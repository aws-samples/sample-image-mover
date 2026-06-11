/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package run

import (
	"context"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/copy"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

func TestWorkerLoop_RunsAllJobsForSingleWorker(t *testing.T) {
	jobs := []mover.Job{newJob("a"), newJob("b"), newJob("c"), newJob("d")}
	c := &fakeCopier{}
	s := state.NewMemory()
	deps := makeDeps(t, c, s)

	completed, err := WorkerLoop(context.Background(), WorkerLoopConfig{
		WorkerID: "w1",
		Jobs:     jobs,
		Store:    s,
		Deps:     deps,
		// Deterministic shuffle keeps the test order-stable.
		Rand: rand.New(rand.NewSource(1)),
	})
	require.NoError(t, err)
	assert.Equal(t, 4, completed)
	assert.Equal(t, int32(4), c.calls.Load())

	// All four results should be persisted as Succeeded.
	for _, j := range jobs {
		got, err := s.Get(context.Background(), j.ID)
		require.NoError(t, err)
		assert.Equal(t, mover.StatusSucceeded, got.Status)
	}
}

func TestWorkerLoop_TwoWorkersClaimDisjointSubsets(t *testing.T) {
	// Property: two workers running concurrently against the same
	// job set never run the same jobID twice. Each worker claims
	// some subset; the union is everything.
	jobs := make([]mover.Job, 20)
	for i := range jobs {
		jobs[i] = newJob(string(rune('a' + i)))
	}
	// Small delay per copy so the two goroutines actually interleave.
	// Without it, the fast worker can occasionally drain the entire
	// queue before the second one calls Claim once — which is
	// technically valid behavior of WorkerLoop, but defeats the
	// "two workers split the work" property this test asserts.
	c := &fakeCopier{delay: 5 * time.Millisecond}
	s := state.NewMemory()
	deps := makeDeps(t, c, s)

	var wg sync.WaitGroup
	completed := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			n, err := WorkerLoop(context.Background(), WorkerLoopConfig{
				WorkerID: "w" + string(rune('1'+idx)),
				Jobs:     jobs,
				Store:    s,
				Deps:     deps,
				Rand:     rand.New(rand.NewSource(int64(idx + 1))),
			})
			require.NoError(t, err)
			completed[idx] = n
		}(i)
	}
	wg.Wait()

	// Total claimed == 20, no duplicate copies.
	assert.Equal(t, 20, completed[0]+completed[1], "every job claimed exactly once across the workers")
	// Both workers should have done some work.
	assert.Greater(t, completed[0], 0, "worker 1 should claim at least one job")
	assert.Greater(t, completed[1], 0, "worker 2 should claim at least one job")
	// Copier was called exactly 20 times — no double-runs.
	assert.Equal(t, int32(20), c.calls.Load())

	for _, j := range jobs {
		got, err := s.Get(context.Background(), j.ID)
		require.NoError(t, err)
		assert.Equal(t, mover.StatusSucceeded, got.Status)
	}
}

func TestWorkerLoop_ExitsWhenNoClaimable(t *testing.T) {
	// Pre-populate every job as terminal so the loop's first pass
	// claims nothing and exits cleanly. The worker's claim-rejection
	// branch emits NO metric (the authoritative skip count comes from
	// the reconciler's snapshot, on a single clock — see worker.go),
	// so we assert zero copier calls and zero Skipped metrics from this
	// path regardless of how the rows became terminal.
	jobs := []mover.Job{newJob("a"), newJob("b")}
	c := &fakeCopier{}
	s := state.NewMemory()
	for _, j := range jobs {
		require.NoError(t, s.Put(context.Background(), mover.JobResult{
			Job: j, Status: mover.StatusSucceeded,
		}))
	}
	deps := makeDeps(t, c, s)
	deps.Metrics = metrics.New()
	reg := prometheus.NewRegistry()
	deps.Metrics.MustRegister(reg)

	completed, err := WorkerLoop(context.Background(), WorkerLoopConfig{
		WorkerID: "w1",
		Jobs:     jobs,
		Store:    s,
		Deps:     deps,
		Rand:     rand.New(rand.NewSource(1)),
	})
	require.NoError(t, err)
	assert.Equal(t, 0, completed)
	assert.Equal(t, int32(0), c.calls.Load(), "no copier calls when every job is already terminal")

	// The claim loop must not emit Skipped metrics — doing so per
	// terminal-claim-rejected row is exactly the clock-skew-dependent
	// phantom-skip bug we removed.
	mfs, err := reg.Gather()
	require.NoError(t, err)
	skipped := jobsTotalForStatus(mfs, "Skipped")
	assert.Equal(t, float64(0), skipped,
		"claim loop must NOT emit Skipped metrics (authoritative count is the reconciler's)")
}

func TestWorkerLoop_NoSkipMetricForTerminalRows(t *testing.T) {
	// Regression guard for the phantom-skip bug: NO matter how many
	// jobs are already terminal (prior run OR peer contention), the
	// worker's claim loop emits zero Skipped metrics. Cross-pod
	// timestamp comparison can't reliably distinguish the two under
	// clock skew, so we don't try — the reconciler owns the count.
	jobs := []mover.Job{newJob("a"), newJob("b"), newJob("c")}
	c := &fakeCopier{}
	s := state.NewMemory()
	for _, j := range jobs {
		require.NoError(t, s.Put(context.Background(), mover.JobResult{
			Job: j, Status: mover.StatusSucceeded,
		}))
	}
	deps := makeDeps(t, c, s)
	deps.Metrics = metrics.New()
	reg := prometheus.NewRegistry()
	deps.Metrics.MustRegister(reg)

	_, err := WorkerLoop(context.Background(), WorkerLoopConfig{
		WorkerID: "w1",
		Jobs:     jobs,
		Store:    s,
		Deps:     deps,
		Rand:     rand.New(rand.NewSource(1)),
	})
	require.NoError(t, err)

	mfs, err := reg.Gather()
	require.NoError(t, err)
	assert.Equal(t, float64(0), jobsTotalForStatus(mfs, "Skipped"),
		"terminal rows must never produce a claim-loop Skipped metric")
}

// jobsTotalForStatus sums image_mover_jobs_total{status=<status>}
// across all label combinations. Helper for the worker tests above.
func jobsTotalForStatus(mfs []*dto.MetricFamily, status string) float64 {
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != "image_mover_jobs_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := false
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "status" && lp.GetValue() == status {
					matched = true
					break
				}
			}
			if matched {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

func TestWorkerLoop_RespectsContextCancellation(t *testing.T) {
	jobs := []mover.Job{newJob("a"), newJob("b"), newJob("c")}
	// Slow copier so the cancel lands while the worker is mid-job.
	c := &fakeCopier{delay: 200 * time.Millisecond}
	s := state.NewMemory()
	deps := makeDeps(t, c, s)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	completed, err := WorkerLoop(ctx, WorkerLoopConfig{
		WorkerID: "w1",
		Jobs:     jobs,
		Store:    s,
		Deps:     deps,
		Rand:     rand.New(rand.NewSource(1)),
	})
	require.NoError(t, err, "context cancellation is not an error")
	// At most 1 job got fully done (the in-flight one when cancel fires).
	// The point is the loop exits cleanly instead of running through.
	assert.LessOrEqual(t, completed, 1)
}

func TestWorkerLoop_RequiresWorkerIDStoreDeps(t *testing.T) {
	cases := []struct {
		name string
		cfg  WorkerLoopConfig
	}{
		{"missing worker id", WorkerLoopConfig{Store: state.NewMemory(), Deps: &RunOneDeps{}}},
		{"missing store", WorkerLoopConfig{WorkerID: "w", Deps: &RunOneDeps{}}},
		{"missing deps", WorkerLoopConfig{WorkerID: "w", Store: state.NewMemory()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := WorkerLoop(context.Background(), tc.cfg)
			assert.Error(t, err)
		})
	}
}

func TestWorkerLoop_FailedJobIsRetriableOnNextPass(t *testing.T) {
	// First copy fails (transient), second succeeds. The worker
	// should claim, fail, then be allowed to re-claim on a
	// subsequent pass and succeed. Same workerID is treated as a
	// lease refresh so the second claim is accepted.
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {
			{Status: mover.StatusFailed, Err: testRetryableErr()},
			{Status: mover.StatusSucceeded},
		},
	}}
	s := state.NewMemory()
	deps := makeDeps(t, c, s)
	deps.Retry = RetryPolicy{MaxAttempts: 1, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond}

	// Single-worker, single-job loop. Pass 1 fails (Failed result
	// persists, claim still held by w1). Pass 2: claim is held by
	// w1, idempotent re-claim allowed, RunOne sees Failed-prior so
	// it re-runs the copy → Succeeded.
	//
	// Today's loop exits after a pass with zero claims, so this
	// test specifically asserts the *single-pass* behavior: failed
	// jobs leave the row in a state where the same worker can
	// re-claim it. We test the multi-pass dynamic via direct
	// Claim+RunOne calls below to keep the loop's behavior tight.

	c.calls.Store(0)

	// Direct claim + RunOne to mimic two-pass behavior.
	ctx := context.Background()
	now := time.Now
	ok, _ := s.Claim(ctx, "a", "w1", LeaseSeconds, now)
	assert.True(t, ok, "first claim must succeed")
	r1, _ := RunOne(ctx, newJob("a"), deps)
	assert.Equal(t, mover.StatusFailed, r1.Status)

	// Same worker re-claims (idempotent refresh).
	ok, _ = s.Claim(ctx, "a", "w1", LeaseSeconds, now)
	assert.True(t, ok, "same worker re-claim is allowed")
	r2, _ := RunOne(ctx, newJob("a"), deps)
	assert.Equal(t, mover.StatusSucceeded, r2.Status)

	got, err := s.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, mover.StatusSucceeded, got.Status)
}

// testRetryableErr returns an error that isRetryable classifies as
// transient. We pick a generic error here — any non-Auth, non-NotFound
// error is retried per pkg/mover/run/run.go.
func testRetryableErr() error {
	return &copyTestErr{msg: "transient"}
}

type copyTestErr struct{ msg string }

func (e *copyTestErr) Error() string { return e.msg }
