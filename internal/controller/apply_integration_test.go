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

package controller

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	"github.com/jicowan/image-mover/internal/bulkcli"
)

// These tests live in the controller package so they can reuse the envtest
// k8sClient without standing up a second control plane.

func TestBulkApply_CreatesCR(t *testing.T) {
	cfg := bulkcli.Config{
		MigrationID: "apply-create",
		Source:      bulkcli.SourceConfig{URL: "https://registry.internal.example.com"},
		RoutesFile:  "/tmp/ignored-by-apply",
		Filters: bulkcli.Filters{
			IncludeRepos: []string{"team-*/*"},
			MaxAgeDays:   180,
		},
		Apply: bulkcli.ApplyConfig{
			Namespace:        "default",
			SourceAuthSecret: "src-creds",
			RoutesConfigMap:  "routes",
		},
	}

	var out bytes.Buffer
	require.NoError(t, bulkcli.ApplyWithClient(testCtx, k8sClient, cfg, false, &out))
	t.Cleanup(func() {
		_ = k8sClient.Delete(testCtx, &imagemoverv1alpha1.MigrationRun{})
	})

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Name: "apply-create", Namespace: "default"}, &got))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, &got) })

	assert.Equal(t, "apply-create", got.Spec.MigrationID)
	assert.Equal(t, "src-creds", got.Spec.Source.AuthSecretRef.Name)
	assert.Equal(t, "routes", got.Spec.RoutesConfigMapRef.Name)
	assert.Equal(t, []string{"team-*/*"}, got.Spec.Filters.IncludeRepos)
	assert.Equal(t, int32(180), got.Spec.Filters.MaxAgeDays)
	assert.Contains(t, out.String(), "submitted MigrationRun default/apply-create")
}

func TestBulkApply_UpdatesExistingCR(t *testing.T) {
	// Pre-create a CR with one filter, then re-apply with a different filter.
	cfg := bulkcli.Config{
		MigrationID: "apply-update",
		Source:      bulkcli.SourceConfig{URL: "https://x.example.com"},
		RoutesFile:  "/r",
		Filters:     bulkcli.Filters{IncludeRepos: []string{"a/*"}},
		Apply: bulkcli.ApplyConfig{
			Namespace:        "default",
			SourceAuthSecret: "creds",
			RoutesConfigMap:  "routes",
		},
	}

	require.NoError(t, bulkcli.ApplyWithClient(testCtx, k8sClient, cfg, false, &bytes.Buffer{}))
	t.Cleanup(func() {
		var existing imagemoverv1alpha1.MigrationRun
		_ = k8sClient.Get(testCtx, types.NamespacedName{Name: "apply-update", Namespace: "default"}, &existing)
		_ = k8sClient.Delete(testCtx, &existing)
	})

	cfg.Filters.IncludeRepos = []string{"b/*"}
	require.NoError(t, bulkcli.ApplyWithClient(testCtx, k8sClient, cfg, false, &bytes.Buffer{}))

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Name: "apply-update", Namespace: "default"}, &got))
	assert.Equal(t, []string{"b/*"}, got.Spec.Filters.IncludeRepos)
}

func TestBulkStatus_PrintsPhaseAndTotals(t *testing.T) {
	mr := &imagemoverv1alpha1.MigrationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "status-print", Namespace: "default"},
		Spec: imagemoverv1alpha1.MigrationRunSpec{
			MigrationID: "status-print",
			Source: imagemoverv1alpha1.SourceSpec{
				URL:           "https://x.example.com",
				AuthSecretRef: imagemoverv1alpha1.SecretRef{Name: "creds", Namespace: "default"},
			},
			RoutesConfigMapRef: imagemoverv1alpha1.ConfigMapRef{Name: "routes", Namespace: "default"},
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	// Bump status so there's something to print.
	mr.Status.Phase = imagemoverv1alpha1.PhaseSucceeded
	mr.Status.Totals.Planned = 7
	mr.Status.Totals.Succeeded = 6
	mr.Status.Totals.Skipped = 1
	mr.Status.SummaryArtifactURL = "s3://example/summary.json"
	require.NoError(t, k8sClient.Status().Update(testCtx, mr))

	var out bytes.Buffer
	require.NoError(t, bulkcli.StatusWithClient(testCtx, k8sClient, "status-print", "default", &out))

	got := out.String()
	assert.Contains(t, got, "MigrationRun: default/status-print")
	assert.Contains(t, got, "phase:     Succeeded")
	assert.Contains(t, got, "planned=7 succeeded=6 skipped=1 failed=0 in_progress=0")
	assert.Contains(t, got, "summary:   s3://example/summary.json")
}

func TestBulkApply_RejectsMissingApplyFields(t *testing.T) {
	cfg := bulkcli.Config{
		MigrationID: "x",
		Source:      bulkcli.SourceConfig{URL: "https://x.example.com"},
		RoutesFile:  "/r",
		// Missing Apply.* fields.
	}
	err := bulkcli.ApplyWithClient(testCtx, k8sClient, cfg, false, &bytes.Buffer{})
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "source_auth_secret") || strings.Contains(err.Error(), "routes_config_map"))
}
