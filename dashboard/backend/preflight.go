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
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
)

/*
preflight is the dashboard's "is the operator configured for
scale-out?" probe (PRD docs/04-prd-scale-out.md §6.11).

The handler returns one row per check:

	{
	  name:    short identifier ("operator-args", "pushgateway", ...)
	  title:   human-readable label
	  status:  "ok" | "warn" | "fail" | "skipped"
	  detail:  prose explaining the status
	}

We deliberately don't fail the request when individual checks
fail — the frontend renders each row's status pill regardless. A
500 from this endpoint should mean "the dashboard itself is
broken", not "the cluster has a problem."

Three checks today:
  - operator-args:    Read the operator Deployment, confirm
                      --execution-mode=scaleout plus the three
                      flags it implies (--worker-image,
                      --pushgateway-url, --run-namespace) are set.
  - pushgateway:      HTTP GET /-/ready against the URL the operator
                      is configured with. Two-second timeout; warn
                      (not fail) on transport errors so a brief
                      Pushgateway hiccup doesn't paint everything red.
  - schedulable-nodes: Count Ready, schedulable nodes; warn if the
                      operator's --workers default exceeds it. EKS
                      Auto Mode scales up so this is informational.

DDB reachability is intentionally not checked here: the dashboard
backend has no AWS SDK today, and a "DDB describe" call adds an IAM
dependency for a question the operator's own --state-backend flag
(read by operator-args) effectively answers.
*/

const (
	preflightOK      = "ok"
	preflightWarn    = "warn"
	preflightFail    = "fail"
	preflightSkipped = "skipped"

	operatorDeploymentName = "image-mover-operator"
)

type preflightCheck struct {
	Name   string `json:"name"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type preflightResponse struct {
	Checks []preflightCheck `json:"checks"`
}

func (s *server) handlePreflight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	// Read the operator Deployment first because two of the other
	// checks need values from it (pushgateway URL, --workers).
	args, argsCheck := s.checkOperatorArgs(ctx)

	var (
		pgCheck    preflightCheck
		nodesCheck preflightCheck
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		pgCheck = checkPushgateway(ctx, args.pushgatewayURL)
	}()
	go func() {
		defer wg.Done()
		nodesCheck = s.checkSchedulableNodes(ctx, args.workers, args.executionMode)
	}()
	wg.Wait()

	writeJSON(w, http.StatusOK, preflightResponse{
		Checks: []preflightCheck{argsCheck, pgCheck, nodesCheck},
	})
}

// operatorArgs holds the flag values the dashboard cares about
// from the operator Deployment.
type operatorArgs struct {
	executionMode  string
	workerImage    string
	pushgatewayURL string
	runNamespace   string
	workers        int
}

func (s *server) checkOperatorArgs(ctx context.Context) (operatorArgs, preflightCheck) {
	check := preflightCheck{
		Name:  "operator-args",
		Title: "Operator arguments",
	}

	var dep appsv1.Deployment
	err := s.k8s.Get(ctx, types.NamespacedName{
		Namespace: s.configMapNS,
		Name:      operatorDeploymentName,
	}, &dep)
	if apierrors.IsNotFound(err) {
		check.Status = preflightFail
		check.Detail = fmt.Sprintf("Deployment %s/%s not found. The dashboard expects the operator to live in the same namespace as the routes ConfigMap.", s.configMapNS, operatorDeploymentName)
		return operatorArgs{}, check
	}
	if err != nil {
		check.Status = preflightWarn
		check.Detail = fmt.Sprintf("could not read operator Deployment: %v", err)
		return operatorArgs{}, check
	}

	if len(dep.Spec.Template.Spec.Containers) == 0 {
		check.Status = preflightFail
		check.Detail = "operator Deployment has no containers"
		return operatorArgs{}, check
	}
	args := parseOperatorArgs(dep.Spec.Template.Spec.Containers[0].Args)

	var problems []string
	if args.executionMode != "scaleout" {
		problems = append(problems,
			fmt.Sprintf("--execution-mode is %q, expected \"scaleout\"", args.executionMode))
	}
	if args.workerImage == "" {
		problems = append(problems, "--worker-image is unset")
	}
	if args.pushgatewayURL == "" {
		problems = append(problems, "--pushgateway-url is unset (worker metrics will not be visible)")
	}
	if args.runNamespace == "" {
		problems = append(problems, "--run-namespace is unset")
	}

	if len(problems) > 0 {
		check.Status = preflightFail
		check.Detail = strings.Join(problems, "; ")
		return args, check
	}
	check.Status = preflightOK
	check.Detail = fmt.Sprintf(
		"scaleout mode; image=%s; pushgateway set; run-namespace=%s",
		args.workerImage, args.runNamespace,
	)
	return args, check
}

func parseOperatorArgs(rawArgs []string) operatorArgs {
	out := operatorArgs{}
	for _, a := range rawArgs {
		k, v := splitFlag(a)
		switch k {
		case "--execution-mode":
			out.executionMode = v
		case "--worker-image":
			out.workerImage = v
		case "--pushgateway-url":
			out.pushgatewayURL = v
		case "--run-namespace":
			out.runNamespace = v
		case "--workers":
			// best-effort; non-numeric values fall through as 0.
			fmt.Sscanf(v, "%d", &out.workers)
		}
	}
	return out
}

func splitFlag(s string) (key, value string) {
	if i := strings.Index(s, "="); i >= 0 {
		return s[:i], s[i+1:]
	}
	return s, ""
}

func checkPushgateway(ctx context.Context, baseURL string) preflightCheck {
	check := preflightCheck{
		Name:  "pushgateway",
		Title: "Pushgateway reachability",
	}
	if baseURL == "" {
		check.Status = preflightSkipped
		check.Detail = "no --pushgateway-url configured on the operator"
		return check
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/-/ready"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, url, nil)
	if err != nil {
		check.Status = preflightFail
		check.Detail = fmt.Sprintf("malformed URL %q: %v", baseURL, err)
		return check
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		check.Status = preflightWarn
		check.Detail = fmt.Sprintf("could not reach %s: %v", url, err)
		return check
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		check.Status = preflightOK
		check.Detail = fmt.Sprintf("%s → %d", url, resp.StatusCode)
		return check
	}
	check.Status = preflightWarn
	check.Detail = fmt.Sprintf("%s returned %d", url, resp.StatusCode)
	return check
}

func (s *server) checkSchedulableNodes(ctx context.Context, configuredWorkers int, executionMode string) preflightCheck {
	check := preflightCheck{
		Name:  "schedulable-nodes",
		Title: "Schedulable nodes",
	}

	var nodes corev1.NodeList
	if err := s.k8s.List(ctx, &nodes); err != nil {
		check.Status = preflightSkipped
		check.Detail = fmt.Sprintf("could not list nodes (RBAC?): %v", err)
		return check
	}

	ready := 0
	for _, n := range nodes.Items {
		if n.Spec.Unschedulable {
			continue
		}
		if isNodeReady(n) {
			ready++
		}
	}

	// The operator's --workers flag only sizes the in-process engine
	// pool used in --execution-mode=in-pod. In scaleout mode it's
	// ignored entirely: per-run spec.concurrency.workers drives the
	// K8s Job's parallelism (and thus the hostname anti-affinity node
	// demand), and that's chosen per MigrationRun, not by this flag.
	// Comparing --workers against node count in scaleout therefore
	// warns about a number that has no effect — so we report the node
	// count plainly and skip the comparison.
	if executionMode == "scaleout" {
		check.Status = preflightOK
		check.Detail = fmt.Sprintf(
			"%d schedulable Ready nodes (scaleout: per-run spec.concurrency.workers drives parallelism; the operator --workers flag is not used)",
			ready,
		)
		return check
	}

	if configuredWorkers <= 0 {
		check.Status = preflightOK
		check.Detail = fmt.Sprintf("%d schedulable Ready nodes", ready)
		return check
	}
	if ready >= configuredWorkers {
		check.Status = preflightOK
		check.Detail = fmt.Sprintf("%d schedulable Ready nodes ≥ --workers=%d", ready, configuredWorkers)
		return check
	}
	check.Status = preflightWarn
	check.Detail = fmt.Sprintf(
		"%d schedulable Ready nodes < --workers=%d; EKS Auto Mode / Karpenter will scale up to satisfy the kubernetes.io/hostname anti-affinity, but cold-start latency rises with the gap",
		ready, configuredWorkers,
	)
	return check
}

func isNodeReady(n corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
