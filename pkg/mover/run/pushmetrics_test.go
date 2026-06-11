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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover/metrics"
)

func TestNewPusher_NoOpWhenURLEmpty(t *testing.T) {
	p, err := NewPusher(PusherConfig{})
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.False(t, p.enabled)

	// All entry points must be safe no-ops.
	assert.NoError(t, p.Start(context.Background()))
	assert.NoError(t, p.Push(context.Background()))
	assert.NoError(t, p.Delete(context.Background()))
}

func TestNewPusher_RequiresIDsWhenURLSet(t *testing.T) {
	_, err := NewPusher(PusherConfig{URL: "http://x"})
	assert.Error(t, err)
	_, err = NewPusher(PusherConfig{URL: "http://x", MigrationID: "m"})
	assert.Error(t, err)
	_, err = NewPusher(PusherConfig{URL: "http://x", MigrationID: "m", WorkerID: "w"})
	assert.Error(t, err, "Collectors is required")
}

func TestPusher_PushSendsToGateway(t *testing.T) {
	// Stand up a fake Pushgateway and observe the actual HTTP
	// request: the path encodes the grouping (`metrics/job/<id>/
	// instance/<worker>`) and the body is in Prometheus text
	// exposition format.
	var gotPath, gotBody string
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotPath = r.URL.Path
		buf := make([]byte, 1<<20)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cols := metrics.New()
	cols.RecordJob("Succeeded", "111111111111", 100, 0.5)

	p, err := NewPusher(PusherConfig{
		URL:         srv.URL,
		MigrationID: "run-1",
		WorkerID:    "worker-A",
		Collectors:  cols,
	})
	require.NoError(t, err)

	require.NoError(t, p.Push(context.Background()))
	assert.Equal(t, int32(1), calls.Load(), "exactly one push request")
	// Path encodes the grouping. Pushgateway uses /metrics/job/<job>/<key>/<value>/...
	assert.Contains(t, gotPath, "/metrics/job/run-1")
	assert.Contains(t, gotPath, "/instance/worker-A")
	// migration_id is pushed as an explicit grouping key so the dashboard's
	// PromQL can filter on `migration_id="..."` instead of relying on the
	// Pushgateway-derived `job=` label.
	assert.Contains(t, gotPath, "/migration_id/run-1")
	// Body should include the metric we just recorded.
	assert.Contains(t, gotBody, "image_mover_jobs_total")
}

func TestPusher_DeleteRemovesGroup(t *testing.T) {
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			// Pushgateway returns 202 Accepted on successful
			// delete; the client library validates against that.
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p, err := NewPusher(PusherConfig{
		URL:         srv.URL,
		MigrationID: "run-1",
		WorkerID:    "worker-A",
		Collectors:  metrics.New(),
	})
	require.NoError(t, err)

	require.NoError(t, p.Delete(context.Background()))
	assert.Equal(t, int32(1), deletes.Load())
}

func TestPusher_PushFailureIsReturnedNotPanic(t *testing.T) {
	// Gateway returns 500. The push library wraps that as a
	// transport error; we should propagate it (workers log+continue,
	// they don't crash).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	p, err := NewPusher(PusherConfig{
		URL:         srv.URL,
		MigrationID: "m",
		WorkerID:    "w",
		Collectors:  metrics.New(),
	})
	require.NoError(t, err)

	err = p.Push(context.Background())
	require.Error(t, err)
	// The library's error message includes the status code; sanity
	// check we're propagating something useful.
	assert.True(t, strings.Contains(err.Error(), "500") ||
		strings.Contains(err.Error(), "unexpected status"),
		"error should mention upstream failure, got: %v", err)
}
