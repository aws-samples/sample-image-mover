// Package plan turns a configured migration into a deterministic list of Jobs.
//
// The pipeline: catalog the source registry, list tags per repo, apply name and
// tag filters, HEAD each surviving manifest for its digest, apply age and
// last-pull filters, resolve the destination via the route resolver, and emit a
// Job with a deterministic ID. Two plan runs on the same source state and
// config produce identical plan artifacts (modulo timestamps).
package plan
