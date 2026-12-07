package hls

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/schollz/progressbar/v3"
)

func TestFetchSegments_SlowSegmentDoesNotBlockOtherWorkers(t *testing.T) {
	segments := []string{"seg0", "seg1", "seg2"}
	seg2Started := make(chan struct{})
	fetch := func(ctx context.Context, url string) (io.ReadCloser, error) {
		switch url {
		case "seg0":
			select {
			case <-seg2Started:
			case <-time.After(time.Second):
				return nil, errors.New("seg2 never started while seg0 was in flight")
			}
		case "seg2":
			close(seg2Started)
		}
		return io.NopCloser(strings.NewReader(url)), nil
	}
	path := filepath.Join(t.TempDir(), "out.ts")
	err := FetchSegments(context.Background(), segments, FetchOptions{Concurrency: 2, Fetch: fetch, RetryAttempts: 1}, path)
	if err != nil {
		t.Fatalf("FetchSegments: %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "seg0seg1seg2" {
		t.Errorf("output = %q, want playlist order", got)
	}
}

func TestFetchSegments_BoundsStagedSegmentsAheadOfSlowHead(t *testing.T) {
	segments := make([]string, 20)
	for i := range segments {
		segments[i] = fmt.Sprintf("seg%d", i)
	}
	var started atomic.Int32
	var startedWhileHeadBlocked atomic.Int32
	fetch := func(ctx context.Context, url string) (io.ReadCloser, error) {
		started.Add(1)
		if url == "seg0" {
			time.Sleep(50 * time.Millisecond)
			startedWhileHeadBlocked.Store(started.Load())
		}
		return io.NopCloser(strings.NewReader("x")), nil
	}
	path := filepath.Join(t.TempDir(), "out.ts")
	if err := FetchSegments(context.Background(), segments, FetchOptions{Concurrency: 2, Fetch: fetch}, path); err != nil {
		t.Fatalf("FetchSegments: %v", err)
	}
	if got := startedWhileHeadBlocked.Load(); got > 4 {
		t.Errorf("started %d fetches while seg0 was blocked, want <= 4 (2*Concurrency)", got)
	}
}

func TestFetchSegments_CheckpointsContiguousSegmentsBeforeFailure(t *testing.T) {
	segments := []string{"seg0", "seg1", "bad", "seg3"}
	errSentinel := errors.New("boom")
	fetch := func(ctx context.Context, url string) (io.ReadCloser, error) {
		if url == "bad" {
			return nil, errSentinel
		}
		return io.NopCloser(strings.NewReader(url)), nil
	}
	path := filepath.Join(t.TempDir(), "out.ts")
	err := FetchSegments(context.Background(), segments, FetchOptions{Concurrency: 1, Fetch: fetch, RetryAttempts: 1}, path)
	if !errors.Is(err, errSentinel) {
		t.Fatalf("err = %v, want wrapped sentinel", err)
	}
	manifest, err := LoadManifest(path + ".part")
	if err != nil || manifest == nil {
		t.Fatalf("LoadManifest = %v, %v", manifest, err)
	}
	if manifest.Completed != 2 || !manifest.ValidOutput(path) {
		t.Errorf("manifest = %+v, want Completed=2 matching output size", manifest)
	}
}

func TestFetchSegments_FailureRemovesStagedSegments(t *testing.T) {
	segments := make([]string, 10)
	for i := range segments {
		segments[i] = fmt.Sprintf("seg%d", i)
	}
	fetch := func(ctx context.Context, url string) (io.ReadCloser, error) {
		if url == "seg0" {
			time.Sleep(10 * time.Millisecond)
			return nil, errors.New("head failed")
		}
		return io.NopCloser(strings.NewReader(url)), nil
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "out.ts")
	if err := FetchSegments(context.Background(), segments, FetchOptions{Concurrency: 4, Fetch: fetch, RetryAttempts: 1}, path); err == nil {
		t.Fatal("expected error, got nil")
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".segment-") {
			t.Errorf("staged segment %q left behind after failure", entry.Name())
		}
	}
}

func TestProduceJobs_EmitsRemainingSegmentsInOrder(t *testing.T) {
	window := make(chan struct{}, 10)
	jobs := produceJobs(context.Background(), []string{"a", "b", "c"}, 1, window)
	var got []segmentJob
	for job := range jobs {
		got = append(got, job)
	}
	want := []segmentJob{{index: 1, url: "b"}, {index: 2, url: "c"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("jobs = %v, want %v", got, want)
	}
}

func TestProduceJobs_StopsWhenWindowFullAndContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	window := make(chan struct{}, 1)
	jobs := produceJobs(ctx, []string{"a", "b", "c"}, 0, window)
	<-jobs
	cancel()
	for range jobs {
	}
	if len(window) != 1 {
		t.Errorf("window slots taken = %d, want 1", len(window))
	}
}

func TestStageWorkers_ClosesResultsAfterAllJobs(t *testing.T) {
	jobs := make(chan segmentJob, 3)
	for i := range 3 {
		jobs <- segmentJob{index: i, url: fmt.Sprint(i)}
	}
	close(jobs)
	opts := FetchOptions{Concurrency: 2, RetryAttempts: 1, Fetch: func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("x")), nil
	}}
	seen := 0
	for result := range stageWorkers(context.Background(), jobs, opts, filepath.Join(t.TempDir(), "out.ts")) {
		if result.err != nil {
			t.Errorf("result %d err = %v", result.index, result.err)
		}
		_ = os.Remove(result.path)
		seen++
	}
	if seen != 3 {
		t.Errorf("results = %d, want 3", seen)
	}
}

func newTestCollector(t *testing.T, window chan struct{}) (*segmentCollector, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out.ts")
	state, err := openFreshState([]string{"a", "b", "c"}, path+".part", path)
	if err != nil {
		t.Fatalf("openFreshState: %v", err)
	}
	t.Cleanup(func() { _ = state.output.Close() })
	return newSegmentCollector(state, window, progressbar.DefaultBytesSilent(-1, "")), path
}

func stageTestSegment(t *testing.T, dir, body string) string {
	t.Helper()
	path, err := writeSegmentStream(filepath.Join(dir, "out.ts"), strings.NewReader(body))
	if err != nil {
		t.Fatalf("writeSegmentStream: %v", err)
	}
	return path
}

func TestSegmentCollector_AppendsOutOfOrderResultsInPlaylistOrder(t *testing.T) {
	window := make(chan struct{}, 3)
	collector, path := newTestCollector(t, window)
	dir := filepath.Dir(path)
	results := make(chan stagedSegment, 3)
	for _, index := range []int{2, 0, 1} {
		window <- struct{}{}
		results <- stagedSegment{index: index, path: stageTestSegment(t, dir, fmt.Sprint(index))}
	}
	close(results)
	if err := collector.collect(results, func() {}); err != nil {
		t.Fatalf("collect: %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "012" {
		t.Errorf("output = %q, want %q", got, "012")
	}
	if len(window) != 0 {
		t.Errorf("window slots still taken = %d, want 0", len(window))
	}
	if collector.state.manifest.Completed != 3 {
		t.Errorf("manifest.Completed = %d, want 3", collector.state.manifest.Completed)
	}
}

func TestSegmentCollector_ErrorCancelsAndCleansUpLaterResults(t *testing.T) {
	window := make(chan struct{}, 3)
	collector, path := newTestCollector(t, window)
	dir := filepath.Dir(path)
	errSentinel := errors.New("boom")
	late := stageTestSegment(t, dir, "late")
	pending := stageTestSegment(t, dir, "pending")
	results := make(chan stagedSegment, 3)
	results <- stagedSegment{index: 1, path: pending}
	results <- stagedSegment{index: 0, err: errSentinel}
	results <- stagedSegment{index: 2, path: late}
	close(results)
	cancelled := false
	err := collector.collect(results, func() { cancelled = true })
	if !errors.Is(err, errSentinel) || !cancelled {
		t.Fatalf("collect = %v, cancelled = %v; want sentinel and cancel", err, cancelled)
	}
	for _, staged := range []string{late, pending} {
		if _, statErr := os.Stat(staged); !os.IsNotExist(statErr) {
			t.Errorf("staged segment %q not removed", staged)
		}
	}
}

func TestSegmentCollector_FlushWaitsForHeadSegment(t *testing.T) {
	window := make(chan struct{}, 2)
	collector, path := newTestCollector(t, window)
	window <- struct{}{}
	if err := collector.accept(stagedSegment{index: 1, path: stageTestSegment(t, filepath.Dir(path), "b")}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if collector.next != 0 || len(window) != 1 {
		t.Errorf("next = %d, window = %d; want nothing flushed before head", collector.next, len(window))
	}
	cleanupSegmentFiles([]string{collector.pending[1]})
}
