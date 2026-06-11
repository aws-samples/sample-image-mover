// Package copy copies a single image (manifest + config + layers) from a source
// reference to a destination reference using crane as a library
// (github.com/google/go-containerregistry/pkg/crane and pkg/v1/remote).
//
// Idempotency is enforced by HEAD-ing the destination manifest before copying:
// if the digest already matches, the job is reported as Skipped (already-present).
// crane handles cross-repo blob mounting where source/dest support it.
package copy
