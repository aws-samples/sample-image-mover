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

package copy

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
)

// stripScheme returns host[:port] for a httptest URL like "http://127.0.0.1:54321".
func stripScheme(u string) string {
	return strings.TrimPrefix(u, "http://")
}

// pushImage pushes a random image to the in-memory registry and returns its digest.
func pushImage(t *testing.T, regHost, repo, tag string) string {
	t.Helper()
	img, err := random.Image(64, 1)
	require.NoError(t, err)
	ref, err := name.ParseReference(regHost+"/"+repo+":"+tag, name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, img, remote.WithAuth(authn.Anonymous)))
	d, err := img.Digest()
	require.NoError(t, err)
	return d.String()
}

func newRegistry(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	return stripScheme(srv.URL)
}

// anonKeychain is a Keychain that returns Anonymous for everything. The
// in-memory registry doesn't enforce auth so anonymous is sufficient.
type anonKeychain struct{}

func (anonKeychain) Resolve(_ authn.Resource) (authn.Authenticator, error) {
	return authn.Anonymous, nil
}

func TestCopy_TransfersImage(t *testing.T) {
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)

	digest := pushImage(t, srcReg, "infra/golang", "1.22")

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	res := c.Copy(context.Background(), mover.Job{
		Source: mover.ImageRef{Registry: srcReg, Repository: "infra/golang", Reference: digest},
		Dest:   mover.ImageRef{Registry: dstReg, Repository: "platform/infra/golang", Reference: "1.22"},
	})

	require.NoError(t, res.Err, "unexpected copy error")
	assert.Equal(t, mover.StatusSucceeded, res.Status)
	assert.Equal(t, digest, res.Digest)
	assert.Greater(t, res.Bytes, int64(0))

	// Confirm the destination really has the manifest.
	dstRef, err := name.ParseReference(dstReg+"/platform/infra/golang:1.22", name.Insecure)
	require.NoError(t, err)
	desc, err := remote.Head(dstRef, remote.WithAuth(authn.Anonymous))
	require.NoError(t, err)
	assert.Equal(t, digest, desc.Digest.String())
}

func TestCopy_IsIdempotent(t *testing.T) {
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)

	digest := pushImage(t, srcReg, "infra/golang", "1.22")

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	job := mover.Job{
		Source: mover.ImageRef{Registry: srcReg, Repository: "infra/golang", Reference: digest},
		Dest:   mover.ImageRef{Registry: dstReg, Repository: "platform/infra/golang", Reference: "1.22"},
	}

	first := c.Copy(context.Background(), job)
	require.Equal(t, mover.StatusSucceeded, first.Status)

	second := c.Copy(context.Background(), job)
	require.NoError(t, second.Err)
	assert.Equal(t, mover.StatusSkipped, second.Status, "second copy should HEAD-match and skip")
	assert.Equal(t, int64(0), second.Bytes, "skipped copy reports no bytes")
}

func TestCopy_DigestMismatchTriggersOverwrite(t *testing.T) {
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)

	// Pre-populate the destination tag with a *different* image, then ensure
	// the planner-correct source (different digest) overwrites it.
	preexisting := pushImage(t, dstReg, "platform/infra/golang", "1.22")
	srcDigest := pushImage(t, srcReg, "infra/golang", "1.22")
	require.NotEqual(t, preexisting, srcDigest)

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	res := c.Copy(context.Background(), mover.Job{
		Source: mover.ImageRef{Registry: srcReg, Repository: "infra/golang", Reference: srcDigest},
		Dest:   mover.ImageRef{Registry: dstReg, Repository: "platform/infra/golang", Reference: "1.22"},
	})
	require.NoError(t, res.Err)
	assert.Equal(t, mover.StatusSucceeded, res.Status)
	assert.Equal(t, srcDigest, res.Digest)
}

func TestCopy_RequiresKeychains(t *testing.T) {
	c := &Copier{}
	res := c.Copy(context.Background(), mover.Job{})
	assert.Equal(t, mover.StatusFailed, res.Status)
	require.Error(t, res.Err)
}

func TestIsSameDigest(t *testing.T) {
	assert.True(t, isSameDigest("sha256:abc", "sha256:abc"))
	assert.False(t, isSameDigest("sha256:abc", "sha256:def"))
	assert.False(t, isSameDigest("sha256:abc", "v1"), "tag refs must force a copy")
}

func TestCopy_SourceNotFound(t *testing.T) {
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	res := c.Copy(context.Background(), mover.Job{
		Source: mover.ImageRef{Registry: srcReg, Repository: "missing/repo", Reference: "sha256:" + strings.Repeat("a", 64)},
		Dest:   mover.ImageRef{Registry: dstReg, Repository: "missing/repo", Reference: "v1"},
	})
	assert.Equal(t, mover.StatusFailed, res.Status)
	require.Error(t, res.Err)
}

// ensure unused import warning doesn't bite if v1 is removed somewhere
var _ = v1.Time{}

func TestCopyReferrer_Transfers(t *testing.T) {
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)

	// Push a "signature" image to the source under the cosign tag scheme.
	parentDigest := pushImage(t, srcReg, "team/api", "v1") // parent
	sigDigest := pushImage(t, srcReg, "team/api", "sha256-"+stripDigest(parentDigest)+".sig")

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	res := c.CopyReferrer(context.Background(), ReferrerJob{
		SrcRegistry:  srcReg,
		SrcRepo:      "team/api",
		Digest:       sigDigest,
		Tag:          "sha256-" + stripDigest(parentDigest) + ".sig",
		DestRegistry: dstReg,
		DestRepo:     "team/api",
	})
	require.NoError(t, res.Err)
	assert.Equal(t, mover.StatusSucceeded, res.Status)
	assert.Equal(t, sigDigest, res.Digest)

	// Confirm both digest and tag references resolve at the destination.
	digestRef, err := name.NewDigest(dstReg+"/team/api@"+sigDigest, name.Insecure)
	require.NoError(t, err)
	d1, err := remote.Head(digestRef, remote.WithAuth(authn.Anonymous))
	require.NoError(t, err)
	assert.Equal(t, sigDigest, d1.Digest.String())

	tagRef, err := name.ParseReference(dstReg+"/team/api:sha256-"+stripDigest(parentDigest)+".sig", name.Insecure)
	require.NoError(t, err)
	d2, err := remote.Head(tagRef, remote.WithAuth(authn.Anonymous))
	require.NoError(t, err)
	assert.Equal(t, sigDigest, d2.Digest.String())
}

func TestCopyReferrer_Idempotent(t *testing.T) {
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)
	parentDigest := pushImage(t, srcReg, "team/api", "v1")
	sigDigest := pushImage(t, srcReg, "team/api", "sha256-"+stripDigest(parentDigest)+".sig")

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	job := ReferrerJob{
		SrcRegistry: srcReg, SrcRepo: "team/api",
		Digest:       sigDigest,
		DestRegistry: dstReg, DestRepo: "team/api",
	}
	first := c.CopyReferrer(context.Background(), job)
	require.Equal(t, mover.StatusSucceeded, first.Status)

	second := c.CopyReferrer(context.Background(), job)
	assert.Equal(t, mover.StatusSkipped, second.Status, "second referrer copy should HEAD-match and skip")
}

func TestCopyReferrer_RejectsNonDigest(t *testing.T) {
	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	res := c.CopyReferrer(context.Background(), ReferrerJob{
		Digest: "v1", // not sha256:
	})
	assert.Equal(t, mover.StatusFailed, res.Status)
	assert.Contains(t, res.Err.Error(), "sha256:")
}

func stripDigest(d string) string { return strings.TrimPrefix(d, "sha256:") }

// pushIndex builds a multi-arch OCI image index with N child
// manifests at fixed platforms and pushes it under regHost/repo:tag.
// Returns the index's digest and the per-platform child digests so
// tests can assert every architecture made it across.
func pushIndex(t *testing.T, regHost, repo, tag string, platforms ...v1.Platform) (string, map[string]string) {
	t.Helper()
	require.NotEmpty(t, platforms, "pushIndex needs at least one platform")
	addenda := make([]mutate.IndexAddendum, 0, len(platforms))
	childDigests := make(map[string]string, len(platforms))
	for _, p := range platforms {
		// random.Image produces a unique image per call, so each
		// child genuinely has a distinct digest.
		img, err := random.Image(64, 1)
		require.NoError(t, err)
		platform := p // copy for closure
		addenda = append(addenda, mutate.IndexAddendum{
			Add: img,
			Descriptor: v1.Descriptor{
				MediaType: types.OCIManifestSchema1,
				Platform:  &platform,
			},
		})
		d, err := img.Digest()
		require.NoError(t, err)
		childDigests[p.OS+"/"+p.Architecture] = d.String()
	}
	idx := mutate.AppendManifests(empty.Index, addenda...)
	// Force the OCI index media type so the copier's IsIndex()
	// check fires (default is the Docker manifest list).
	idx = mutate.IndexMediaType(idx, types.OCIImageIndex)

	ref, err := name.ParseReference(regHost+"/"+repo+":"+tag, name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(ref, idx, remote.WithAuth(authn.Anonymous)))

	idxDigest, err := idx.Digest()
	require.NoError(t, err)
	return idxDigest.String(), childDigests
}

func TestCopy_PreservesAllArchitecturesOfManifestList(t *testing.T) {
	// Multi-arch correctness: a source image that's an OCI image
	// index with N children must land at the destination as the
	// SAME index, not a single resolved-by-default child manifest.
	// remote.Image silently flattens; remote.Get + dispatch on
	// MediaType.IsIndex() preserves every platform.
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)

	platforms := []v1.Platform{
		{OS: "linux", Architecture: "amd64"},
		{OS: "linux", Architecture: "arm64"},
		{OS: "linux", Architecture: "arm", Variant: "v7"},
		{OS: "linux", Architecture: "s390x"},
	}
	idxDigest, srcChildren := pushIndex(t, srcReg, "infra/multi", "v1", platforms...)

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	res := c.Copy(context.Background(), mover.Job{
		Source: mover.ImageRef{Registry: srcReg, Repository: "infra/multi", Reference: idxDigest},
		Dest:   mover.ImageRef{Registry: dstReg, Repository: "platform/infra/multi", Reference: "v1"},
	})
	require.NoError(t, res.Err, "unexpected copy error")
	assert.Equal(t, mover.StatusSucceeded, res.Status)
	assert.Equal(t, idxDigest, res.Digest,
		"index digest should round-trip; if this is the digest of a single child the copier flattened the index")
	assert.Greater(t, res.Bytes, int64(0))

	// The destination tag must resolve to the SAME index media type.
	dstRef, err := name.ParseReference(dstReg+"/platform/infra/multi:v1", name.Insecure)
	require.NoError(t, err)
	desc, err := remote.Get(dstRef, remote.WithAuth(authn.Anonymous))
	require.NoError(t, err)
	assert.True(t, desc.MediaType.IsIndex(),
		"destination must be an index, not a single manifest (got %s)", desc.MediaType)
	assert.Equal(t, idxDigest, desc.Digest.String())

	// And every per-platform child manifest must be reachable at
	// the destination — that's what proves we didn't drop any arch.
	dstIdx, err := desc.ImageIndex()
	require.NoError(t, err)
	dstManifest, err := dstIdx.IndexManifest()
	require.NoError(t, err)
	require.Len(t, dstManifest.Manifests, len(platforms),
		"destination index has %d children, expected %d (one per platform)",
		len(dstManifest.Manifests), len(platforms))

	dstChildren := make(map[string]string, len(dstManifest.Manifests))
	for _, m := range dstManifest.Manifests {
		require.NotNil(t, m.Platform, "child manifest missing platform descriptor")
		dstChildren[m.Platform.OS+"/"+m.Platform.Architecture] = m.Digest.String()
	}
	for k, srcD := range srcChildren {
		assert.Equal(t, srcD, dstChildren[k],
			"child digest mismatch for %s — index pushed wrong content", k)
	}
}

func TestCopy_MultiArch_IsIdempotent(t *testing.T) {
	// Same idempotency story as the single-arch path: if the
	// destination tag already matches the source index digest,
	// the second Copy returns Skipped without re-pushing layers.
	srcReg := newRegistry(t)
	dstReg := newRegistry(t)

	idxDigest, _ := pushIndex(t, srcReg, "infra/multi", "v1",
		v1.Platform{OS: "linux", Architecture: "amd64"},
		v1.Platform{OS: "linux", Architecture: "arm64"},
	)

	c := &Copier{SourceAuth: authn.Anonymous, DestKeychain: anonKeychain{}, Insecure: true}
	job := mover.Job{
		Source: mover.ImageRef{Registry: srcReg, Repository: "infra/multi", Reference: idxDigest},
		Dest:   mover.ImageRef{Registry: dstReg, Repository: "platform/infra/multi", Reference: "v1"},
	}

	first := c.Copy(context.Background(), job)
	require.Equal(t, mover.StatusSucceeded, first.Status)
	require.NoError(t, first.Err)

	second := c.Copy(context.Background(), job)
	require.NoError(t, second.Err)
	assert.Equal(t, mover.StatusSkipped, second.Status,
		"second copy should HEAD-match index digest and skip")
	assert.Equal(t, int64(0), second.Bytes)
}
