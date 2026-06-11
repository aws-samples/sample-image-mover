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
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/copy"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/referrers"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// RunOneDeps carries every shared dependency RunOne needs to copy a
// single image and persist its result. It's the thing a worker pod
// constructs once at startup and reuses across every job it claims
// (PRD `docs/04-prd-scale-out.md` §6.5).
//
// The limiter map is goroutine-safe: workers may call RunOne from
// multiple goroutines if `--mode=worker` ever grows an in-pod
// concurrency knob (today it's serial). The mutex protects the map,
// not the per-account *rate.Limiter — those are themselves
// goroutine-safe per golang.org/x/time/rate.
type RunOneDeps struct {
	Copier     Copier
	Store      state.Store
	Discoverer Discoverer
	Metrics    *metrics.Collectors
	Logger     Logger
	Retry      RetryPolicy

	// PerDestAccountPushesPerSec / PerSourcePullsPerSec mirror
	// Options. Zero on either disables that limiter.
	PerDestAccountPushesPerSec int
	PerSourcePullsPerSec       int

	// Now/Sleep are injectable for tests. Nil falls back to
	// time.Now / time.Sleep on first use.
	Now   func() time.Time
	Sleep func(time.Duration)

	// Internal limiter state, lazily initialized on first use.
	// Public callers should not touch these fields; they're
	// exported to keep the struct copyable in tests.
	destLimiterMu sync.Mutex
	destLimiters  map[string]*rate.Limiter
	sourceOnce    sync.Once
	sourceLimiter *rate.Limiter
}

// applyDefaults fills in any nil/zero fields with sensible defaults.
// Idempotent; safe to call repeatedly.
func (d *RunOneDeps) applyDefaults() {
	if d.Retry.MaxAttempts == 0 {
		d.Retry = DefaultRetryPolicy()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Sleep == nil {
		d.Sleep = time.Sleep
	}
}

func (d *RunOneDeps) destLimiterFor(account string) *rate.Limiter {
	if d.PerDestAccountPushesPerSec <= 0 {
		return nil
	}
	d.destLimiterMu.Lock()
	defer d.destLimiterMu.Unlock()
	if d.destLimiters == nil {
		d.destLimiters = make(map[string]*rate.Limiter)
	}
	l, ok := d.destLimiters[account]
	if !ok {
		l = rate.NewLimiter(
			rate.Limit(d.PerDestAccountPushesPerSec),
			burstFor(d.PerDestAccountPushesPerSec),
		)
		d.destLimiters[account] = l
	}
	return l
}

func (d *RunOneDeps) sourceLimiterRef() *rate.Limiter {
	if d.PerSourcePullsPerSec <= 0 {
		return nil
	}
	d.sourceOnce.Do(func() {
		d.sourceLimiter = rate.NewLimiter(
			rate.Limit(d.PerSourcePullsPerSec),
			burstFor(d.PerSourcePullsPerSec),
		)
	})
	return d.sourceLimiter
}

func (d *RunOneDeps) waitDestLimit(ctx context.Context, account string) error {
	l := d.destLimiterFor(account)
	if l == nil || l.Allow() {
		return nil
	}
	d.Metrics.RecordRateLimited("dest", account)
	return l.Wait(ctx)
}

func (d *RunOneDeps) waitSourceLimit(ctx context.Context, account string) error {
	l := d.sourceLimiterRef()
	if l == nil || l.Allow() {
		return nil
	}
	d.Metrics.RecordRateLimited("source", account)
	return l.Wait(ctx)
}

// RunOne executes a single Job end-to-end:
//
//  1. Resumability check — if Store has a prior Succeeded/Skipped result,
//     return it without copying. This is the cross-product idempotency
//     PRD §6.3 calls out and what makes scale-out worker death cheap.
//  2. Copy with retry + rate-limit gates + referrer discovery & copy.
//  3. Persist the resulting JobResult via Store.Put.
//  4. Side effects: metrics (RecordJob, RecordThrottle on 429s) and
//     the per-job structured log line via deps.Logger.
//
// Returns the terminal JobResult. The boolean second return is true
// when the result came from the resumability fast path (prior
// Succeeded/Skipped) — useful for the worker's claim loop to log
// "skipped, already done" without re-running the copier.
//
// RunOne never returns an error — every failure mode collapses into
// a JobResult with Status=Failed and a populated Err. This matches
// today's Engine.runJob contract and lets workers focus on the
// claim/release loop instead of error juggling.
func RunOne(ctx context.Context, job mover.Job, deps *RunOneDeps) (mover.JobResult, bool) {
	deps.applyDefaults()

	if reused, ok := checkResumable(ctx, deps.Store, job); ok {
		deps.Metrics.RecordJob(string(reused.Status), job.DestAccount, reused.Bytes, reused.Duration.Seconds())
		emitJobLog(deps.Logger, reused)
		return reused, true
	}

	res := runJobOnce(ctx, job, deps)

	if err := deps.Store.Put(ctx, res); err != nil {
		// State write failures don't abort the run — they're an
		// observability concern, not a correctness one. Future
		// callers of RunOne for the same Job.ID may not see this
		// status, which is the same blast radius as a controller
		// (or worker pod) restart mid-write.
		_ = err
	}
	deps.Metrics.RecordJob(string(res.Status), job.DestAccount, res.Bytes, res.Duration.Seconds())
	if res.Status == mover.StatusFailed && isThrottle(res.Err) {
		deps.Metrics.RecordThrottle(job.DestAccount)
	}
	emitJobLog(deps.Logger, res)
	return res, false
}

// checkResumable returns the previously-recorded JobResult if the job
// already completed in a prior run. state.ErrNotFound is the common
// case (first run) and is treated as not-resumable. Any other store
// error is also treated as not-resumable; falling through to the
// copier is safe because the copier itself does an idempotent HEAD
// before transferring layers.
//
// Failed prior results are *not* honored — failed jobs retry from
// scratch. This is intentional: a transient ECR outage shouldn't
// poison the retry across runs.
func checkResumable(ctx context.Context, s state.Store, job mover.Job) (mover.JobResult, bool) {
	prior, err := s.Get(ctx, job.ID)
	if err != nil {
		return mover.JobResult{}, false
	}
	switch prior.Status {
	case mover.StatusSucceeded, mover.StatusSkipped:
		return prior, true
	default:
		return mover.JobResult{}, false
	}
}

// runJobOnce drives the retry loop, the rate-limit gates, and the
// referrer copies for a single Job. It does NOT touch the store and
// does NOT emit metrics — RunOne owns those. This split keeps the
// pure copy-with-retry mechanics testable in isolation and lets the
// store/metrics side stay in one place.
//
// The duration field is wall-clock across all attempts, matching the
// behavior operators expect from the per-job log line.
func runJobOnce(ctx context.Context, job mover.Job, deps *RunOneDeps) mover.JobResult {
	var lastErr error
	start := deps.Now()
	delay := deps.Retry.InitialDelay

	for attempt := 1; attempt <= deps.Retry.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return mover.JobResult{
				Job:        job,
				Status:     mover.StatusFailed,
				Err:        err,
				Duration:   deps.Now().Sub(start),
				AttemptNum: attempt,
			}
		}
		if err := deps.waitSourceLimit(ctx, job.DestAccount); err != nil {
			return mover.JobResult{
				Job:        job,
				Status:     mover.StatusFailed,
				Err:        err,
				Duration:   deps.Now().Sub(start),
				AttemptNum: attempt,
			}
		}
		if err := deps.waitDestLimit(ctx, job.DestAccount); err != nil {
			return mover.JobResult{
				Job:        job,
				Status:     mover.StatusFailed,
				Err:        err,
				Duration:   deps.Now().Sub(start),
				AttemptNum: attempt,
			}
		}
		res := deps.Copier.Copy(ctx, job)
		if res.Status == mover.StatusSucceeded || res.Status == mover.StatusSkipped {
			refSummary := copyReferrers(ctx, job, res, deps)
			result := mover.JobResult{
				Job:              job,
				Status:           res.Status,
				Bytes:            res.Bytes + refSummary.Bytes,
				Duration:         deps.Now().Sub(start),
				AttemptNum:       attempt,
				ReferrersFound:   refSummary.Found,
				ReferrersCopied:  refSummary.Copied,
				ReferrersSkipped: refSummary.Skipped,
				ReferrersFailed:  refSummary.Failed,
			}
			if refSummary.Failed > 0 {
				result.Status = mover.StatusFailed
				result.Err = refSummary.Err
			}
			return result
		}

		lastErr = res.Err
		if !isRetryable(res.Err) {
			return mover.JobResult{
				Job:        job,
				Status:     mover.StatusFailed,
				Err:        lastErr,
				Duration:   deps.Now().Sub(start),
				AttemptNum: attempt,
			}
		}
		if attempt == deps.Retry.MaxAttempts {
			break
		}
		// Exponential backoff with jitter — avoid synchronized retry
		// storms when a registry recovers from a transient outage.
		jitter := time.Duration(rand.Int63n(int64(delay) / 4)) // up to 25%
		deps.Sleep(delay + jitter)
		if delay *= 2; delay > deps.Retry.MaxDelay {
			delay = deps.Retry.MaxDelay
		}
	}

	return mover.JobResult{
		Job:        job,
		Status:     mover.StatusFailed,
		Err:        fmt.Errorf("after %d attempts: %w", deps.Retry.MaxAttempts, lastErr),
		Duration:   deps.Now().Sub(start),
		AttemptNum: deps.Retry.MaxAttempts,
	}
}

// emitJobLog publishes the per-job log line. The reference strings
// are formatted in the same registry/repo@digest or registry/repo:tag
// style the source/copy packages produce internally so downstream
// search tools can grep on a single canonical form.
func emitJobLog(logger Logger, jr mover.JobResult) {
	if logger == nil {
		return
	}
	srcRef := jr.Job.Source.Registry + "/" + jr.Job.Source.Repository
	if strings.HasPrefix(jr.Job.Source.Reference, "sha256:") {
		srcRef += "@" + jr.Job.Source.Reference
	} else {
		srcRef += ":" + jr.Job.Source.Reference
	}
	dstRef := jr.Job.Dest.Registry + "/" + jr.Job.Dest.Repository + ":" + jr.Job.Dest.Reference
	logger.Job(jr.Job.ID, srcRef, dstRef, string(jr.Status), jr.AttemptNum, jr.Duration.Seconds(), jr.Bytes, jr.Err)
}

// referrerSummary aggregates per-job referrer outcomes.
type referrerSummary struct {
	Found   int
	Copied  int
	Skipped int
	Failed  int
	Bytes   int64
	Err     error
}

// copyReferrers discovers and copies referrers for a successfully-copied
// parent image. If discovery fails, the run continues (referrer
// absence is expected on plenty of images and on registries without a
// Referrers API). If a referrer copy fails, it's counted but does not
// abort the others — we want a complete tally. The caller upgrades
// the parent JobResult to Failed if Failed > 0.
//
// For multi-arch source images (manifest list / OCI image index),
// discovery runs both on the index digest AND every child manifest
// digest. Signing tools commonly target the index (the modern
// default — `cosign sign image:v1` signs the index when v1 is a
// manifest list), but per-child signing is also valid OCI 1.1 and
// shows up in some pipelines (e.g. CI that builds and signs each
// platform separately before assembling the index). Discovering at
// both levels gets the common case AND the long tail.
func copyReferrers(ctx context.Context, parent mover.Job, parentRes copy.CopyResult, deps *RunOneDeps) referrerSummary {
	var summary referrerSummary
	if deps.Discoverer == nil {
		deps.Metrics.RecordReferrerDiscovery("none")
		return summary
	}
	parentDigest := parentRes.Digest
	if parentDigest == "" {
		parentDigest = parent.Source.Reference
	}
	if !strings.HasPrefix(parentDigest, "sha256:") {
		deps.Metrics.RecordReferrerDiscovery("none")
		return summary
	}

	// Build the fully-qualified "host/repo" form. Without the registry host,
	// go-containerregistry's name.NewDigest defaults to index.docker.io and
	// the discoverer ends up querying Docker Hub instead of the source
	// registry — silent zero referrers, no error.
	srcRepoFQ := parent.Source.Registry + "/" + parent.Source.Repository

	// Build a digest ladder: the parent first (most common), then
	// every child. Dedupe defensively in case a registry weirdly
	// surfaces the parent digest in its own children list (it
	// shouldn't, but the OCI spec is permissive).
	digests := []string{parentDigest}
	seen := map[string]struct{}{parentDigest: {}}
	for _, c := range parentRes.ChildDigests {
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		digests = append(digests, c)
	}

	for _, digest := range digests {
		discoverAndCopy(ctx, parent, srcRepoFQ, digest, deps, &summary)
	}
	// "none" reflects "this image had no referrers anywhere we
	// looked." Recorded once per image, regardless of how many
	// digests we queried. Without this, an image with N children
	// and zero referrers wouldn't show up at all in the
	// image_mover_referrer_discovery_total{method="none"} counter.
	if summary.Found == 0 {
		deps.Metrics.RecordReferrerDiscovery("none")
	}
	return summary
}

// discoverAndCopy runs discovery against one digest and copies every
// referrer it finds. Mutates summary in place. Pulled out of
// copyReferrers so the index-walking loop above stays readable.
func discoverAndCopy(ctx context.Context, parent mover.Job, srcRepoFQ, digest string, deps *RunOneDeps, summary *referrerSummary) {
	refs, err := deps.Discoverer.Discover(ctx, srcRepoFQ, digest)
	if err != nil {
		// Discovery failure on a single digest is non-fatal — most
		// child manifests have no referrers anyway. We don't
		// record a "none" metric here because that would clobber
		// the parent's recording above; "none" is meant to mean
		// "discovery was disabled for this Job", not "this
		// particular sub-query was empty."
		return
	}
	if len(refs) == 0 {
		return
	}
	summary.Found += len(refs)

	for _, ref := range refs {
		switch ref.Source {
		case referrers.SourceReferrersAPI:
			deps.Metrics.RecordReferrerDiscovery("referrers_api")
		case referrers.SourceCosignTag:
			deps.Metrics.RecordReferrerDiscovery("tag_scheme")
		}
		// Referrer copies hit the same source pull and ECR push
		// paths as parent images, so they share the limiters. Wait
		// failures here surface as a referrer copy failure (which
		// the caller upgrades the parent JobResult to Failed for).
		if err := deps.waitSourceLimit(ctx, parent.DestAccount); err != nil {
			summary.Failed++
			if summary.Err == nil {
				summary.Err = err
			}
			continue
		}
		if err := deps.waitDestLimit(ctx, parent.DestAccount); err != nil {
			summary.Failed++
			if summary.Err == nil {
				summary.Err = err
			}
			continue
		}
		j := copy.ReferrerJob{
			SrcRegistry:  parent.Source.Registry,
			SrcRepo:      parent.Source.Repository,
			Digest:       ref.Digest,
			Tag:          ref.Tag,
			DestRegistry: parent.Dest.Registry,
			DestRepo:     parent.Dest.Repository,
		}
		res := deps.Copier.CopyReferrer(ctx, j)
		kind := metrics.ReferrerKind(ref.Tag, ref.MediaType)
		switch res.Status {
		case mover.StatusSucceeded:
			summary.Copied++
			summary.Bytes += res.Bytes
			deps.Metrics.RecordReferrer(kind, "copied")
		case mover.StatusSkipped:
			summary.Skipped++
			deps.Metrics.RecordReferrer(kind, "skipped")
		default:
			summary.Failed++
			if summary.Err == nil {
				summary.Err = res.Err
			}
			deps.Metrics.RecordReferrer(kind, "failed")
		}
	}
}

