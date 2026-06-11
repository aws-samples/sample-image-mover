/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

// Package jobsapi exposes a small HTTP read-only API the dashboard
// can use to render the per-MigrationRun job-state heatmap (PRD
// docs/04-prd-scale-out.md §6.11).
//
// Single endpoint:
//
//	GET /api/jobs/{migration_id}
//
//	→ {
//	    counts: {planned, pending, inProgress, succeeded, skipped, failed},
//	    jobs:   [{id, source, dest, destAccount, status, attemptNum, error}],
//	  }
//
// The handler is intentionally read-only and unauthenticated — the
// chart's NetworkPolicy story (which we don't have yet) is the right
// layer for "who can read this." Today the Service is a ClusterIP and
// the dashboard is the only known consumer.
package jobsapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// Config bundles the inputs the Server needs. Address is the
// listen address (e.g. ":8082"); Store is the backing Store that
// already holds manifests and JobResults.
type Config struct {
	Address string
	Store   state.Store
	Logger  logr.Logger
}

// Server is an http.Server wrapper that implements
// controller-runtime's Runnable so the operator's manager owns its
// lifecycle (graceful shutdown on signal, etc.).
type Server struct {
	cfg Config
	srv *http.Server
}

// New returns a Server ready to be added to a controller-runtime
// manager via mgr.Add(s).
func New(cfg Config) *Server {
	mux := http.NewServeMux()
	s := &Server{cfg: cfg}
	mux.HandleFunc("/api/jobs/", s.handleJobs)
	mux.HandleFunc("/healthz", s.handleHealthz)
	s.srv = &http.Server{
		Addr:              cfg.Address,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		// The handler runs DDB BatchGetItem under the hood; a 30s
		// budget is generous but not unreasonable for very large
		// manifests over a transient hiccup.
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	return s
}

// Start runs the server until ctx is cancelled. Implements
// sigs.k8s.io/controller-runtime/pkg/manager.Runnable.
func (s *Server) Start(ctx context.Context) error {
	log := s.cfg.Logger.WithName("jobsapi")
	log.Info("starting jobs API server", "addr", s.cfg.Address)

	errCh := make(chan error, 1)
	go func() {
		if err := s.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down jobs API server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return s.srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// NeedLeaderElection returns false because the jobs API is a
// read-only HTTP layer that should answer from any operator pod.
// Required by manager.LeaderElectionRunnable.
func (s *Server) NeedLeaderElection() bool { return false }

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

type jobsResponse struct {
	MigrationID string     `json:"migrationId"`
	Counts      countsBody `json:"counts"`
	Jobs        []jobBody  `json:"jobs"`
}

type countsBody struct {
	Planned    int `json:"planned"`
	Pending    int `json:"pending"`
	InProgress int `json:"inProgress"`
	Succeeded  int `json:"succeeded"`
	Skipped    int `json:"skipped"`
	Failed     int `json:"failed"`
}

type jobBody struct {
	ID          string `json:"id"`
	Source      string `json:"source"`
	Dest        string `json:"dest"`
	DestAccount string `json:"destAccount,omitempty"`
	Status      string `json:"status"`
	AttemptNum  int    `json:"attemptNum,omitempty"`
	Error       string `json:"error,omitempty"`
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	migrationID := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	if migrationID == "" || strings.Contains(migrationID, "/") {
		http.Error(w, "expected /api/jobs/{migration_id}", http.StatusBadRequest)
		return
	}

	// Optional ?startedAt=<RFC3339> reclassifies pre-run Succeeded
	// rows as Skipped for this run's view. The dashboard backend
	// supplies it from the CR's status.startedAt; ad-hoc curl
	// callers can omit it and get the raw DDB statuses. PRD
	// docs/04-prd-scale-out.md §6.6 — same logic the scaleout
	// runner's snapshot translator applies.
	var runStartedAt time.Time
	if v := r.URL.Query().Get("startedAt"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			http.Error(w, "startedAt must be RFC3339: "+err.Error(), http.StatusBadRequest)
			return
		}
		runStartedAt = t
	}

	jobs, err := s.cfg.Store.GetManifest(r.Context(), migrationID)
	if errors.Is(err, state.ErrNotFound) {
		http.Error(w, "manifest not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.cfg.Logger.Error(err, "GetManifest", "migration_id", migrationID)
		http.Error(w, "GetManifest failed", http.StatusInternalServerError)
		return
	}

	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	results, err := s.cfg.Store.GetMany(r.Context(), ids)
	if err != nil {
		s.cfg.Logger.Error(err, "GetMany", "migration_id", migrationID)
		http.Error(w, "GetMany failed", http.StatusInternalServerError)
		return
	}

	resp := buildResponse(migrationID, jobs, results, runStartedAt)
	w.Header().Set("Content-Type", "application/json")
	// Heatmap polls every 5s; tell intermediaries not to cache.
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.cfg.Logger.Error(err, "encode response", "migration_id", migrationID)
	}
}

// buildResponse zips manifest order with the JobResult map. A job
// in the manifest with no JobResult yet is reported as Pending —
// this is the work-stealing model's pre-claim state. Status
// rendering on the dashboard relies on every manifest job appearing
// in the response exactly once, so we iterate the manifest, not
// the result list.
//
// runStartedAt (zero = no reclassification) reclassifies a row's
// Succeeded status as Skipped when the row's UpdatedAt predates
// the run's start. This keeps the heatmap aligned with the run's
// totals: a run that short-circuited because every job was already
// terminal-Succeeded shows Skipped cells, not Succeeded cells.
// The underlying DDB JobResult is unchanged — the operator's bulk
// CLI report and the S3 summary artifact still see Succeeded.
func buildResponse(migrationID string, jobs []mover.Job, results []mover.JobResult, runStartedAt time.Time) jobsResponse {
	resByID := make(map[string]mover.JobResult, len(results))
	for _, r := range results {
		resByID[r.Job.ID] = r
	}
	resp := jobsResponse{
		MigrationID: migrationID,
		Jobs:        make([]jobBody, 0, len(jobs)),
		Counts:      countsBody{Planned: len(jobs)},
	}
	for _, j := range jobs {
		jr, ok := resByID[j.ID]
		status := string(mover.StatusPending)
		var errMsg string
		var attempts int
		if ok && jr.Status != "" {
			status = string(jr.Status)
			if jr.Err != nil {
				errMsg = jr.Err.Error()
			}
			attempts = jr.AttemptNum
			// Per-run reclassification: a Succeeded row written
			// before this run started belongs to the prior run; for
			// THIS run the worker would have Claim-rejected it (or
			// the runner would have short-circuited), so it should
			// render as Skipped.
			if !runStartedAt.IsZero() &&
				mover.Status(status) == mover.StatusSucceeded &&
				!jr.UpdatedAt.IsZero() &&
				jr.UpdatedAt.Before(runStartedAt) {
				status = string(mover.StatusSkipped)
			}
		}
		switch mover.Status(status) {
		case mover.StatusPending:
			resp.Counts.Pending++
		case mover.StatusInProgress:
			resp.Counts.InProgress++
		case mover.StatusSucceeded:
			resp.Counts.Succeeded++
		case mover.StatusSkipped:
			resp.Counts.Skipped++
		case mover.StatusFailed:
			resp.Counts.Failed++
		}
		resp.Jobs = append(resp.Jobs, jobBody{
			ID:          j.ID,
			Source:      formatRef(j.Source),
			Dest:        formatRef(j.Dest),
			DestAccount: j.DestAccount,
			Status:      status,
			AttemptNum:  attempts,
			Error:       errMsg,
		})
	}
	return resp
}

func formatRef(r mover.ImageRef) string {
	if r.Reference == "" {
		return fmt.Sprintf("%s/%s", r.Registry, r.Repository)
	}
	return fmt.Sprintf("%s/%s:%s", r.Registry, r.Repository, r.Reference)
}
