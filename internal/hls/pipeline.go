package hls

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/schollz/progressbar/v3"
)

// The segment download is a three-stage channel pipeline:
//
//	produceJobs ──jobs──▶ stageWorkers (×Concurrency) ──results──▶ segmentCollector
//
// Workers pull jobs as soon as they are free, so a slow segment no longer
// stalls a whole batch. The collector is the only goroutine that touches the
// output file and the resume manifest, and it restores playlist order.

// segmentJob is one segment queued for staging; index is its playlist position.
type segmentJob struct {
	index int
	url   string
}

// stagedSegment is a worker's outcome for one job. When err is nil, path names
// a temp file holding the segment body.
type stagedSegment struct {
	index int
	path  string
	err   error
}

// produceJobs emits jobs for segments[start:] in playlist order. Before each
// job it takes a slot in window, which the collector frees after appending a
// segment. This bounds how many segments can sit staged on disk while workers
// run ahead of a slow head segment. The returned channel is closed when every
// job is sent or ctx is cancelled.
func produceJobs(ctx context.Context, segments []string, start int, window chan<- struct{}) <-chan segmentJob {
	jobs := make(chan segmentJob)
	go func() {
		defer close(jobs)
		for i := start; i < len(segments); i++ {
			if !sendJob(ctx, jobs, window, segmentJob{index: i, url: segments[i]}) {
				return
			}
		}
	}()
	return jobs
}

// sendJob waits for a free window slot, then hands job to a worker. It reports
// false when ctx is cancelled first.
func sendJob(ctx context.Context, jobs chan<- segmentJob, window chan<- struct{}, job segmentJob) bool {
	select {
	case window <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	select {
	case jobs <- job:
		return true
	case <-ctx.Done():
		return false
	}
}

// stageWorkers starts opts.Concurrency workers that stage each job to a temp
// file and report on the returned channel. That channel is closed once jobs is
// drained and every worker has exited, so callers must read it to completion.
func stageWorkers(ctx context.Context, jobs <-chan segmentJob, opts FetchOptions, outputPath string) <-chan stagedSegment {
	results := make(chan stagedSegment)
	var wg sync.WaitGroup
	for range opts.Concurrency {
		wg.Go(func() { stageJobs(ctx, jobs, results, opts, outputPath) })
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	return results
}

// stageJobs is one worker's loop: stage each job and send its outcome.
func stageJobs(ctx context.Context, jobs <-chan segmentJob, results chan<- stagedSegment, opts FetchOptions, outputPath string) {
	for job := range jobs {
		path, err := stageSegmentWithRetry(ctx, job.url, outputPath, opts)
		if err != nil {
			err = fmt.Errorf("fetch and stage segment %s: %w", job.url, err)
		}
		results <- stagedSegment{index: job.index, path: path, err: err}
	}
}

// segmentCollector is the pipeline's sink. It buffers out-of-order results,
// appends the contiguous run starting at next to the output, checkpoints the
// resume manifest, and frees one window slot per appended segment.
type segmentCollector struct {
	state   *fetchState
	window  <-chan struct{}
	bar     *progressbar.ProgressBar
	pending map[int]string
	next    int
}

// newSegmentCollector returns a collector that resumes at state.completed.
func newSegmentCollector(state *fetchState, window <-chan struct{}, bar *progressbar.ProgressBar) *segmentCollector {
	return &segmentCollector{
		state:   state,
		window:  window,
		bar:     bar,
		pending: make(map[int]string),
		next:    state.completed,
	}
}

// collect drains results until the workers close it. On the first error it
// calls cancel so the producer and workers stop, then keeps draining (deleting
// staged files) so no worker blocks on send. It returns that first error.
func (c *segmentCollector) collect(results <-chan stagedSegment, cancel context.CancelFunc) error {
	var firstErr error
	for result := range results {
		if firstErr != nil {
			cleanupSegmentFiles([]string{result.path})
			continue
		}
		if err := c.accept(result); err != nil {
			firstErr = err
			cancel()
		}
	}
	cleanupSegmentFiles(slices.Collect(maps.Values(c.pending)))
	return firstErr
}

// accept records one worker result and flushes any segments it unblocks.
func (c *segmentCollector) accept(result stagedSegment) error {
	if result.err != nil {
		return result.err
	}
	c.pending[result.index] = result.path
	return c.flush()
}

// flush appends every buffered segment contiguous with next, then saves a
// checkpoint so an interruption here leaves a resumable state.
func (c *segmentCollector) flush() error {
	ready := c.takeContiguous()
	if len(ready) == 0 {
		return nil
	}
	err := c.state.appendBatch(ready, c.bar)
	for range ready {
		<-c.window
	}
	if err != nil {
		cleanupSegmentFiles(ready)
		return err
	}
	return c.state.recordBatch(len(ready))
}

// takeContiguous removes and returns the buffered paths for next, next+1, ...
func (c *segmentCollector) takeContiguous() []string {
	var ready []string
	for path, ok := c.pending[c.next]; ok; path, ok = c.pending[c.next] {
		ready = append(ready, path)
		delete(c.pending, c.next)
		c.next++
	}
	return ready
}
