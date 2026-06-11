/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	authzv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newTestServer wires up a server backed by controller-runtime's fake
// client, prepopulated with the supplied objects. The hub uses a
// no-op logger so test output stays quiet.
func newTestServer(t *testing.T, objs ...runtime.Object) *server {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, imagemoverv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, authzv1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(objs...).
		Build()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &server{
		k8s:         cli,
		configMapNS: "image-mover",
		logger:      logger,
		metrics:     newBackendMetrics(),
		hub:         newHub(logger),
	}
}

func newRun(name string, phase imagemoverv1alpha1.MigrationRunPhase) *imagemoverv1alpha1.MigrationRun {
	return &imagemoverv1alpha1.MigrationRun{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "image-mover"},
		Spec: imagemoverv1alpha1.MigrationRunSpec{
			MigrationID: name,
			Source: imagemoverv1alpha1.SourceSpec{
				URL: "http://example.test",
				AuthSecretRef: imagemoverv1alpha1.SecretRef{
					Name: "src", Namespace: "image-mover",
				},
			},
			RoutesConfigMapRef: imagemoverv1alpha1.ConfigMapRef{
				Name: "routes", Namespace: "image-mover",
			},
		},
		Status: imagemoverv1alpha1.MigrationRunStatus{Phase: phase},
	}
}

func TestHealthz(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleHealthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "ok", rec.Body.String())
}

func TestSecurityHeaders_LandOnEveryResponse(t *testing.T) {
	// Wrap a trivial handler so we exercise the middleware in
	// isolation without dragging in the full route tree.
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "hi")
	})
	h := withSecurityHeaders(inner)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/anywhere", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	csp := rec.Header().Get("Content-Security-Policy")
	assert.Contains(t, csp, "default-src 'self'")
	assert.Contains(t, csp, "script-src 'self'")
	// PRD §7: script must not allow unsafe-inline. The CSP is one
	// header so we extract the script-src clause and assert on it.
	scriptSrc := extractCSPDirective(csp, "script-src")
	assert.NotContains(t, scriptSrc, "unsafe-inline",
		"script-src must not allow unsafe-inline")
	assert.Contains(t, csp, "frame-ancestors 'none'")
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	assert.Contains(t, rec.Header().Get("Permissions-Policy"), "camera=()")
}

func TestSecurityHeaders_OnErrorResponses(t *testing.T) {
	// Misconfigured clusters mustn't lose CSP just because a probe
	// returned 503. Verify the middleware still applies on non-2xx.
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusServiceUnavailable)
	})
	h := withSecurityHeaders(inner)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Content-Security-Policy"))
}

func TestConfig_ReportsRegionPromFlagAndVersion(t *testing.T) {
	s := newTestServer(t)
	s.summaryRegion = "us-east-2"
	s.prometheusURL = "http://prom"
	s.jobsAPIURL = "http://op:8082"
	s.version = "0.1.0"

	rec := httptest.NewRecorder()
	s.handleConfig(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var got map[string]any
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "us-east-2", got["summaryRegion"])
	assert.Equal(t, true, got["prometheusConfigured"])
	assert.Equal(t, true, got["jobsAPIConfigured"])
	assert.Equal(t, "0.1.0", got["version"])
}

func TestPermissions_AllowsAllUnderFakeClient(t *testing.T) {
	// The fake controller-runtime client allows SAR Create and the
	// returned object's Status.Allowed defaults to false. We seed
	// Status.Allowed=true via a Reactor in the fake builder is
	// overkill; instead the test asserts the *shape* of the response
	// (every check returns a row, no panics) — the real auth path is
	// the API server's, exercised in the air-gap smoke (D6 #105).
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handlePermissions(rec, httptest.NewRequest(http.MethodGet, "/api/permissions", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var got struct {
		Checks []struct {
			Verb     string `json:"verb"`
			Resource string `json:"resource"`
			Allowed  bool   `json:"allowed"`
			Reason   string `json:"reason"`
		} `json:"checks"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Len(t, got.Checks, 4, "list+watch+patch on migrationruns + get on configmaps")
	verbs := []string{}
	for _, c := range got.Checks {
		verbs = append(verbs, c.Verb+" "+c.Resource)
	}
	assert.Contains(t, verbs, "list migrationruns")
	assert.Contains(t, verbs, "patch migrationruns")
	assert.Contains(t, verbs, "get configmaps")
}

func TestPermissions_RejectsNonGet(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handlePermissions(rec, httptest.NewRequest(http.MethodPost, "/api/permissions", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestConfig_DefaultsAreEmpty(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleConfig(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var got map[string]any
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "", got["summaryRegion"])
	assert.Equal(t, false, got["prometheusConfigured"])
	assert.Equal(t, false, got["jobsAPIConfigured"])
}

func TestReadyz_OKWhenAPIServerReachable(t *testing.T) {
	s := newTestServer(t, newRun("a", imagemoverv1alpha1.PhaseRunning))
	rec := httptest.NewRecorder()
	s.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestListRuns_ReturnsAll(t *testing.T) {
	s := newTestServer(t,
		newRun("a", imagemoverv1alpha1.PhaseRunning),
		newRun("b", imagemoverv1alpha1.PhaseSucceeded),
		newRun("c", imagemoverv1alpha1.PhaseFailed),
	)
	rec := httptest.NewRecorder()
	s.handleListRuns(rec, httptest.NewRequest(http.MethodGet, "/api/migrationruns", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var got imagemoverv1alpha1.MigrationRunList
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Len(t, got.Items, 3)
}

func TestListRuns_RejectsNonGet(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleListRuns(rec, httptest.NewRequest(http.MethodPost, "/api/migrationruns", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestGetRunByPath_RoutesAndReturns(t *testing.T) {
	s := newTestServer(t, newRun("alpha", imagemoverv1alpha1.PhaseRunning))
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet, "/api/migrationruns/image-mover/alpha", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var mr imagemoverv1alpha1.MigrationRun
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&mr))
	assert.Equal(t, "alpha", mr.Name)
	assert.Equal(t, "image-mover", mr.Namespace)
}

func TestGetRunByPath_404OnMissing(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet, "/api/migrationruns/image-mover/ghost", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestGetRunByPath_400OnBadPath(t *testing.T) {
	s := newTestServer(t)
	cases := []string{
		"/api/migrationruns/onlyone",
		"/api/migrationruns//emptyname",
		"/api/migrationruns/ns/",
	}
	for _, p := range cases {
		t.Run(p, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet, p, nil))
			assert.NotEqual(t, http.StatusOK, rec.Code)
		})
	}
}

func TestPauseRun_FlipsSpec(t *testing.T) {
	s := newTestServer(t, newRun("alpha", imagemoverv1alpha1.PhaseRunning))

	body := strings.NewReader(`{"pause": true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/migrationruns/image-mover/alpha/pause", body)
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Confirm the underlying CR was patched.
	var mr imagemoverv1alpha1.MigrationRun
	require.NoError(t, s.k8s.Get(context.Background(),
		types.NamespacedName{Namespace: "image-mover", Name: "alpha"}, &mr))
	assert.True(t, mr.Spec.Pause)
}

func TestPauseRun_RequiresPauseField(t *testing.T) {
	s := newTestServer(t, newRun("alpha", imagemoverv1alpha1.PhaseRunning))
	req := httptest.NewRequest(http.MethodPost, "/api/migrationruns/image-mover/alpha/pause",
		strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestPauseRun_BadJSON(t *testing.T) {
	s := newTestServer(t, newRun("alpha", imagemoverv1alpha1.PhaseRunning))
	req := httptest.NewRequest(http.MethodPost, "/api/migrationruns/image-mover/alpha/pause",
		strings.NewReader(`not json`))
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestConfigMap_Returns(t *testing.T) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "routes", Namespace: "image-mover"},
		Data:       map[string]string{"routes.yaml": "default:\n  account: \"111111111111\"\n"},
	}
	s := newTestServer(t, cm)
	rec := httptest.NewRecorder()
	s.handleConfigMap(rec, httptest.NewRequest(http.MethodGet, "/api/configmaps/routes", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var got map[string]any
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "routes", got["name"])
	data, _ := got["data"].(map[string]any)
	assert.Contains(t, data["routes.yaml"], "111111111111")
}

func TestConfigMap_404OnMissing(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleConfigMap(rec, httptest.NewRequest(http.MethodGet, "/api/configmaps/nope", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestConfigMap_RejectsNestedPath(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	// The handler shouldn't try to read configmaps in other namespaces or
	// from sub-paths — that's a defense-in-depth check on top of RBAC.
	s.handleConfigMap(rec, httptest.NewRequest(http.MethodGet, "/api/configmaps/foo/bar", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// TestStream_PublishedEventReachesClient verifies the SSE handler's
// happy path: a hub.publish() produces a `data: {...}` line on the
// open response. Use a real HTTP server because httptest.Recorder
// can't model streaming responses.
func TestStream_PublishedEventReachesClient(t *testing.T) {
	s := newTestServer(t)
	srv := httptest.NewServer(http.HandlerFunc(s.handleStream))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	// The hub's subscribe + the SSE write happen concurrently with the
	// publish; give the goroutine a moment to register before publishing.
	deadline := time.Now().Add(1 * time.Second)
	for s.hub.clientCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, 1, s.hub.clientCount(), "client should have subscribed")

	s.hub.publish(watchEvent{Type: "added", Namespace: "image-mover", Name: "alpha", Phase: "Running"})

	// Read until we see a data: line. Keepalive comments may interleave.
	scanner := bufio.NewScanner(resp.Body)
	var dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			dataLine = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	require.NotEmpty(t, dataLine, "expected an SSE data line")
	assert.Contains(t, dataLine, `"type":"added"`)
	assert.Contains(t, dataLine, `"name":"alpha"`)
	assert.Contains(t, dataLine, `"phase":"Running"`)
}

func TestPromQuery_503WhenUnconfigured(t *testing.T) {
	s := newTestServer(t)
	// Prometheus URL deliberately empty.
	rec := httptest.NewRecorder()
	s.handlePromQuery(rec, httptest.NewRequest(http.MethodGet,
		"/api/metrics/query?query=up", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestPromQuery_ProxiesUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/query", r.URL.Path)
		assert.Equal(t, "image_mover_jobs_total", r.URL.Query().Get("query"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer upstream.Close()

	s := newTestServer(t)
	s.prometheusURL = upstream.URL

	rec := httptest.NewRecorder()
	s.handlePromQuery(rec, httptest.NewRequest(http.MethodGet,
		"/api/metrics/query?query=image_mover_jobs_total", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"success"`)
}

// extractCSPDirective pulls a single directive's value (everything up
// to the next semicolon) out of a CSP header string, for targeted
// assertions in tests.
func extractCSPDirective(csp, directive string) string {
	for _, part := range strings.Split(csp, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, directive+" ") || part == directive {
			return part
		}
	}
	return ""
}

// workerJobObj/workerPodObj build the K8s objects the scaleout runner
// would create for a given migration_id. Mirrors the labels the
// dashboard handler filters on.
func workerJobObj(name, migrationID string, parallelism, succeeded, active int32) *batchv1.Job {
	p := parallelism
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "image-mover",
			Labels: map[string]string{
				"app.kubernetes.io/component":         "worker",
				"app.kubernetes.io/name":              "image-mover-worker",
				"imagemover.example.com/migration-id": migrationID,
			},
			CreationTimestamp: metav1.Time{Time: time.Now()},
		},
		Spec: batchv1.JobSpec{
			Parallelism: &p,
			Completions: &p,
		},
		Status: batchv1.JobStatus{
			Active:    active,
			Succeeded: succeeded,
		},
	}
}

func workerPodObj(name, node, migrationID, phase string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "image-mover",
			Labels: map[string]string{
				"app.kubernetes.io/component":         "worker",
				"app.kubernetes.io/name":              "image-mover-worker",
				"imagemover.example.com/migration-id": migrationID,
			},
		},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: corev1.PodPhase(phase)},
	}
}

func TestListWorkers_ScaleoutModeReturnsJobAndPods(t *testing.T) {
	mr := newRun("alpha", imagemoverv1alpha1.PhaseRunning)
	job := workerJobObj("image-mover-worker-alpha", "alpha", 4, 1, 3)
	p1 := workerPodObj("image-mover-worker-alpha-aaa", "node-1", "alpha", "Running")
	p2 := workerPodObj("image-mover-worker-alpha-bbb", "node-2", "alpha", "Succeeded")
	s := newTestServer(t, mr, job, p1, p2)

	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/alpha/workers", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp workersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "scaleout", resp.ExecutionMode)
	require.NotNil(t, resp.Job)
	assert.Equal(t, "image-mover-worker-alpha", resp.Job.Name)
	assert.Equal(t, int32(4), resp.Job.Parallelism)
	assert.Equal(t, int32(1), resp.Job.Succeeded)
	assert.Equal(t, int32(3), resp.Job.Active)
	require.Len(t, resp.Pods, 2)
	// Pod ordering isn't asserted because controller-runtime's fake
	// client returns objects in insertion order, which fluctuates;
	// build a name set instead.
	names := []string{resp.Pods[0].Name, resp.Pods[1].Name}
	assert.Contains(t, names, "image-mover-worker-alpha-aaa")
	assert.Contains(t, names, "image-mover-worker-alpha-bbb")
}

func TestListWorkers_InPodModeReturnsEmptyFleet(t *testing.T) {
	// MigrationRun exists but no Job — represents --execution-mode=in-pod.
	mr := newRun("solo", imagemoverv1alpha1.PhaseRunning)
	s := newTestServer(t, mr)

	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/solo/workers", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp workersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "in-pod", resp.ExecutionMode)
	assert.Nil(t, resp.Job)
	assert.Empty(t, resp.Pods)
}

func TestListWorkers_ShortCircuitedRunReportsScaleoutSkipped(t *testing.T) {
	// A short-circuited run: terminal Succeeded, all-Skipped totals,
	// and crucially NO worker Job in the cluster (the reconciler
	// never created one). Backend should surface
	// executionMode="scaleout-skipped" so the frontend can render
	// the right empty-state copy.
	mr := newRun("alpha", imagemoverv1alpha1.PhaseSucceeded)
	mr.Status.Totals = imagemoverv1alpha1.Totals{
		Planned:   50,
		Succeeded: 0,
		Skipped:   50,
		Failed:    0,
	}
	s := newTestServer(t, mr)

	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/alpha/workers", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp workersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "scaleout-skipped", resp.ExecutionMode)
	assert.Nil(t, resp.Job)
	assert.Empty(t, resp.Pods)
}

func TestListWorkers_PartiallySkippedRunIsNotShortCircuited(t *testing.T) {
	// 49 skipped + 1 succeeded means workers DID run. With no Job
	// in the cluster (e.g. TTL already collected it), the response
	// should still report "in-pod" because the all-Skipped signature
	// is the only safe signal that short-circuit fired.
	mr := newRun("alpha", imagemoverv1alpha1.PhaseSucceeded)
	mr.Status.Totals = imagemoverv1alpha1.Totals{
		Planned:   50,
		Succeeded: 1,
		Skipped:   49,
		Failed:    0,
	}
	s := newTestServer(t, mr)

	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/alpha/workers", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var resp workersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "in-pod", resp.ExecutionMode,
		"a partially-skipped run is NOT a short-circuit signature")
}

func TestListWorkers_404OnUnknownRun(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/missing/workers", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestListWorkers_RejectsNonGet(t *testing.T) {
	mr := newRun("alpha", imagemoverv1alpha1.PhaseRunning)
	s := newTestServer(t, mr)
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodPost,
		"/api/migrationruns/image-mover/alpha/workers", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestListJobs_ProxiesToOperator(t *testing.T) {
	body := `{"migrationId":"alpha","counts":{"planned":2,"succeeded":2},"jobs":[]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/jobs/alpha", r.URL.Path,
			"backend must rewrite to migration_id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer upstream.Close()

	mr := newRun("alpha", imagemoverv1alpha1.PhaseSucceeded)
	s := newTestServer(t, mr)
	s.jobsAPIURL = upstream.URL

	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/alpha/jobs", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, body, rec.Body.String())
}

func TestListJobs_503WhenJobsAPIURLUnset(t *testing.T) {
	mr := newRun("alpha", imagemoverv1alpha1.PhaseSucceeded)
	s := newTestServer(t, mr)
	// jobsAPIURL deliberately unset.
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/alpha/jobs", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestListJobs_404WhenMigrationRunMissing(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	s := newTestServer(t)
	s.jobsAPIURL = upstream.URL
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/missing/jobs", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestListJobs_502WhenOperatorUnreachable(t *testing.T) {
	mr := newRun("alpha", imagemoverv1alpha1.PhaseRunning)
	s := newTestServer(t, mr)
	// Closed port → connect refused.
	s.jobsAPIURL = "http://127.0.0.1:1"
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/alpha/jobs", nil))
	assert.Equal(t, http.StatusBadGateway, rec.Code)
}

func TestListJobs_PropagatesUpstreamStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "manifest not found", http.StatusNotFound)
	}))
	defer upstream.Close()
	mr := newRun("alpha", imagemoverv1alpha1.PhaseRunning)
	s := newTestServer(t, mr)
	s.jobsAPIURL = upstream.URL
	rec := httptest.NewRecorder()
	s.handleRunByPath(rec, httptest.NewRequest(http.MethodGet,
		"/api/migrationruns/image-mover/alpha/jobs", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code,
		"operator's 404 must surface to the client unchanged")
}
