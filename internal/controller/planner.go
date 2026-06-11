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
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	"github.com/jicowan/image-mover/pkg/mover/filter"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/plan"
	"github.com/jicowan/image-mover/pkg/mover/route"
	"github.com/jicowan/image-mover/pkg/mover/source"
)

// Planner produces a deterministic plan for a MigrationRun and resolves the
// source-side credential the engine will use when copying.
//
// Defining this as an interface lets the reconciler tests substitute a fake
// (returning canned counts) instead of standing up a real Distribution
// registry inside envtest. The production implementation is kubePlanner.
type Planner interface {
	Plan(ctx context.Context, mr *imagemoverv1alpha1.MigrationRun) (*PlannedRun, error)
}

// PlannedRun pairs a deterministic plan with the source authenticator the
// engine should use when copying images for that plan. Each MigrationRun has
// its own SourceAuth (read from its referenced Secret), so the plan and auth
// are kept together — passing one without the other would invite mismatches.
type PlannedRun struct {
	Plan             *plan.Plan
	SourceAuth       authn.Authenticator
	DisableReferrers bool

	// SourceURL is the operator's spec.source.url, propagated here so
	// the scale-out runner can write it into the worker's run-config
	// ConfigMap. The in-pod runner uses SourceAuth + the Plan's Job
	// records directly and doesn't need this field.
	SourceURL string

	// SourceAuthSecretName is the namespace-local name of the
	// Secret holding source registry credentials (the spec's
	// source.authSecretRef.name). Workers mount this Secret as a
	// volume; the in-pod runner uses SourceAuth and ignores this.
	SourceAuthSecretName string

	// SourceInsecure tells the copier to allow plain-HTTP requests to the
	// source registry. Mirrored from the spec's source.url scheme so an
	// http:// URL doesn't get silently upgraded to https:// during copy.
	SourceInsecure bool

	// MigrationID is mirrored from MigrationRunSpec.MigrationID so the engine
	// runner can scope per-job logs and the bulk_run_progress gauge to it.
	MigrationID string

	// Workers is the configured worker count (spec.concurrency.workers).
	// In-pod runner uses this to size its goroutine pool; scale-out
	// runner uses it as the K8s Job's parallelism.
	Workers int

	// PerDestAccountPushesPerSec mirrors spec.concurrency.perDestAccountPushesPerSec.
	// 0 falls back to the EngineRunner's default (DefaultDestPushesPerSec).
	PerDestAccountPushesPerSec int

	// PerSourcePullsPerSec mirrors spec.concurrency.perSourcePullsPerSec.
	// 0 means unlimited — Distribution doesn't publish quotas, so the
	// default is to leave this off.
	PerSourcePullsPerSec int
}

// kubePlanner is the production Planner: reads the source-creds Secret and
// the routes ConfigMap from the cluster, then runs pkg/mover/plan.Generate.
type kubePlanner struct {
	client  client.Client
	metrics *metrics.Collectors
}

// NewKubePlanner returns the production planner used by main.go's reconciler.
// The collectors argument may be nil (metrics-off).
func NewKubePlanner(c client.Client, m *metrics.Collectors) Planner {
	return &kubePlanner{client: c, metrics: m}
}

func (p *kubePlanner) Plan(ctx context.Context, mr *imagemoverv1alpha1.MigrationRun) (*PlannedRun, error) {
	auth, err := p.loadSourceAuth(ctx, mr.Spec.Source.AuthSecretRef)
	if err != nil {
		return nil, fmt.Errorf("load source auth: %w", err)
	}

	routesYAML, err := p.loadRoutesConfigMap(ctx, mr.Spec.RoutesConfigMapRef)
	if err != nil {
		return nil, fmt.Errorf("load routes: %w", err)
	}

	router, err := route.NewFromBytes(routesYAML)
	if err != nil {
		return nil, fmt.Errorf("parse routes: %w", err)
	}

	srcClient, err := source.NewClient(mr.Spec.Source.URL, auth)
	if err != nil {
		return nil, fmt.Errorf("source client: %w", err)
	}

	host, err := registryHost(mr.Spec.Source.URL)
	if err != nil {
		return nil, err
	}

	names, meta, err := buildFilterChains(mr.Spec.Filters, mr.Spec.IncludeReferrerTags)
	if err != nil {
		return nil, err
	}

	pl, err := plan.Generate(ctx, srcClient, router, plan.Options{
		SourceRegistry: host,
		NamesFilter:    names,
		MetadataFilter: meta,
		Metrics:        p.metrics,
	})
	if err != nil {
		return nil, err
	}
	return &PlannedRun{
		Plan:                       pl,
		SourceAuth:                 auth,
		SourceURL:                  mr.Spec.Source.URL,
		SourceAuthSecretName:       mr.Spec.Source.AuthSecretRef.Name,
		DisableReferrers:           mr.Spec.DisableReferrers,
		SourceInsecure:             strings.HasPrefix(mr.Spec.Source.URL, "http://"),
		MigrationID:                mr.Spec.MigrationID,
		Workers:                    int(mr.Spec.Concurrency.Workers),
		PerDestAccountPushesPerSec: int(mr.Spec.Concurrency.PerDestAccountPushesPerSec),
		PerSourcePullsPerSec:       int(mr.Spec.Concurrency.PerSourcePullsPerSec),
	}, nil
}

// loadSourceAuth fetches the source-creds Secret and returns an Authenticator.
//
// Recognized keys (mirrors the convention used by the bulk CLI's auth file,
// minus the prefix scheme): either {"username","password"} for basic auth or
// {"token"} for a pre-issued bearer. Missing all of these is an error — we
// don't silently fall through to anonymous because doing so on a private
// registry would produce a planner error from a confusing layer.
func (p *kubePlanner) loadSourceAuth(ctx context.Context, ref imagemoverv1alpha1.SecretRef) (authn.Authenticator, error) {
	if ref.Name == "" {
		return nil, errors.New("source.authSecretRef.name is empty")
	}
	var sec corev1.Secret
	key := types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}
	if err := p.client.Get(ctx, key, &sec); err != nil {
		return nil, fmt.Errorf("get secret %s: %w", key, err)
	}
	if u, has := sec.Data["username"]; has {
		pw := sec.Data["password"]
		return &authn.Basic{Username: string(u), Password: string(pw)}, nil
	}
	if t, has := sec.Data["token"]; has {
		return &authn.Bearer{Token: strings.TrimSpace(string(t))}, nil
	}
	return nil, fmt.Errorf("secret %s has neither {username,password} nor {token}", key)
}

func (p *kubePlanner) loadRoutesConfigMap(ctx context.Context, ref imagemoverv1alpha1.ConfigMapRef) ([]byte, error) {
	if ref.Name == "" {
		return nil, errors.New("routesConfigMapRef.name is empty")
	}
	var cm corev1.ConfigMap
	key := types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}
	if err := p.client.Get(ctx, key, &cm); err != nil {
		return nil, fmt.Errorf("get configmap %s: %w", key, err)
	}
	// We accept the routes payload under any of the conventional keys to keep
	// the CRD ergonomic for whichever the platform team chooses.
	for _, k := range []string{"routes.yaml", "routes.yml", "routes"} {
		if v, has := cm.Data[k]; has {
			return []byte(v), nil
		}
	}
	return nil, fmt.Errorf("configmap %s has none of routes.yaml/routes.yml/routes", key)
}

func buildFilterChains(f imagemoverv1alpha1.Filters, includeReferrerTags bool) (names *filter.Chain, meta *filter.Chain, err error) {
	var nameFilters []filter.Predicate

	// Always-on (unless explicitly disabled): drop referrer-shaped tags
	// before the rest of the filter chain runs. Reasoning lives in
	// pkg/mover/filter.SkipReferrerTags. We put this first so the cheaper
	// reject happens before any other globbing work.
	if !includeReferrerTags {
		nameFilters = append(nameFilters, filter.SkipReferrerTags())
	}

	if len(f.IncludeRepos)+len(f.ExcludeRepos) > 0 {
		p, e := filter.RepoGlob(f.IncludeRepos, f.ExcludeRepos)
		if e != nil {
			return nil, nil, fmt.Errorf("filters.repos: %w", e)
		}
		nameFilters = append(nameFilters, p)
	}
	if len(f.IncludeTags)+len(f.ExcludeTags) > 0 {
		p, e := filter.TagGlob(f.IncludeTags, f.ExcludeTags)
		if e != nil {
			return nil, nil, fmt.Errorf("filters.tags: %w", e)
		}
		nameFilters = append(nameFilters, p)
	}

	var metaFilters []filter.Predicate
	if f.MaxAgeDays > 0 {
		metaFilters = append(metaFilters, filter.MaxAge(int(f.MaxAgeDays)))
	}
	if f.MinLastPullDays > 0 {
		metaFilters = append(metaFilters, filter.MinLastPull(int(f.MinLastPullDays)))
	}

	if len(nameFilters) > 0 {
		names = filter.NewChain(nameFilters...)
	}
	if len(metaFilters) > 0 {
		meta = filter.NewChain(metaFilters...)
	}
	return names, meta, nil
}

func registryHost(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse source.url %q: %w", raw, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("source.url %q has no host", raw)
	}
	return u.Host, nil
}
