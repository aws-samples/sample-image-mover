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
	"sync"

	"k8s.io/apimachinery/pkg/types"

	"github.com/jicowan/image-mover/pkg/mover"
)

// Runner is what the reconciler asks to actually execute a plan. The
// production implementation builds an engine + copier per CR; tests can
// substitute a fake that returns canned counts.
//
// Start kicks off the run asynchronously — it returns immediately. The
// returned Handle is used by subsequent Reconcile calls to read progress and
// detect completion. Cancel() stops a run mid-flight; the handle still
// reports the final counts on the next Snapshot.
type Runner interface {
	Start(ctx context.Context, planned *PlannedRun) RunHandle
}

// RunHandle is the live state of one MigrationRun's worker pool.
type RunHandle interface {
	// Snapshot returns the current per-status counters. Safe to call from any
	// goroutine, including before the run finishes.
	Snapshot() RunSnapshot
	// Done returns a channel that closes when the run reaches a terminal state.
	Done() <-chan struct{}
	// Cancel asks the run to stop. Done will close once in-flight workers exit.
	Cancel()
}

// RunSnapshot is the reconciler-visible view of a Run's progress.
type RunSnapshot struct {
	Planned    int64
	Succeeded  int64
	Skipped    int64
	Failed     int64
	InProgress int64
}

// activeRun bundles the planned run + run handle for one in-flight MigrationRun.
type activeRun struct {
	planned *PlannedRun
	handle  RunHandle
}

// activeRuns holds in-flight runs keyed by NamespacedName. It survives across
// reconciles within a single controller process; on controller restart, the
// reconciler observes that there's no handle and replans.
type activeRuns struct {
	mu   sync.Mutex
	runs map[types.NamespacedName]*activeRun
}

func newActiveRuns() *activeRuns {
	return &activeRuns{runs: make(map[types.NamespacedName]*activeRun)}
}

func (a *activeRuns) setPlan(key types.NamespacedName, p *PlannedRun) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.runs[key]
	if !ok {
		r = &activeRun{}
		a.runs[key] = r
	}
	r.planned = p
}

func (a *activeRuns) setHandle(key types.NamespacedName, h RunHandle) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.runs[key]
	if !ok {
		r = &activeRun{}
		a.runs[key] = r
	}
	r.handle = h
}

func (a *activeRuns) plan(key types.NamespacedName) *PlannedRun {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.runs[key]; ok {
		return r.planned
	}
	return nil
}

func (a *activeRuns) handle(key types.NamespacedName) RunHandle {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.runs[key]; ok {
		return r.handle
	}
	return nil
}

func (a *activeRuns) drop(key types.NamespacedName) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.runs[key]; ok {
		if r.handle != nil {
			r.handle.Cancel()
		}
		delete(a.runs, key)
	}
}

// inMemoryHandle is a Runner+RunHandle wrapper around a mover engine run that
// runs in a goroutine and exposes a snapshot atomically.
type inMemoryHandle struct {
	mu        sync.RWMutex
	snap      RunSnapshot
	done      chan struct{}
	cancelCtx context.CancelFunc
}

func (h *inMemoryHandle) Snapshot() RunSnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.snap
}

func (h *inMemoryHandle) Done() <-chan struct{} { return h.done }

func (h *inMemoryHandle) Cancel() {
	if h.cancelCtx != nil {
		h.cancelCtx()
	}
}

func (h *inMemoryHandle) update(s RunSnapshot) {
	h.mu.Lock()
	h.snap = s
	h.mu.Unlock()
}

// translateResult converts a finished engine.Result into a RunSnapshot. Total
// minus terminals = InProgress (always 0 once Done has fired, but reused by
// tests that snapshot pre-completion).
func translateResult(planned int64, succeeded, skipped, failed int64) RunSnapshot {
	terminal := succeeded + skipped + failed
	return RunSnapshot{
		Planned:    planned,
		Succeeded:  succeeded,
		Skipped:    skipped,
		Failed:     failed,
		InProgress: planned - terminal,
	}
}

// jobsCount lets the runner avoid pulling in pkg/mover/plan in this file
// just for the slice length.
func jobsCount(jobs []mover.Job) int64 { return int64(len(jobs)) }
