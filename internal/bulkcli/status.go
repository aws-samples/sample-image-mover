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

package bulkcli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
)

// Status fetches a MigrationRun by name and prints its phase + totals to out.
//
// Mirrors the ergonomics of `kubectl describe migrationrun` but in a single
// command without the kubectl-shaped wall of conditions; auditors and operators
// asked for a one-line "what's the state right now?" view.
//
// kubeconfigPath empty uses the default loading rules. namespace empty uses
// the same default ApplyConfig.Namespace ("image-mover") so callers don't
// have to thread it through.
func Status(ctx context.Context, migrationID, namespace, kubeconfigPath string, out io.Writer) error {
	if migrationID == "" {
		return errors.New("migration_id is required")
	}
	c, err := buildClient(kubeconfigPath)
	if err != nil {
		return err
	}
	return StatusWithClient(ctx, c, migrationID, namespace, out)
}

// StatusWithClient is the implementation behind Status, exposed for tests.
func StatusWithClient(ctx context.Context, c client.Client, migrationID, namespace string, out io.Writer) error {
	if namespace == "" {
		namespace = defaultApplyNamespace
	}
	var mr imagemoverv1alpha1.MigrationRun
	key := types.NamespacedName{Name: migrationID, Namespace: namespace}
	if err := c.Get(ctx, key, &mr); err != nil {
		return fmt.Errorf("get %s: %w", key, err)
	}

	fmt.Fprintf(out, "MigrationRun: %s/%s\n", mr.Namespace, mr.Name)
	fmt.Fprintf(out, "  phase:     %s\n", mr.Status.Phase)
	fmt.Fprintf(out, "  totals:    planned=%d succeeded=%d skipped=%d failed=%d in_progress=%d\n",
		mr.Status.Totals.Planned,
		mr.Status.Totals.Succeeded,
		mr.Status.Totals.Skipped,
		mr.Status.Totals.Failed,
		mr.Status.Totals.InProgress)
	if mr.Status.StartedAt != nil {
		fmt.Fprintf(out, "  started:   %s\n", mr.Status.StartedAt.Format("2006-01-02T15:04:05Z07:00"))
	}
	if mr.Status.CompletedAt != nil {
		fmt.Fprintf(out, "  completed: %s\n", mr.Status.CompletedAt.Format("2006-01-02T15:04:05Z07:00"))
	}
	if mr.Status.SummaryArtifactURL != "" {
		fmt.Fprintf(out, "  summary:   %s\n", mr.Status.SummaryArtifactURL)
	}
	for _, c := range mr.Status.Conditions {
		fmt.Fprintf(out, "  condition: %s=%s reason=%s message=%q\n", c.Type, c.Status, c.Reason, c.Message)
	}
	return nil
}
