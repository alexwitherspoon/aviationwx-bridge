package scheduler

// Target tests for issue #243: SetMaxConcurrent's read-modify-write was
// not atomic. Two concurrent calls read the same workerCount, each spawned
// a full complement with overlapping worker IDs, and the pool ended up
// above the requested cap with workerCount accumulating both deltas. The
// fix reserves the new worker count and ID range under poolMu before
// spawning, so these tests pin the bound under concurrency.

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// startPoolForCapTest starts a worker with two pool goroutines and waits
// for its run() to create the work channel, the state production is in
// when the config-apply path calls SetMaxConcurrent.
func startPoolForCapTest(t *testing.T) *UploadWorker {
	t.Helper()
	w := NewUploadWorker(UploadWorkerConfig{MaxConcurrent: 2})
	t.Cleanup(w.Stop)
	w.Start()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		w.poolMu.Lock()
		started := w.workChan != nil
		w.poolMu.Unlock()
		if started {
			return w
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("upload worker never started its pool")
	return w
}

// releaseHerd runs one call per goroutine, all synchronized so every
// caller is live and spinning before any proceeds. The pre-fix
// read-spawn-add window is microseconds wide; a barrier with channel
// release leaves scheduler wake skew, a spin release puts every caller on
// a core at the same instant.
func releaseHerd(w *UploadWorker, targets []int) {
	var arrived, done sync.WaitGroup
	var ready atomic.Bool
	for _, n := range targets {
		arrived.Add(1)
		done.Add(1)
		go func(n int) {
			defer done.Done()
			arrived.Done()
			for !ready.Load() {
				runtime.Gosched()
			}
			w.SetMaxConcurrent(n)
		}(n)
	}
	arrived.Wait()
	ready.Store(true)
	done.Wait()
}

// TestSetMaxConcurrent_ConcurrentSameTargetRespectsCap: twelve callers
// raising to the same target must leave exactly that many workers, not
// twelve complements.
func TestSetMaxConcurrent_ConcurrentSameTargetRespectsCap(t *testing.T) {
	const rounds = 100
	targets := make([]int, 12)
	for i := range targets {
		targets[i] = 5
	}
	for round := 0; round < rounds; round++ {
		w := startPoolForCapTest(t)
		releaseHerd(w, targets)

		w.poolMu.Lock()
		count := w.workerCount
		w.poolMu.Unlock()
		if count != 5 {
			t.Fatalf("round %d: workerCount = %d after twelve concurrent SetMaxConcurrent(5) calls, want 5", round, count)
		}
	}
}

// TestSetMaxConcurrent_ConcurrentDifferentTargetsRespectMax: concurrent
// raises to different targets must converge on the highest requested cap,
// not stack every caller's complement.
func TestSetMaxConcurrent_ConcurrentDifferentTargetsRespectMax(t *testing.T) {
	const rounds = 100
	targets := []int{3, 5, 8, 10, 4, 6, 9, 7, 3, 5, 8, 10}
	for round := 0; round < rounds; round++ {
		w := startPoolForCapTest(t)
		releaseHerd(w, targets)

		w.poolMu.Lock()
		count := w.workerCount
		w.poolMu.Unlock()
		if count != 10 {
			t.Fatalf("round %d: workerCount = %d after concurrent raises to %v, want 10", round, count, targets)
		}
	}
}
