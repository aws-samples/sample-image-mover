/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package jobsapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

func newTestServer(t *testing.T) (*Server, state.Store) {
	t.Helper()
	store := state.NewMemory()
	s := New(Config{
		Store:  store,
		Logger: logr.Discard(),
	})
	return s, store
}

func mkJob(id string) mover.Job {
	return mover.Job{
		ID: id,
		Source: mover.ImageRef{
			Registry: "src", Repository: "team/" + id, Reference: "v1",
		},
		Dest: mover.ImageRef{
			Registry: "111.dkr.ecr.us-west-2.amazonaws.com",
			Repository: "team/" + id, Reference: "v1",
		},
		DestAccount: "111111111111",
	}
}

func TestHandleJobs_PendingWhenNoResultsYet(t *testing.T) {
	s, store := newTestServer(t)
	ctx := context.Background()
	require.NoError(t, store.PutManifest(ctx, "run-1",
		[]mover.Job{mkJob("a"), mkJob("b"), mkJob("c")}))

	rec := httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/run-1", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp jobsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	assert.Equal(t, "run-1", resp.MigrationID)
	assert.Equal(t, 3, resp.Counts.Planned)
	assert.Equal(t, 3, resp.Counts.Pending,
		"jobs in the manifest with no JobResult yet are Pending")
	assert.Equal(t, 0, resp.Counts.Succeeded)
	require.Len(t, resp.Jobs, 3)
	for _, j := range resp.Jobs {
		assert.Equal(t, "Pending", j.Status)
	}
}

func TestHandleJobs_MixedStatusCountsAndOrder(t *testing.T) {
	s, store := newTestServer(t)
	ctx := context.Background()
	jobs := []mover.Job{mkJob("a"), mkJob("b"), mkJob("c"), mkJob("d"), mkJob("e")}
	require.NoError(t, store.PutManifest(ctx, "run-1", jobs))
	// Mix every status. "e" stays uncovered → counts as Pending.
	require.NoError(t, store.Put(ctx, mover.JobResult{
		Job: jobs[0], Status: mover.StatusSucceeded,
	}))
	require.NoError(t, store.Put(ctx, mover.JobResult{
		Job: jobs[1], Status: mover.StatusInProgress,
	}))
	require.NoError(t, store.Put(ctx, mover.JobResult{
		Job: jobs[2], Status: mover.StatusFailed,
		Err: errors.New("boom"), AttemptNum: 3,
	}))
	require.NoError(t, store.Put(ctx, mover.JobResult{
		Job: jobs[3], Status: mover.StatusSkipped,
	}))

	rec := httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/run-1", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp jobsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, 5, resp.Counts.Planned)
	assert.Equal(t, 1, resp.Counts.Succeeded)
	assert.Equal(t, 1, resp.Counts.InProgress)
	assert.Equal(t, 1, resp.Counts.Failed)
	assert.Equal(t, 1, resp.Counts.Skipped)
	assert.Equal(t, 1, resp.Counts.Pending)

	// Manifest order is preserved.
	require.Len(t, resp.Jobs, 5)
	assert.Equal(t, "a", resp.Jobs[0].ID)
	assert.Equal(t, "Succeeded", resp.Jobs[0].Status)
	assert.Equal(t, "Failed", resp.Jobs[2].Status)
	assert.Equal(t, "boom", resp.Jobs[2].Error)
	assert.Equal(t, 3, resp.Jobs[2].AttemptNum)
	assert.Equal(t, "Pending", resp.Jobs[4].Status)

	// Spot-check rendered refs.
	assert.Equal(t, "src/team/a:v1", resp.Jobs[0].Source)
	assert.Equal(t,
		"111.dkr.ecr.us-west-2.amazonaws.com/team/a:v1",
		resp.Jobs[0].Dest)
	assert.Equal(t, "111111111111", resp.Jobs[0].DestAccount)
}

func TestHandleJobs_ReclassifiesPreRunSucceededAsSkippedWhenStartedAtSupplied(t *testing.T) {
	// Two jobs: one Succeeded by an earlier run (UpdatedAt before
	// runStart), one Succeeded by THIS run (UpdatedAt after).
	// With ?startedAt= supplied, the prior-run job renders as
	// Skipped while the fresh job stays Succeeded — keeping the
	// heatmap aligned with the scaleout runner's per-run accounting.
	s, store := newTestServer(t)
	ctx := context.Background()
	jobs := []mover.Job{mkJob("a"), mkJob("b")}
	require.NoError(t, store.PutManifest(ctx, "run-1", jobs))

	priorRunFinish := time.Now().Add(-1 * time.Hour)
	thisRunStart := time.Now().Add(-30 * time.Second)
	freshFinish := time.Now()

	require.NoError(t, store.Put(ctx, mover.JobResult{
		Job: jobs[0], Status: mover.StatusSucceeded, UpdatedAt: priorRunFinish,
	}))
	require.NoError(t, store.Put(ctx, mover.JobResult{
		Job: jobs[1], Status: mover.StatusSucceeded, UpdatedAt: freshFinish,
	}))

	rec := httptest.NewRecorder()
	url := "/api/jobs/run-1?startedAt=" +
		thisRunStart.UTC().Format(time.RFC3339)
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet, url, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp jobsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, 1, resp.Counts.Succeeded, "fresh run row stays Succeeded")
	assert.Equal(t, 1, resp.Counts.Skipped, "pre-run row reclassifies to Skipped")
	require.Len(t, resp.Jobs, 2)
	// Order preserved (jobs[0] is the prior one).
	assert.Equal(t, "Skipped", resp.Jobs[0].Status)
	assert.Equal(t, "Succeeded", resp.Jobs[1].Status)
}

func TestHandleJobs_NoStartedAtKeepsRawDDBStatuses(t *testing.T) {
	// Without ?startedAt=, the response reflects DDB ground-truth.
	// Useful for ad-hoc curl callers and for backwards compatibility.
	s, store := newTestServer(t)
	ctx := context.Background()
	jobs := []mover.Job{mkJob("a")}
	require.NoError(t, store.PutManifest(ctx, "run-1", jobs))
	require.NoError(t, store.Put(ctx, mover.JobResult{
		Job: jobs[0], Status: mover.StatusSucceeded,
		UpdatedAt: time.Now().Add(-1 * time.Hour),
	}))

	rec := httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/run-1", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var resp jobsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, 1, resp.Counts.Succeeded,
		"no startedAt = no reclassification = raw DDB Succeeded")
	assert.Equal(t, 0, resp.Counts.Skipped)
}

func TestHandleJobs_BadStartedAtIs400(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet,
		"/api/jobs/run-1?startedAt=not-a-time", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestHandleJobs_NotFoundWhenManifestMissing(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/missing", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestHandleJobs_BadPathRejected(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/foo/bar", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestHandleJobs_RejectsNonGet(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleJobs(rec, httptest.NewRequest(http.MethodPost, "/api/jobs/run-1", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestHealthz(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleHealthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "ok", rec.Body.String())
}

// TestServer_StartShutsDownOnContextCancel verifies the Runnable
// contract: Start returns nil when its context is cancelled.
func TestServer_StartShutsDownOnContextCancel(t *testing.T) {
	store := state.NewMemory()
	// Bind to :0 so the OS picks a free port.
	s := New(Config{
		Address: "127.0.0.1:0",
		Store:   store,
		Logger:  logr.Discard(),
	})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- s.Start(ctx) }()

	// Give Start a moment to call ListenAndServe.
	cancel()
	select {
	case err := <-errCh:
		assert.NoError(t, err)
	case <-context.Background().Done():
		t.Fatal("Start never returned after context cancel")
	}
}

func TestNeedLeaderElection_False(t *testing.T) {
	s, _ := newTestServer(t)
	assert.False(t, s.NeedLeaderElection(),
		"jobs API is read-only and should answer from any pod")
}
