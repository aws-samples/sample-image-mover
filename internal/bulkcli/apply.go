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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
)

const defaultApplyNamespace = "image-mover"

// Apply submits (or updates) a MigrationRun CR built from the YAML config.
//
// If watch is true, Apply blocks until the CR reaches a terminal phase
// (Succeeded or Failed) and writes progress lines to out. Returns a non-nil
// error iff the run terminated in Failed.
//
// kubeconfigPath is optional; empty uses the default loading rules.
func Apply(ctx context.Context, cfg Config, kubeconfigPath string, watch bool, out io.Writer) error {
	if err := cfg.ValidateForApply(); err != nil {
		return err
	}
	c, err := buildClient(kubeconfigPath)
	if err != nil {
		return err
	}
	return ApplyWithClient(ctx, c, cfg, watch, out)
}

// ApplyWithClient is the implementation behind Apply, exposed for tests that
// already have a controller-runtime client (e.g. the envtest harness).
func ApplyWithClient(ctx context.Context, c client.Client, cfg Config, watch bool, out io.Writer) error {
	if err := cfg.ValidateForApply(); err != nil {
		return err
	}
	mr := buildMigrationRun(cfg)
	if err := upsert(ctx, c, mr); err != nil {
		return err
	}
	fmt.Fprintf(out, "submitted MigrationRun %s/%s\n", mr.Namespace, mr.Name)

	if !watch {
		return nil
	}
	return watchUntilTerminal(ctx, c, mr, out)
}

// buildClient loads a kubeconfig and returns a client.Client wired with the
// imagemover scheme. Mirrors controller-runtime's GetConfigOrDie path but
// returns an error rather than calling os.Exit.
func buildClient(kubeconfigPath string) (client.Client, error) {
	cfg, err := loadRestConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	sch := runtime.NewScheme()
	if err := scheme.AddToScheme(sch); err != nil {
		return nil, fmt.Errorf("register core scheme: %w", err)
	}
	if err := imagemoverv1alpha1.AddToScheme(sch); err != nil {
		return nil, fmt.Errorf("register imagemover scheme: %w", err)
	}
	return client.New(cfg, client.Options{Scheme: sch})
}

func loadRestConfig(path string) (*rest.Config, error) {
	if path != "" {
		return clientcmd.BuildConfigFromFlags("", path)
	}
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
	return cc.ClientConfig()
}

// buildMigrationRun translates the CLI config into the CRD type.
func buildMigrationRun(cfg Config) *imagemoverv1alpha1.MigrationRun {
	ns := cfg.Apply.Namespace
	if ns == "" {
		ns = defaultApplyNamespace
	}
	return &imagemoverv1alpha1.MigrationRun{
		ObjectMeta: metav1.ObjectMeta{Name: cfg.MigrationID, Namespace: ns},
		Spec: imagemoverv1alpha1.MigrationRunSpec{
			MigrationID: cfg.MigrationID,
			Source: imagemoverv1alpha1.SourceSpec{
				URL: cfg.Source.URL,
				AuthSecretRef: imagemoverv1alpha1.SecretRef{
					Name: cfg.Apply.SourceAuthSecret, Namespace: ns,
				},
			},
			RoutesConfigMapRef: imagemoverv1alpha1.ConfigMapRef{
				Name: cfg.Apply.RoutesConfigMap, Namespace: ns,
			},
			Filters: imagemoverv1alpha1.Filters{
				IncludeRepos:    cfg.Filters.IncludeRepos,
				ExcludeRepos:    cfg.Filters.ExcludeRepos,
				IncludeTags:     cfg.Filters.IncludeTags,
				ExcludeTags:     cfg.Filters.ExcludeTags,
				MaxAgeDays:      int32(cfg.Filters.MaxAgeDays),
				MinLastPullDays: int32(cfg.Filters.MinLastPullDays),
			},
			DryRun: cfg.DryRun,
		},
	}
}

// upsert creates the CR if absent or updates Spec if present. Spec is
// declared immutable post-creation in the PRD, but in practice the operator
// may want to re-run with updated filters; we honor that here. The pause
// field is the only intentionally mutable surface.
func upsert(ctx context.Context, c client.Client, mr *imagemoverv1alpha1.MigrationRun) error {
	var existing imagemoverv1alpha1.MigrationRun
	err := c.Get(ctx, client.ObjectKeyFromObject(mr), &existing)
	switch {
	case apierrors.IsNotFound(err):
		return c.Create(ctx, mr)
	case err != nil:
		return fmt.Errorf("get existing CR: %w", err)
	}
	existing.Spec = mr.Spec
	return c.Update(ctx, &existing)
}

// watchUntilTerminal polls the CR's status until it reaches a terminal phase
// and prints progress on each tick. We use Get-and-poll instead of List-watch
// to keep the CLI dependency-light; for an end-of-run watch this is fine.
func watchUntilTerminal(ctx context.Context, c client.Client, mr *imagemoverv1alpha1.MigrationRun, out io.Writer) error {
	key := types.NamespacedName{Name: mr.Name, Namespace: mr.Namespace}

	const pollInterval = 2 * time.Second
	timer := time.NewTicker(pollInterval)
	defer timer.Stop()

	var lastPhase imagemoverv1alpha1.MigrationRunPhase
	var lastTotals imagemoverv1alpha1.Totals
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			var got imagemoverv1alpha1.MigrationRun
			if err := c.Get(ctx, key, &got); err != nil {
				return fmt.Errorf("get CR while watching: %w", err)
			}

			if got.Status.Phase != lastPhase || got.Status.Totals != lastTotals {
				fmt.Fprintf(out, "phase=%s planned=%d succeeded=%d skipped=%d failed=%d in_progress=%d\n",
					got.Status.Phase,
					got.Status.Totals.Planned,
					got.Status.Totals.Succeeded,
					got.Status.Totals.Skipped,
					got.Status.Totals.Failed,
					got.Status.Totals.InProgress)
				lastPhase = got.Status.Phase
				lastTotals = got.Status.Totals
			}

			switch got.Status.Phase {
			case imagemoverv1alpha1.PhaseSucceeded:
				return nil
			case imagemoverv1alpha1.PhaseFailed:
				return errors.New("migration run failed")
			}
		}
	}
}
