//go:build e2e
// +build e2e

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

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/test/utils"
)

const (
	namespace              = "image-mover-system"
	serviceAccountName     = "image-mover-controller-manager"
	metricsServiceName     = "image-mover-controller-manager-metrics-service"
	metricsRoleBindingName = "image-mover-metrics-binding"
)

// eventually polls fn at the given interval until it returns nil, or fails the test on timeout.
func eventually(t *testing.T, timeout, interval time.Duration, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := fn(); err == nil {
			return
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			require.NoError(t, lastErr, "condition not met within %s", timeout)
			return
		}
		time.Sleep(interval)
	}
}

func TestManager(t *testing.T) {
	var controllerPodName string

	// Bring up namespace, CRDs, and controller-manager once for the whole test.
	require.NoError(t, runKubectl("create", "ns", namespace))
	t.Cleanup(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "pod", "curl-metrics", "-n", namespace))
		_, _ = utils.Run(exec.Command("make", "undeploy"))
		_, _ = utils.Run(exec.Command("make", "uninstall"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", namespace))
	})

	require.NoError(t, runKubectl(
		"label", "--overwrite", "ns", namespace,
		"pod-security.kubernetes.io/enforce=restricted",
	))

	_, err := utils.Run(exec.Command("make", "install"))
	require.NoError(t, err, "install CRDs")

	_, err = utils.Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", managerImage)))
	require.NoError(t, err, "deploy controller-manager")

	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		dumpDiagnostics(t, controllerPodName)
	})

	t.Run("controller-manager pod is running", func(t *testing.T) {
		eventually(t, 2*time.Minute, time.Second, func() error {
			cmd := exec.Command("kubectl", "get",
				"pods", "-l", "control-plane=controller-manager",
				"-o", "go-template={{ range .items }}"+
					"{{ if not .metadata.deletionTimestamp }}"+
					"{{ .metadata.name }}"+
					"{{ \"\\n\" }}{{ end }}{{ end }}",
				"-n", namespace,
			)
			podOutput, err := utils.Run(cmd)
			if err != nil {
				return fmt.Errorf("list controller pods: %w", err)
			}
			podNames := utils.GetNonEmptyLines(podOutput)
			if len(podNames) != 1 {
				return fmt.Errorf("expected 1 controller pod, got %d", len(podNames))
			}
			controllerPodName = podNames[0]
			if !strings.Contains(controllerPodName, "controller-manager") {
				return fmt.Errorf("unexpected pod name %q", controllerPodName)
			}

			out, err := utils.Run(exec.Command("kubectl", "get",
				"pods", controllerPodName, "-o", "jsonpath={.status.phase}", "-n", namespace,
			))
			if err != nil {
				return err
			}
			if out != "Running" {
				return fmt.Errorf("pod phase = %q, want Running", out)
			}
			return nil
		})
	})

	t.Run("metrics endpoint serves metrics", func(t *testing.T) {
		require.NotEmpty(t, controllerPodName, "controller pod must be discovered first")

		require.NoError(t, runKubectl(
			"create", "clusterrolebinding", metricsRoleBindingName,
			"--clusterrole=image-mover-metrics-reader",
			fmt.Sprintf("--serviceaccount=%s:%s", namespace, serviceAccountName),
		))

		_, err := utils.Run(exec.Command("kubectl", "get", "service", metricsServiceName, "-n", namespace))
		require.NoError(t, err, "metrics service should exist")

		token, err := serviceAccountToken(t)
		require.NoError(t, err)
		require.NotEmpty(t, token)

		eventually(t, 3*time.Minute, time.Second, func() error {
			out, err := utils.Run(exec.Command("kubectl", "get", "pod", controllerPodName, "-n", namespace,
				"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}"))
			if err != nil {
				return err
			}
			if out != "True" {
				return fmt.Errorf("pod ready = %q", out)
			}
			return nil
		})

		eventually(t, 3*time.Minute, time.Second, func() error {
			out, err := utils.Run(exec.Command("kubectl", "logs", controllerPodName, "-n", namespace))
			if err != nil {
				return err
			}
			if !strings.Contains(out, "Serving metrics server") {
				return fmt.Errorf("metrics server not yet started")
			}
			return nil
		})

		// +kubebuilder:scaffold:e2e-metrics-webhooks-readiness

		curlOverride := fmt.Sprintf(`{
			"spec": {
				"containers": [{
					"name": "curl",
					"image": "curlimages/curl:latest",
					"command": ["/bin/sh", "-c"],
					"args": ["curl -v -k -H 'Authorization: Bearer %s' https://%s.%s.svc.cluster.local:8443/metrics"],
					"securityContext": {
						"readOnlyRootFilesystem": true,
						"allowPrivilegeEscalation": false,
						"capabilities": {"drop": ["ALL"]},
						"runAsNonRoot": true,
						"runAsUser": 1000,
						"seccompProfile": {"type": "RuntimeDefault"}
					}
				}],
				"serviceAccountName": "%s"
			}
		}`, token, metricsServiceName, namespace, serviceAccountName)

		_, err = utils.Run(exec.Command("kubectl", "run", "curl-metrics", "--restart=Never",
			"--namespace", namespace,
			"--image=curlimages/curl:latest",
			"--overrides", curlOverride,
		))
		require.NoError(t, err, "create curl-metrics pod")

		eventually(t, 5*time.Minute, time.Second, func() error {
			out, err := utils.Run(exec.Command("kubectl", "get", "pods", "curl-metrics",
				"-o", "jsonpath={.status.phase}", "-n", namespace))
			if err != nil {
				return err
			}
			if out != "Succeeded" {
				return fmt.Errorf("curl phase = %q", out)
			}
			return nil
		})

		eventually(t, 2*time.Minute, time.Second, func() error {
			out, err := utils.Run(exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace))
			if err != nil {
				return fmt.Errorf("read curl logs: %w", err)
			}
			if out == "" {
				return fmt.Errorf("empty curl output")
			}
			if !strings.Contains(out, "< HTTP/1.1 200 OK") {
				return fmt.Errorf("metrics endpoint not 200 OK")
			}
			return nil
		})

		// +kubebuilder:scaffold:e2e-webhooks-checks
		assert.NotEmpty(t, controllerPodName)
	})
}

func runKubectl(args ...string) error {
	_, err := utils.Run(exec.Command("kubectl", args...))
	return err
}

func dumpDiagnostics(t *testing.T, podName string) {
	t.Helper()
	if podName != "" {
		if logs, err := utils.Run(exec.Command("kubectl", "logs", podName, "-n", namespace)); err == nil {
			t.Logf("Controller logs:\n%s", logs)
		} else {
			t.Logf("Failed to get controller logs: %v", err)
		}
		if desc, err := utils.Run(exec.Command("kubectl", "describe", "pod", podName, "-n", namespace)); err == nil {
			t.Logf("Pod description:\n%s", desc)
		}
	}
	if events, err := utils.Run(exec.Command("kubectl", "get", "events", "-n", namespace, "--sort-by=.lastTimestamp")); err == nil {
		t.Logf("Kubernetes events:\n%s", events)
	}
	if metricsLogs, err := utils.Run(exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)); err == nil {
		t.Logf("curl-metrics logs:\n%s", metricsLogs)
	}
}

// serviceAccountToken mints a fresh token for the controller's service account via the TokenRequest API.
func serviceAccountToken(t *testing.T) (string, error) {
	t.Helper()
	const tokenRequestRawString = `{
		"apiVersion": "authentication.k8s.io/v1",
		"kind": "TokenRequest"
	}`

	tokenRequestFile := filepath.Join("/tmp", fmt.Sprintf("%s-token-request", serviceAccountName))
	if err := os.WriteFile(tokenRequestFile, []byte(tokenRequestRawString), 0o644); err != nil {
		return "", err
	}

	var tok string
	eventually(t, time.Minute, time.Second, func() error {
		cmd := exec.Command("kubectl", "create", "--raw",
			fmt.Sprintf("/api/v1/namespaces/%s/serviceaccounts/%s/token", namespace, serviceAccountName),
			"-f", tokenRequestFile)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("token request: %w (%s)", err, string(out))
		}
		var parsed struct {
			Status struct {
				Token string `json:"token"`
			} `json:"status"`
		}
		if err := json.Unmarshal(out, &parsed); err != nil {
			return err
		}
		if parsed.Status.Token == "" {
			return fmt.Errorf("empty token in response")
		}
		tok = parsed.Status.Token
		return nil
	})
	return tok, nil
}
