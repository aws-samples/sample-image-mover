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
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pushTestImages stands up an in-memory Distribution registry and seeds it
// with the (repo, tag) pairs given. Returns the registry URL.
func pushTestImages(t *testing.T, repos map[string][]string) string {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)

	for repo, tags := range repos {
		img, err := random.Image(64, 1)
		require.NoError(t, err)
		for _, tag := range tags {
			ref, err := name.ParseReference(srv.URL[len("http://"):]+"/"+repo+":"+tag, name.Insecure)
			require.NoError(t, err)
			require.NoError(t, remote.Write(ref, img, remote.WithAuth(authn.Anonymous)))
			_ = v1.Image(img) // silence unused if random.Image API ever changes shape
		}
	}
	return srv.URL
}

func writeRoutesFile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "routes.yaml")
	body := `
default:
  account: "111111111111"
  region: "us-west-2"
rules:
  - match: "team-payments/*"
    account: "222222222222"
    region: "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	return path
}

func TestRunPlan_EndToEnd(t *testing.T) {
	srcURL := pushTestImages(t, map[string][]string{
		"team-payments/api": {"v1", "v2"},
		"infra/golang":      {"1.22"},
		"vendor/thing":      {"latest"},
	})
	routes := writeRoutesFile(t)

	// http:// URL is required because the in-memory registry doesn't speak TLS.
	cfg := Config{
		MigrationID: "test-run",
		Source:      SourceConfig{URL: srcURL},
		RoutesFile:  routes,
		Filters: Filters{
			IncludeRepos: []string{"team-*/*", "infra/*"},
		},
	}
	require.NoError(t, cfg.Validate())

	p, err := RunPlan(context.Background(), cfg)
	require.NoError(t, err)
	require.NotNil(t, p)

	// 3 admitted: team-payments/api{v1,v2} + infra/golang:1.22.
	require.Len(t, p.Jobs, 3)
	// 1 skipped: vendor/thing.
	skips := 0
	for _, o := range p.Outcomes {
		if o.Repository == "vendor/thing" {
			skips++
			assert.NotEqual(t, "admitted", o.Stage)
		}
	}
	assert.Equal(t, 1, skips)

	// Sanity: ECR host should be derived from the routed account+region.
	for _, j := range p.Jobs {
		if j.Source.Repository == "team-payments/api" {
			assert.Equal(t, "222222222222.dkr.ecr.us-east-1.amazonaws.com", j.Dest.Registry)
		}
	}
}

func TestRunPlan_MissingRoutesFile(t *testing.T) {
	srcURL := pushTestImages(t, map[string][]string{"x/y": {"v1"}})
	cfg := Config{
		MigrationID: "x",
		Source:      SourceConfig{URL: srcURL},
		RoutesFile:  "/nonexistent/routes.yaml",
	}
	require.NoError(t, cfg.Validate())
	_, err := RunPlan(context.Background(), cfg)
	require.Error(t, err)
}

func TestRunPlan_BadFilterPattern(t *testing.T) {
	srcURL := pushTestImages(t, map[string][]string{"x/y": {"v1"}})
	routes := writeRoutesFile(t)
	cfg := Config{
		MigrationID: "x",
		Source:      SourceConfig{URL: srcURL},
		RoutesFile:  routes,
		Filters:     Filters{IncludeRepos: []string{"["}},
	}
	require.NoError(t, cfg.Validate())
	_, err := RunPlan(context.Background(), cfg)
	require.Error(t, err)
}

func TestWriteArtifacts(t *testing.T) {
	srcURL := pushTestImages(t, map[string][]string{"infra/golang": {"1.22"}})
	cfg := Config{
		MigrationID: "x",
		Source:      SourceConfig{URL: srcURL},
		RoutesFile:  writeRoutesFile(t),
	}
	require.NoError(t, cfg.Validate())
	p, err := RunPlan(context.Background(), cfg)
	require.NoError(t, err)

	out := t.TempDir()
	require.NoError(t, WriteArtifacts(out, p))

	for _, name := range []string{"plan.csv", "plan.json"} {
		st, err := os.Stat(filepath.Join(out, name))
		require.NoError(t, err)
		assert.Greater(t, st.Size(), int64(0), "%s should be non-empty", name)
	}
}

func TestRegistryHost(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"https://registry.internal.example.com", "registry.internal.example.com"},
		{"http://localhost:5000", "localhost:5000"},
	}
	for _, tc := range cases {
		got, err := registryHost(tc.in)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}

	_, err := url.Parse("://broken")
	require.Error(t, err) // sanity: net/url rejects this
	_, err = registryHost("not-a-url")
	require.Error(t, err)
}
