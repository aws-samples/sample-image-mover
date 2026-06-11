// Package route resolves a source repository path to a destination ECR
// registry: account ID, region, and destination repo name.
//
// v1 reads a YAML rules file (default + ordered rules, first-match-wins). The
// resolver is hot-reloadable so the self-service product picks up new team
// onboarding without a restart.
package route
