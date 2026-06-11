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
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadConfig_ValidatesFields(t *testing.T) {
	dir := t.TempDir()

	good := `
migration_id: "bulk-2026-05"
source:
  url: "https://registry.internal.example.com"
routes_file: "/etc/image-mover/routes.yaml"
filters:
  include_repos: ["team-*/*"]
  max_age_days: 365
`
	path := filepath.Join(dir, "ok.yaml")
	require.NoError(t, os.WriteFile(path, []byte(good), 0o644))
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "bulk-2026-05", cfg.MigrationID)
	assert.Equal(t, []string{"team-*/*"}, cfg.Filters.IncludeRepos)
	assert.Equal(t, 365, cfg.Filters.MaxAgeDays)
}

func TestLoadConfig_RejectsMissingRequired(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "no migration_id",
			body: "source:\n  url: https://x\nroutes_file: /r.yaml",
			want: "migration_id",
		},
		{
			name: "no source.url",
			body: "migration_id: x\nroutes_file: /r.yaml",
			want: "source.url",
		},
		{
			name: "bad source.url scheme",
			body: "migration_id: x\nsource:\n  url: ftp://nope\nroutes_file: /r.yaml",
			want: "http",
		},
		{
			name: "no routes_file",
			body: "migration_id: x\nsource:\n  url: https://x",
			want: "routes_file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0o644))
			_, err := LoadConfig(path)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestLoadAuth_FilePrecedence(t *testing.T) {
	dir := t.TempDir()
	authFile := filepath.Join(dir, "auth")
	require.NoError(t, os.WriteFile(authFile, []byte("user:alice:s3cret"), 0o600))
	t.Setenv("BULK_AUTH", "bearer:env-token")

	got, err := loadAuth(SourceConfig{AuthFile: authFile, AuthEnv: "BULK_AUTH"})
	require.NoError(t, err)

	basic, ok := got.(*authn.Basic)
	require.True(t, ok, "expected basic auth from file precedence")
	assert.Equal(t, "alice", basic.Username)
	assert.Equal(t, "s3cret", basic.Password)
}

func TestLoadAuth_BearerEnv(t *testing.T) {
	t.Setenv("BULK_AUTH", "bearer:abc.def.ghi")
	got, err := loadAuth(SourceConfig{AuthEnv: "BULK_AUTH"})
	require.NoError(t, err)
	bearer, ok := got.(*authn.Bearer)
	require.True(t, ok)
	assert.Equal(t, "abc.def.ghi", bearer.Token)
}

func TestLoadAuth_EmptyIsAnonymous(t *testing.T) {
	got, err := loadAuth(SourceConfig{})
	require.NoError(t, err)
	assert.Equal(t, authn.Anonymous, got)
}

func TestLoadAuth_BadPrefix(t *testing.T) {
	t.Setenv("BULK_AUTH", "alice:s3cret") // missing user: or bearer: prefix
	_, err := loadAuth(SourceConfig{AuthEnv: "BULK_AUTH"})
	require.Error(t, err)
}

func TestLoadAuth_PasswordWithColons(t *testing.T) {
	// Registry passwords frequently contain colons — make sure we don't split
	// at the wrong one.
	t.Setenv("BULK_AUTH", "user:alice:p:a:s:s")
	got, err := loadAuth(SourceConfig{AuthEnv: "BULK_AUTH"})
	require.NoError(t, err)
	basic := got.(*authn.Basic)
	assert.Equal(t, "alice", basic.Username)
	assert.Equal(t, "p:a:s:s", basic.Password)
}
