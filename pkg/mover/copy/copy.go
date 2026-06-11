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
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/jicowan/image-mover/pkg/mover"
)

// Copier copies a single image from source to destination using
// go-containerregistry's remote package.
//
// We split this from pkg/mover/source so that the source registry's catalog/
// tags/HEAD client (which uses a single keychain) is independent from the
// per-job copy that needs both source AND destination keychains. The same
// remote package serves both cases — the difference is only which keychains
// flow into the option list.
type Copier struct {
	// SourceAuth is the authenticator for the source registry. Required.
	SourceAuth authn.Authenticator

	// DestKeychain resolves auth per destination registry. Required for
	// copying to ECR; tests can pass a single-account static keychain.
	DestKeychain authn.Keychain

	// Transport overrides the HTTP transport for both source and dest. Tests
	// use this to point at httptest servers.
	Transport http.RoundTripper

	// Insecure, when true, allows http:// destinations and source. ECR is
	// always TLS in production; this is for tests using the in-memory
	// Distribution registry.
	Insecure bool
}

// CopyResult is the per-job outcome that the run package records into the state store.
type CopyResult struct {
	// Status is one of Skipped, Succeeded, or Failed.
	Status mover.Status
	// Bytes is the total transferred bytes; 0 for Skipped.
	Bytes int64
	// Digest is the manifest digest at the destination after the copy.
	// For index/manifest-list sources, this is the digest of the index
	// itself, not any child manifest.
	Digest string
	// ChildDigests carries the per-platform child manifest digests when
	// the source was an OCI image index or Docker manifest list. Empty
	// for single-manifest sources. Used by the referrer discovery path
	// so per-child cosign sigs / SBOMs / attestations are also copied
	// (signing tools commonly target the index, but per-child signing
	// is also valid OCI 1.1).
	ChildDigests []string
	// Err is set when Status == Failed.
	Err error
}

// Copy performs the source → destination transfer for one Job.
//
// Algorithm:
//  1. HEAD the destination manifest at the destination tag.
//  2. If the destination already exists and its digest matches the source's
//     reference (which is always sha256:... for plan-generated jobs), return Skipped.
//  3. Otherwise pull source manifest + config + layers and push to destination,
//     letting go-containerregistry mount blobs cross-repo where possible.
//
// On any error from the registry, Status is Failed with Err set; classification
// (auth/throttle/server) happens in pkg/mover/run.
func (c *Copier) Copy(ctx context.Context, job mover.Job) CopyResult {
	if c.SourceAuth == nil {
		return CopyResult{Status: mover.StatusFailed, Err: errors.New("copy: SourceAuth is nil")}
	}
	if c.DestKeychain == nil {
		return CopyResult{Status: mover.StatusFailed, Err: errors.New("copy: DestKeychain is nil")}
	}

	srcRef, err := c.parseSource(job)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: err}
	}
	dstRef, err := c.parseDest(job)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: err}
	}

	// Idempotency: if the destination already has this digest at the target
	// reference, skip the transfer entirely.
	if existing, err := c.headDigest(ctx, dstRef); err == nil {
		if isSameDigest(existing, job.Source.Reference) {
			return CopyResult{Status: mover.StatusSkipped, Digest: existing}
		}
	}
	// Errors from the destination HEAD are tolerated (404 = not present;
	// auth/throttle errors will surface again on the push and be classified
	// there). We don't bail early on HEAD failures to keep the call site simple.

	// Use Get rather than Image so we can detect manifest lists / OCI
	// image indexes and preserve every architecture. remote.Image
	// transparently resolves an index to a single per-platform child,
	// which would silently flatten a multi-arch source to a
	// single-arch destination — a real correctness loss for any
	// migration of base images.
	desc, err := remote.Get(srcRef, c.srcOpts(ctx)...)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("pull manifest %s: %w", srcRef, err)}
	}

	if desc.MediaType.IsIndex() {
		return c.copyIndex(ctx, srcRef, dstRef, desc)
	}
	return c.copyImage(ctx, srcRef, dstRef, desc)
}

// copyImage handles the single-manifest path (Docker manifest v2 or
// OCI image manifest v1). Same algorithm we shipped originally;
// extracted from Copy so the index path can sit alongside it.
func (c *Copier) copyImage(ctx context.Context, srcRef name.Reference, dstRef name.Reference, desc *remote.Descriptor) CopyResult {
	srcImg, err := desc.Image()
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("read image %s: %w", srcRef, err)}
	}

	// Compute byte total before writing so we can report it on success.
	manifest, err := srcImg.Manifest()
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("read manifest %s: %w", srcRef, err)}
	}
	var total int64
	total += manifest.Config.Size
	for _, l := range manifest.Layers {
		total += l.Size
	}

	if err := remote.Write(dstRef, srcImg, c.dstOpts(ctx, dstRef)...); err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("push %s: %w", dstRef, err)}
	}

	digest, err := srcImg.Digest()
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("digest %s: %w", srcRef, err)}
	}

	return CopyResult{
		Status: mover.StatusSucceeded,
		Bytes:  total,
		Digest: digest.String(),
	}
}

// copyIndex handles the manifest list / OCI image index path. The
// child manifests + their layers + their configs all need to be
// pushed before the index itself can be tagged at the destination.
// remote.WriteIndex walks the index for us; we just sum byte totals
// across every child so the JobResult reflects the real transfer.
//
// ECR supports both application/vnd.oci.image.index.v1+json and
// application/vnd.docker.distribution.manifest.list.v2+json with no
// content-type translation needed — WriteIndex preserves the source
// index's MediaType.
func (c *Copier) copyIndex(ctx context.Context, srcRef name.Reference, dstRef name.Reference, desc *remote.Descriptor) CopyResult {
	srcIdx, err := desc.ImageIndex()
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("read index %s: %w", srcRef, err)}
	}

	total, err := indexBytes(srcIdx)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("size index %s: %w", srcRef, err)}
	}

	// Enumerate child manifests once. The engine passes these to the
	// referrer discovery path so per-platform cosign sigs / SBOMs /
	// attestations get migrated too — without this, signing tools
	// that target individual children rather than the index would
	// see their referrers silently dropped at the destination.
	children, err := flattenChildDigests(srcIdx)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("enumerate children %s: %w", srcRef, err)}
	}

	if err := remote.WriteIndex(dstRef, srcIdx, c.dstOpts(ctx, dstRef)...); err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("push index %s: %w", dstRef, err)}
	}

	digest, err := srcIdx.Digest()
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("digest index %s: %w", srcRef, err)}
	}

	return CopyResult{
		Status:       mover.StatusSucceeded,
		Bytes:        total,
		Digest:       digest.String(),
		ChildDigests: children,
	}
}

// flattenChildDigests returns every direct child manifest digest of
// the index. Nested indexes recurse (rare in practice). Order is
// deterministic — index iteration order — so callers (referrer
// discovery, in particular) can de-dup against the parent digest
// reliably.
func flattenChildDigests(idx v1.ImageIndex) ([]string, error) {
	manifest, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range manifest.Manifests {
		out = append(out, m.Digest.String())
		if m.MediaType.IsIndex() {
			child, err := idx.ImageIndex(m.Digest)
			if err != nil {
				return nil, fmt.Errorf("read nested index %s: %w", m.Digest, err)
			}
			nested, err := flattenChildDigests(child)
			if err != nil {
				return nil, err
			}
			out = append(out, nested...)
		}
	}
	return out, nil
}

// indexBytes sums config + layer bytes across every child manifest
// of an image index. Nested indexes (an index whose child is another
// index) recurse; this is rare in practice but valid OCI.
func indexBytes(idx v1.ImageIndex) (int64, error) {
	manifest, err := idx.IndexManifest()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, m := range manifest.Manifests {
		switch {
		case m.MediaType.IsImage():
			img, err := idx.Image(m.Digest)
			if err != nil {
				return 0, fmt.Errorf("read child image %s: %w", m.Digest, err)
			}
			cm, err := img.Manifest()
			if err != nil {
				return 0, fmt.Errorf("read child manifest %s: %w", m.Digest, err)
			}
			total += cm.Config.Size
			for _, l := range cm.Layers {
				total += l.Size
			}
		case m.MediaType.IsIndex():
			child, err := idx.ImageIndex(m.Digest)
			if err != nil {
				return 0, fmt.Errorf("read child index %s: %w", m.Digest, err)
			}
			n, err := indexBytes(child)
			if err != nil {
				return 0, err
			}
			total += n
		default:
			// Attestation manifests, signatures, etc. inside an
			// index. Their MediaType is typically
			// application/vnd.oci.image.manifest.v1+json with an
			// artifactType set. Treat as an image for sizing.
			img, err := idx.Image(m.Digest)
			if err != nil {
				// Some non-image artifacts can't be loaded as
				// Image; skip the size, the push still works.
				continue
			}
			cm, err := img.Manifest()
			if err != nil {
				continue
			}
			total += cm.Config.Size
			for _, l := range cm.Layers {
				total += l.Size
			}
		}
	}
	return total, nil
}

// ReferrerJob describes one referrer (signature, SBOM, attestation) to copy
// alongside its parent image. The Copier copies it as either:
//   - a digest reference (Tag=""), which is what the OCI Referrers API path uses
//   - a cosign-style tag (Tag="sha256-<hex>.sig" etc.), which the fallback path uses
//
// Repository is the SOURCE repo; the destination repo is the parent's dest
// repo (referrers always live in the same repo as the parent at the destination).
type ReferrerJob struct {
	SrcRegistry  string
	SrcRepo      string
	Digest       string // "sha256:..."
	Tag          string // optional cosign tag at dest; empty = push by digest only
	DestRegistry string
	DestRepo     string
}

// CopyReferrer copies one referrer artifact from source to destination. The
// destination always lives in the parent's dest repo. If Tag is set, the
// referrer is also tagged at the destination so cosign can find it via the
// tag scheme; otherwise it's pushed by digest only.
//
// HEAD-based idempotency check matches the parent: if the destination already
// has this digest (via tag or just the manifest), Skipped is returned.
func (c *Copier) CopyReferrer(ctx context.Context, j ReferrerJob) CopyResult {
	if c.SourceAuth == nil {
		return CopyResult{Status: mover.StatusFailed, Err: errors.New("copy: SourceAuth is nil")}
	}
	if c.DestKeychain == nil {
		return CopyResult{Status: mover.StatusFailed, Err: errors.New("copy: DestKeychain is nil")}
	}
	if !strings.HasPrefix(j.Digest, "sha256:") {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: referrer digest %q must start with sha256:", j.Digest)}
	}

	srcRef, err := name.NewDigest(j.SrcRegistry+"/"+j.SrcRepo+"@"+j.Digest, c.nameOpts()...)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: parse source %s@%s: %w", j.SrcRepo, j.Digest, err)}
	}

	dstByDigest, err := name.NewDigest(j.DestRegistry+"/"+j.DestRepo+"@"+j.Digest, c.nameOpts()...)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: parse dest %s@%s: %w", j.DestRepo, j.Digest, err)}
	}

	if existing, err := c.headDigest(ctx, dstByDigest); err == nil && existing == j.Digest {
		return CopyResult{Status: mover.StatusSkipped, Digest: existing}
	}

	srcImg, err := remote.Image(srcRef, c.srcOpts(ctx)...)
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: pull referrer %s: %w", srcRef, err)}
	}

	manifest, err := srcImg.Manifest()
	if err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: referrer manifest %s: %w", srcRef, err)}
	}
	var total int64
	total += manifest.Config.Size
	for _, l := range manifest.Layers {
		total += l.Size
	}

	// Push by digest first so the manifest is durable in the destination,
	// then add the cosign-style tag if requested.
	if err := remote.Write(dstByDigest, srcImg, c.dstOpts(ctx, dstByDigest)...); err != nil {
		return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: push referrer %s: %w", dstByDigest, err)}
	}
	if j.Tag != "" {
		dstByTag, err := name.ParseReference(j.DestRegistry+"/"+j.DestRepo+":"+j.Tag, c.nameOpts()...)
		if err != nil {
			return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: parse dest tag %s: %w", j.Tag, err)}
		}
		if err := remote.Write(dstByTag, srcImg, c.dstOpts(ctx, dstByTag)...); err != nil {
			return CopyResult{Status: mover.StatusFailed, Err: fmt.Errorf("copy: tag referrer %s: %w", dstByTag, err)}
		}
	}

	return CopyResult{Status: mover.StatusSucceeded, Bytes: total, Digest: j.Digest}
}

func (c *Copier) parseSource(job mover.Job) (name.Reference, error) {
	full := job.Source.Registry + "/" + job.Source.Repository
	if strings.HasPrefix(job.Source.Reference, "sha256:") {
		full += "@" + job.Source.Reference
	} else {
		full += ":" + job.Source.Reference
	}
	return name.ParseReference(full, c.nameOpts()...)
}

func (c *Copier) parseDest(job mover.Job) (name.Reference, error) {
	full := job.Dest.Registry + "/" + job.Dest.Repository + ":" + job.Dest.Reference
	return name.ParseReference(full, c.nameOpts()...)
}

func (c *Copier) nameOpts() []name.Option {
	if c.Insecure {
		return []name.Option{name.Insecure}
	}
	return nil
}

func (c *Copier) srcOpts(ctx context.Context) []remote.Option {
	opts := []remote.Option{
		remote.WithAuth(c.SourceAuth),
		remote.WithContext(ctx),
	}
	if c.Transport != nil {
		opts = append(opts, remote.WithTransport(c.Transport))
	}
	return opts
}

func (c *Copier) dstOpts(ctx context.Context, _ name.Reference) []remote.Option {
	opts := []remote.Option{
		remote.WithAuthFromKeychain(c.DestKeychain),
		remote.WithContext(ctx),
	}
	if c.Transport != nil {
		opts = append(opts, remote.WithTransport(c.Transport))
	}
	return opts
}

func (c *Copier) headDigest(ctx context.Context, ref name.Reference) (string, error) {
	desc, err := remote.Head(ref, c.dstOpts(ctx, ref)...)
	if err != nil {
		// 404 is the common case (destination not present yet); return the
		// error so the caller knows there's no existing image, but don't log.
		var te *transport.Error
		if errors.As(err, &te) && te.StatusCode == http.StatusNotFound {
			return "", err
		}
		return "", err
	}
	return desc.Digest.String(), nil
}

// isSameDigest tolerates either a digest reference (`sha256:...`) or a tag
// reference. The plan generator always sets Source.Reference to a digest, but
// be defensive: if it ever holds a tag, return false to force a copy.
func isSameDigest(have, want string) bool {
	if !strings.HasPrefix(want, "sha256:") {
		return false
	}
	return have == want
}
