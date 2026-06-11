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
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/copy"
	"github.com/jicowan/image-mover/pkg/mover/referrers"
	"github.com/jicowan/image-mover/pkg/mover/source"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// makeDeps builds a RunOneDeps suitable for tests. The fakeCopier is
// shared with run_test.go (same package).
func makeDeps(t *testing.T, c *fakeCopier, s state.Store) *RunOneDeps {
	t.Helper()
	d := &RunOneDeps{
		Copier: c,
		Store:  s,
		Sleep:  noSleep,
	}
	d.applyDefaults()
	return d
}

func TestRunOne_HappyPath(t *testing.T) {
	c := &fakeCopier{script: map[string][]copy.CopyResult{}}
	s := state.NewMemory()
	d := makeDeps(t, c, s)

	res, reused := RunOne(context.Background(), newJob("a"), d)

	assert.False(t, reused, "first run should not be from resumability cache")
	assert.Equal(t, mover.StatusSucceeded, res.Status)
	assert.Equal(t, 1, res.AttemptNum)
	assert.Equal(t, int32(1), c.calls.Load())

	// Store should hold the persisted result.
	got, err := s.Get(context.Background(), "a")
	require.NoError(t, err)
	assert.Equal(t, mover.StatusSucceeded, got.Status)
}

func TestRunOne_ResumableSucceededIsReplayedWithoutCopy(t *testing.T) {
	// Pre-populate the store with a Succeeded result so RunOne should
	// short-circuit and never call the copier.
	c := &fakeCopier{script: map[string][]copy.CopyResult{}}
	s := state.NewMemory()
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: newJob("a"), Status: mover.StatusSucceeded, Bytes: 1234,
	}))
	d := makeDeps(t, c, s)

	res, reused := RunOne(context.Background(), newJob("a"), d)

	assert.True(t, reused, "Succeeded prior result should be replayed")
	assert.Equal(t, mover.StatusSucceeded, res.Status)
	assert.Equal(t, int64(1234), res.Bytes)
	assert.Equal(t, int32(0), c.calls.Load(), "copier must not be called on resumable hit")
}

func TestRunOne_ResumableSkippedIsAlsoReplayed(t *testing.T) {
	// Skipped is the other resumable terminal — it means "we found the
	// destination already had this image" on a prior run. Same fast path.
	c := &fakeCopier{}
	s := state.NewMemory()
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: newJob("a"), Status: mover.StatusSkipped,
	}))
	d := makeDeps(t, c, s)

	res, reused := RunOne(context.Background(), newJob("a"), d)
	assert.True(t, reused)
	assert.Equal(t, mover.StatusSkipped, res.Status)
	assert.Equal(t, int32(0), c.calls.Load())
}

func TestRunOne_ResumableFailedIsRetried(t *testing.T) {
	// A prior Failed result must NOT short-circuit — failed jobs retry
	// from scratch on the next RunOne call.
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusSucceeded}},
	}}
	s := state.NewMemory()
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: newJob("a"), Status: mover.StatusFailed, Err: errors.New("prior boom"),
	}))
	d := makeDeps(t, c, s)

	res, reused := RunOne(context.Background(), newJob("a"), d)
	assert.False(t, reused)
	assert.Equal(t, mover.StatusSucceeded, res.Status)
	assert.Equal(t, int32(1), c.calls.Load())
}

func TestRunOne_FailureExhaustsRetries(t *testing.T) {
	transient := &source.ServerError{Op: "push", Status: 502, Err: errors.New("upstream")}
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusFailed, Err: transient}},
	}}
	s := state.NewMemory()
	d := makeDeps(t, c, s)
	d.Retry = RetryPolicy{MaxAttempts: 3, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond}

	res, reused := RunOne(context.Background(), newJob("a"), d)
	assert.False(t, reused)
	assert.Equal(t, mover.StatusFailed, res.Status)
	assert.Equal(t, 3, res.AttemptNum)
	assert.Contains(t, res.Err.Error(), "after 3 attempts")
	assert.Equal(t, int32(3), c.calls.Load())
}

func TestRunOne_AuthErrorDoesNotRetry(t *testing.T) {
	auth := &source.AuthError{Op: "head", Status: 401, Err: errors.New("token rejected")}
	c := &fakeCopier{script: map[string][]copy.CopyResult{
		"a": {{Status: mover.StatusFailed, Err: auth}},
	}}
	d := makeDeps(t, c, state.NewMemory())

	res, _ := RunOne(context.Background(), newJob("a"), d)
	assert.Equal(t, mover.StatusFailed, res.Status)
	assert.Equal(t, int32(1), c.calls.Load(), "AuthError is terminal — must not retry")
}

func TestRunOne_PersistsSuccessToStore(t *testing.T) {
	// Specifically verify the Store.Put side effect — workers in S2
	// rely on this to make pod restarts cheap. If RunOne doesn't write,
	// the next worker re-runs the whole job.
	c := &fakeCopier{}
	s := state.NewMemory()
	d := makeDeps(t, c, s)

	_, _ = RunOne(context.Background(), newJob("alpha"), d)
	got, err := s.Get(context.Background(), "alpha")
	require.NoError(t, err)
	assert.Equal(t, mover.StatusSucceeded, got.Status)
	assert.Equal(t, "alpha", got.Job.ID)
}

func TestRunOne_ContextCanceledBeforeCopyReturnsFailure(t *testing.T) {
	c := &fakeCopier{}
	d := makeDeps(t, c, state.NewMemory())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, _ := RunOne(ctx, newJob("a"), d)
	assert.Equal(t, mover.StatusFailed, res.Status)
	assert.ErrorIs(t, res.Err, context.Canceled)
	assert.Equal(t, int32(0), c.calls.Load(), "copier must not be invoked on a cancelled context")
}

// recordingDiscoverer captures every digest passed to Discover so
// tests can prove discovery walked the full ladder
// (parent + per-platform children) rather than just the parent.
type recordingDiscoverer struct {
	mu       sync.Mutex
	queried  []string
	resultsByDigest map[string][]referrers.Referrer
}

func (r *recordingDiscoverer) Discover(_ context.Context, _, digest string) ([]referrers.Referrer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queried = append(r.queried, digest)
	if r.resultsByDigest == nil {
		return nil, nil
	}
	return r.resultsByDigest[digest], nil
}

func TestRunOne_MultiArchReferrers_DiscoverParentAndChildren(t *testing.T) {
	// Multi-arch correctness: copyReferrers must run discovery on
	// every digest in the index (parent + per-platform children),
	// because signing tools sometimes target individual children
	// rather than the index. Without this, per-child cosign sigs
	// silently get left at the source.
	c := &fakeCopier{
		script: map[string][]copy.CopyResult{
			"multi": {{
				Status: mover.StatusSucceeded,
				Digest: "sha256:idx",
				ChildDigests: []string{
					"sha256:amd64",
					"sha256:arm64",
					"sha256:arm-v7",
				},
			}},
		},
	}
	disc := &recordingDiscoverer{
		resultsByDigest: map[string][]referrers.Referrer{
			"sha256:idx":   {{Digest: "sha256:idx-sig", Tag: "sha256-idx.sig"}},
			"sha256:amd64": {{Digest: "sha256:amd64-sig", Tag: "sha256-amd64.sig"}},
			// arm64 has no referrers — verifies the empty-result
			// branch doesn't blow up the loop.
			"sha256:arm-v7": {{Digest: "sha256:arm-v7-sig", Tag: "sha256-arm-v7.sig"}},
		},
	}
	d := makeDeps(t, c, state.NewMemory())
	d.Discoverer = disc

	res, _ := RunOne(context.Background(), mover.Job{
		ID:     "multi",
		Source: mover.ImageRef{Registry: "src", Repository: "team/api", Reference: "sha256:idx"},
		Dest:   mover.ImageRef{Registry: "dst", Repository: "team/api", Reference: "v1"},
	}, d)

	require.Equal(t, mover.StatusSucceeded, res.Status, "%v", res.Err)
	// Discovery was called for the parent index AND every child.
	assert.ElementsMatch(t, disc.queried, []string{
		"sha256:idx",
		"sha256:amd64",
		"sha256:arm64",
		"sha256:arm-v7",
	}, "discovery should walk parent + every child digest")
	// 3 referrers found total (parent + amd64 + arm-v7); arm64 had none.
	assert.Equal(t, 3, res.ReferrersFound)
	assert.Equal(t, 3, res.ReferrersCopied)
	assert.Equal(t, 0, res.ReferrersFailed)
}

func TestRunOne_SingleArchImage_DoesNotWalkChildren(t *testing.T) {
	// Sanity check the no-regression path: a non-index source
	// returns no ChildDigests; discovery runs once on the parent.
	c := &fakeCopier{
		script: map[string][]copy.CopyResult{
			"single": {{
				Status: mover.StatusSucceeded,
				Digest: "sha256:single",
				// no ChildDigests
			}},
		},
	}
	disc := &recordingDiscoverer{}
	d := makeDeps(t, c, state.NewMemory())
	d.Discoverer = disc

	_, _ = RunOne(context.Background(), mover.Job{
		ID:     "single",
		Source: mover.ImageRef{Registry: "src", Repository: "team/api", Reference: "sha256:single"},
		Dest:   mover.ImageRef{Registry: "dst", Repository: "team/api", Reference: "v1"},
	}, d)

	assert.Equal(t, []string{"sha256:single"}, disc.queried,
		"single-arch images should query exactly one digest")
}
