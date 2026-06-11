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

// Package bulkcli is the in-process logic for the image-mover-bulk binary.
//
// The binary in cmd/bulk/ is a thin shell over this package so that the
// behaviors are testable without forking a process and parsing stdout. At M1
// it implements only `plan`; M2+ adds `apply`, `status`, and `report`.
package bulkcli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"github.com/jicowan/image-mover/pkg/mover/filter"
	"github.com/jicowan/image-mover/pkg/mover/plan"
	"github.com/jicowan/image-mover/pkg/mover/route"
	"github.com/jicowan/image-mover/pkg/mover/source"
)

// Plan is re-exported so the cmd shell doesn't need to import pkg/mover/plan.
type Plan = plan.Plan

// RunPlan walks the source registry, applies filters, resolves routes, and
// returns a deterministic Plan. It is the in-process implementation of
// `image-mover-bulk plan -f migration.yaml`.
func RunPlan(ctx context.Context, cfg Config) (*Plan, error) {
	auth, err := loadAuth(cfg.Source)
	if err != nil {
		return nil, err
	}

	srcClient, err := source.NewClient(cfg.Source.URL, auth)
	if err != nil {
		return nil, fmt.Errorf("source client: %w", err)
	}

	router, err := route.NewFromFile(cfg.RoutesFile)
	if err != nil {
		return nil, fmt.Errorf("routes: %w", err)
	}

	names, meta, err := buildFilterChains(cfg.Filters)
	if err != nil {
		return nil, err
	}

	host, err := registryHost(cfg.Source.URL)
	if err != nil {
		return nil, err
	}

	return plan.Generate(ctx, srcClient, router, plan.Options{
		SourceRegistry: host,
		NamesFilter:    names,
		MetadataFilter: meta,
	})
}

// buildFilterChains constructs the names-stage and metadata-stage filter chains
// from the YAML config. Both can be nil if no relevant fields are set.
func buildFilterChains(f Filters) (names *filter.Chain, meta *filter.Chain, err error) {
	var nameFilters []filter.Predicate
	if hasGlobs(f.IncludeRepos, f.ExcludeRepos) {
		p, e := filter.RepoGlob(f.IncludeRepos, f.ExcludeRepos)
		if e != nil {
			return nil, nil, fmt.Errorf("filters.repos: %w", e)
		}
		nameFilters = append(nameFilters, p)
	}
	if hasGlobs(f.IncludeTags, f.ExcludeTags) {
		p, e := filter.TagGlob(f.IncludeTags, f.ExcludeTags)
		if e != nil {
			return nil, nil, fmt.Errorf("filters.tags: %w", e)
		}
		nameFilters = append(nameFilters, p)
	}

	var metaFilters []filter.Predicate
	if f.MaxAgeDays > 0 {
		metaFilters = append(metaFilters, filter.MaxAge(f.MaxAgeDays))
	}
	if f.MinLastPullDays > 0 {
		metaFilters = append(metaFilters, filter.MinLastPull(f.MinLastPullDays))
	}

	if len(nameFilters) > 0 {
		names = filter.NewChain(nameFilters...)
	}
	if len(metaFilters) > 0 {
		meta = filter.NewChain(metaFilters...)
	}
	return names, meta, nil
}

func hasGlobs(a, b []string) bool { return len(a)+len(b) > 0 }

// registryHost extracts host[:port] from a URL whose scheme has already been
// validated by Config.Validate. We re-derive it here (rather than reusing
// source.parseRegistryURL, which is unexported) because plan.Options needs the
// bare host to embed in Job.Source.Registry — that's the value DynamoDB and
// the audit trail will key on.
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

// WriteCSV is a thin re-export so callers don't import pkg/mover/plan directly.
func WriteCSV(w io.Writer, p *Plan) error { return plan.WriteCSV(w, p) }

// WriteJSON is the JSON counterpart.
func WriteJSON(w io.Writer, p *Plan) error { return plan.WriteJSON(w, p) }

// WriteArtifacts writes plan.csv and plan.json into outDir.
func WriteArtifacts(outDir string, p *Plan) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %q: %w", outDir, err)
	}
	if err := writeFile(filepath.Join(outDir, "plan.csv"), func(w io.Writer) error { return WriteCSV(w, p) }); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(outDir, "plan.json"), func(w io.Writer) error { return WriteJSON(w, p) }); err != nil {
		return err
	}
	return nil
}

func writeFile(path string, write func(io.Writer) error) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %q: %w", path, err)
	}
	defer f.Close()
	if err := write(f); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	return nil
}
