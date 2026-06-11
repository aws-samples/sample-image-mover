/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// operatorDeployment builds the same shape the chart produces, with
// args set to the supplied values. Pass empty strings to omit a flag.
func operatorDeployment(execMode, workerImage, pgURL, runNS string) *appsv1.Deployment {
	args := []string{"--health-probe-bind-address=:8081"}
	if execMode != "" {
		args = append(args, "--execution-mode="+execMode)
	}
	if workerImage != "" {
		args = append(args, "--worker-image="+workerImage)
	}
	if pgURL != "" {
		args = append(args, "--pushgateway-url="+pgURL)
	}
	if runNS != "" {
		args = append(args, "--run-namespace="+runNS)
	}
	args = append(args, "--workers=4")
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "image-mover-operator",
			Namespace: "image-mover",
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "manager",
						Args: args,
					}},
				},
			},
		},
	}
}

func node(name string, ready bool, schedulable bool) *corev1.Node {
	condStatus := corev1.ConditionFalse
	if ready {
		condStatus = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: !schedulable},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{
				Type:   corev1.NodeReady,
				Status: condStatus,
			}},
		},
	}
}

func decodePreflight(t *testing.T, rec *httptest.ResponseRecorder) preflightResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp preflightResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func findCheck(checks []preflightCheck, name string) preflightCheck {
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	return preflightCheck{}
}

func TestPreflight_HappyPath(t *testing.T) {
	// Pushgateway stub so the reachability check returns ok.
	pg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/-/ready", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer pg.Close()

	dep := operatorDeployment("scaleout",
		"ghcr.io/jicowan/image-mover-operator:v0.2.1",
		pg.URL,
		"image-mover")
	n1 := node("ip-1", true, true)
	n2 := node("ip-2", true, true)
	n3 := node("ip-3", true, true)
	n4 := node("ip-4", true, true)

	s := newTestServer(t, dep, n1, n2, n3, n4)

	rec := httptest.NewRecorder()
	s.handlePreflight(rec, httptest.NewRequest(http.MethodGet, "/api/preflight", nil))
	resp := decodePreflight(t, rec)

	assert.Len(t, resp.Checks, 3)
	assert.Equal(t, preflightOK, findCheck(resp.Checks, "operator-args").Status)
	assert.Equal(t, preflightOK, findCheck(resp.Checks, "pushgateway").Status)
	assert.Equal(t, preflightOK, findCheck(resp.Checks, "schedulable-nodes").Status)
}

func TestPreflight_OperatorMissing(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handlePreflight(rec, httptest.NewRequest(http.MethodGet, "/api/preflight", nil))
	resp := decodePreflight(t, rec)

	args := findCheck(resp.Checks, "operator-args")
	assert.Equal(t, preflightFail, args.Status)
	assert.Contains(t, args.Detail, "not found")
}

func TestPreflight_OperatorInPodModeFails(t *testing.T) {
	dep := operatorDeployment("in-pod", "", "", "image-mover")
	s := newTestServer(t, dep)
	rec := httptest.NewRecorder()
	s.handlePreflight(rec, httptest.NewRequest(http.MethodGet, "/api/preflight", nil))
	resp := decodePreflight(t, rec)

	args := findCheck(resp.Checks, "operator-args")
	assert.Equal(t, preflightFail, args.Status)
	assert.Contains(t, args.Detail, "in-pod")
	assert.Contains(t, args.Detail, "--worker-image is unset")
	assert.Contains(t, args.Detail, "--pushgateway-url is unset")
}

func TestPreflight_PushgatewayUnreachableWarns(t *testing.T) {
	dep := operatorDeployment("scaleout",
		"ghcr.io/jicowan/image-mover-operator:v0.2.1",
		"http://127.0.0.1:1/", // closed port → connect refused
		"image-mover")
	s := newTestServer(t, dep, node("ip-1", true, true), node("ip-2", true, true),
		node("ip-3", true, true), node("ip-4", true, true))

	rec := httptest.NewRecorder()
	s.handlePreflight(rec, httptest.NewRequest(http.MethodGet, "/api/preflight", nil))
	resp := decodePreflight(t, rec)

	pg := findCheck(resp.Checks, "pushgateway")
	assert.Equal(t, preflightWarn, pg.Status)
	assert.Contains(t, pg.Detail, "127.0.0.1")
}

func TestPreflight_SchedulableNodesBelowWorkers_InPodWarns(t *testing.T) {
	pg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer pg.Close()

	// in-pod mode: --workers=4 DOES size the engine pool, so 2 nodes <
	// 4 workers is a legitimate warning.
	dep := operatorDeployment("in-pod", "img", pg.URL, "image-mover")
	s := newTestServer(t, dep,
		node("ip-1", true, true),
		node("ip-2", true, true),
		node("ip-3", false, true), // NotReady
		node("ip-4", true, false), // cordoned
	)

	rec := httptest.NewRecorder()
	s.handlePreflight(rec, httptest.NewRequest(http.MethodGet, "/api/preflight", nil))
	resp := decodePreflight(t, rec)

	nodes := findCheck(resp.Checks, "schedulable-nodes")
	assert.Equal(t, preflightWarn, nodes.Status)
	assert.Contains(t, nodes.Detail, "2 schedulable")
	assert.Contains(t, nodes.Detail, "Auto Mode")
}

func TestPreflight_SchedulableNodesScaleoutIgnoresWorkers(t *testing.T) {
	pg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer pg.Close()

	// scaleout mode: the operator --workers=4 flag is unused; per-run
	// spec.concurrency.workers drives Job parallelism. So even with
	// only 2 schedulable nodes the check must NOT warn — it reports the
	// node count plainly and explains the flag is irrelevant.
	dep := operatorDeployment("scaleout", "img", pg.URL, "image-mover")
	s := newTestServer(t, dep,
		node("ip-1", true, true),
		node("ip-2", true, true),
		node("ip-3", false, true), // NotReady
		node("ip-4", true, false), // cordoned
	)

	rec := httptest.NewRecorder()
	s.handlePreflight(rec, httptest.NewRequest(http.MethodGet, "/api/preflight", nil))
	resp := decodePreflight(t, rec)

	nodes := findCheck(resp.Checks, "schedulable-nodes")
	assert.Equal(t, preflightOK, nodes.Status)
	assert.Contains(t, nodes.Detail, "2 schedulable")
	assert.Contains(t, nodes.Detail, "spec.concurrency.workers")
	assert.NotContains(t, nodes.Detail, "Auto Mode")
}

func TestPreflight_RejectsNonGet(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handlePreflight(rec, httptest.NewRequest(http.MethodPost, "/api/preflight", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestParseOperatorArgs(t *testing.T) {
	args := parseOperatorArgs([]string{
		"--execution-mode=scaleout",
		"--worker-image=foo:1",
		"--pushgateway-url=http://pg:9091",
		"--run-namespace=image-mover",
		"--workers=8",
		"--unrelated=ignored",
	})
	assert.Equal(t, "scaleout", args.executionMode)
	assert.Equal(t, "foo:1", args.workerImage)
	assert.Equal(t, "http://pg:9091", args.pushgatewayURL)
	assert.Equal(t, "image-mover", args.runNamespace)
	assert.Equal(t, 8, args.workers)
}
