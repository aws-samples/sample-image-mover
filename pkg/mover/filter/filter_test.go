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

package filter

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr(t time.Time) *time.Time { return &t }

func TestEmptyChain_AdmitsEverything(t *testing.T) {
	d := NewChain().Eval(Candidate{Repository: "x", Tag: "y"})
	assert.True(t, d.Admit)
}

func TestRepoGlob_Include(t *testing.T) {
	p, err := RepoGlob([]string{"team-*/*", "infra/*"}, nil)
	require.NoError(t, err)

	cases := []struct {
		repo  string
		admit bool
	}{
		{"team-foo/api", true},
		{"infra/golang", true},
		{"vendor/thing", false},
		// Glob does not cross "/" boundary.
		{"team-foo/api/v2", false},
	}
	for _, tc := range cases {
		t.Run(tc.repo, func(t *testing.T) {
			d := p.Eval(Candidate{Repository: tc.repo})
			assert.Equal(t, tc.admit, d.Admit, d.Reason)
		})
	}
}

func TestRepoGlob_Exclude(t *testing.T) {
	p, err := RepoGlob(nil, []string{"*/sandbox/*", "scratch/*"})
	require.NoError(t, err)

	d := p.Eval(Candidate{Repository: "scratch/foo"})
	assert.False(t, d.Admit)
	assert.Contains(t, d.Reason, "exclude pattern")

	d = p.Eval(Candidate{Repository: "team/api"})
	assert.True(t, d.Admit)
}

func TestRepoGlob_RejectsEmptyRepository(t *testing.T) {
	p, err := RepoGlob([]string{"*"}, nil)
	require.NoError(t, err)

	d := p.Eval(Candidate{Repository: ""})
	assert.False(t, d.Admit)
}

func TestTagGlob(t *testing.T) {
	p, err := TagGlob([]string{"v*", "release-*", "main", "latest"}, []string{"*-tmp"})
	require.NoError(t, err)

	for _, tag := range []string{"v1.2.3", "release-2026-05", "main", "latest"} {
		d := p.Eval(Candidate{Tag: tag})
		assert.True(t, d.Admit, "tag %q should be admitted: %s", tag, d.Reason)
	}
	for _, tag := range []string{"experimental", "build-tmp"} {
		d := p.Eval(Candidate{Tag: tag})
		assert.False(t, d.Admit, "tag %q should be skipped", tag)
	}
}

func TestMaxAge(t *testing.T) {
	now := time.Date(2026, 5, 19, 12, 0, 0, 0, time.UTC)
	p := MaxAge(365).(*maxAge)
	p.now = func() time.Time { return now }

	// 100 days old: admitted.
	old := now.AddDate(0, 0, -100)
	d := p.Eval(Candidate{CreatedAt: ptr(old)})
	assert.True(t, d.Admit)

	// 400 days old: skipped.
	older := now.AddDate(0, 0, -400)
	d = p.Eval(Candidate{CreatedAt: ptr(older)})
	assert.False(t, d.Admit)

	// Missing signal: admitted.
	d = p.Eval(Candidate{CreatedAt: nil})
	assert.True(t, d.Admit)
	assert.Contains(t, d.Reason, "no created timestamp")
}

func TestMaxAge_ZeroDisables(t *testing.T) {
	assert.Nil(t, MaxAge(0))
	assert.Nil(t, MaxAge(-1))
}

func TestMinLastPull(t *testing.T) {
	now := time.Date(2026, 5, 19, 12, 0, 0, 0, time.UTC)
	p := MinLastPull(90).(*minLastPull)
	p.now = func() time.Time { return now }

	// Pulled 30 days ago: admitted.
	d := p.Eval(Candidate{LastPullAt: ptr(now.AddDate(0, 0, -30))})
	assert.True(t, d.Admit)

	// Pulled 200 days ago: skipped.
	d = p.Eval(Candidate{LastPullAt: ptr(now.AddDate(0, 0, -200))})
	assert.False(t, d.Admit)

	// No signal: admitted with warning reason (per PRD).
	d = p.Eval(Candidate{LastPullAt: nil})
	assert.True(t, d.Admit)
	assert.Contains(t, strings.ToLower(d.Reason), "warning")
}

func TestMinLastPull_ZeroDisables(t *testing.T) {
	assert.Nil(t, MinLastPull(0))
}

func TestChain_FirstRejectionWins(t *testing.T) {
	repo, err := RepoGlob([]string{"team-*/*"}, nil)
	require.NoError(t, err)
	tag, err := TagGlob([]string{"v*"}, nil)
	require.NoError(t, err)

	chain := NewChain(repo, tag)

	// Repo fails first: chain reports the repo predicate's reason.
	d := chain.Eval(Candidate{Repository: "vendor/api", Tag: "v1"})
	assert.False(t, d.Admit)
	assert.True(t, strings.HasPrefix(d.Reason, "repo_glob:"), "got: %s", d.Reason)

	// Repo passes, tag fails: tag predicate's reason.
	d = chain.Eval(Candidate{Repository: "team-foo/api", Tag: "experimental"})
	assert.False(t, d.Admit)
	assert.True(t, strings.HasPrefix(d.Reason, "tag_glob:"), "got: %s", d.Reason)

	// Both pass.
	d = chain.Eval(Candidate{Repository: "team-foo/api", Tag: "v1"})
	assert.True(t, d.Admit)

	assert.Equal(t, []string{"repo_glob", "tag_glob"}, chain.Names())
}

func TestRepoGlob_RejectsBadPattern(t *testing.T) {
	_, err := RepoGlob([]string{"["}, nil) // unterminated character class
	require.Error(t, err)
}

func TestTagGlob_RejectsEmptyPattern(t *testing.T) {
	_, err := TagGlob([]string{""}, nil)
	require.Error(t, err)
}

func TestSkipReferrerTags(t *testing.T) {
	p := SkipReferrerTags()

	// 64 hex chars to match a real digest's hex length.
	const hex = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

	cases := []struct {
		name  string
		tag   string
		admit bool
	}{
		// Real image tags — admitted.
		{"plain semver", "v1.2.3", true},
		{"latest", "latest", true},
		{"branch-style", "main", true},
		{"date-shaped", "2026-05-20", true},
		// sha256-shaped non-referrer tags should still be admitted: only
		// the exact pattern (sha256-<64-hex>) and its three suffixes match.
		{"sha256-prefixed but short hex", "sha256-abc123", true},
		{"sha256-prefixed wrong-length hex", "sha256-" + hex + "ff", true}, // 66 hex chars
		{"sha256-prefixed unknown suffix", "sha256-" + hex + ".whatever", true},
		// Referrer-shaped tags — rejected.
		{"OCI 1.1 fallback (bare)", "sha256-" + hex, false},
		{"legacy cosign signature", "sha256-" + hex + ".sig", false},
		{"legacy cosign sbom", "sha256-" + hex + ".sbom", false},
		{"legacy cosign attestation", "sha256-" + hex + ".att", false},
		// Hex must be lowercase OR uppercase, but consistent.
		{"uppercase hex", "sha256-" + "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := p.Eval(Candidate{Repository: "team/api", Tag: tc.tag})
			assert.Equal(t, tc.admit, d.Admit, "tag=%q reason=%s", tc.tag, d.Reason)
		})
	}
}

func TestSkipReferrerTags_Name(t *testing.T) {
	assert.Equal(t, "referrer_tag_skip", SkipReferrerTags().Name())
}
