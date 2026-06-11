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

package state

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jicowan/image-mover/pkg/mover"
)

// ErrNotFound is returned by Get when a Job ID is not in the store.
var ErrNotFound = errors.New("state: not found")

// Store is the interface every backend implements.
//
// All methods are safe for concurrent use. Backends must guarantee that a Put
// followed by a Get returns the same JobResult byte-for-byte (DynamoDB's
// last-write-wins semantics is the model — the worker pool is the only writer
// for any given Job.ID at a time, so we don't need conditional writes here).
type Store interface {
	// Put records the latest known result for Job.ID. Implementations must
	// persist all of JobResult including transient fields like AttemptNum so
	// that resumability after a controller restart works.
	Put(ctx context.Context, jr mover.JobResult) error

	// Get returns the JobResult for the given ID, or ErrNotFound if no Put
	// has been recorded for it.
	Get(ctx context.Context, id string) (mover.JobResult, error)

	// List returns every JobResult in the store. The order is unspecified.
	// Use sparingly with the DynamoDB backend; prefer GetMany when you only
	// need a known set of IDs (e.g. the current plan).
	List(ctx context.Context) ([]mover.JobResult, error)

	// GetMany returns the JobResults whose IDs are in `ids`. Missing IDs are
	// silently omitted from the result. The order is unspecified.
	//
	// This exists so the reconciler's snapshot loop can poll the state of
	// only the jobs in the current plan rather than scanning a shared
	// cross-product DynamoDB table. The in-memory backend implements it as a
	// trivial filter; the DynamoDB backend uses BatchGetItem.
	GetMany(ctx context.Context, ids []string) ([]mover.JobResult, error)

	// Claim atomically reserves a job for the given worker. Returns
	// claimed=true when the caller now holds the claim, false when another
	// worker still holds an unexpired claim.
	//
	// Semantics (PRD docs/04-prd-scale-out.md §6.6): the claim is granted if
	// any of the following is true at the moment of the call:
	//
	//   1. the row has no claim record (first-time claim);
	//   2. claimed_by is empty (the row was Put-ed by a copy result but never
	//      claimed, or the prior claim was explicitly released);
	//   3. claimed_at is older than now - leaseSeconds (the previous holder
	//      crashed and the lease has expired).
	//
	// Implementations must be free of TOCTOU bugs — Memory uses a mutex,
	// DynamoDB uses a ConditionExpression in a single UpdateItem.
	//
	// Implementations also persist enough state to expose the claim across
	// process restarts and across worker pods. Specifically: a Get against
	// a claimed Job.ID that has no JobResult yet must NOT return ErrNotFound;
	// it must return a synthetic JobResult with Status="InProgress" so the
	// reconciler's snapshot loop can count it correctly.
	//
	// `now` is injected so tests can drive lease expiry deterministically.
	// nil falls back to time.Now.
	Claim(ctx context.Context, id, workerID string, leaseSeconds int, now func() time.Time) (claimed bool, err error)

	// PutManifest stores the planned Jobs that belong to a
	// MigrationRun. Workers in the scale-out path call GetManifest to
	// discover what to claim (PRD docs/04-prd-scale-out.md §6.6 and
	// §9.1).
	//
	// The reconciler writes this once at plan time. Idempotent: a
	// second call with the same migrationID overwrites the prior
	// list (a re-plan after pause/unpause is the usual reason).
	//
	// Implementations must persist the full mover.Job (not just the
	// ID) — workers call RunOne which needs Source/Dest/DestAccount
	// to do anything useful. Memory holds a side map; DynamoDB
	// stores the JSON-encoded Job list in a single attribute on a
	// row keyed by manifest:<migrationID>. Production runs above
	// ~25K images need a chunking strategy (TODO §9.1); v1 errors
	// out loudly.
	PutManifest(ctx context.Context, migrationID string, jobs []mover.Job) error

	// GetManifest returns the Jobs the reconciler wrote via
	// PutManifest. Returns ErrNotFound when no manifest exists for
	// the migration. Workers call this once at startup; subsequent
	// reads are unnecessary because the manifest doesn't change
	// mid-run (a re-plan blows the run away and starts over).
	GetManifest(ctx context.Context, migrationID string) ([]mover.Job, error)
}

// Memory is the in-memory Store. It exists for tests and for the short bulk
// runs that don't justify standing up DynamoDB; M3 will add the DynamoDB
// backend that production uses.
//
// Zero value is unusable — call NewMemory.
type Memory struct {
	mu        sync.RWMutex
	results   map[string]mover.JobResult
	claims    map[string]memClaim
	manifests map[string][]mover.Job // migrationID -> Jobs
}

// memClaim is the in-memory equivalent of the (claimed_by, claimed_at) DDB
// columns. The lease semantics live alongside the JobResult map so a single
// mutex covers both.
type memClaim struct {
	worker string
	at     time.Time
}

// NewMemory returns a fresh in-memory Store.
func NewMemory() *Memory {
	return &Memory{
		results:   make(map[string]mover.JobResult),
		claims:    make(map[string]memClaim),
		manifests: make(map[string][]mover.Job),
	}
}

func (m *Memory) Put(_ context.Context, jr mover.JobResult) error {
	if jr.Job.ID == "" {
		return errors.New("state: JobResult has empty Job.ID")
	}
	if jr.UpdatedAt.IsZero() {
		jr.UpdatedAt = time.Now()
	}
	m.mu.Lock()
	m.results[jr.Job.ID] = jr
	m.mu.Unlock()
	return nil
}

func (m *Memory) Get(_ context.Context, id string) (mover.JobResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	jr, ok := m.results[id]
	if !ok {
		return mover.JobResult{}, ErrNotFound
	}
	return jr, nil
}

func (m *Memory) List(_ context.Context) ([]mover.JobResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]mover.JobResult, 0, len(m.results))
	for _, jr := range m.results {
		out = append(out, jr)
	}
	return out, nil
}

func (m *Memory) GetMany(_ context.Context, ids []string) ([]mover.JobResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]mover.JobResult, 0, len(ids))
	for _, id := range ids {
		if jr, ok := m.results[id]; ok {
			out = append(out, jr)
		}
	}
	return out, nil
}

// Claim implements Store.
//
// Refuses to claim a Job whose result is already Succeeded or Skipped —
// those are terminal and the caller should consult Get instead. (Failed
// is not terminal in the resumability sense, so a Failed Job can be
// re-claimed for retry.)
func (m *Memory) Claim(_ context.Context, id, workerID string, leaseSeconds int, now func() time.Time) (bool, error) {
	if id == "" {
		return false, errors.New("state: Claim called with empty id")
	}
	if workerID == "" {
		return false, errors.New("state: Claim called with empty workerID")
	}
	if leaseSeconds <= 0 {
		return false, errors.New("state: Claim called with non-positive leaseSeconds")
	}
	if now == nil {
		now = time.Now
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if jr, ok := m.results[id]; ok {
		switch jr.Status {
		case mover.StatusSucceeded, mover.StatusSkipped:
			return false, nil
		}
	}

	cur, has := m.claims[id]
	t := now()
	// Match the DynamoDB ConditionExpression semantics:
	//   claimable iff claimed_at < cutoff   (cutoff = now - leaseSeconds)
	// equivalently: NOT claimable iff t.Sub(cur.at) <= leaseSeconds.
	// At the exact lease boundary, the existing holder still wins.
	if has && cur.worker != "" && t.Sub(cur.at) <= time.Duration(leaseSeconds)*time.Second {
		// Active claim from another worker; the lease has not expired.
		if cur.worker == workerID {
			// Re-claim by the same worker is idempotent — refresh the
			// timestamp so the lease extends. Useful when the worker
			// retries Claim because of a transient transport error.
			m.claims[id] = memClaim{worker: workerID, at: t}
			return true, nil
		}
		return false, nil
	}

	m.claims[id] = memClaim{worker: workerID, at: t}
	return true, nil
}

// PutManifest implements Store.
func (m *Memory) PutManifest(_ context.Context, migrationID string, jobs []mover.Job) error {
	if migrationID == "" {
		return errors.New("state: PutManifest called with empty migrationID")
	}
	// Defensive copy: callers may mutate their slice after the call.
	cp := make([]mover.Job, len(jobs))
	copy(cp, jobs)
	m.mu.Lock()
	m.manifests[migrationID] = cp
	m.mu.Unlock()
	return nil
}

// GetManifest implements Store.
func (m *Memory) GetManifest(_ context.Context, migrationID string) ([]mover.Job, error) {
	if migrationID == "" {
		return nil, errors.New("state: GetManifest called with empty migrationID")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	jobs, ok := m.manifests[migrationID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := make([]mover.Job, len(jobs))
	copy(cp, jobs)
	return cp, nil
}
