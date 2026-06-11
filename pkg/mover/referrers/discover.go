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
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// Referrer is one discovered OCI artifact that references the parent image.
//
// We carry both the digest (which is what we'd use for an exact remote.Image
// pull) and the tag (cosign-style references) because the cosign fallback
// scheme finds artifacts by tag — those tags resolve to one or more digests
// the caller still needs to enumerate.
type Referrer struct {
	// Repository is the source repository the referrer lives in (same as the
	// parent image's repository in both the Referrers API and cosign schemes).
	Repository string

	// Digest is "sha256:..." when known. When the cosign-tag scheme finds the
	// referrer via a tag lookup, Digest is the tag's resolved digest.
	Digest string

	// Tag is the destination tag the referrer should be pushed under at the
	// destination registry. For Referrers-API discoveries this is empty (push
	// by digest); for cosign-scheme discoveries this is the cosign tag.
	Tag string

	// MediaType is the manifest media type, used by callers for diagnostics
	// (e.g., distinguishing cosign sig from SBOM in logs).
	MediaType string

	// Source labels what discovery path produced this entry; useful in metrics
	// to surface "how many referrers came from API vs fallback".
	Source DiscoverySource
}

// DiscoverySource identifies where a Referrer came from.
type DiscoverySource string

const (
	// SourceReferrersAPI: OCI 1.1 /v2/<name>/referrers/<digest>.
	SourceReferrersAPI DiscoverySource = "referrers_api"
	// SourceCosignTag: legacy cosign tag scheme (sha256-<hex>.{sig,sbom,att}).
	SourceCosignTag DiscoverySource = "cosign_tag"
	// SourceFallbackTag: OCI 1.1 fallback tag (bare sha256-<hex>) — registries
	// without Referrers API support, plus modern cosign 2.x, store an OCI
	// image index here that lists every referrer for the parent.
	SourceFallbackTag DiscoverySource = "fallback_tag"
)

// CosignSuffixes is the canonical set of cosign tag suffixes the fallback
// looks up. Exposed so callers can extend it (e.g., for vendor-specific
// `.intoto.jsonl` schemes) without a fork.
var CosignSuffixes = []string{".sig", ".sbom", ".att"}

// Discoverer wraps a registry client and exposes Discover for one repo+digest.
type Discoverer struct {
	Auth      authn.Authenticator
	Transport http.RoundTripper // optional; tests use httptest
	Insecure  bool              // tests use http://
}

// Discover finds every artifact that references repo@digest.
//
// Strategy (results are unioned and deduped by digest):
//  1. OCI Referrers API: GET /v2/<name>/referrers/<digest>. The standard
//     OCI 1.1 path. Distribution v3+ implements it; older registries 404.
//  2. OCI 1.1 fallback tag: GET the bare sha256-<hex> tag. Cosign 2.x and
//     other modern signers always push here too, in case the registry's
//     Referrers API isn't ready. The manifest at this tag is an OCI image
//     index whose entries are the referrers.
//  3. Legacy cosign tag scheme: HEAD sha256-<hex>.{sig,sbom,att}. Older
//     cosign versions (pre-OCI-1.1) used these suffixed tags. New cosign
//     skips them, but we keep checking so old signed images still migrate.
//
// We dedupe by Digest after all three paths run so a registry that supports
// the API AND has the fallback tag doesn't double-count.
func (d *Discoverer) Discover(ctx context.Context, repo, digest string) ([]Referrer, error) {
	if !strings.HasPrefix(digest, "sha256:") {
		return nil, fmt.Errorf("referrers: digest %q must start with sha256:", digest)
	}

	apiResults, apiErr := d.viaReferrersAPI(ctx, repo, digest)
	fallbackResults := d.viaFallbackTag(ctx, repo, digest)
	tagResults := d.viaCosignTags(ctx, repo, digest)

	merged := mergeUnique(apiResults, mergeUnique(fallbackResults, tagResults))
	if len(merged) == 0 && apiErr != nil && !isNotImplemented(apiErr) {
		// If every path came up empty AND the API surfaced a non-trivial
		// error, propagate it so the caller can decide whether to retry.
		return nil, apiErr
	}
	return merged, nil
}

func (d *Discoverer) viaReferrersAPI(ctx context.Context, repo, digest string) ([]Referrer, error) {
	ref, err := name.NewDigest(repo+"@"+digest, d.nameOpts()...)
	if err != nil {
		return nil, fmt.Errorf("referrers: parse digest %s@%s: %w", repo, digest, err)
	}
	idx, err := remote.Referrers(ref, d.remoteOpts(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("referrers: api %s@%s: %w", repo, digest, err)
	}
	manifest, err := idx.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("referrers: parse index: %w", err)
	}
	out := make([]Referrer, 0, len(manifest.Manifests))
	for _, m := range manifest.Manifests {
		out = append(out, Referrer{
			Repository: repo,
			Digest:     m.Digest.String(),
			MediaType:  string(m.MediaType),
			Source:     SourceReferrersAPI,
		})
	}
	return out, nil
}

// viaFallbackTag implements the OCI 1.1 fallback discovery path. The bare
// "sha256-<hex>" tag (no suffix) at the parent's repo holds either:
//   - an OCI image index whose entries each describe a referrer (modern
//     cosign 2.x, oras, ORAS-go, etc.); or
//   - a single image manifest (less common; some signers skip the index
//     wrapper when there's only one referrer).
//
// We HEAD the tag first to learn the media type cheaply. For an index, we
// GET the body and walk its `manifests` list. For a single manifest, we
// return the tag's resolved digest as one referrer.
//
// 404 on the tag is the common case (parent has no referrers); we swallow
// it and return an empty slice.
func (d *Discoverer) viaFallbackTag(ctx context.Context, repo, digest string) []Referrer {
	tag := cosignTagBase(digest)

	desc, err := d.headTag(ctx, repo, tag)
	if err != nil {
		return nil
	}

	// Single-manifest case: return the tag's resolved digest as a referrer.
	// We tag this as SourceFallbackTag (not SourceCosignTag) because the
	// fallback-tag scheme is registry-agnostic, while .sig/.sbom/.att are
	// cosign-specific by convention.
	if !isIndexMediaType(desc.MediaType) {
		return []Referrer{{
			Repository: repo,
			Digest:     desc.Digest,
			Tag:        tag,
			MediaType:  desc.MediaType,
			Source:     SourceFallbackTag,
		}}
	}

	// Index case: GET the body and walk its manifests.
	ref, err := d.parseTag(repo, tag)
	if err != nil {
		return nil
	}
	idx, err := remote.Index(ref, d.remoteOpts(ctx)...)
	if err != nil {
		return nil
	}
	manifest, err := idx.IndexManifest()
	if err != nil {
		return nil
	}
	out := make([]Referrer, 0, len(manifest.Manifests))
	for _, m := range manifest.Manifests {
		out = append(out, Referrer{
			Repository: repo,
			Digest:     m.Digest.String(),
			MediaType:  string(m.MediaType),
			Source:     SourceFallbackTag,
		})
	}
	return out
}

// isIndexMediaType reports whether mt names an OCI / Docker image index. We
// avoid pulling in pkg/v1/types just for this — keeps the dependency surface
// of pkg/mover/referrers narrower.
func isIndexMediaType(mt string) bool {
	switch mt {
	case "application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json":
		return true
	}
	return false
}

func (d *Discoverer) viaCosignTags(ctx context.Context, repo, digest string) []Referrer {
	tagBase := cosignTagBase(digest)
	var out []Referrer
	for _, suffix := range CosignSuffixes {
		tag := tagBase + suffix
		desc, err := d.headTag(ctx, repo, tag)
		if err != nil {
			continue // 404 etc. — that suffix simply isn't present
		}
		out = append(out, Referrer{
			Repository: repo,
			Digest:     desc.Digest,
			Tag:        tag,
			MediaType:  desc.MediaType,
			Source:     SourceCosignTag,
		})
	}
	return out
}

// cosignTagBase converts "sha256:abc..." → "sha256-abc...".
func cosignTagBase(digest string) string {
	return strings.Replace(digest, ":", "-", 1)
}

// tagDescriptor is a tiny subset of v1.Descriptor — only the bits we need.
type tagDescriptor struct {
	Digest    string
	MediaType string
}

func (d *Discoverer) headTag(ctx context.Context, repo, tag string) (*tagDescriptor, error) {
	ref, err := d.parseTag(repo, tag)
	if err != nil {
		return nil, err
	}
	desc, err := remote.Head(ref, d.remoteOpts(ctx)...)
	if err != nil {
		return nil, err
	}
	return &tagDescriptor{Digest: desc.Digest.String(), MediaType: string(desc.MediaType)}, nil
}

func (d *Discoverer) parseTag(repo, tag string) (name.Reference, error) {
	return name.ParseReference(repo+":"+tag, d.nameOpts()...)
}

func (d *Discoverer) nameOpts() []name.Option {
	if d.Insecure {
		return []name.Option{name.Insecure}
	}
	return nil
}

func (d *Discoverer) remoteOpts(ctx context.Context) []remote.Option {
	auth := d.Auth
	if auth == nil {
		auth = authn.Anonymous
	}
	opts := []remote.Option{remote.WithAuth(auth), remote.WithContext(ctx)}
	if d.Transport != nil {
		opts = append(opts, remote.WithTransport(d.Transport))
	}
	return opts
}

func mergeUnique(a, b []Referrer) []Referrer {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]Referrer, 0, len(a)+len(b))
	for _, r := range append(append([]Referrer{}, a...), b...) {
		if r.Digest == "" {
			continue
		}
		if seen[r.Digest] {
			continue
		}
		seen[r.Digest] = true
		out = append(out, r)
	}
	return out
}

// isNotImplemented returns true when the registry doesn't support the
// Referrers API. Older Distribution releases return 404 with an empty body;
// some return a structured error. Treat both as "no API; try fallback".
func isNotImplemented(err error) bool {
	if err == nil {
		return false
	}
	var te *transport.Error
	if errors.As(err, &te) {
		return te.StatusCode == http.StatusNotFound || te.StatusCode == http.StatusNotImplemented
	}
	return false
}

// silence unused if remote API types are renamed
var _ = v1.Hash{}
