/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package run

import (
	"context"
	"errors"
	"math/rand"
	"time"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// LeaseSeconds is the default claim lease window. PRD docs/04-prd-scale-out.md
// §6.6 picked 5 minutes: long enough to absorb a transient pull or push that
// stalls, short enough that a dead worker's claims can be reassigned without
// holding the whole run hostage.
const LeaseSeconds = 300

// LeaseRefreshInterval is how often the worker's lease-refresh goroutine
// re-claims each in-flight job. Set to LeaseSeconds/3 so two consecutive
// missed refreshes still leave the lease alive. The actual refresh is a
// re-Claim by the same workerID — Memory's claim semantics treat
// idempotent re-claim as a no-op refresh, and DynamoDB's ConditionExpression
// allows it via the "claimed_by = :worker" alternative branch.
const LeaseRefreshInterval = LeaseSeconds / 3 * time.Second

// WorkerLoopConfig controls a single worker's claim-and-run loop.
//
// The loop has no concurrency knob — the worker is the unit of
// concurrency in the scale-out design (PRD §11.4: "worker count =
// node count"). A single worker pulls jobs serially.
type WorkerLoopConfig struct {
	// WorkerID identifies this worker for the lease record. Typical
	// value is the K8s pod name (HOSTNAME env var).
	WorkerID string

	// Jobs is the candidate set to attempt claims against. The
	// worker shuffles them locally so co-running workers don't
	// lockstep on the same first job and stack up retry pressure
	// on each other's lease checks.
	Jobs []mover.Job

	// Store is the same Store the operator uses; the worker
	// claims through it and persists results through it.
	Store state.Store

	// Deps is the per-job dependency bundle (copier, metrics,
	// retry policy, rate limiters). The worker pod constructs
	// one Deps at startup and reuses it for the whole loop.
	Deps *RunOneDeps

	// LeaseSeconds overrides the default claim lease window.
	// Zero falls back to the package-level LeaseSeconds.
	LeaseSeconds int

	// Now is injectable for tests that need to drive the lease
	// refresher deterministically. Nil falls back to time.Now.
	Now func() time.Time

	// Rand is injectable for tests that want a deterministic
	// shuffle order. Nil falls back to a fresh source seeded
	// from time.Now().UnixNano() — every worker pod gets a
	// different ordering.
	Rand *rand.Rand
}

// WorkerLoop runs the claim loop until either:
//
//   - one full pass over Jobs finishes with zero successful claims
//     (the run is considered done from this worker's POV — every
//     remaining job is held by another worker or is terminal), or
//   - the context is canceled (graceful shutdown / pod SIGTERM).
//
// Returns the number of jobs this worker successfully ran (sum of
// claimed and completed) and any non-recoverable error. Per-job
// failures land in the Store as JobResult.Status=Failed and don't
// surface here — same contract as RunOne.
//
// The contract is intentionally simple. There's no "do N jobs and
// exit" knob; the loop runs until the queue is drained from this
// worker's POV. The K8s Job manages worker lifecycle.
func WorkerLoop(ctx context.Context, cfg WorkerLoopConfig) (int, error) {
	if cfg.WorkerID == "" {
		return 0, errors.New("run: WorkerLoop requires a non-empty WorkerID")
	}
	if cfg.Store == nil {
		return 0, errors.New("run: WorkerLoop requires a Store")
	}
	if cfg.Deps == nil {
		return 0, errors.New("run: WorkerLoop requires a Deps")
	}
	lease := cfg.LeaseSeconds
	if lease <= 0 {
		lease = LeaseSeconds
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	// Shuffle the candidate set so concurrent workers don't lock-
	// step on the same first job. Local shuffle: cheap, no shared
	// state, no DB cost.
	jobs := append([]mover.Job(nil), cfg.Jobs...)
	r := cfg.Rand
	if r == nil {
		r = rand.New(rand.NewSource(now().UnixNano()))
	}
	r.Shuffle(len(jobs), func(i, j int) { jobs[i], jobs[j] = jobs[j], jobs[i] })

	completed := 0
	for {
		if err := ctx.Err(); err != nil {
			return completed, nil
		}
		claimsThisPass := 0
		for _, job := range jobs {
			if err := ctx.Err(); err != nil {
				return completed, nil
			}
			ok, err := cfg.Store.Claim(ctx, job.ID, cfg.WorkerID, lease, now)
			if err != nil {
				// Store.Claim transient errors don't abort the
				// loop — the next pass retries. A persistent
				// store outage will manifest as the whole pass
				// returning zero claims and we'll exit naturally.
				continue
			}
			if !ok {
				// Claim was rejected — either a peer holds the lease, or
				// the row is already terminal. We deliberately emit NO
				// metric here.
				//
				// History: this branch used to emit a Skipped metric for
				// every terminal-because-rejected row, "so the dashboard
				// shows data on resumability-only runs." But a single
				// worker cannot tell a genuine prior-run skip from a peer
				// finishing the job during THIS run — and attempts to
				// distinguish them via UpdatedAt vs a run-start time fail
				// because worker pods run on nodes with clocks skewed by
				// minutes, making the comparison non-deterministic (the
				// phantom "392/68/122 skipped" on an 80-image run).
				//
				// The authoritative skip count is computed elsewhere from
				// a single clock: the reconciler's refreshSnapshot reads
				// all job rows from DDB and classifies pre-run-terminal
				// rows as Skipped (scaleout_runner.go). That drives the CR
				// status and the DDB-backed heatmap, both of which have
				// always been correct. Genuine resumability skips that a
				// worker actually claims+processes are still recorded by
				// RunOne's checkResumable path. So dropping the emission
				// here loses nothing authoritative and removes the bug.
				continue
			}

			// Hold the lease while RunOne executes. The refresher
			// re-claims via the same workerID, which DDB and
			// Memory both accept as a lease refresh.
			runCtx, cancel := context.WithCancel(ctx)
			refresherDone := startLeaseRefresher(runCtx, cfg.Store, job.ID, cfg.WorkerID, lease, now)

			_, _ = RunOne(runCtx, job, cfg.Deps)
			cancel()
			<-refresherDone

			completed++
			claimsThisPass++
		}
		if claimsThisPass == 0 {
			// Full pass with zero claims — every job is taken or
			// terminal. The K8s Job aggregates "is this run
			// truly done?" by watching DDB totals; this worker's
			// contribution is finished.
			return completed, nil
		}
	}
}

// startLeaseRefresher spawns a goroutine that re-Claims the job
// every LeaseRefreshInterval to keep the lease alive while RunOne
// executes. Returns a channel that closes when the refresher exits
// (ctx done). The worker waits on it before moving on so we don't
// orphan a refresher writing to a stale lease.
func startLeaseRefresher(ctx context.Context, store state.Store, jobID, workerID string, leaseSeconds int, now func() time.Time) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(LeaseRefreshInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				// Best-effort refresh — failures here are
				// non-fatal. If the lease genuinely expires, the
				// next worker reclaims and the original copy
				// either finishes (DDB write wins) or is
				// stomped (DDB last-write-wins). Either way, the
				// idempotent HEAD-on-destination check in copy
				// keeps us from double-pushing layers.
				_, _ = store.Claim(ctx, jobID, workerID, leaseSeconds, now)
			}
		}
	}()
	return done
}

