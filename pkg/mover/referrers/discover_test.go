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

package referrers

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
)

// stripScheme drops "http://" from httptest URLs.
func stripScheme(u string) string { return strings.TrimPrefix(u, "http://") }

// setup spins up an in-memory Distribution registry, pushes a parent image,
// and returns the host plus the parent's digest.
func setup(t *testing.T) (host, parentDigest string) {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	host = stripScheme(srv.URL)

	img, err := random.Image(64, 1)
	require.NoError(t, err)
	d, err := img.Digest()
	require.NoError(t, err)
	ref, err := name.ParseReference(host+"/team/api:v1", name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, img, remote.WithAuth(authn.Anonymous)))
	return host, d.String()
}

// pushCosignTag pushes a small random image to the registry under a
// cosign-style tag (sha256-<hex>.sig etc.) so the tag-fallback path finds it.
// We push random (rather than empty.Image) so each suffix gets a distinct
// digest — otherwise mergeUnique correctly collapses identical-digest entries.
func pushCosignTag(t *testing.T, host, repo, tag string) string {
	t.Helper()
	img, err := random.Image(8, 1)
	require.NoError(t, err)
	ref, err := name.ParseReference(host+"/"+repo+":"+tag, name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, img, remote.WithAuth(authn.Anonymous)))
	desc, err := remote.Head(ref, remote.WithAuth(authn.Anonymous))
	require.NoError(t, err)
	return desc.Digest.String()
}

func TestCosignTagBase(t *testing.T) {
	assert.Equal(t, "sha256-abc123", cosignTagBase("sha256:abc123"))
}

func TestDiscover_CosignTagFallback(t *testing.T) {
	host, parentDigest := setup(t)

	tagBase := cosignTagBase(parentDigest)
	sigDigest := pushCosignTag(t, host, "team/api", tagBase+".sig")
	sbomDigest := pushCosignTag(t, host, "team/api", tagBase+".sbom")
	// Don't push .att — verifying we don't error on missing suffixes.

	d := &Discoverer{Auth: authn.Anonymous, Insecure: true}
	got, err := d.Discover(context.Background(), host+"/team/api", parentDigest)
	require.NoError(t, err)

	digests := make([]string, 0, len(got))
	for _, r := range got {
		digests = append(digests, r.Digest)
		assert.Equal(t, SourceCosignTag, r.Source)
	}
	assert.ElementsMatch(t, []string{sigDigest, sbomDigest}, digests)
}

func TestDiscover_RejectsNonDigest(t *testing.T) {
	d := &Discoverer{}
	_, err := d.Discover(context.Background(), "x/y", "v1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sha256:")
}

func TestDiscover_NoReferrers(t *testing.T) {
	host, parentDigest := setup(t)

	d := &Discoverer{Auth: authn.Anonymous, Insecure: true}
	got, err := d.Discover(context.Background(), host+"/team/api", parentDigest)
	require.NoError(t, err)
	assert.Empty(t, got, "no signatures pushed → no referrers found")
}

// TestDiscover_FallbackTagSingleManifest covers the case where a signer
// pushes a single referrer manifest directly at the bare sha256-<hex> tag
// (no index wrapper). The discoverer should return one Referrer with
// Source=SourceFallbackTag.
func TestDiscover_FallbackTagSingleManifest(t *testing.T) {
	host, parentDigest := setup(t)

	tagBase := cosignTagBase(parentDigest)
	// Push a small random image at the bare fallback tag (no .sig/.sbom suffix).
	sigDigest := pushCosignTag(t, host, "team/api", tagBase)

	d := &Discoverer{Auth: authn.Anonymous, Insecure: true}
	got, err := d.Discover(context.Background(), host+"/team/api", parentDigest)
	require.NoError(t, err)

	require.Len(t, got, 1, "fallback tag points at a single manifest → one referrer")
	assert.Equal(t, sigDigest, got[0].Digest)
	assert.Equal(t, SourceFallbackTag, got[0].Source)
	assert.Equal(t, tagBase, got[0].Tag)
}

// TestDiscover_FallbackTagIndexWithSigAndSBOM covers the modern cosign 2.x /
// OCI 1.1 case: the bare sha256-<hex> tag holds an image index whose entries
// describe each referrer (signature, SBOM, attestation, …). The discoverer
// must walk the index and surface every entry as a separate Referrer.
//
// Pushes a parent image, then crafts an OCI image index containing two child
// referrer manifests — one stand-in for a cosign signature, one for an SBOM —
// and pushes the index at the fallback tag. Verifies the discoverer returns
// both with Source=SourceFallbackTag.
func TestDiscover_FallbackTagIndexWithSigAndSBOM(t *testing.T) {
	host, parentDigest := setup(t)

	// Two child referrer manifests. random.Image gives us two distinct digests
	// to mirror what cosign would produce for sig + SBOM.
	sigImg, err := random.Image(8, 1)
	require.NoError(t, err)
	sbomImg, err := random.Image(8, 1)
	require.NoError(t, err)

	// Push both children to the same repo so they're addressable by digest.
	for _, img := range []v1.Image{sigImg, sbomImg} {
		dig, err := img.Digest()
		require.NoError(t, err)
		ref, err := name.ParseReference(host+"/team/api@"+dig.String(), name.Insecure)
		require.NoError(t, err)
		require.NoError(t, remote.Write(ref, img, remote.WithAuth(authn.Anonymous)))
	}

	sigDigest, _ := sigImg.Digest()
	sbomDigest, _ := sbomImg.Digest()

	// Build an OCI image index pointing at both children. Set a distinct
	// artifactType so we can confirm the discoverer surfaces it untouched.
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add: sigImg,
			Descriptor: v1.Descriptor{
				MediaType:    types.OCIManifestSchema1,
				ArtifactType: "application/vnd.dev.cosign.simplesigning.v1+json",
			},
		},
		mutate.IndexAddendum{
			Add: sbomImg,
			Descriptor: v1.Descriptor{
				MediaType:    types.OCIManifestSchema1,
				ArtifactType: "application/spdx+json",
			},
		},
	)
	// Force the index to declare itself as the OCI 1.1 image-index media type
	// so the discoverer's isIndexMediaType helper picks it up.
	idx = mutate.IndexMediaType(idx, types.OCIImageIndex)

	tagBase := cosignTagBase(parentDigest)
	idxRef, err := name.ParseReference(host+"/team/api:"+tagBase, name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(idxRef, idx, remote.WithAuth(authn.Anonymous)))

	// Discover.
	d := &Discoverer{Auth: authn.Anonymous, Insecure: true}
	got, err := d.Discover(context.Background(), host+"/team/api", parentDigest)
	require.NoError(t, err)

	require.Len(t, got, 2, "fallback tag index has two entries → two referrers")

	digests := make([]string, 0, len(got))
	for _, r := range got {
		digests = append(digests, r.Digest)
		// pkg/registry's in-memory Distribution DOES implement the Referrers
		// API and will surface the same entries via that path, in which case
		// SourceReferrersAPI wins (it appears first in mergeUnique). Either
		// SourceReferrersAPI or SourceFallbackTag is acceptable here — what
		// matters is that the discoverer found both children.
		assert.Contains(t,
			[]DiscoverySource{SourceReferrersAPI, SourceFallbackTag},
			r.Source,
			"expected discoverer source to be referrers_api or fallback_tag, got %q", r.Source)
		// MediaType is the child's manifest media type, not its artifactType.
		// We just confirm it's set; the engine uses it for diagnostics only.
		assert.NotEmpty(t, r.MediaType)
	}
	assert.ElementsMatch(t,
		[]string{sigDigest.String(), sbomDigest.String()},
		digests)
}

// TestDiscover_FallbackTagDedupesWithLegacyTag verifies that when the same
// referrer is reachable via BOTH the bare sha256-<hex> tag AND a legacy
// .sig suffix tag (some signers still write both for backwards compat),
// it appears once in the result with the API/fallback-tag source winning.
func TestDiscover_FallbackTagDedupesWithLegacyTag(t *testing.T) {
	host, parentDigest := setup(t)

	tagBase := cosignTagBase(parentDigest)

	// One image, two tags pointing at it.
	img, err := random.Image(8, 1)
	require.NoError(t, err)
	for _, tag := range []string{tagBase, tagBase + ".sig"} {
		ref, err := name.ParseReference(host+"/team/api:"+tag, name.Insecure)
		require.NoError(t, err)
		require.NoError(t, remote.Write(ref, img, remote.WithAuth(authn.Anonymous)))
	}

	d := &Discoverer{Auth: authn.Anonymous, Insecure: true}
	got, err := d.Discover(context.Background(), host+"/team/api", parentDigest)
	require.NoError(t, err)

	require.Len(t, got, 1, "same digest reachable via two tags → one entry after dedup")
	// Order in mergeUnique is fallback first (Discover passes apiResults,
	// fallbackResults, tagResults; mergeUnique keeps the first occurrence).
	assert.Equal(t, SourceFallbackTag, got[0].Source)
}

func TestMergeUnique_Dedupes(t *testing.T) {
	a := []Referrer{{Digest: "sha256:1", Source: SourceReferrersAPI}}
	b := []Referrer{
		{Digest: "sha256:1", Source: SourceCosignTag}, // duplicate by digest
		{Digest: "sha256:2", Source: SourceCosignTag},
	}
	got := mergeUnique(a, b)
	assert.Len(t, got, 2)
	// First-wins on dedup: API entry should be kept.
	assert.Equal(t, SourceReferrersAPI, got[0].Source)
}
