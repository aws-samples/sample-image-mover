/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	authzv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type server struct {
	k8s           ctrlclient.Client
	configMapNS   string
	prometheusURL string
	summaryRegion string
	jobsAPIURL    string
	version       string
	logger        *slog.Logger
	metrics       *backendMetrics
	hub           *hub
}

// routes registers every JSON API endpoint on mux. /metrics, /healthz,
// /readyz, and /api/stream are intentionally registered alongside the
// JSON endpoints rather than in a sub-mux — keeping them flat makes
// the route table readable.
func (s *server) routes(mux *http.ServeMux) {
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)

	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/permissions", s.handlePermissions)
	mux.HandleFunc("/api/migrationruns", s.handleListRuns)
	mux.HandleFunc("/api/migrationruns/", s.handleRunByPath)

	mux.HandleFunc("/api/configmaps/", s.handleConfigMap)

	mux.HandleFunc("/api/stream", s.handleStream)
	mux.HandleFunc("/api/metrics/query", s.handlePromQuery)
	mux.HandleFunc("/api/metrics/query_range", s.handlePromQueryRange)

	mux.HandleFunc("/api/preflight", s.handlePreflight)
}

func (s *server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

// handleConfig returns the install-time configuration the frontend
// needs to render correctly. The shape is intentionally narrow: a
// region for S3-console deep-links and a "is Prometheus wired?"
// flag so the UI can show its banner without a probe round-trip.
//
// We never expose the prometheus URL itself — it's an in-cluster
// secret-ish detail. The frontend doesn't need it; the backend
// owns the proxying.
func (s *server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summaryRegion":        s.summaryRegion,
		"prometheusConfigured": s.prometheusURL != "",
		"jobsAPIConfigured":    s.jobsAPIURL != "",
		"version":              s.version,
	})
}

func (s *server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	// Readiness lists MigrationRuns with limit=1. That proves the API
	// server is reachable AND the operator's CRD is installed AND the
	// dashboard's RBAC is wired (any of those failing is a real "not
	// ready"). We use list-with-limit instead of a namespace GET so we
	// don't need cluster-wide namespace read in the chart's RBAC.
	var list imagemoverv1alpha1.MigrationRunList
	if err := s.k8s.List(r.Context(), &list, ctrlclient.Limit(1)); err != nil {
		http.Error(w, "k8s api unreachable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

// handlePermissions runs SelfSubjectAccessReviews for every verb the
// dashboard SA needs and returns a per-check report. The frontend
// turns this into the misinstall banner from PRD §6.9: when a check
// fails, name the missing verb/resource and link the operator to
// the chart's RBAC manifests.
//
// The dashboard runs every K8s call under its own SA in v1 (no
// impersonation; PRD §6.7), so SARs run "as the dashboard pod
// itself" — they're checking that the chart applied the expected
// permissions, not that the browser user has them.
func (s *server) handlePermissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	checks := []permissionCheck{
		{
			verb:     "list",
			group:    "imagemover.example.com",
			resource: "migrationruns",
		},
		{
			verb:     "watch",
			group:    "imagemover.example.com",
			resource: "migrationruns",
		},
		{
			verb:     "patch",
			group:    "imagemover.example.com",
			resource: "migrationruns",
		},
		{
			verb:      "get",
			resource:  "configmaps",
			namespace: s.configMapNS,
		},
	}

	results := make([]permissionResult, 0, len(checks))
	for _, c := range checks {
		results = append(results, s.runPermissionCheck(r.Context(), c))
	}
	writeJSON(w, http.StatusOK, map[string]any{"checks": results})
}

type permissionCheck struct {
	verb      string
	group     string
	resource  string
	namespace string
}

type permissionResult struct {
	Verb      string `json:"verb"`
	Group     string `json:"group,omitempty"`
	Resource  string `json:"resource"`
	Namespace string `json:"namespace,omitempty"`
	Allowed   bool   `json:"allowed"`
	Reason    string `json:"reason,omitempty"`
}

func (s *server) runPermissionCheck(ctx context.Context, c permissionCheck) permissionResult {
	sar := &authzv1.SelfSubjectAccessReview{
		Spec: authzv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authzv1.ResourceAttributes{
				Verb:      c.verb,
				Group:     c.group,
				Resource:  c.resource,
				Namespace: c.namespace,
			},
		},
	}
	out := permissionResult{
		Verb:      c.verb,
		Group:     c.group,
		Resource:  c.resource,
		Namespace: c.namespace,
	}
	if err := s.k8s.Create(ctx, sar); err != nil {
		out.Allowed = false
		out.Reason = err.Error()
		return out
	}
	out.Allowed = sar.Status.Allowed
	if !out.Allowed {
		// Status.Reason is sometimes blank; fall back to EvaluationError.
		switch {
		case sar.Status.Reason != "":
			out.Reason = sar.Status.Reason
		case sar.Status.EvaluationError != "":
			out.Reason = sar.Status.EvaluationError
		default:
			out.Reason = "denied"
		}
	}
	return out
}

// handleListRuns serves GET /api/migrationruns — the runs-list page's
// primary data source. Returns the CR list in JSON form, with no
// projection: the frontend maps fields itself. Keeping the wire
// format identical to the K8s API means upgrades to the CRD don't
// require a backend change.
func (s *server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var list imagemoverv1alpha1.MigrationRunList
	if err := s.k8s.List(r.Context(), &list); err != nil {
		s.logger.Error("list migrationruns", "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// handleRunByPath dispatches:
//
//	GET    /api/migrationruns/{ns}/{name}          → handleGetRun
//	POST   /api/migrationruns/{ns}/{name}/pause    → handlePauseRun (body: {"pause": bool})
//	GET    /api/migrationruns/{ns}/{name}/workers  → handleListWorkers (scale-out only)
func (s *server) handleRunByPath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/migrationruns/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		http.Error(w, "expected /api/migrationruns/{ns}/{name}[/pause|/workers]", http.StatusBadRequest)
		return
	}
	ns, name := parts[0], parts[1]
	if ns == "" || name == "" {
		http.Error(w, "namespace and name are required", http.StatusBadRequest)
		return
	}
	if len(parts) == 3 {
		switch parts[2] {
		case "pause":
			s.handlePauseRun(w, r, ns, name)
			return
		case "workers":
			s.handleListWorkers(w, r, ns, name)
			return
		case "jobs":
			s.handleListJobs(w, r, ns, name)
			return
		default:
			http.Error(w, "unexpected path segments", http.StatusNotFound)
			return
		}
	}
	if len(parts) != 2 {
		http.Error(w, "unexpected path segments", http.StatusNotFound)
		return
	}
	s.handleGetRun(w, r, ns, name)
}

func (s *server) handleGetRun(w http.ResponseWriter, r *http.Request, ns, name string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var mr imagemoverv1alpha1.MigrationRun
	err := s.k8s.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &mr)
	if apierrors.IsNotFound(err) {
		http.Error(w, "migrationrun not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.logger.Error("get migrationrun", "err", err, "ns", ns, "name", name)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, mr)
}

// handlePauseRun is the single mutating endpoint in v1. Body is
// {"pause": bool}. The dashboard SA's RBAC must include patch on
// migrationruns; the chart's ClusterRole grants it.
func (s *server) handlePauseRun(w http.ResponseWriter, r *http.Request, ns, name string) {
	if r.Method != http.MethodPost && r.Method != http.MethodPatch {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Pause *bool `json:"pause"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	if body.Pause == nil {
		http.Error(w, `body must include {"pause": <bool>}`, http.StatusBadRequest)
		return
	}

	var mr imagemoverv1alpha1.MigrationRun
	if err := s.k8s.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &mr); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "migrationrun not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	patch := ctrlclient.MergeFrom(mr.DeepCopy())
	mr.Spec.Pause = *body.Pause
	if err := s.k8s.Patch(r.Context(), &mr, patch); err != nil {
		s.logger.Error("patch migrationrun pause", "err", err, "ns", ns, "name", name)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pause": *body.Pause})
}

// handleListWorkers returns the per-MigrationRun K8s Job + worker
// pods for the run, used by the RunDetail page's worker fleet panel
// (PRD docs/04-prd-scale-out.md §6.11). The response shape is
// deliberately small — the frontend re-fetches every few seconds, so
// we only ship what the panel renders.
//
// In --execution-mode=in-pod the operator never creates a worker Job,
// so the response carries job=null and an empty pod list. The
// frontend uses that to render "in-pod (no worker fleet)" instead of
// hiding the panel entirely; surfacing the absence is more useful
// than silence.
func (s *server) handleListWorkers(w http.ResponseWriter, r *http.Request, ns, name string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// We need the run's spec.migrationId to filter by label. The
	// MigrationRun's name and migration_id can differ — the chart's
	// scaleout runner labels Jobs/Pods with the migration_id, not
	// the CR name.
	var mr imagemoverv1alpha1.MigrationRun
	if err := s.k8s.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &mr); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "migrationrun not found", http.StatusNotFound)
			return
		}
		s.logger.Error("get migrationrun for workers", "err", err, "ns", ns, "name", name)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	migrationID := mr.Spec.MigrationID
	if migrationID == "" {
		// Older runs created without spec.migrationId fall through
		// here. Safer to return an empty fleet than to guess.
		writeJSON(w, http.StatusOK, workersResponse{ExecutionMode: "in-pod", Pods: []workerPod{}})
		return
	}

	selector := ctrlclient.MatchingLabels{
		"imagemover.example.com/migration-id": migrationID,
		"app.kubernetes.io/component":         "worker",
	}

	var jobList batchv1.JobList
	if err := s.k8s.List(r.Context(), &jobList, ctrlclient.InNamespace(ns), selector); err != nil {
		s.logger.Error("list worker jobs", "err", err, "migration_id", migrationID)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var podList corev1.PodList
	if err := s.k8s.List(r.Context(), &podList, ctrlclient.InNamespace(ns), selector); err != nil {
		s.logger.Error("list worker pods", "err", err, "migration_id", migrationID)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp := workersResponse{
		ExecutionMode: "in-pod",
		Pods:          make([]workerPod, 0, len(podList.Items)),
	}
	switch {
	case len(jobList.Items) > 0:
		resp.ExecutionMode = "scaleout"
	case isShortCircuited(mr):
		// Terminal run with all jobs Skipped and no Succeeded — the
		// scaleout runner short-circuited because every job was
		// already terminal in DDB from a prior run, so it never
		// created the K8s Job (and the K8s Job's TTL may also have
		// already collected one from an earlier identical run).
		// PRD docs/04-prd-scale-out.md §6.6 resumability story.
		resp.ExecutionMode = "scaleout-skipped"
	}
	if len(jobList.Items) > 0 {
		// In v1 we expect at most one Job per migration_id. If the
		// list returned multiple, the newest is the live one (older
		// rows are TTL-pending).
		j := pickNewestJob(jobList.Items)
		resp.Job = &workerJob{
			Name:        j.Name,
			Parallelism: derefInt32(j.Spec.Parallelism),
			Completions: derefInt32(j.Spec.Completions),
			Active:      j.Status.Active,
			Succeeded:   j.Status.Succeeded,
			Failed:      j.Status.Failed,
			StartTime:   timePtrToString(j.Status.StartTime),
			Conditions:  jobConditionStrings(j.Status.Conditions),
		}
	}
	for _, p := range podList.Items {
		resp.Pods = append(resp.Pods, workerPod{
			Name:      p.Name,
			Node:      p.Spec.NodeName,
			Phase:     string(p.Status.Phase),
			StartTime: timePtrToString(p.Status.StartTime),
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

type workersResponse struct {
	// ExecutionMode is "scaleout" when the operator created a worker
	// Job for this run, "in-pod" otherwise. Inferred from the
	// presence of a Job carrying the run's migration-id label —
	// nothing in the CR tells us directly because PRD §6 G3 keeps
	// the user-facing surface unchanged across modes.
	ExecutionMode string      `json:"executionMode"`
	Job           *workerJob  `json:"job"`
	Pods          []workerPod `json:"pods"`
}

type workerJob struct {
	Name        string   `json:"name"`
	Parallelism int32    `json:"parallelism"`
	Completions int32    `json:"completions"`
	Active      int32    `json:"active"`
	Succeeded   int32    `json:"succeeded"`
	Failed      int32    `json:"failed"`
	StartTime   string   `json:"startTime,omitempty"`
	Conditions  []string `json:"conditions,omitempty"`
}

type workerPod struct {
	Name      string `json:"name"`
	Node      string `json:"node,omitempty"`
	Phase     string `json:"phase"`
	StartTime string `json:"startTime,omitempty"`
}

// isShortCircuited reports whether a MigrationRun finished without
// the scaleout runner ever creating a K8s Job. The signature is a
// terminal phase plus all-Skipped totals (no Succeeded, no Failed) —
// no normal completed run produces that pattern. PRD
// docs/04-prd-scale-out.md §6.6.
func isShortCircuited(mr imagemoverv1alpha1.MigrationRun) bool {
	switch mr.Status.Phase {
	case imagemoverv1alpha1.PhaseSucceeded, imagemoverv1alpha1.PhaseFailed:
	default:
		return false
	}
	t := mr.Status.Totals
	return t.Planned > 0 && t.Skipped == t.Planned && t.Succeeded == 0 && t.Failed == 0
}

func pickNewestJob(jobs []batchv1.Job) batchv1.Job {
	newest := jobs[0]
	for _, j := range jobs[1:] {
		if j.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = j
		}
	}
	return newest
}

func derefInt32(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

func timePtrToString(t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func jobConditionStrings(conds []batchv1.JobCondition) []string {
	out := make([]string, 0, len(conds))
	for _, c := range conds {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		out = append(out, string(c.Type))
	}
	return out
}

// handleListJobs proxies to the operator's read-only jobs API
// (internal/jobsapi/server.go) so the run-detail page's heatmap can
// show per-job state without the dashboard talking to DynamoDB
// directly. PRD docs/04-prd-scale-out.md §6.11.
//
// We keep the proxy thin: rewrite the path, forward the response
// body unchanged. The dashboard SA needs no extra IAM, and DDB
// access stays inside the operator's Pod Identity boundary.
//
// The operator exposes /api/jobs/{migration_id} keyed on the run's
// spec.migrationId, not the CR name; we look the CR up first to
// resolve the right ID. A run without spec.migrationId returns
// 404 to avoid silently fetching a different run that happens to
// share a CR name.
func (s *server) handleListJobs(w http.ResponseWriter, r *http.Request, ns, name string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.jobsAPIURL == "" {
		http.Error(w, "jobs API URL not configured", http.StatusServiceUnavailable)
		return
	}

	var mr imagemoverv1alpha1.MigrationRun
	if err := s.k8s.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &mr); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "migrationrun not found", http.StatusNotFound)
			return
		}
		s.logger.Error("get migrationrun for jobs", "err", err, "ns", ns, "name", name)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if mr.Spec.MigrationID == "" {
		http.Error(w, "migrationrun has no spec.migrationId", http.StatusNotFound)
		return
	}

	upstream, err := url.Parse(s.jobsAPIURL)
	if err != nil {
		s.logger.Error("parse jobs API URL", "err", err, "url", s.jobsAPIURL)
		http.Error(w, "jobs API URL invalid", http.StatusInternalServerError)
		return
	}
	upstream.Path = strings.TrimRight(upstream.Path, "/") + "/api/jobs/" + mr.Spec.MigrationID
	// Forward the run's startedAt so the operator's jobsapi can
	// reclassify pre-run Succeeded rows as Skipped — keeps the
	// heatmap aligned with the run's totals on resumability runs.
	if mr.Status.StartedAt != nil && !mr.Status.StartedAt.IsZero() {
		q := upstream.Query()
		q.Set("startedAt", mr.Status.StartedAt.UTC().Format(time.RFC3339))
		upstream.RawQuery = q.Encode()
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.String(), nil)
	if err != nil {
		http.Error(w, "build upstream request: "+err.Error(), http.StatusInternalServerError)
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.logger.Error("call operator jobs API", "err", err, "url", upstream.String())
		http.Error(w, "operator jobs API unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// handleConfigMap returns a configmap's data map as JSON. PRD §6.3:
// the spec block surfaces the routes ConfigMap raw YAML in a
// collapsed code block; the dashboard pulls it via this endpoint.
//
// RBAC scope: the chart's namespaced Role grants `get` only in
// configMapNS, so requests for configmaps elsewhere will 403 from
// the API server (correctly).
func (s *server) handleConfigMap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/configmaps/")
	if name == "" || strings.Contains(name, "/") {
		http.Error(w, "expected /api/configmaps/{name}", http.StatusBadRequest)
		return
	}
	var cm corev1.ConfigMap
	err := s.k8s.Get(r.Context(), types.NamespacedName{Namespace: s.configMapNS, Name: name}, &cm)
	if apierrors.IsNotFound(err) {
		http.Error(w, "configmap not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.logger.Error("get configmap", "err", err, "name", name)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":      cm.Name,
		"namespace": cm.Namespace,
		"data":      cm.Data,
	})
}

// handleStream serves Server-Sent Events. Each subscriber gets a
// channel from the hub; on each watch event we write a "data: <json>"
// line. Connections close when the client disconnects (ctx.Done) or
// the server shuts down.
func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// X-Accel-Buffering disables proxy buffering when the dashboard
	// sits behind nginx. Harmless when there's no proxy.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)
	s.metrics.sseClientsCurrent.Set(float64(s.hub.clientCount()))
	defer func() {
		s.metrics.sseClientsCurrent.Set(float64(s.hub.clientCount()))
	}()

	// Keep-alive ticker so connections through aggressive proxies
	// don't get reaped at idle. SSE comments (`:` lines) are ignored
	// by the EventSource API but reset proxy idle timers.
	keepAlive := time.NewTicker(20 * time.Second)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepAlive.C:
			_, err := fmt.Fprintf(w, ": keepalive\n\n")
			if err != nil {
				return
			}
			flusher.Flush()
		case e, ok := <-ch:
			if !ok {
				return
			}
			payload, err := json.Marshal(e)
			if err != nil {
				continue
			}
			_, err = fmt.Fprintf(w, "data: %s\n\n", payload)
			if err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// handlePromQuery proxies an instant query to the configured
// Prometheus. The frontend sends `?query=<promql>&time=<rfc3339>`;
// we forward to /api/v1/query upstream and return the raw response
// body. No projection: the frontend understands Prometheus's JSON
// format and reusing it avoids re-translating value tuples.
func (s *server) handlePromQuery(w http.ResponseWriter, r *http.Request) {
	s.proxyProm(w, r, "/api/v1/query")
}

func (s *server) handlePromQueryRange(w http.ResponseWriter, r *http.Request) {
	s.proxyProm(w, r, "/api/v1/query_range")
}

func (s *server) proxyProm(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.prometheusURL == "" {
		http.Error(w, "prometheus is not configured on this dashboard", http.StatusServiceUnavailable)
		return
	}
	upstream, err := url.Parse(s.prometheusURL)
	if err != nil {
		http.Error(w, "invalid upstream prometheus url", http.StatusInternalServerError)
		return
	}
	upstream.Path = strings.TrimRight(upstream.Path, "/") + path
	upstream.RawQuery = r.URL.RawQuery

	start := time.Now()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstream.String(), nil)
	if err != nil {
		s.metrics.prometheusQueryErrors.Inc()
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	resp, err := http.DefaultClient.Do(req)
	s.metrics.prometheusQueryDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		s.metrics.prometheusQueryErrors.Inc()
		s.logger.Warn("prometheus query failed", "err", err, "path", path)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		s.metrics.prometheusQueryErrors.Inc()
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// runWatchLoop drives the hub. It uses a controller-runtime cache-
// less watch via the dynamic-client style available in client-go;
// for simplicity in v1 we poll the list and emit synthetic events
// when phase or counts change. A full informer is a v1.x upgrade
// once we want better watch semantics — the polling fallback gets
// us correct behavior with simpler code.
func (s *server) runWatchLoop(ctx context.Context) {
	const interval = 5 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	prev := map[string]string{} // key=ns/name → phase
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var list imagemoverv1alpha1.MigrationRunList
		if err := s.k8s.List(ctx, &list); err != nil {
			s.metrics.watchReconnectsTotal.Inc()
			s.logger.Warn("watch list failed", "err", err)
			continue
		}
		seen := make(map[string]bool, len(list.Items))
		for _, mr := range list.Items {
			key := mr.Namespace + "/" + mr.Name
			seen[key] = true
			phase := string(mr.Status.Phase)
			if prevPhase, ok := prev[key]; !ok {
				s.hub.publish(watchEvent{Type: "added", Namespace: mr.Namespace, Name: mr.Name, Phase: phase})
			} else if prevPhase != phase {
				s.hub.publish(watchEvent{Type: "modified", Namespace: mr.Namespace, Name: mr.Name, Phase: phase})
			}
			prev[key] = phase
		}
		for key := range prev {
			if !seen[key] {
				parts := strings.SplitN(key, "/", 2)
				s.hub.publish(watchEvent{Type: "deleted", Namespace: parts[0], Name: parts[1]})
				delete(prev, key)
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil && !errors.Is(err, http.ErrHandlerTimeout) {
		// Best-effort; the response is already partially written.
		_ = err
	}
}
