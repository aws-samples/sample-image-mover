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

package controller

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/jicowan/image-mover/pkg/mover/copy"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/referrers"
	"github.com/jicowan/image-mover/pkg/mover/run"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// DefaultDestPushesPerSec is the default per-destination-account push rate the
// engine applies when a MigrationRun doesn't set spec.concurrency.perDestAccountPushesPerSec.
// AWS's documented PutImage quota is 10 TPS per account/region; we leave 20%
// headroom for retries to flow through without immediately tripping ECR's
// throttling.
const DefaultDestPushesPerSec = 8

// EngineRunner is the production Runner. It wraps a run.Engine in a goroutine
// and exposes a RunHandle that the reconciler polls.
//
// The store and destination keychain are shared across CRs (cross-product
// idempotency, single operator-pod ECR identity). Source auth is per-CR, so
// we build a fresh Copier and Discoverer per Start using the PlannedRun's
// SourceAuth.
type EngineRunner struct {
	DestKeychain authn.Keychain
	Store        state.Store
	Workers      int

	// Metrics, when non-nil, is forwarded into run.Options so the engine
	// records jobs/throttles/referrers; passed nil means metrics-off.
	Metrics *metrics.Collectors

	// BaseLogger is the controller-runtime logger the engine borrows for
	// per-job log lines. The Runner wraps it with migration_id per CR so
	// every job line is correlatable. Zero value is safe (no log lines emitted).
	BaseLogger logr.Logger

	// DisableReferrers, when true, skips referrer discovery and copy globally.
	// The CRD has its own per-run DisableReferrers field; that wiring lands
	// when the reconciler reads spec.disableReferrers (M3 follow-up).
	DisableReferrers bool
}

// NewEngineRunner constructs the production Runner.
func NewEngineRunner(kc authn.Keychain, s state.Store, workers int, m *metrics.Collectors, baseLog logr.Logger) *EngineRunner {
	if workers < 1 {
		workers = 8
	}
	return &EngineRunner{DestKeychain: kc, Store: s, Workers: workers, Metrics: m, BaseLogger: baseLog}
}

// Start kicks off the engine in a goroutine and returns a handle the
// reconciler can poll. The provided ctx is used as the parent for the
// per-run context — cancelling it cancels every active run.
func (r *EngineRunner) Start(parent context.Context, planned *PlannedRun) RunHandle {
	ctx, cancel := context.WithCancel(parent)
	jobs := planned.Plan.Jobs
	h := &inMemoryHandle{
		done:      make(chan struct{}),
		cancelCtx: cancel,
		snap:      translateResult(int64(len(jobs)), 0, 0, 0),
	}

	copier := &copy.Copier{
		SourceAuth:   planned.SourceAuth,
		DestKeychain: r.DestKeychain,
		Insecure:     planned.SourceInsecure,
	}
	var disc run.Discoverer
	if !r.DisableReferrers && !planned.DisableReferrers {
		disc = &referrers.Discoverer{Auth: planned.SourceAuth, Insecure: planned.SourceInsecure}
	}

	jobLog := newJobLogger(r.BaseLogger, planned.MigrationID)

	destRate := planned.PerDestAccountPushesPerSec
	if destRate == 0 {
		destRate = DefaultDestPushesPerSec
	}

	eng, err := run.NewEngine(copier, r.Store, run.Options{
		Workers:                    r.Workers,
		Discoverer:                 disc,
		Metrics:                    r.Metrics,
		Logger:                     jobLog,
		PerDestAccountPushesPerSec: destRate,
		PerSourcePullsPerSec:       planned.PerSourcePullsPerSec,
	})
	if err != nil {
		go func() {
			h.update(RunSnapshot{Planned: int64(len(jobs)), Failed: int64(len(jobs))})
			close(h.done)
		}()
		return h
	}

	go func() {
		defer close(h.done)
		stop := make(chan struct{})
		go r.tickSnapshot(ctx, planned, h, stop)
		res := eng.Run(ctx, jobs)
		close(stop)
		h.update(translateResult(int64(len(jobs)), res.Succeeded, res.Skipped, res.Failed))
	}()
	return h
}

// tickSnapshot polls the state store and updates the handle's snapshot until
// the run completes or ctx cancels. We tally by walking List() since the
// engine doesn't expose a partial-progress channel — keeping it pull-based
// avoids racing on close.
func (r *EngineRunner) tickSnapshot(ctx context.Context, planned *PlannedRun, h *inMemoryHandle, stop <-chan struct{}) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C:
			r.refreshSnapshot(ctx, planned, h)
		}
	}
}

func (r *EngineRunner) refreshSnapshot(ctx context.Context, planned *PlannedRun, h *inMemoryHandle) {
	jobs := planned.Plan.Jobs
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	results, err := r.Store.GetMany(ctx, ids)
	if err != nil {
		return
	}
	var succ, skip, fail int64
	for _, jr := range results {
		switch jr.Status {
		case "Succeeded":
			succ++
		case "Skipped":
			skip++
		case "Failed":
			fail++
		}
	}
	h.update(translateResult(int64(len(jobs)), succ, skip, fail))
}
