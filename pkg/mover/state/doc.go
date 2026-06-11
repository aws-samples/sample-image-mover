// Package state defines the JobResult store interface and its backends.
//
// The interface is small: Put(JobResult), Get(jobID), List(filter). v1 ships an
// in-memory backend (for tests and short bulk runs) and a DynamoDB backend used
// by both products. Cross-product idempotency relies on both products writing
// to the same DynamoDB table with the same deterministic Job.ID formula.
package state
