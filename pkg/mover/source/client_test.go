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

package source

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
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

// startTestRegistry boots an in-memory Distribution-compatible registry on a
// random port and returns its host[:port] (suitable for NewClient).
func startTestRegistry(t *testing.T) (host string, srv *httptest.Server) {
	t.Helper()
	srv = httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Host, srv
}

// pushImages pushes a small random image at each (repo, tag) into the in-memory registry.
func pushImages(t *testing.T, host string, refs map[string][]string) {
	t.Helper()
	for repo, tags := range refs {
		for _, tag := range tags {
			img, err := random.Image(64, 1)
			require.NoError(t, err)
			ref, err := name.NewTag(host+"/"+repo+":"+tag, name.Insecure)
			require.NoError(t, err)
			require.NoError(t, remote.Write(ref, img))
		}
	}
}

func TestNewClient_ValidatesAuth(t *testing.T) {
	_, err := NewClient("https://registry.example.com", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authenticator")
}

func TestParseRegistryURL(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		host     string
		insecure bool
		wantErr  bool
	}{
		{name: "https", in: "https://registry.example.com", host: "registry.example.com"},
		{name: "https with port", in: "https://registry.example.com:443", host: "registry.example.com:443"},
		{name: "http insecure", in: "http://localhost:5000", host: "localhost:5000", insecure: true},
		{name: "bare host", in: "registry.example.com", host: "registry.example.com"},
		{name: "empty", in: "", wantErr: true},
		{name: "bad scheme", in: "ftp://registry.example.com", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, insecure, err := parseRegistryURL(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.host, host)
			assert.Equal(t, tc.insecure, insecure)
		})
	}
}

func TestClient_CatalogAndTags(t *testing.T) {
	host, _ := startTestRegistry(t)

	pushImages(t, host, map[string][]string{
		"team-foo/api":      {"v1.0.0", "v1.1.0", "latest"},
		"team-bar/worker":   {"v0.1.0"},
		"infra/base/golang": {"1.21", "1.22"},
	})

	c, err := NewClient("http://"+host, authn.Anonymous)
	require.NoError(t, err)

	ctx := context.Background()

	repos, err := c.Catalog(ctx)
	require.NoError(t, err)
	sort.Strings(repos)
	assert.Equal(t, []string{"infra/base/golang", "team-bar/worker", "team-foo/api"}, repos)

	tags, err := c.Tags(ctx, "team-foo/api")
	require.NoError(t, err)
	sort.Strings(tags)
	assert.Equal(t, []string{"latest", "v1.0.0", "v1.1.0"}, tags)
}

func TestClient_HeadManifest_TagAndDigest(t *testing.T) {
	host, _ := startTestRegistry(t)
	pushImages(t, host, map[string][]string{"app/foo": {"v1"}})

	c, err := NewClient("http://"+host, authn.Anonymous)
	require.NoError(t, err)
	ctx := context.Background()

	tagDesc, err := c.HeadManifest(ctx, "app/foo", "v1")
	require.NoError(t, err)
	assert.NotEmpty(t, tagDesc.Digest)
	assert.Greater(t, tagDesc.Size, int64(0))

	digestDesc, err := c.HeadManifest(ctx, "app/foo", tagDesc.Digest)
	require.NoError(t, err)
	assert.Equal(t, tagDesc.Digest, digestDesc.Digest)
}

func TestClient_HeadManifest_NotFound(t *testing.T) {
	host, _ := startTestRegistry(t)

	c, err := NewClient("http://"+host, authn.Anonymous)
	require.NoError(t, err)

	_, err = c.HeadManifest(context.Background(), "no/such/repo", "v1")
	require.Error(t, err)
	var nf *NotFoundError
	require.True(t, errors.As(err, &nf), "expected NotFoundError, got %T: %v", err, err)
}

func TestClient_GetImage(t *testing.T) {
	host, _ := startTestRegistry(t)
	pushImages(t, host, map[string][]string{"app/foo": {"v1"}})

	c, err := NewClient("http://"+host, authn.Anonymous)
	require.NoError(t, err)

	img, err := c.GetImage(context.Background(), "app/foo", "v1")
	require.NoError(t, err)

	cfg, err := img.ConfigFile()
	require.NoError(t, err)
	assert.NotNil(t, cfg)

	mf, err := img.Manifest()
	require.NoError(t, err)
	assert.NotEmpty(t, mf.Layers)
}

func TestClient_AuthError(t *testing.T) {
	// Advertise Basic auth so go-containerregistry surfaces the 401 directly
	// rather than chasing a token-service URL.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	c, err := NewClient("http://"+u.Host, authn.Anonymous)
	require.NoError(t, err)

	_, err = c.Catalog(context.Background())
	require.Error(t, err)
	var ae *AuthError
	require.True(t, errors.As(err, &ae), "expected AuthError, got %T: %v", err, err)
	assert.Equal(t, http.StatusUnauthorized, ae.Status)
}

// Ensure the *v1.Image type stays importable from this package's tests so that
// future filter work (manifest config `created`) can read it the same way.
var _ v1.Image = (v1.Image)(nil)
