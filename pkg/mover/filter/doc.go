// Package filter holds the predicates that decide which (repo, tag) pairs are
// admitted to a migration plan.
//
// Each filter has the signature `func(candidate) (bool, reason string)` so the
// engine can record *why* an image was skipped. v1 ships repo-name globs, tag
// globs, image age (manifest config `created`), and last-pull-time predicates.
// Last-pull is sourced from Distribution access logs, not the /metrics endpoint.
package filter
