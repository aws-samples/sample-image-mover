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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
)

// fakeDDB is an in-memory stand-in for the DynamoDB client. It exists only to
// exercise the marshalling and batch-chunking logic of the Store. Using a
// fake (rather than DynamoDB Local) keeps tests fast and dependency-free.
type fakeDDB struct {
	mu    sync.Mutex
	items map[string]map[string]ddbtypes.AttributeValue
	// failNext can be set per-method to inject a one-shot error.
	failNextPut, failNextGet, failNextBatch, failNextScan, failNextUpdate error
}

func newFakeDDB() *fakeDDB {
	return &fakeDDB{items: make(map[string]map[string]ddbtypes.AttributeValue)}
}

func (f *fakeDDB) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextPut != nil {
		err := f.failNextPut
		f.failNextPut = nil
		return nil, err
	}
	idAV := in.Item["id"].(*ddbtypes.AttributeValueMemberS)
	f.items[idAV.Value] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

func (f *fakeDDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextGet != nil {
		err := f.failNextGet
		f.failNextGet = nil
		return nil, err
	}
	id := in.Key["id"].(*ddbtypes.AttributeValueMemberS).Value
	if item, ok := f.items[id]; ok {
		return &dynamodb.GetItemOutput{Item: item}, nil
	}
	return &dynamodb.GetItemOutput{}, nil
}

func (f *fakeDDB) BatchGetItem(_ context.Context, in *dynamodb.BatchGetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextBatch != nil {
		err := f.failNextBatch
		f.failNextBatch = nil
		return nil, err
	}
	resp := &dynamodb.BatchGetItemOutput{Responses: make(map[string][]map[string]ddbtypes.AttributeValue)}
	for table, ka := range in.RequestItems {
		var found []map[string]ddbtypes.AttributeValue
		for _, key := range ka.Keys {
			id := key["id"].(*ddbtypes.AttributeValueMemberS).Value
			if item, ok := f.items[id]; ok {
				found = append(found, item)
			}
		}
		resp.Responses[table] = found
	}
	return resp, nil
}

func (f *fakeDDB) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextScan != nil {
		err := f.failNextScan
		f.failNextScan = nil
		return nil, err
	}
	out := make([]map[string]ddbtypes.AttributeValue, 0, len(f.items))
	// We model the exact FilterExpression Store.List emits: skip rows
	// where kind == "manifest". Anything more general is out of scope.
	skipManifest := false
	if in != nil && in.FilterExpression != nil {
		if v, ok := in.ExpressionAttributeValues[":manifest"].(*ddbtypes.AttributeValueMemberS); ok && v.Value == "manifest" {
			skipManifest = true
		}
	}
	for _, item := range f.items {
		if skipManifest {
			if k, ok := item["kind"].(*ddbtypes.AttributeValueMemberS); ok && k.Value == "manifest" {
				continue
			}
		}
		out = append(out, item)
	}
	return &dynamodb.ScanOutput{Items: out}, nil
}

// UpdateItem is the only DDB op the fake implements with real
// semantics — Claim depends on the ConditionExpression rejecting
// when another worker still holds the lease, and tests need to
// observe both branches. We special-case the exact shape Claim
// emits in dynamodb.go (status-aware lease check) rather than
// implementing a general DDB expression evaluator.
func (f *fakeDDB) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextUpdate != nil {
		err := f.failNextUpdate
		f.failNextUpdate = nil
		return nil, err
	}
	id := in.Key["id"].(*ddbtypes.AttributeValueMemberS).Value
	item := f.items[id]
	if item == nil {
		item = map[string]ddbtypes.AttributeValue{
			"id": &ddbtypes.AttributeValueMemberS{Value: id},
		}
	}

	// Evaluate the condition. The Claim ConditionExpression has two
	// halves; both must pass.
	if in.ConditionExpression != nil {
		cutoffStr := in.ExpressionAttributeValues[":cutoff"].(*ddbtypes.AttributeValueMemberN).Value
		var cutoff int64
		_, _ = fmt.Sscanf(cutoffStr, "%d", &cutoff)
		// (a) no active claim
		claimable := false
		if cb, ok := item["claimed_by"]; !ok {
			claimable = true
		} else if s, ok := cb.(*ddbtypes.AttributeValueMemberS); ok && s.Value == "" {
			claimable = true
		} else if ca, ok := item["claimed_at"]; ok {
			n := ca.(*ddbtypes.AttributeValueMemberN).Value
			var at int64
			_, _ = fmt.Sscanf(n, "%d", &at)
			if at < cutoff {
				claimable = true
			}
		}
		// (b) status not terminal
		statusOK := true
		if st, ok := item["status"]; ok {
			if s, sok := st.(*ddbtypes.AttributeValueMemberS); sok {
				if s.Value == string(mover.StatusSucceeded) || s.Value == string(mover.StatusSkipped) {
					statusOK = false
				}
			}
		}
		if !claimable || !statusOK {
			return nil, &ddbtypes.ConditionalCheckFailedException{}
		}
	}

	// Apply the SET clause from Claim. We only need to interpret the
	// exact expression Claim emits; parsing arbitrary DDB syntax is
	// out of scope.
	item["claimed_by"] = in.ExpressionAttributeValues[":worker"]
	item["claimed_at"] = in.ExpressionAttributeValues[":now"]
	item["status"] = in.ExpressionAttributeValues[":inprogress"]
	f.items[id] = item
	return &dynamodb.UpdateItemOutput{}, nil
}

func TestDynamoDB_PutGet_Roundtrip(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "image-mover-state")
	require.NoError(t, err)

	jr := mover.JobResult{
		Job: mover.Job{
			ID:          "job-abc",
			Source:      mover.ImageRef{Registry: "src.example.com", Repository: "team/api", Reference: "sha256:deadbeef"},
			Dest:        mover.ImageRef{Registry: "111.dkr.ecr.us-west-2.amazonaws.com", Repository: "team/api", Reference: "v1"},
			DestAccount: "111111111111",
			DestRegion:  "us-west-2",
			Filters:     []string{"repo_glob", "max_age"},
		},
		Status:           mover.StatusSucceeded,
		Bytes:            42 * 1024 * 1024,
		Duration:         3 * time.Second,
		AttemptNum:       2,
		ReferrersFound:   1,
		ReferrersCopied:  1,
		ReferrersSkipped: 0,
		ReferrersFailed:  0,
	}
	require.NoError(t, s.Put(context.Background(), jr))

	got, err := s.Get(context.Background(), "job-abc")
	require.NoError(t, err)
	assert.Equal(t, jr.Job.ID, got.Job.ID)
	assert.Equal(t, jr.Job.Source, got.Job.Source)
	assert.Equal(t, jr.Job.Dest, got.Job.Dest)
	assert.Equal(t, jr.Job.DestAccount, got.Job.DestAccount)
	assert.Equal(t, jr.Job.Filters, got.Job.Filters)
	assert.Equal(t, jr.Status, got.Status)
	assert.Equal(t, jr.Bytes, got.Bytes)
	assert.Equal(t, jr.Duration, got.Duration)
	assert.Equal(t, jr.AttemptNum, got.AttemptNum)
	assert.Equal(t, jr.ReferrersCopied, got.ReferrersCopied)
}

func TestDynamoDB_PutErrPreserved(t *testing.T) {
	fdb := newFakeDDB()
	s, _ := NewDynamoDB(fdb, "t")

	original := errors.New("something went wrong")
	require.NoError(t, s.Put(context.Background(), mover.JobResult{
		Job: mover.Job{ID: "x"}, Status: mover.StatusFailed, Err: original,
	}))

	got, err := s.Get(context.Background(), "x")
	require.NoError(t, err)
	require.Error(t, got.Err)
	assert.Equal(t, original.Error(), got.Err.Error())
}

func TestDynamoDB_GetMissing(t *testing.T) {
	fdb := newFakeDDB()
	s, _ := NewDynamoDB(fdb, "t")
	_, err := s.Get(context.Background(), "missing")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestDynamoDB_GetMany(t *testing.T) {
	fdb := newFakeDDB()
	s, _ := NewDynamoDB(fdb, "t")

	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, s.Put(context.Background(), mover.JobResult{Job: mover.Job{ID: id}, Status: mover.StatusSucceeded}))
	}

	got, err := s.GetMany(context.Background(), []string{"a", "missing", "c"})
	require.NoError(t, err)
	assert.Len(t, got, 2)
	ids := []string{got[0].Job.ID, got[1].Job.ID}
	assert.ElementsMatch(t, []string{"a", "c"}, ids)
}

func TestDynamoDB_GetMany_ChunksOver100(t *testing.T) {
	fdb := newFakeDDB()
	s, _ := NewDynamoDB(fdb, "t")

	// Insert 250 items.
	ids := make([]string, 250)
	for i := range ids {
		ids[i] = string(rune('A')) + string(rune('A')) + string(rune('A')) + "-" + string(rune(i))
		require.NoError(t, s.Put(context.Background(), mover.JobResult{Job: mover.Job{ID: ids[i]}, Status: mover.StatusSkipped}))
	}

	got, err := s.GetMany(context.Background(), ids)
	require.NoError(t, err)
	assert.Len(t, got, 250, "all 250 items should be retrieved across 3 batches")
}

func TestDynamoDB_List(t *testing.T) {
	fdb := newFakeDDB()
	s, _ := NewDynamoDB(fdb, "t")
	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, s.Put(context.Background(), mover.JobResult{Job: mover.Job{ID: id}, Status: mover.StatusSucceeded}))
	}
	got, err := s.List(context.Background())
	require.NoError(t, err)
	assert.Len(t, got, 3)
}

func TestDynamoDB_PutEmptyID(t *testing.T) {
	fdb := newFakeDDB()
	s, _ := NewDynamoDB(fdb, "t")
	err := s.Put(context.Background(), mover.JobResult{})
	require.Error(t, err)
}

func TestDynamoDB_PutPropagatesError(t *testing.T) {
	fdb := newFakeDDB()
	fdb.failNextPut = errors.New("ProvisionedThroughputExceededException")
	s, _ := NewDynamoDB(fdb, "t")
	err := s.Put(context.Background(), mover.JobResult{Job: mover.Job{ID: "x"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PutItem")
}

func TestDynamoDB_NewRequiresClientAndTable(t *testing.T) {
	_, err := NewDynamoDB(nil, "t")
	require.Error(t, err)
	_, err = NewDynamoDB(&fakeDDB{}, "")
	require.Error(t, err)
}

func TestDynamoDB_Claim_FirstClaimWins(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)

	now, _ := fakeClock(time.Unix(1_000_000_000, 0))

	got, err := s.Claim(context.Background(), "j1", "worker-A", 300, now)
	require.NoError(t, err)
	assert.True(t, got)

	got, err = s.Claim(context.Background(), "j1", "worker-B", 300, now)
	require.NoError(t, err)
	assert.False(t, got, "B must be denied while A's lease is fresh")
}

func TestDynamoDB_Claim_LeaseExpiry(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)

	now, advance := fakeClock(time.Unix(1_000_000_000, 0))

	got, err := s.Claim(context.Background(), "j1", "worker-A", 300, now)
	require.NoError(t, err)
	assert.True(t, got)

	advance(301 * time.Second)
	got, err = s.Claim(context.Background(), "j1", "worker-B", 300, now)
	require.NoError(t, err)
	assert.True(t, got, "lease expired: B reclaims")
}

func TestDynamoDB_Claim_RejectsTerminal(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, s.Put(ctx, mover.JobResult{
		Job: mover.Job{ID: "j1"}, Status: mover.StatusSucceeded,
	}))

	got, err := s.Claim(ctx, "j1", "worker-A", 300, time.Now)
	require.NoError(t, err)
	assert.False(t, got, "Succeeded jobs are off-limits to claims")
}

func TestDynamoDB_Claim_PropagatesNonConditionErrors(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)

	fdb.failNextUpdate = errors.New("network died")
	_, err = s.Claim(context.Background(), "j1", "worker-A", 300, time.Now)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "network died")
}

func TestDynamoDB_Claim_ValidatesArgs(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)
	ctx := context.Background()

	_, err = s.Claim(ctx, "", "w", 300, time.Now)
	assert.Error(t, err)
	_, err = s.Claim(ctx, "j", "", 300, time.Now)
	assert.Error(t, err)
	_, err = s.Claim(ctx, "j", "w", 0, time.Now)
	assert.Error(t, err)
}

func TestDynamoDB_Manifest_PutGet(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, s.PutManifest(ctx, "run-1", jobsForManifest("a", "b", "c")))
	got, err := s.GetManifest(ctx, "run-1")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a", "b", "c"}, jobIDs(got))
	// Round-trip preserves non-ID fields.
	assert.Equal(t, "111111111111", got[0].DestAccount)
}

func TestDynamoDB_Manifest_NotFoundReturnsErrNotFound(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)

	_, err = s.GetManifest(context.Background(), "nope")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestDynamoDB_Manifest_RejectsEmptyArgs(t *testing.T) {
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)
	ctx := context.Background()

	assert.Error(t, s.PutManifest(ctx, "", jobsForManifest("a")))
	assert.Error(t, s.PutManifest(ctx, "run-1", nil))
	assert.Error(t, s.PutManifest(ctx, "run-1", []mover.Job{}))

	_, err = s.GetManifest(ctx, "")
	assert.Error(t, err)
}

func TestDynamoDB_Manifest_DoesNotLeakIntoList(t *testing.T) {
	// List should return only JobResult rows, not manifest scaffolding.
	fdb := newFakeDDB()
	s, err := NewDynamoDB(fdb, "t")
	require.NoError(t, err)
	ctx := context.Background()

	// Put one real JobResult plus one manifest.
	require.NoError(t, s.Put(ctx, mover.JobResult{
		Job: mover.Job{ID: "real-job"}, Status: mover.StatusSucceeded,
	}))
	require.NoError(t, s.PutManifest(ctx, "run-1", jobsForManifest("a", "b")))

	got, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1, "List must filter out manifest rows")
	assert.Equal(t, "real-job", got[0].Job.ID)
}

func TestDBItem_RoundtripPreservesEverything(t *testing.T) {
	// Direct test of the marshal/unmarshal helpers: catches any tag drift
	// (e.g. forgetting to add a `dynamodbav:` tag for a new field).
	jr := mover.JobResult{
		Job:        mover.Job{ID: "x", Source: mover.ImageRef{Registry: "r", Repository: "p", Reference: "v1"}},
		Status:     mover.StatusInProgress,
		Bytes:      99,
		Duration:   123 * time.Millisecond,
		AttemptNum: 7,
	}
	item := toDBItem(jr)

	av, err := attributevalue.MarshalMap(item)
	require.NoError(t, err)

	var roundtrip dbItem
	require.NoError(t, attributevalue.UnmarshalMap(av, &roundtrip))
	got := fromDBItem(roundtrip)

	assert.Equal(t, jr.Job.ID, got.Job.ID)
	assert.Equal(t, jr.Job.Source, got.Job.Source)
	assert.Equal(t, jr.Status, got.Status)
	assert.Equal(t, jr.Bytes, got.Bytes)
	assert.Equal(t, jr.Duration, got.Duration)
	assert.Equal(t, jr.AttemptNum, got.AttemptNum)
}
