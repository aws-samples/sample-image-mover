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

package plan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/filter"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/route"
	"github.com/jicowan/image-mover/pkg/mover/source"
)

// Source is the subset of *source.Client the planner needs. Defining it as
// an interface keeps the planner testable without standing up a real registry.
type Source interface {
	Catalog(ctx context.Context) ([]string, error)
	Tags(ctx context.Context, repository string) ([]string, error)
	HeadManifest(ctx context.Context, repository, reference string) (*source.Descriptor, error)
	GetImage(ctx context.Context, repository, reference string) (v1.Image, error)
}

// Router is the subset of *route.Resolver the planner needs.
type Router interface {
	Resolve(sourceRepo string) (route.Destination, error)
}

// LastPullProvider returns the most recent pull timestamp for a (repo, digest)
// from the Distribution access-log pipeline. Returning (nil, nil) means "no
// signal available" — the planner forwards that to the filter chain, which
// admits with a warning reason per the documented degradation.
type LastPullProvider interface {
	LastPull(ctx context.Context, repository, digest string) (*time.Time, error)
}

// Options controls how Generate runs.
//
// The two-chain split mirrors PRD §6.4: NamesFilter is applied right after
// listing tags (cheap), and MetadataFilter is applied only after we've paid
// for a HEAD + manifest-config fetch (expensive). Splitting them this way
// avoids fetching manifests for tags that name globs would have rejected.
type Options struct {
	// SourceRegistry is the host[:port] embedded into Job.Source.Registry.
	// Required — the source.Client doesn't carry a stable name string the
	// engine can serialize, so the caller passes one in.
	SourceRegistry string

	// NamesFilter applies cheap name/tag predicates before any HEAD request.
	// May be nil to admit every (repo, tag).
	NamesFilter *filter.Chain

	// MetadataFilter applies expensive predicates (age, last-pull) after the
	// manifest descriptor and config have been fetched. May be nil.
	MetadataFilter *filter.Chain

	// LastPullProvider, if non-nil, is consulted to populate Candidate.LastPullAt
	// before MetadataFilter runs. nil leaves LastPullAt unset.
	LastPullProvider LastPullProvider

	// Metrics, when non-nil, receives a RecordFilterSkip call for each
	// candidate rejected by a name- or metadata-stage predicate. nil means
	// metrics-off (Collectors methods are nil-safe).
	Metrics *metrics.Collectors
}

// Stage names every candidate ends up tagged with.
const (
	StageAdmitted = "admitted"
	StageNames    = "names"
	StageMetadata = "metadata"
)

// Outcome records one candidate's fate. Skipped candidates have Stage set to
// the filter chain that rejected them; admitted candidates carry the resulting
// Job. Outcomes feed the plan-artifact CSV/JSON.
type Outcome struct {
	Repository string
	Tag        string
	Digest     string // empty if rejected before HEAD
	Reason     string
	Stage      string
	Job        *mover.Job // non-nil iff Stage == StageAdmitted
}

// Plan is the result of one planning pass. Jobs and Outcomes are in
// deterministic (repository, tag) order so two plan runs over the same source
// state produce byte-identical artifacts.
type Plan struct {
	Jobs     []mover.Job
	Outcomes []Outcome
	Stats    Stats
}

// Stats are the per-run counters the controller writes into MigrationRun
// status.totals (and that the CLI prints as a summary).
type Stats struct {
	RepositoriesScanned int
	TagsScanned         int
	AdmittedByNames     int
	AdmittedByMetadata  int
	SkippedAtNames      int
	SkippedAtMetadata   int
}

// Generate walks the source registry and produces a deterministic plan,
// implementing PRD §6.4 step-for-step:
//
//  1. Catalog the source.
//  2. List tags per repo.
//  3. Apply NamesFilter (cheap, no network HEAD).
//  4. HEAD each survivor for its digest.
//  5. Fetch manifest config to populate CreatedAt; consult LastPullProvider.
//  6. Apply MetadataFilter.
//  7. Resolve the destination via Router.
//  8. Emit a Job with deterministic ID = sha256(source_ref|dest_ref).
func Generate(ctx context.Context, src Source, router Router, opts Options) (*Plan, error) {
	if src == nil {
		return nil, errors.New("plan: source must not be nil")
	}
	if router == nil {
		return nil, errors.New("plan: router must not be nil")
	}
	if opts.SourceRegistry == "" {
		return nil, errors.New("plan: SourceRegistry is required")
	}

	repos, err := src.Catalog(ctx)
	if err != nil {
		return nil, fmt.Errorf("plan: catalog: %w", err)
	}
	sort.Strings(repos)

	p := &Plan{}
	p.Stats.RepositoriesScanned = len(repos)

	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tags, err := src.Tags(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("plan: tags %q: %w", repo, err)
		}
		sort.Strings(tags)
		p.Stats.TagsScanned += len(tags)

		for _, tag := range tags {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			outcome, err := planOne(ctx, src, router, opts, repo, tag)
			if err != nil {
				return nil, err
			}
			p.Outcomes = append(p.Outcomes, outcome)
			switch outcome.Stage {
			case StageAdmitted:
				p.Jobs = append(p.Jobs, *outcome.Job)
				p.Stats.AdmittedByNames++
				p.Stats.AdmittedByMetadata++
			case StageMetadata:
				p.Stats.AdmittedByNames++
				p.Stats.SkippedAtMetadata++
				opts.Metrics.RecordFilterSkip(filterName(outcome.Reason))
			case StageNames:
				p.Stats.SkippedAtNames++
				opts.Metrics.RecordFilterSkip(filterName(outcome.Reason))
			}
		}
	}

	return p, nil
}

func planOne(ctx context.Context, src Source, router Router, opts Options, repo, tag string) (Outcome, error) {
	if opts.NamesFilter != nil {
		d := opts.NamesFilter.Eval(filter.Candidate{Repository: repo, Tag: tag})
		if !d.Admit {
			return Outcome{Repository: repo, Tag: tag, Reason: d.Reason, Stage: StageNames}, nil
		}
	}

	desc, err := src.HeadManifest(ctx, repo, tag)
	if err != nil {
		return Outcome{}, fmt.Errorf("plan: HEAD %s:%s: %w", repo, tag, err)
	}

	cand := filter.Candidate{Repository: repo, Tag: tag, Digest: desc.Digest}

	if opts.MetadataFilter != nil {
		img, err := src.GetImage(ctx, repo, desc.Digest)
		if err != nil {
			return Outcome{}, fmt.Errorf("plan: get image %s@%s: %w", repo, desc.Digest, err)
		}
		if cf, cerr := img.ConfigFile(); cerr == nil && !cf.Created.Time.IsZero() {
			t := cf.Created.Time
			cand.CreatedAt = &t
		}
		if opts.LastPullProvider != nil {
			t, lerr := opts.LastPullProvider.LastPull(ctx, repo, desc.Digest)
			if lerr != nil {
				return Outcome{}, fmt.Errorf("plan: last-pull %s@%s: %w", repo, desc.Digest, lerr)
			}
			cand.LastPullAt = t
		}
		d := opts.MetadataFilter.Eval(cand)
		if !d.Admit {
			return Outcome{Repository: repo, Tag: tag, Digest: desc.Digest, Reason: d.Reason, Stage: StageMetadata}, nil
		}
	}

	dest, err := router.Resolve(repo)
	if err != nil {
		return Outcome{}, fmt.Errorf("plan: route %s: %w", repo, err)
	}

	job := mover.Job{
		Source: mover.ImageRef{
			Registry:   opts.SourceRegistry,
			Repository: repo,
			Reference:  desc.Digest,
		},
		Dest: mover.ImageRef{
			Registry:   ecrHost(dest.Account, dest.Region),
			Repository: dest.Repository,
			Reference:  tag,
		},
		DestAccount: dest.Account,
		DestRegion:  dest.Region,
		Filters:     filterNames(opts),
	}
	job.ID = JobID(job)

	return Outcome{
		Repository: repo,
		Tag:        tag,
		Digest:     desc.Digest,
		Stage:      StageAdmitted,
		Job:        &job,
	}, nil
}

func filterNames(opts Options) []string {
	var out []string
	if opts.NamesFilter != nil {
		out = append(out, opts.NamesFilter.Names()...)
	}
	if opts.MetadataFilter != nil {
		out = append(out, opts.MetadataFilter.Names()...)
	}
	return out
}

// ecrHost renders the standard ECR registry hostname for a (account, region).
// AWS guarantees the form `<account>.dkr.ecr.<region>.amazonaws.com` for
// commercial regions; the few partitions that diverge (China, GovCloud) need
// their own router types when we extend there.
func ecrHost(account, region string) string {
	return fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", account, region)
}

// filterName extracts the predicate name from a Chain reason of the form
// "<predicate_name>: <details>". When the chain's reason format ever changes
// this helper needs to update with it; today it's the inverse of
// pkg/mover/filter.Chain.Eval's prefix construction.
func filterName(reason string) string {
	if i := strings.Index(reason, ":"); i > 0 {
		return reason[:i]
	}
	return "unknown"
}

// JobID is the deterministic identifier the engine uses for cross-product
// idempotency in DynamoDB: the same (source@digest, dest:tag) pair always
// produces the same ID, so bulk and self-service can't double-copy a logically
// identical job. The pipe separator prevents source-vs-dest ambiguity for
// pathological repository names.
func JobID(j mover.Job) string {
	src := j.Source.Registry + "/" + j.Source.Repository + "@" + j.Source.Reference
	dst := j.Dest.Registry + "/" + j.Dest.Repository + ":" + j.Dest.Reference
	h := sha256.Sum256([]byte(src + "|" + dst))
	return hex.EncodeToString(h[:])
}
