// Package mover is the shared engine library used by both image-mover-bulk
// (via the operator) and image-mover-self-service (in-process).
//
// The engine handles everything that is identical between the two products:
// catalog/tag discovery against the source Distribution registry, multi-account
// ECR keychains, crane-as-library copy, referrer (signature/SBOM/attestation)
// migration, filtering, routing, planning, worker-pool execution, and state.
//
// Both products are thin shells around the engine. They differ only in how they
// acquire credentials and where they run — see docs/03-shared-engine.md.
package mover
