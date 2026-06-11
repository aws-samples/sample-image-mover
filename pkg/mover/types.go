package mover

import "time"

// ImageRef identifies a single image manifest in a registry.
type ImageRef struct {
	Registry   string // host[:port]
	Repository string // e.g. "team-foo/api"
	Reference  string // tag or digest
}

// Job is one unit of migration work: copy an image from Source to Dest.
//
// ID is a deterministic hash of the source and destination references so
// that bulk and self-service produce the same Job.ID for the same logical
// migration, enabling cross-product idempotency in the shared state store.
type Job struct {
	ID          string
	Source      ImageRef
	Dest        ImageRef
	DestAccount string
	DestRegion  string
	Filters     []string // names of filters that admitted this job (audit trail)
}

// Status is the terminal or in-flight state of a Job.
type Status string

const (
	StatusPending    Status = "Pending"
	StatusInProgress Status = "InProgress"
	StatusSucceeded  Status = "Succeeded"
	StatusSkipped    Status = "Skipped"
	StatusFailed     Status = "Failed"
)

// JobResult records the outcome of running a single Job.
//
// Referrer counters track the cosign signatures, SBOMs, and attestations that
// were carried over with the parent image. A parent Job is only Succeeded when
// the image and all its referrers reach terminal success.
type JobResult struct {
	Job        Job
	Status     Status
	Bytes      int64
	Duration   time.Duration
	Err        error
	AttemptNum int

	ReferrersFound   int
	ReferrersCopied  int
	ReferrersSkipped int
	ReferrersFailed  int

	// UpdatedAt is when the store last persisted this result. Used
	// by the scaleout snapshot translator to distinguish "succeeded
	// by THIS run" from "succeeded by an earlier run we
	// short-circuited via the resumability fast path." The Memory
	// store stamps it on Put; the DynamoDB store reads it from the
	// `updated_at` column. Zero when the store didn't populate it.
	UpdatedAt time.Time
}
