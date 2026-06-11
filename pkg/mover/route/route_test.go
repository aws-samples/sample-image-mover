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

package route

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleYAML = `
default:
  account: "111111111111"
  region: "us-west-2"
  dest_repo_template: "{source_repo}"

rules:
  - match: "team-payments/*"
    account: "222222222222"
    region: "us-east-1"
  - match: "infra/*"
    account: "333333333333"
    region: "us-west-2"
    dest_repo_template: "platform/{source_repo}"
`

func TestNewFromBytes_ParsesAndValidates(t *testing.T) {
	r, err := NewFromBytes([]byte(sampleYAML))
	require.NoError(t, err)
	require.NotNil(t, r)
}

func TestNewFromBytes_RejectsMissingDefault(t *testing.T) {
	_, err := NewFromBytes([]byte(`rules: []`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default.account")
}

func TestNewFromBytes_RejectsRuleWithoutMatch(t *testing.T) {
	bad := `
default:
  account: "111111111111"
  region: "us-west-2"
rules:
  - account: "222222222222"
    region: "us-east-1"
`
	_, err := NewFromBytes([]byte(bad))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "match is required")
}

func TestResolve_FirstMatchWins(t *testing.T) {
	r, err := NewFromBytes([]byte(sampleYAML))
	require.NoError(t, err)

	cases := []struct {
		repo       string
		wantAcct   string
		wantRegion string
		wantRepo   string
		wantRule   int
	}{
		{"team-payments/api", "222222222222", "us-east-1", "team-payments/api", 0},
		{"team-payments/worker", "222222222222", "us-east-1", "team-payments/worker", 0},
		{"infra/golang", "333333333333", "us-west-2", "platform/infra/golang", 1},
		// No rule matches → default
		{"team-other/api", "111111111111", "us-west-2", "team-other/api", -1},
	}
	for _, tc := range cases {
		t.Run(tc.repo, func(t *testing.T) {
			d, err := r.Resolve(tc.repo)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAcct, d.Account)
			assert.Equal(t, tc.wantRegion, d.Region)
			assert.Equal(t, tc.wantRepo, d.Repository)
			assert.Equal(t, tc.wantRule, d.MatchedRule)
		})
	}
}

func TestResolve_GlobDoesNotCrossSlash(t *testing.T) {
	// "team-payments/*" must not match "team-payments/api/v2" — that's the
	// path.Match contract and we rely on it so subpaths don't accidentally
	// route to the wrong account.
	r, err := NewFromBytes([]byte(sampleYAML))
	require.NoError(t, err)

	d, err := r.Resolve("team-payments/api/v2")
	require.NoError(t, err)
	assert.Equal(t, -1, d.MatchedRule, "should fall through to default")
	assert.Equal(t, "111111111111", d.Account)
}

func TestResolve_EmptyRepoIsError(t *testing.T) {
	r, err := NewFromBytes([]byte(sampleYAML))
	require.NoError(t, err)

	_, err = r.Resolve("")
	require.Error(t, err)
}

func TestNewFromFile_AndReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routes.yaml")
	require.NoError(t, os.WriteFile(path, []byte(sampleYAML), 0o644))

	r, err := NewFromFile(path)
	require.NoError(t, err)

	d, err := r.Resolve("team-payments/api")
	require.NoError(t, err)
	assert.Equal(t, "222222222222", d.Account)

	// Rewrite the file with a different routing for the same repo.
	updated := `
default:
  account: "111111111111"
  region: "us-west-2"
rules:
  - match: "team-payments/*"
    account: "999999999999"
    region: "eu-west-1"
`
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o644))
	require.NoError(t, r.Reload())

	d, err = r.Resolve("team-payments/api")
	require.NoError(t, err)
	assert.Equal(t, "999999999999", d.Account)
	assert.Equal(t, "eu-west-1", d.Region)
}

func TestReload_LeavesPriorConfigOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routes.yaml")
	require.NoError(t, os.WriteFile(path, []byte(sampleYAML), 0o644))

	r, err := NewFromFile(path)
	require.NoError(t, err)

	// Replace with garbage and try to reload.
	require.NoError(t, os.WriteFile(path, []byte("not: [valid"), 0o644))
	require.Error(t, r.Reload())

	// Original config still works.
	d, err := r.Resolve("team-payments/api")
	require.NoError(t, err)
	assert.Equal(t, "222222222222", d.Account)
}

func TestReload_RequiresFileBackedConstructor(t *testing.T) {
	r, err := NewFromBytes([]byte(sampleYAML))
	require.NoError(t, err)
	err = r.Reload()
	require.Error(t, err)
}

func TestResolve_ConcurrentReadDuringReload(t *testing.T) {
	// Smoke test for the RWMutex: hammer Resolve from multiple goroutines while
	// a separate goroutine swaps in a new rule set. We don't assert specific
	// outcomes per call (either old or new is acceptable mid-swap); we just want
	// to confirm there are no races (-race must be passed to `go test`).
	dir := t.TempDir()
	path := filepath.Join(dir, "routes.yaml")
	require.NoError(t, os.WriteFile(path, []byte(sampleYAML), 0o644))

	r, err := NewFromFile(path)
	require.NoError(t, err)

	updated := `
default:
  account: "111111111111"
  region: "us-west-2"
rules:
  - match: "team-payments/*"
    account: "999999999999"
    region: "eu-west-1"
`

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = r.Resolve("team-payments/api")
				}
			}
		}()
	}

	for i := 0; i < 50; i++ {
		body := sampleYAML
		if i%2 == 0 {
			body = updated
		}
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
		require.NoError(t, r.Reload())
	}
	close(stop)
	wg.Wait()
}
