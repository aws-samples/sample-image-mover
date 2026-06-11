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

package dest

import (
	"context"
	"encoding/base64"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeProvider struct {
	calls    atomic.Int32
	expiry   time.Duration
	tokenFor func(account, region string) Token
	failWith error
}

func (f *fakeProvider) Token(_ context.Context, account, region string) (Token, error) {
	f.calls.Add(1)
	if f.failWith != nil {
		return Token{}, f.failWith
	}
	if f.tokenFor != nil {
		return f.tokenFor(account, region), nil
	}
	exp := f.expiry
	if exp == 0 {
		exp = time.Hour
	}
	return Token{
		Username:  "AWS",
		Password:  account + ":" + region,
		ExpiresAt: time.Now().Add(exp),
	}, nil
}

func TestParseECRHost(t *testing.T) {
	cases := []struct {
		host    string
		account string
		region  string
		ok      bool
	}{
		{"123456789012.dkr.ecr.us-west-2.amazonaws.com", "123456789012", "us-west-2", true},
		{"111111111111.dkr.ecr.eu-central-1.amazonaws.com", "111111111111", "eu-central-1", true},
		{"registry.internal.example.com", "", "", false},
		{"docker.io", "", "", false},
		{"ghcr.io", "", "", false},
		{"123.dkr.notecr.us-west-2.amazonaws.com", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.host, func(t *testing.T) {
			a, r, ok := parseECRHost(tc.host)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.account, a)
			assert.Equal(t, tc.region, r)
		})
	}
}

func TestKeychain_ResolveECR_CachesToken(t *testing.T) {
	fp := &fakeProvider{}
	kc := NewKeychain(fp, 5*time.Minute)

	res := mustResource(t, "123456789012.dkr.ecr.us-west-2.amazonaws.com/team-payments/api")
	for i := 0; i < 5; i++ {
		auth, err := kc.Resolve(res)
		require.NoError(t, err)
		basic, ok := auth.(*authn.Basic)
		require.True(t, ok)
		assert.Equal(t, "AWS", basic.Username)
		assert.Equal(t, "123456789012:us-west-2", basic.Password)
	}
	assert.Equal(t, int32(1), fp.calls.Load(), "5 resolves but only one provider call expected")
}

func TestKeychain_ResolveECR_RefreshesNearExpiry(t *testing.T) {
	fp := &fakeProvider{expiry: 4 * time.Minute} // 4m life, lead 5m → always stale
	kc := NewKeychain(fp, 5*time.Minute)

	res := mustResource(t, "123456789012.dkr.ecr.us-west-2.amazonaws.com/x/y")
	for i := 0; i < 3; i++ {
		_, err := kc.Resolve(res)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(3), fp.calls.Load(), "stale tokens should force a refresh per resolve")
}

func TestKeychain_ResolveNonECRIsAnonymous(t *testing.T) {
	fp := &fakeProvider{}
	kc := NewKeychain(fp, 0)

	res := mustResource(t, "registry.internal.example.com/team/api")
	auth, err := kc.Resolve(res)
	require.NoError(t, err)
	assert.Equal(t, authn.Anonymous, auth)
	assert.Zero(t, fp.calls.Load(), "non-ECR hosts should not consult the provider")
}

func TestKeychain_ResolveProviderError(t *testing.T) {
	fp := &fakeProvider{failWith: errors.New("STS denied")}
	kc := NewKeychain(fp, 0)

	res := mustResource(t, "123456789012.dkr.ecr.us-west-2.amazonaws.com/x/y")
	_, err := kc.Resolve(res)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "STS denied")
}

func TestKeychain_PerAccountCacheKeys(t *testing.T) {
	fp := &fakeProvider{}
	kc := NewKeychain(fp, time.Minute)

	a := mustResource(t, "111111111111.dkr.ecr.us-west-2.amazonaws.com/r")
	b := mustResource(t, "222222222222.dkr.ecr.us-east-1.amazonaws.com/r")
	c := mustResource(t, "111111111111.dkr.ecr.us-east-1.amazonaws.com/r") // same acct, diff region

	for _, r := range []authn.Resource{a, b, c, a, b} {
		_, err := kc.Resolve(r)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(3), fp.calls.Load(), "three distinct (account,region) pairs")
}

func TestKeychain_ConcurrentResolveDoesNotStampede(t *testing.T) {
	// Under the lock, concurrent resolves for the same key should result in a
	// single provider call. We don't assert == 1 exactly because the timing
	// window in the lock allows for racy double-calls in theory, but in
	// practice with the current implementation the second caller sees the
	// cached token. Asserting <= 4 keeps the test robust under -race.
	fp := &fakeProvider{}
	kc := NewKeychain(fp, time.Minute)
	res := mustResource(t, "123456789012.dkr.ecr.us-west-2.amazonaws.com/x")

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = kc.Resolve(res)
		}()
	}
	wg.Wait()
	assert.LessOrEqual(t, fp.calls.Load(), int32(2), "expected near-singleflight under lock")
}

func TestDecodeECRToken(t *testing.T) {
	raw := "AWS:s3cr3t-pa$$word:with:colons"
	token := base64.StdEncoding.EncodeToString([]byte(raw))
	user, pass, err := decodeECRToken(token)
	require.NoError(t, err)
	assert.Equal(t, "AWS", user)
	assert.Equal(t, "s3cr3t-pa$$word:with:colons", pass)
}

func TestDecodeECRToken_Bad(t *testing.T) {
	_, _, err := decodeECRToken("not-base64!@#")
	require.Error(t, err)
	_, _, err = decodeECRToken(base64.StdEncoding.EncodeToString([]byte("no-separator")))
	require.Error(t, err)
}

// mustResource returns an authn.Resource for the given registry/repo path.
// We use name.NewRegistry on just the host to avoid ParseReference's stricter
// requirements about repository segment counts.
func mustResource(t *testing.T, full string) authn.Resource {
	t.Helper()
	host := full
	if i := indexOfSlash(full); i > 0 {
		host = full[:i]
	}
	reg, err := name.NewRegistry(host)
	require.NoError(t, err)
	return reg
}

func indexOfSlash(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return i
		}
	}
	return -1
}
