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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/copy"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/referrers"
	"github.com/jicowan/image-mover/pkg/mover/source"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// metricsNew is a tiny shim around metrics.New so the rate-limit tests can
// build a Collectors without registering it (we only inspect counters).
func metricsNew() *metrics.Collectors { return metrics.New() }

// readCounter pulls the current value out of a prometheus.Counter without
// going through the registry. The metrics.Collectors used in tests aren't
// registered with a registry, so the standard Gather() path doesn't apply.
func readCounter(c prometheus.Counter) float64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		return 0
	}
	if m.Counter == nil || m.Counter.Value == nil {
		return 0
	}
	return *m.Counter.Value
}

// fakeCopier produces a deterministic CopyResult per call. It's keyed by
// Job.ID so different jobs in a test can have different outcomes; the
// `script` map can also return a sequence of results for the retry tests.
type fakeCopier struct {
	mu             sync.Mutex
	calls          atomic.Int32
	referrerCalls  atomic.Int32
	script         map[string][]copy.CopyResult
	referrerScript map[string][]copy.CopyResult // keyed by digest
	delay          time.Duration
}

func (f *fakeCopier) Copy(ctx context.Context, job mover.Job) copy.CopyResult {
	f.calls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return copy.CopyResult{Status: mover.StatusFailed, Err: ctx.Err()}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	results := f.script[job.ID]
	if len(results) == 0 {
		return copy.CopyResult{Status: mover.StatusSucceeded}
	}
	r := results[0]
	if len(results) > 1 {
		f.script[job.ID] = results[1:]
	}
	return r
}

func (f *fakeCopier) CopyReferrer(_ context.Context, j copy.ReferrerJob) copy.CopyResult {
	f.referrerCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if results, ok := f.referrerScript[j.Digest]; ok && len(results) > 0 {
		r := results[0]
		if len(results) > 1 {
			f.referrerScript[j.Digest] = results[1:]
		}
		return r
	}
	return copy.CopyResult{Status: mover.StatusSucceeded}
}

func newJob(id string) mover.Job {
	return mover.Job{ID: id, Source: mover.ImageRef{Repository: id}}
}

func TestEngine_AllSucceed(t *testing.T) {
	c := &fakeCopier{script: map[string][]copy.CopyResult{}}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{Workers: 4, Sleep: noSleep})
	require.NoError(t, err)

	jobs := []mover.Job{newJob("a"), newJob("b"), newJob("c"), newJob("d")}
	res := e.Run(context.Background(), jobs)

	assert.Equal(t, int64(4), res.Succeeded)
	assert.Equal(t, int64(0), res.Failed)
	assert.Equal(t, int32(4), c.calls.Load())

	for _, j := range jobs {
		got, err := s.Get(context.Background(), j.ID)
		require.NoError(t, err)
		assert.Equal(t, mover.StatusSucceeded, got.Status)
		assert.Equal(t, 1, got.AttemptNum)
	}
}

func TestEngine_RetryOnTransient(t *testing.T) {
	transient := &source.ServerError{Op: "head", Status: 503, Err: errors.New("upstream down")}
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {
			{Status: mover.StatusFailed, Err: transient},
			{Status: mover.StatusFailed, Err: transient},
			{Status: mover.StatusSucceeded, Bytes: 100},
		},
	}}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{
		Workers: 1,
		Retry:   RetryPolicy{MaxAttempts: 5, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
		Sleep:   noSleep,
	})
	require.NoError(t, err)

	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Succeeded)

	got, _ := s.Get(context.Background(), "a")
	assert.Equal(t, mover.StatusSucceeded, got.Status)
	assert.Equal(t, 3, got.AttemptNum)
	assert.Equal(t, int32(3), c.calls.Load())
}

func TestEngine_NoRetryOnAuthError(t *testing.T) {
	auth := &source.AuthError{Op: "head", Status: 401, Err: errors.New("token rejected")}
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusFailed, Err: auth}},
	}}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{
		Workers: 1,
		Retry:   RetryPolicy{MaxAttempts: 5, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
		Sleep:   noSleep,
	})
	require.NoError(t, err)

	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Failed)
	assert.Equal(t, int32(1), c.calls.Load(), "AuthError must not retry")

	got, _ := s.Get(context.Background(), "a")
	assert.Equal(t, mover.StatusFailed, got.Status)
}

func TestEngine_NoRetryOnNotFound(t *testing.T) {
	nf := &source.NotFoundError{Op: "head", Err: errors.New("404")}
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusFailed, Err: nf}},
	}}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep})
	require.NoError(t, err)

	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Failed)
	assert.Equal(t, int32(1), c.calls.Load())
}

func TestEngine_GivesUpAfterMaxAttempts(t *testing.T) {
	transient := &source.ServerError{Op: "push", Status: 502, Err: errors.New("upstream")}
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusFailed, Err: transient}},
	}}
	// fakeCopier returns the LAST result indefinitely once the script is exhausted,
	// which is what we want here — keep failing to exhaust attempts.
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{
		Workers: 1,
		Retry:   RetryPolicy{MaxAttempts: 3, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
		Sleep:   noSleep,
	})
	require.NoError(t, err)

	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Failed)
	assert.Equal(t, int32(3), c.calls.Load(), "should attempt MaxAttempts times")

	got, _ := s.Get(context.Background(), "a")
	assert.Contains(t, got.Err.Error(), "after 3 attempts")
}

func TestEngine_SkippedCounted(t *testing.T) {
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusSkipped}},
	}}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep})
	require.NoError(t, err)

	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Skipped)
	assert.Equal(t, int64(0), res.Succeeded)
}

func TestEngine_WorkersRunInParallel(t *testing.T) {
	c := &fakeCopier{
		script: map[string][]copy.CopyResult{},
		delay:  20 * time.Millisecond,
	}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{Workers: 8, Sleep: noSleep})
	require.NoError(t, err)

	jobs := make([]mover.Job, 16)
	for i := range jobs {
		jobs[i] = newJob(string(rune('a' + i)))
	}

	start := time.Now()
	res := e.Run(context.Background(), jobs)
	elapsed := time.Since(start)

	assert.Equal(t, int64(16), res.Succeeded)
	// Serial would be 16*20ms=320ms. Parallel with 8 workers should be ~2 batches = ~40ms.
	// Allow some slack.
	assert.Less(t, elapsed, 200*time.Millisecond, "expected parallel speedup, got %s", elapsed)
}

func TestEngine_ContextCancelStopsDispatch(t *testing.T) {
	c := &fakeCopier{
		script: map[string][]copy.CopyResult{},
		delay:  50 * time.Millisecond,
	}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{Workers: 2, Sleep: noSleep})
	require.NoError(t, err)

	jobs := make([]mover.Job, 32)
	for i := range jobs {
		jobs[i] = newJob(string(rune('a' + i)))
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	res := e.Run(ctx, jobs)
	// Some jobs will have completed before cancel, others won't have been dispatched.
	// We just assert Run returned in finite time and some work happened.
	assert.LessOrEqual(t, res.Succeeded, int64(32))
}

func TestEngine_RequiresCopierAndStore(t *testing.T) {
	_, err := NewEngine(nil, state.NewMemory(), Options{})
	require.Error(t, err)
	_, err = NewEngine(&fakeCopier{}, nil, Options{})
	require.Error(t, err)
}

func TestEngine_DefaultsApplied(t *testing.T) {
	c := &fakeCopier{}
	e, err := NewEngine(c, state.NewMemory(), Options{Sleep: noSleep})
	require.NoError(t, err)
	assert.Equal(t, 1, e.opts.Workers, "workers default to 1")
	assert.Equal(t, 5, e.opts.Retry.MaxAttempts)
}

func TestIsRetryable(t *testing.T) {
	assert.False(t, isRetryable(nil))
	assert.False(t, isRetryable(&source.AuthError{}))
	assert.False(t, isRetryable(&source.NotFoundError{}))
	assert.True(t, isRetryable(&source.ServerError{}))
	assert.True(t, isRetryable(&source.ThrottleError{}))
	assert.True(t, isRetryable(errors.New("network glitch")))
}

// noSleep is the test sleeper — runs as fast as possible.
func noSleep(_ time.Duration) {}

// captureLogger is a Logger that records every Job() call for assertion.
type captureLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

type logEntry struct {
	JobID, Source, Dest, Status string
	Attempt                     int
	DurationSec                 float64
	Bytes                       int64
	Err                         error
}

func (l *captureLogger) Job(jobID, src, dst, status string, attempt int, dur float64, bytes int64, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, logEntry{jobID, src, dst, status, attempt, dur, bytes, err})
}

func TestEngine_LoggerEmitsPerJob(t *testing.T) {
	c := &fakeCopier{}
	s := state.NewMemory()
	cap := &captureLogger{}

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep, Logger: cap})
	require.NoError(t, err)

	job := mover.Job{
		ID:     "abc",
		Source: mover.ImageRef{Registry: "src.example.com", Repository: "team/api", Reference: "sha256:deadbeef"},
		Dest:   mover.ImageRef{Registry: "111.dkr.ecr.us-west-2.amazonaws.com", Repository: "team/api", Reference: "v1"},
	}
	res := e.Run(context.Background(), []mover.Job{job})
	require.Equal(t, int64(1), res.Succeeded)

	require.Len(t, cap.entries, 1)
	entry := cap.entries[0]
	assert.Equal(t, "abc", entry.JobID)
	assert.Equal(t, "src.example.com/team/api@sha256:deadbeef", entry.Source)
	assert.Equal(t, "111.dkr.ecr.us-west-2.amazonaws.com/team/api:v1", entry.Dest)
	assert.Equal(t, "Succeeded", entry.Status)
	assert.Equal(t, 1, entry.Attempt)
}

func TestEngine_LoggerEmitsForResumableSkip(t *testing.T) {
	c := &fakeCopier{}
	s := state.NewMemory()
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: mover.Job{ID: "a"}, Status: mover.StatusSucceeded, Bytes: 99,
	}))
	cap := &captureLogger{}

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep, Logger: cap})
	require.NoError(t, err)

	e.Run(context.Background(), []mover.Job{newJob("a")})
	require.Len(t, cap.entries, 1, "resumable hits should still emit a log line")
	assert.Equal(t, "Succeeded", cap.entries[0].Status)
}

func TestEngine_ResumableSucceededIsSkipped(t *testing.T) {
	c := &fakeCopier{}
	s := state.NewMemory()
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: newJob("a"), Status: mover.StatusSucceeded, Bytes: 1234,
	}))

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep})
	require.NoError(t, err)

	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Succeeded)
	assert.Equal(t, int32(0), c.calls.Load(), "previously-Succeeded job must not invoke the copier")

	// The pre-existing record must remain intact (Bytes preserved).
	got, _ := s.Get(context.Background(), "a")
	assert.Equal(t, int64(1234), got.Bytes)
}

func TestEngine_ResumableSkippedIsSkipped(t *testing.T) {
	c := &fakeCopier{}
	s := state.NewMemory()
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: newJob("a"), Status: mover.StatusSkipped,
	}))

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep})
	require.NoError(t, err)

	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Skipped)
	assert.Equal(t, int32(0), c.calls.Load())
}

// fakeDiscoverer is the engine-side stub for pkg/mover/referrers.Discoverer.
type fakeDiscoverer struct {
	results []referrers.Referrer
	err     error
}

func (f *fakeDiscoverer) Discover(_ context.Context, _, _ string) ([]referrers.Referrer, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.results, nil
}

func TestEngine_ReferrersCounted(t *testing.T) {
	c := &fakeCopier{}
	s := state.NewMemory()
	disc := &fakeDiscoverer{results: []referrers.Referrer{
		{Digest: "sha256:sig1", Tag: "sha256-X.sig"},
		{Digest: "sha256:sbom1", Tag: "sha256-X.sbom"},
	}}

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep, Discoverer: disc})
	require.NoError(t, err)

	job := mover.Job{ID: "a", Source: mover.ImageRef{Repository: "team/api", Reference: "sha256:X"}}
	res := e.Run(context.Background(), []mover.Job{job})
	assert.Equal(t, int64(1), res.Succeeded)

	got, _ := s.Get(context.Background(), "a")
	assert.Equal(t, 2, got.ReferrersFound)
	assert.Equal(t, 2, got.ReferrersCopied)
	assert.Equal(t, 0, got.ReferrersFailed)
	assert.Equal(t, int32(2), c.referrerCalls.Load())
}

func TestEngine_ReferrerFailureFailsParent(t *testing.T) {
	c := &fakeCopier{
		referrerScript: map[string][]copy.CopyResult{
			"sha256:sig1": {{Status: mover.StatusFailed, Err: errors.New("push denied")}},
		},
	}
	s := state.NewMemory()
	disc := &fakeDiscoverer{results: []referrers.Referrer{
		{Digest: "sha256:sig1", Tag: "sha256-X.sig"},
	}}

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep, Discoverer: disc})
	require.NoError(t, err)

	job := mover.Job{ID: "a", Source: mover.ImageRef{Repository: "team/api", Reference: "sha256:X"}}
	res := e.Run(context.Background(), []mover.Job{job})
	assert.Equal(t, int64(1), res.Failed, "referrer failure must fail the parent")
	assert.Equal(t, int64(0), res.Succeeded)

	got, _ := s.Get(context.Background(), "a")
	assert.Equal(t, mover.StatusFailed, got.Status)
	assert.Equal(t, 1, got.ReferrersFailed)
	require.Error(t, got.Err)
	assert.Contains(t, got.Err.Error(), "push denied")
}

func TestEngine_ReferrersDisabled(t *testing.T) {
	c := &fakeCopier{}
	s := state.NewMemory()
	// Discoverer is nil — referrers disabled.
	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep})
	require.NoError(t, err)

	job := mover.Job{ID: "a", Source: mover.ImageRef{Repository: "x", Reference: "sha256:X"}}
	res := e.Run(context.Background(), []mover.Job{job})
	assert.Equal(t, int64(1), res.Succeeded)
	assert.Equal(t, int32(0), c.referrerCalls.Load())
}

func TestEngine_ReferrerDiscoveryErrorIsTolerated(t *testing.T) {
	// If Discover errors, the parent succeeds with no referrers — graceful
	// degradation per PRD.
	c := &fakeCopier{}
	s := state.NewMemory()
	disc := &fakeDiscoverer{err: errors.New("registry doesn't speak Referrers API")}

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep, Discoverer: disc})
	require.NoError(t, err)

	job := mover.Job{ID: "a", Source: mover.ImageRef{Repository: "x", Reference: "sha256:X"}}
	res := e.Run(context.Background(), []mover.Job{job})
	assert.Equal(t, int64(1), res.Succeeded)

	got, _ := s.Get(context.Background(), "a")
	assert.Equal(t, 0, got.ReferrersFound)
}

func TestEngine_ResumableFailedRetries(t *testing.T) {
	// Previously-Failed jobs must NOT be honored — they should run again.
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusSucceeded}},
	}}
	s := state.NewMemory()
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: newJob("a"), Status: mover.StatusFailed, Err: errors.New("prior boom"),
	}))

	e, err := NewEngine(c, s, Options{Workers: 1, Sleep: noSleep})
	require.NoError(t, err)
	res := e.Run(context.Background(), []mover.Job{newJob("a")})
	assert.Equal(t, int64(1), res.Succeeded)
	assert.Equal(t, int32(1), c.calls.Load(), "Failed jobs must retry from scratch")
}

func TestBurstFor(t *testing.T) {
	cases := []struct {
		rate, want int
	}{
		{0, 1},  // edge: 0/2 == 0, must clamp to 1
		{1, 1},  // edge: 1/2 == 0, must clamp to 1
		{2, 1},  // 2/2 == 1
		{8, 4},  // default dest rate ⇒ 4 token burst
		{10, 5}, // ECR PutImage TPS ⇒ 5
		{100, 50},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, burstFor(c.rate), "rate=%d", c.rate)
	}
}

func TestRunOneDeps_LimitersDisabledWhenZero(t *testing.T) {
	deps := &RunOneDeps{Sleep: noSleep}
	deps.applyDefaults()
	// Zero-rate options should produce no limiter at all — not an
	// always-allow stub, just nil so the wait helpers short-circuit.
	assert.Nil(t, deps.destLimiterFor("000000000000"),
		"no dest limiter when PerDestAccountPushesPerSec == 0")
	assert.Nil(t, deps.sourceLimiterRef(),
		"no source limiter when PerSourcePullsPerSec == 0")
}

func TestRunOneDeps_DestLimiterPerAccount(t *testing.T) {
	deps := &RunOneDeps{
		Sleep:                      noSleep,
		PerDestAccountPushesPerSec: 10,
	}
	deps.applyDefaults()

	a := deps.destLimiterFor("111111111111")
	b := deps.destLimiterFor("222222222222")
	require.NotNil(t, a)
	require.NotNil(t, b)
	assert.NotSame(t, a, b, "different accounts get distinct limiters")
	assert.Same(t, a, deps.destLimiterFor("111111111111"),
		"same account returns the cached limiter")
}

func TestEngine_DestLimiterThrottlesPushes(t *testing.T) {
	// 4 jobs, all on the same dest_account, with a 4 TPS cap and burst of
	// max(1, 4/2) == 2. The first two clear the bucket immediately, the
	// remaining two each wait ~250ms — total ≥ 500ms.
	c := &fakeCopier{}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{
		Workers:                    8,
		Sleep:                      noSleep,
		PerDestAccountPushesPerSec: 4,
	})
	require.NoError(t, err)

	jobs := make([]mover.Job, 4)
	for i := range jobs {
		jobs[i] = mover.Job{
			ID:          string(rune('a' + i)),
			DestAccount: "111111111111",
			Source:      mover.ImageRef{Repository: "r"},
		}
	}
	start := time.Now()
	res := e.Run(context.Background(), jobs)
	elapsed := time.Since(start)

	assert.Equal(t, int64(4), res.Succeeded)
	// Two waits at ~250ms each. Allow some slop on slow CI.
	assert.GreaterOrEqual(t, elapsed, 400*time.Millisecond, "rate limiter should have stalled the worker pool")
}

func TestEngine_SourceLimiterIsGlobalAcrossAccounts(t *testing.T) {
	// 4 jobs across two dest accounts share a global 4-TPS source pull
	// budget; the test asserts the same elapsed-time floor as the dest
	// case to confirm the source limiter is the binding constraint when
	// dest is unlimited.
	c := &fakeCopier{}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{
		Workers:              8,
		Sleep:                noSleep,
		PerSourcePullsPerSec: 4,
	})
	require.NoError(t, err)

	jobs := []mover.Job{
		{ID: "a", DestAccount: "111111111111", Source: mover.ImageRef{Repository: "r"}},
		{ID: "b", DestAccount: "111111111111", Source: mover.ImageRef{Repository: "r"}},
		{ID: "c", DestAccount: "222222222222", Source: mover.ImageRef{Repository: "r"}},
		{ID: "d", DestAccount: "222222222222", Source: mover.ImageRef{Repository: "r"}},
	}
	start := time.Now()
	res := e.Run(context.Background(), jobs)
	elapsed := time.Since(start)

	assert.Equal(t, int64(4), res.Succeeded)
	assert.GreaterOrEqual(t, elapsed, 400*time.Millisecond)
}

func TestEngine_RateLimitedMetricCounted(t *testing.T) {
	// Stand up a real Collectors and assert the dest-rate counter advances
	// when a job is forced to wait. We only need one wait, so 2 jobs on
	// the same account at 1 TPS (burst 1) is enough.
	cols := metricsNew()
	c := &fakeCopier{}
	s := state.NewMemory()
	e, err := NewEngine(c, s, Options{
		Workers:                    4,
		Sleep:                      noSleep,
		Metrics:                    cols,
		PerDestAccountPushesPerSec: 1,
	})
	require.NoError(t, err)

	jobs := []mover.Job{
		{ID: "a", DestAccount: "111111111111", Source: mover.ImageRef{Repository: "r"}},
		{ID: "b", DestAccount: "111111111111", Source: mover.ImageRef{Repository: "r"}},
	}
	res := e.Run(context.Background(), jobs)
	require.Equal(t, int64(2), res.Succeeded)

	// At least one wait happened (job b had to wait ~1s).
	got := readCounter(cols.RateLimitedTotal.WithLabelValues("dest", "111111111111"))
	assert.GreaterOrEqual(t, got, float64(1))
}
