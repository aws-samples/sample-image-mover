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
	"sync"
	"sync/atomic"
	"time"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/copy"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/referrers"
	"github.com/jicowan/image-mover/pkg/mover/source"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// Copier is the interface the worker pool consumes. The production
// implementation is *copy.Copier; tests use a fake.
type Copier interface {
	Copy(ctx context.Context, job mover.Job) copy.CopyResult
	CopyReferrer(ctx context.Context, j copy.ReferrerJob) copy.CopyResult
}

// Discoverer finds referrers (signatures, SBOMs, attestations) for a copied
// parent image. Implementations live in pkg/mover/referrers.
type Discoverer interface {
	Discover(ctx context.Context, repo, digest string) ([]referrers.Referrer, error)
}

// Logger receives one structured event per job state transition. The engine
// uses it to publish the per-job correlation lines the PRD calls for; the
// reconciler wires a logger that injects migration_id into every record.
//
// Defining a small interface here means the engine doesn't depend on
// controller-runtime's logr or any specific logging library.
type Logger interface {
	// Job is called when a job reaches a terminal state. status is one of
	// "Succeeded", "Skipped", "Failed". For Failed, err is the underlying
	// error; for the others, err is nil.
	Job(jobID, sourceRef, destRef, status string, attempt int, durationSec float64, bytes int64, err error)
}

// RetryPolicy controls how transient failures are retried per job.
//
// Transient = source ThrottleError, source ServerError, or any non-classified
// network error. AuthError and NotFoundError are non-retryable: bad auth or a
// missing tag won't fix itself by waiting.
type RetryPolicy struct {
	// MaxAttempts is the inclusive cap on attempts. 1 = no retries.
	MaxAttempts int
	// InitialDelay is the first backoff delay; subsequent delays double up to MaxDelay.
	InitialDelay time.Duration
	// MaxDelay caps the backoff between retries.
	MaxDelay time.Duration
}

// DefaultRetryPolicy mirrors the PRD default (max_attempts: 5, exponential
// 5s..5m). Callers can override via Options.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{MaxAttempts: 5, InitialDelay: 5 * time.Second, MaxDelay: 5 * time.Minute}
}

// Options configures Engine.
type Options struct {
	// Workers is the size of the worker pool. Must be >= 1.
	Workers int

	// Retry controls per-job retry behavior. Zero value uses DefaultRetryPolicy.
	Retry RetryPolicy

	// Discoverer, when non-nil, is used after each successful parent copy to
	// find referrers (cosign sigs, SBOMs, attestations). Each referrer is
	// copied as a child operation; a failed referrer fails the parent.
	// nil disables referrer discovery (matches MigrationRunSpec.DisableReferrers=true).
	Discoverer Discoverer

	// Metrics, when non-nil, receives every RecordJob/RecordReferrer/etc call
	// the engine makes. nil means metrics-off (the Collectors methods are
	// nil-safe so call sites don't have to check).
	Metrics *metrics.Collectors

	// Logger, when non-nil, is called once per job terminal transition. nil
	// disables the per-job log line.
	Logger Logger

	// PerDestAccountPushesPerSec caps the steady-state rate of logical copy
	// operations dispatched per destination AWS account. The token bucket's
	// burst is set to max(1, rate/2) so a brief spike of parallel workers
	// can't blow past AWS's documented PutImage quota (10 TPS/account/region
	// for ECR). 0 means unlimited.
	PerDestAccountPushesPerSec int

	// PerSourcePullsPerSec caps the steady-state rate of logical pull
	// operations dispatched against the source registry, summed across all
	// destinations. Burst follows the same max(1, rate/2) rule. 0 means
	// unlimited (Distribution doesn't publish quotas, so leaving this off
	// is the right default unless the operator has bespoke knowledge).
	PerSourcePullsPerSec int

	// Now is injectable for tests. nil means time.Now.
	Now func() time.Time

	// Sleep is injectable for tests so retries don't actually wait.
	// nil means time.Sleep.
	Sleep func(time.Duration)
}

// Engine runs a plan using a worker pool, persisting per-job results to a
// Store. Engine instances are single-use: call Run once, and the resulting
// Result is the terminal snapshot.
//
// The Engine wraps RunOne (in runone.go) — it owns the worker pool and
// the count aggregation, and per-job mechanics live in RunOne. Workers
// in the future scale-out path (PRD docs/04) call RunOne directly with
// their own RunOneDeps; the Engine is the in-pod execution mode.
type Engine struct {
	copier     Copier
	store      state.Store
	discoverer Discoverer
	metrics    *metrics.Collectors
	logger     Logger
	opts       Options
}

// NewEngine constructs an Engine. The copier and store must be non-nil;
// Workers defaults to 1 if unset.
func NewEngine(c Copier, s state.Store, opts Options) (*Engine, error) {
	if c == nil {
		return nil, errors.New("run: copier is nil")
	}
	if s == nil {
		return nil, errors.New("run: store is nil")
	}
	if opts.Workers < 1 {
		opts.Workers = 1
	}
	if opts.Retry.MaxAttempts == 0 {
		opts.Retry = DefaultRetryPolicy()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Sleep == nil {
		opts.Sleep = time.Sleep
	}
	return &Engine{
		copier:     c,
		store:      s,
		discoverer: opts.Discoverer,
		metrics:    opts.Metrics,
		logger:     opts.Logger,
		opts:       opts,
	}, nil
}

// burstFor returns the token-bucket burst size for a configured rate.
// We use rate/2 (minimum 1) instead of the more common burst==rate so
// a fleet of workers ramping up at once can't drain a full second's
// worth of tokens before the bucket starts refilling. ECR's PutImage
// quota (10 TPS/account) has no documented burst allowance, so the
// conservative choice is right. Lives in run.go because RunOneDeps in
// runone.go uses it during its lazy limiter construction.
func burstFor(ratePerSec int) int {
	b := ratePerSec / 2
	if b < 1 {
		return 1
	}
	return b
}

// Run dispatches every Job to the worker pool and returns when all
// jobs reach a terminal state (Succeeded, Skipped, or Failed). The
// returned Result tallies outcomes across the run; per-job records
// live in the Store.
//
// Cancelling ctx causes in-flight workers to abandon their current
// attempt and exit; jobs not yet dispatched are recorded as Failed
// with the context error so the totals stay consistent.
//
// Run is now a thin pool wrapper over RunOne (PRD `docs/04-prd-scale-out.md`
// §6.5). The per-job machinery lives in runone.go and is shared with
// the standalone worker binary that S2 introduces.
func (e *Engine) Run(ctx context.Context, jobs []mover.Job) Result {
	if len(jobs) == 0 {
		return Result{}
	}

	deps := e.deps()
	work := make(chan mover.Job)
	var wg sync.WaitGroup
	var counts Counts
	for i := 0; i < e.opts.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range work {
				res, _ := RunOne(ctx, job, deps)
				counts.add(res.Status)
			}
		}()
	}

	go func() {
		defer close(work)
		for _, j := range jobs {
			select {
			case <-ctx.Done():
				return
			case work <- j:
			}
		}
	}()

	wg.Wait()
	return Result{
		Succeeded: counts.Succeeded.Load(),
		Skipped:   counts.Skipped.Load(),
		Failed:    counts.Failed.Load(),
	}
}

// deps materializes the Engine's shared dependencies into the
// RunOneDeps shape RunOne consumes. We reuse the Engine's existing
// rate-limiter map by promoting it into the deps struct — the
// limiter map is the only shared mutable state, and a single Deps
// per Engine.Run() call is sufficient because all worker goroutines
// hold the same reference.
func (e *Engine) deps() *RunOneDeps {
	d := &RunOneDeps{
		Copier:                     e.copier,
		Store:                      e.store,
		Discoverer:                 e.discoverer,
		Metrics:                    e.metrics,
		Logger:                     e.logger,
		Retry:                      e.opts.Retry,
		PerDestAccountPushesPerSec: e.opts.PerDestAccountPushesPerSec,
		PerSourcePullsPerSec:       e.opts.PerSourcePullsPerSec,
		Now:                        e.opts.Now,
		Sleep:                      e.opts.Sleep,
	}
	d.applyDefaults()
	return d
}

// isThrottle is true when err originated from a 429 response, surfaced by
// pkg/mover/source as ThrottleError. Used to label image_mover_throttle_total.
func isThrottle(err error) bool {
	if err == nil {
		return false
	}
	var t *source.ThrottleError
	return errors.As(err, &t)
}

// isRetryable classifies a copy error using the typed errors from
// pkg/mover/source. AuthError and NotFoundError are terminal; ThrottleError
// and ServerError are transient. Anything else (network glitches, partial
// uploads) is also retried — better to retry once too many than to give up
// on a flaky network.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var auth *source.AuthError
	if errors.As(err, &auth) {
		return false
	}
	var notFound *source.NotFoundError
	if errors.As(err, &notFound) {
		return false
	}
	return true
}

// Result is the terminal snapshot returned by Run.
type Result struct {
	Succeeded int64
	Skipped   int64
	Failed    int64
}

// Counts tracks per-status totals atomically so workers can update without a mutex.
type Counts struct {
	Succeeded atomic.Int64
	Skipped   atomic.Int64
	Failed    atomic.Int64
}

func (c *Counts) add(s mover.Status) {
	switch s {
	case mover.StatusSucceeded:
		c.Succeeded.Add(1)
	case mover.StatusSkipped:
		c.Skipped.Add(1)
	case mover.StatusFailed:
		c.Failed.Add(1)
	}
}
