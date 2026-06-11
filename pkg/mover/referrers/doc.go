// Package referrers discovers and copies the OCI artifacts that reference a
// given image manifest: cosign signatures, SBOMs, in-toto attestations, SLSA
// provenance, and any other OCI 1.1 referrers.
//
// Discovery tries the OCI Referrers API (GET /v2/<repo>/referrers/<digest>)
// first, then falls back to the cosign tag scheme (sha256-<hex>.{sig,sbom,att}).
// Results are unioned and deduplicated by digest. Each referrer is copied as a
// child operation of the parent image Job; a failed referrer fails the parent.
package referrers
