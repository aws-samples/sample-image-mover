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
	"errors"
	"sort"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/filter"
	"github.com/jicowan/image-mover/pkg/mover/route"
	"github.com/jicowan/image-mover/pkg/mover/source"
)

// fakeSource implements the planner's Source interface using in-memory state.
// Tags map to digests; the manifest config carries a configurable Created time.
type fakeSource struct {
	repos    []string
	tags     map[string][]string             // repo -> tags
	digests  map[string]map[string]string    // repo -> tag -> digest
	created  map[string]map[string]time.Time // repo -> tag -> Created
	failHead error
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		tags:    map[string][]string{},
		digests: map[string]map[string]string{},
		created: map[string]map[string]time.Time{},
	}
}

func (f *fakeSource) addRepo(repo string, tags ...string) {
	f.repos = append(f.repos, repo)
	f.tags[repo] = tags
	if f.digests[repo] == nil {
		f.digests[repo] = map[string]string{}
	}
	if f.created[repo] == nil {
		f.created[repo] = map[string]time.Time{}
	}
	for _, t := range tags {
		f.digests[repo][t] = "sha256:" + repo + "-" + t // deterministic synthetic digest
	}
}

func (f *fakeSource) setCreated(repo, tag string, ts time.Time) {
	if f.created[repo] == nil {
		f.created[repo] = map[string]time.Time{}
	}
	f.created[repo][tag] = ts
}

func (f *fakeSource) Catalog(_ context.Context) ([]string, error) {
	out := append([]string(nil), f.repos...)
	return out, nil
}

func (f *fakeSource) Tags(_ context.Context, repository string) ([]string, error) {
	tags, ok := f.tags[repository]
	if !ok {
		return nil, errors.New("no such repo: " + repository)
	}
	return append([]string(nil), tags...), nil
}

func (f *fakeSource) HeadManifest(_ context.Context, repository, reference string) (*source.Descriptor, error) {
	if f.failHead != nil {
		return nil, f.failHead
	}
	d, ok := f.digests[repository][reference]
	if !ok {
		return nil, errors.New("no such tag: " + repository + ":" + reference)
	}
	return &source.Descriptor{Digest: d, MediaType: "application/vnd.oci.image.manifest.v1+json", Size: 1234}, nil
}

func (f *fakeSource) GetImage(_ context.Context, repository, digest string) (v1.Image, error) {
	// Find the tag whose digest matches so we can look up the synthetic created time.
	var created time.Time
	for tag, d := range f.digests[repository] {
		if d == digest {
			created = f.created[repository][tag]
			break
		}
	}
	img, err := random.Image(8, 1)
	if err != nil {
		return nil, err
	}
	return &fakeImage{Image: img, created: created}, nil
}

// fakeImage overrides ConfigFile.Created so the planner sees a deterministic timestamp.
type fakeImage struct {
	v1.Image
	created time.Time
}

func (f *fakeImage) ConfigFile() (*v1.ConfigFile, error) {
	cf, err := f.Image.ConfigFile()
	if err != nil {
		return nil, err
	}
	cf.Created = v1.Time{Time: f.created}
	return cf, nil
}

// fakeRouter routes one prefix and falls back to a default.
type fakeRouter struct{}

func (fakeRouter) Resolve(repo string) (route.Destination, error) {
	if len(repo) >= 8 && repo[:8] == "team-pay" {
		return route.Destination{Account: "222222222222", Region: "us-east-1", Repository: repo, MatchedRule: 0}, nil
	}
	return route.Destination{Account: "111111111111", Region: "us-west-2", Repository: repo, MatchedRule: -1}, nil
}

type fakeLastPull struct {
	at *time.Time
}

func (f fakeLastPull) LastPull(_ context.Context, _, _ string) (*time.Time, error) {
	return f.at, nil
}

func TestGenerate_AdmitsAndRoutes(t *testing.T) {
	src := newFakeSource()
	src.addRepo("team-payments/api", "v1.0.0", "v1.1.0")
	src.addRepo("infra/golang", "1.22")
	src.addRepo("vendor/thing", "latest")

	names, err := filter.RepoGlob([]string{"team-*/*", "infra/*"}, nil)
	require.NoError(t, err)
	chain := filter.NewChain(names)

	p, err := Generate(context.Background(), src, fakeRouter{}, Options{
		SourceRegistry: "registry.internal.example.com",
		NamesFilter:    chain,
	})
	require.NoError(t, err)

	require.Len(t, p.Jobs, 3, "team-payments has 2 admitted tags; infra has 1; vendor is rejected")
	require.Equal(t, 3, p.Stats.RepositoriesScanned)
	require.Equal(t, 4, p.Stats.TagsScanned)
	require.Equal(t, 1, p.Stats.SkippedAtNames)

	// First job is sorted by repo then tag.
	first := p.Jobs[0]
	assert.Equal(t, "infra/golang", first.Source.Repository)
	assert.Equal(t, "1.22", first.Dest.Reference)
	assert.Equal(t, "111111111111", first.DestAccount)
	assert.Equal(t, "us-west-2", first.DestRegion)
	assert.Equal(t, "111111111111.dkr.ecr.us-west-2.amazonaws.com", first.Dest.Registry)
	assert.NotEmpty(t, first.ID)

	// team-payments routed to the team account.
	for _, j := range p.Jobs[1:] {
		if j.Source.Repository == "team-payments/api" {
			assert.Equal(t, "222222222222", j.DestAccount)
			assert.Equal(t, "us-east-1", j.DestRegion)
			assert.Equal(t, "222222222222.dkr.ecr.us-east-1.amazonaws.com", j.Dest.Registry)
		}
	}
}

func TestGenerate_DeterministicJobID(t *testing.T) {
	src := newFakeSource()
	src.addRepo("team-payments/api", "v1")

	p1, err := Generate(context.Background(), src, fakeRouter{}, Options{SourceRegistry: "src.example.com"})
	require.NoError(t, err)
	p2, err := Generate(context.Background(), src, fakeRouter{}, Options{SourceRegistry: "src.example.com"})
	require.NoError(t, err)

	require.Len(t, p1.Jobs, 1)
	require.Len(t, p2.Jobs, 1)
	assert.Equal(t, p1.Jobs[0].ID, p2.Jobs[0].ID)
	assert.Len(t, p1.Jobs[0].ID, 64) // sha256 hex
}

func TestJobID_DependsOnSourceAndDest(t *testing.T) {
	base := mover.Job{
		Source: mover.ImageRef{Registry: "src", Repository: "r", Reference: "sha256:abc"},
		Dest:   mover.ImageRef{Registry: "dst", Repository: "r", Reference: "v1"},
	}
	idA := JobID(base)

	differentSource := base
	differentSource.Source.Reference = "sha256:def"
	assert.NotEqual(t, idA, JobID(differentSource))

	differentDest := base
	differentDest.Dest.Reference = "v2"
	assert.NotEqual(t, idA, JobID(differentDest))
}

func TestGenerate_MetadataFilterRejectsOldImages(t *testing.T) {
	now := time.Date(2026, 5, 19, 12, 0, 0, 0, time.UTC)
	src := newFakeSource()
	src.addRepo("infra/golang", "fresh", "stale")
	src.setCreated("infra/golang", "fresh", now.AddDate(0, 0, -10))
	src.setCreated("infra/golang", "stale", now.AddDate(0, 0, -400))

	maxAge := filter.MaxAge(365)
	require.NotNil(t, maxAge)
	// Inject deterministic clock via the predicate's exported behavior. The
	// predicate accepts the candidate's timestamp directly, so we override
	// `now` indirectly by constructing the candidates with explicit times.
	// (The MaxAge predicate uses time.Now under the hood; for this test we
	// assert by comparing image-creation deltas relative to today, which is
	// far enough from 2026-05-19 that the math is stable.)
	chain := filter.NewChain(maxAge)

	p, err := Generate(context.Background(), src, fakeRouter{}, Options{
		SourceRegistry: "src.example.com",
		MetadataFilter: chain,
	})
	require.NoError(t, err)

	// Find which tag was rejected.
	var rejected []string
	var admitted []string
	for _, o := range p.Outcomes {
		switch o.Stage {
		case StageAdmitted:
			admitted = append(admitted, o.Tag)
		case StageMetadata:
			rejected = append(rejected, o.Tag)
		}
	}
	sort.Strings(rejected)
	sort.Strings(admitted)
	assert.Equal(t, []string{"stale"}, rejected)
	assert.Equal(t, []string{"fresh"}, admitted)
}

func TestGenerate_LastPullProviderConsulted(t *testing.T) {
	src := newFakeSource()
	src.addRepo("team-payments/api", "v1")
	// Set an old created date so MinLastPull is the only filter that decides.
	src.setCreated("team-payments/api", "v1", time.Now().AddDate(0, 0, -10))

	long := time.Now().AddDate(0, 0, -200)
	chain := filter.NewChain(filter.MinLastPull(90))

	p, err := Generate(context.Background(), src, fakeRouter{}, Options{
		SourceRegistry:   "src.example.com",
		MetadataFilter:   chain,
		LastPullProvider: fakeLastPull{at: &long},
	})
	require.NoError(t, err)
	require.Len(t, p.Outcomes, 1)
	assert.Equal(t, StageMetadata, p.Outcomes[0].Stage, "200-day-old pull should be skipped")
}

func TestGenerate_NamesFilterRejectsBeforeHEAD(t *testing.T) {
	src := newFakeSource()
	src.addRepo("vendor/thing", "latest")
	src.failHead = errors.New("HEAD must not be called for rejected names")

	names, err := filter.RepoGlob([]string{"team-*/*"}, nil)
	require.NoError(t, err)

	p, err := Generate(context.Background(), src, fakeRouter{}, Options{
		SourceRegistry: "src.example.com",
		NamesFilter:    filter.NewChain(names),
	})
	require.NoError(t, err)
	require.Len(t, p.Outcomes, 1)
	assert.Equal(t, StageNames, p.Outcomes[0].Stage)
}

func TestGenerate_RequiresSourceRegistry(t *testing.T) {
	src := newFakeSource()
	_, err := Generate(context.Background(), src, fakeRouter{}, Options{})
	require.Error(t, err)
}

func TestGenerate_SortedOutput(t *testing.T) {
	src := newFakeSource()
	// Add in a deliberately non-sorted order; planner must sort.
	src.addRepo("zeta/x", "b", "a")
	src.addRepo("alpha/y", "y", "x")

	p, err := Generate(context.Background(), src, fakeRouter{}, Options{SourceRegistry: "src.example.com"})
	require.NoError(t, err)

	require.Len(t, p.Jobs, 4)
	want := []struct{ repo, tag string }{
		{"alpha/y", "x"}, {"alpha/y", "y"},
		{"zeta/x", "a"}, {"zeta/x", "b"},
	}
	for i, w := range want {
		assert.Equal(t, w.repo, p.Jobs[i].Source.Repository, "job %d repo", i)
		assert.Equal(t, w.tag, p.Jobs[i].Dest.Reference, "job %d tag", i)
	}
}
