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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
)

// fakeClock returns a Now func backed by a single mutable value so
// tests can drive lease expiry without wall-clock sleeps.
func fakeClock(at time.Time) (now func() time.Time, advance func(time.Duration)) {
	cur := at
	return func() time.Time { return cur }, func(d time.Duration) { cur = cur.Add(d) }
}

func TestMemory_PutGet(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()

	jr := mover.JobResult{
		Job:    mover.Job{ID: "abc"},
		Status: mover.StatusSucceeded,
		Bytes:  1024,
	}
	require.NoError(t, s.Put(ctx, jr))

	got, err := s.Get(ctx, "abc")
	require.NoError(t, err)
	// Put stamps UpdatedAt at write time; assert on the user-supplied
	// fields independently and confirm the stamp is non-zero.
	assert.False(t, got.UpdatedAt.IsZero(), "Put should stamp UpdatedAt")
	got.UpdatedAt = time.Time{}
	assert.Equal(t, jr, got)
}

func TestMemory_PutPreservesExplicitUpdatedAt(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, s.Put(ctx, mover.JobResult{
		Job:       mover.Job{ID: "abc"},
		Status:    mover.StatusSucceeded,
		UpdatedAt: stamp,
	}))
	got, err := s.Get(ctx, "abc")
	require.NoError(t, err)
	assert.True(t, got.UpdatedAt.Equal(stamp),
		"explicit UpdatedAt must round-trip; got %s", got.UpdatedAt)
}

func TestMemory_GetMissing(t *testing.T) {
	s := NewMemory()
	_, err := s.Get(context.Background(), "missing")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestMemory_PutEmptyID(t *testing.T) {
	s := NewMemory()
	err := s.Put(context.Background(), mover.JobResult{})
	require.Error(t, err)
}

func TestMemory_List(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, s.Put(ctx, mover.JobResult{Job: mover.Job{ID: id}}))
	}
	got, err := s.List(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 3)
}

func TestMemory_PutOverwrites(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()
	require.NoError(t, s.Put(ctx, mover.JobResult{Job: mover.Job{ID: "x"}, Status: mover.StatusInProgress}))
	require.NoError(t, s.Put(ctx, mover.JobResult{Job: mover.Job{ID: "x"}, Status: mover.StatusSucceeded}))
	got, err := s.Get(ctx, "x")
	require.NoError(t, err)
	assert.Equal(t, mover.StatusSucceeded, got.Status)
}

func TestMemory_Claim_FirstClaimWins(t *testing.T) {
	s := NewMemory()
	now, _ := fakeClock(time.Unix(1_000_000_000, 0))

	got, err := s.Claim(context.Background(), "j1", "worker-A", 300, now)
	require.NoError(t, err)
	assert.True(t, got, "first claim must succeed")

	// Same worker re-claiming is idempotent (refreshes lease).
	got, err = s.Claim(context.Background(), "j1", "worker-A", 300, now)
	require.NoError(t, err)
	assert.True(t, got, "same worker re-claim is allowed")

	// Different worker must be denied while lease is fresh.
	got, err = s.Claim(context.Background(), "j1", "worker-B", 300, now)
	require.NoError(t, err)
	assert.False(t, got, "second worker must be denied while lease is fresh")
}

func TestMemory_Claim_LeaseExpiryReleasesToNextWorker(t *testing.T) {
	s := NewMemory()
	now, advance := fakeClock(time.Unix(1_000_000_000, 0))

	// Worker A claims.
	got, err := s.Claim(context.Background(), "j1", "worker-A", 300, now)
	require.NoError(t, err)
	assert.True(t, got)

	// Right at the lease boundary — must still be denied (lease is
	// strict-less-than now-cutoff).
	advance(300 * time.Second)
	got, err = s.Claim(context.Background(), "j1", "worker-B", 300, now)
	require.NoError(t, err)
	assert.False(t, got, "boundary case: at-the-second is still A's claim")

	// Past the lease — B reclaims.
	advance(1 * time.Second)
	got, err = s.Claim(context.Background(), "j1", "worker-B", 300, now)
	require.NoError(t, err)
	assert.True(t, got, "lease expired: B reclaims")
}

func TestMemory_Claim_RejectsTerminalSucceeded(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()
	require.NoError(t, s.Put(ctx, mover.JobResult{
		Job: mover.Job{ID: "j1"}, Status: mover.StatusSucceeded,
	}))

	got, err := s.Claim(ctx, "j1", "worker-A", 300, time.Now)
	require.NoError(t, err)
	assert.False(t, got, "Succeeded jobs are off-limits — resumability fast path replays them")
}

func TestMemory_Claim_RejectsTerminalSkipped(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()
	require.NoError(t, s.Put(ctx, mover.JobResult{
		Job: mover.Job{ID: "j1"}, Status: mover.StatusSkipped,
	}))

	got, err := s.Claim(ctx, "j1", "worker-A", 300, time.Now)
	require.NoError(t, err)
	assert.False(t, got, "Skipped jobs are off-limits — same as Succeeded")
}

func TestMemory_Claim_AllowsRetryAfterFailed(t *testing.T) {
	// Failed is NOT terminal-resumable — retries from scratch are
	// expected, including reclaim by a fresh worker pod.
	s := NewMemory()
	ctx := context.Background()
	require.NoError(t, s.Put(ctx, mover.JobResult{
		Job: mover.Job{ID: "j1"}, Status: mover.StatusFailed,
	}))

	got, err := s.Claim(ctx, "j1", "worker-A", 300, time.Now)
	require.NoError(t, err)
	assert.True(t, got, "Failed jobs are reclaimable for retry")
}

func TestMemory_Claim_ValidatesArgs(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()

	_, err := s.Claim(ctx, "", "worker-A", 300, time.Now)
	assert.Error(t, err, "empty id is invalid")

	_, err = s.Claim(ctx, "j1", "", 300, time.Now)
	assert.Error(t, err, "empty workerID is invalid")

	_, err = s.Claim(ctx, "j1", "worker-A", 0, time.Now)
	assert.Error(t, err, "non-positive lease is invalid")

	_, err = s.Claim(ctx, "j1", "worker-A", -1, time.Now)
	assert.Error(t, err)
}

func TestMemory_Claim_ConcurrentClaimsHaveOneWinner(t *testing.T) {
	// Property test: under heavy concurrent claims for the same
	// jobID, exactly one worker observes claimed=true.
	s := NewMemory()
	const N = 20
	results := make([]bool, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			workerID := "worker-" + string(rune('A'+i))
			got, err := s.Claim(context.Background(), "j1", workerID, 300, time.Now)
			require.NoError(t, err)
			results[i] = got
		}(i)
	}
	wg.Wait()

	winners := 0
	for _, r := range results {
		if r {
			winners++
		}
	}
	assert.Equal(t, 1, winners, "exactly one worker must win the claim")
}

// jobsForManifest builds dummy mover.Job records for manifest tests.
// We only care about Job.ID for these tests, but the schema now
// stores the full Job, so we round-trip a non-trivial shape to make
// sure JSON marshalling preserves fields.
func jobsForManifest(ids ...string) []mover.Job {
	out := make([]mover.Job, len(ids))
	for i, id := range ids {
		out[i] = mover.Job{
			ID:          id,
			Source:      mover.ImageRef{Registry: "src", Repository: "team/" + id, Reference: "v1"},
			Dest:        mover.ImageRef{Registry: "111.dkr.ecr.us-west-2.amazonaws.com", Repository: "team/" + id, Reference: "v1"},
			DestAccount: "111111111111",
			DestRegion:  "us-west-2",
		}
	}
	return out
}

func jobIDs(jobs []mover.Job) []string {
	out := make([]string, len(jobs))
	for i, j := range jobs {
		out[i] = j.ID
	}
	return out
}

func TestMemory_Manifest_PutGet(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()

	require.NoError(t, s.PutManifest(ctx, "run-1", jobsForManifest("a", "b", "c")))
	got, err := s.GetManifest(ctx, "run-1")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a", "b", "c"}, jobIDs(got))
	// Spot-check that non-ID fields survive the round trip.
	assert.Equal(t, "111111111111", got[0].DestAccount)
}

func TestMemory_Manifest_OverwritesOnRePlan(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()

	require.NoError(t, s.PutManifest(ctx, "run-1", jobsForManifest("a", "b")))
	require.NoError(t, s.PutManifest(ctx, "run-1", jobsForManifest("c", "d", "e")))

	got, err := s.GetManifest(ctx, "run-1")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"c", "d", "e"}, jobIDs(got),
		"second PutManifest overwrites the first")
}

func TestMemory_Manifest_DefensiveCopy(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()
	in := jobsForManifest("a", "b")
	require.NoError(t, s.PutManifest(ctx, "run-1", in))
	in[0].ID = "MUTATED"

	got, err := s.GetManifest(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, jobIDs(got), "store must defensively copy on Put")

	got[1].ID = "MUTATED"
	got2, _ := s.GetManifest(ctx, "run-1")
	assert.Equal(t, []string{"a", "b"}, jobIDs(got2), "store must defensively copy on Get")
}

func TestMemory_Manifest_ErrNotFound(t *testing.T) {
	s := NewMemory()
	_, err := s.GetManifest(context.Background(), "nope")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestMemory_Manifest_ValidatesArgs(t *testing.T) {
	s := NewMemory()
	ctx := context.Background()

	assert.Error(t, s.PutManifest(ctx, "", jobsForManifest("a")))
	_, err := s.GetManifest(ctx, "")
	assert.Error(t, err)
}

func TestMemory_ConcurrentAccess(t *testing.T) {
	// Smoke test under -race: many goroutines hammer Put/Get/List concurrently.
	s := NewMemory()
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_ = s.Put(ctx, mover.JobResult{Job: mover.Job{ID: "k"}, AttemptNum: j})
				_, _ = s.Get(ctx, "k")
				_, _ = s.List(ctx)
			}
		}(i)
	}
	wg.Wait()
}
