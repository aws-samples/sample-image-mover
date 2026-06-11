// Package run executes a plan: a bounded worker pool dispatches Jobs, calls the
// copy package, persists JobResults to the state store, applies retries with
// classified-error backoff, and respects per-destination-account and per-source
// rate limiters.
//
// Resumability comes from the state store + idempotency check: before copying,
// the engine looks up state[Job.ID] and HEADs the destination manifest, so an
// interrupted run replays planned work without duplicating completed copies.
package run
