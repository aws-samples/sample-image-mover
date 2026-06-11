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
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/jicowan/image-mover/pkg/mover"
)

// DDBClient is the subset of the DynamoDB client API the Store uses.
//
// Defining a tight interface lets tests substitute a fake without depending
// on a real AWS endpoint or DynamoDB Local. The methods listed here are the
// only ones any Store method calls.
type DDBClient interface {
	PutItem(ctx context.Context, params *dynamodb.PutItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	GetItem(ctx context.Context, params *dynamodb.GetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	BatchGetItem(ctx context.Context, params *dynamodb.BatchGetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error)
	Scan(ctx context.Context, params *dynamodb.ScanInput, optFns ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
	UpdateItem(ctx context.Context, params *dynamodb.UpdateItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
}

// DynamoDB is the production Store backed by a single-table DynamoDB schema.
//
// Schema: a single string partition key `id` (the deterministic Job.ID hash).
// The table is shared across products and across migration runs — cross-
// product idempotency is a feature, not a bug. List() is implemented as a
// table Scan and should be used sparingly; the reconciler's hot path uses
// GetMany (BatchGetItem) instead.
type DynamoDB struct {
	client    DDBClient
	tableName string
}

// NewDynamoDB returns a Store backed by the given DynamoDB client + table.
func NewDynamoDB(client DDBClient, tableName string) (*DynamoDB, error) {
	if client == nil {
		return nil, errors.New("state: DDBClient is nil")
	}
	if tableName == "" {
		return nil, errors.New("state: DynamoDB table name is empty")
	}
	return &DynamoDB{client: client, tableName: tableName}, nil
}

// dbItem is the DynamoDB-shaped form of JobResult. We don't marshal mover.Job
// directly because (a) Job has nested ImageRef structs and we want flat
// AttributeValues for cheaper scans, and (b) errors aren't natively marshalable.
type dbItem struct {
	ID               string   `dynamodbav:"id"`
	Status           string   `dynamodbav:"status"`
	SourceRegistry   string   `dynamodbav:"src_registry"`
	SourceRepository string   `dynamodbav:"src_repo"`
	SourceReference  string   `dynamodbav:"src_ref"`
	DestRegistry     string   `dynamodbav:"dst_registry"`
	DestRepository   string   `dynamodbav:"dst_repo"`
	DestReference    string   `dynamodbav:"dst_ref"`
	DestAccount      string   `dynamodbav:"dst_account"`
	DestRegion       string   `dynamodbav:"dst_region"`
	Filters          []string `dynamodbav:"filters,omitempty"`
	Bytes            int64    `dynamodbav:"bytes"`
	DurationNanos    int64    `dynamodbav:"duration_ns"`
	AttemptNum       int      `dynamodbav:"attempt"`
	ErrMsg           string   `dynamodbav:"err,omitempty"`
	ReferrersFound   int      `dynamodbav:"refs_found,omitempty"`
	ReferrersCopied  int      `dynamodbav:"refs_copied,omitempty"`
	ReferrersSkipped int      `dynamodbav:"refs_skipped,omitempty"`
	ReferrersFailed  int      `dynamodbav:"refs_failed,omitempty"`
	UpdatedAt        int64    `dynamodbav:"updated_at"`
}

func toDBItem(jr mover.JobResult) dbItem {
	item := dbItem{
		ID:               jr.Job.ID,
		Status:           string(jr.Status),
		SourceRegistry:   jr.Job.Source.Registry,
		SourceRepository: jr.Job.Source.Repository,
		SourceReference:  jr.Job.Source.Reference,
		DestRegistry:     jr.Job.Dest.Registry,
		DestRepository:   jr.Job.Dest.Repository,
		DestReference:    jr.Job.Dest.Reference,
		DestAccount:      jr.Job.DestAccount,
		DestRegion:       jr.Job.DestRegion,
		Filters:          jr.Job.Filters,
		Bytes:            jr.Bytes,
		DurationNanos:    int64(jr.Duration),
		AttemptNum:       jr.AttemptNum,
		ReferrersFound:   jr.ReferrersFound,
		ReferrersCopied:  jr.ReferrersCopied,
		ReferrersSkipped: jr.ReferrersSkipped,
		ReferrersFailed:  jr.ReferrersFailed,
		UpdatedAt:        time.Now().Unix(),
	}
	if jr.Err != nil {
		item.ErrMsg = jr.Err.Error()
	}
	return item
}

func fromDBItem(item dbItem) mover.JobResult {
	jr := mover.JobResult{
		Job: mover.Job{
			ID:          item.ID,
			Source:      mover.ImageRef{Registry: item.SourceRegistry, Repository: item.SourceRepository, Reference: item.SourceReference},
			Dest:        mover.ImageRef{Registry: item.DestRegistry, Repository: item.DestRepository, Reference: item.DestReference},
			DestAccount: item.DestAccount,
			DestRegion:  item.DestRegion,
			Filters:     item.Filters,
		},
		Status:           mover.Status(item.Status),
		Bytes:            item.Bytes,
		Duration:         time.Duration(item.DurationNanos),
		AttemptNum:       item.AttemptNum,
		ReferrersFound:   item.ReferrersFound,
		ReferrersCopied:  item.ReferrersCopied,
		ReferrersSkipped: item.ReferrersSkipped,
		ReferrersFailed:  item.ReferrersFailed,
	}
	if item.UpdatedAt > 0 {
		jr.UpdatedAt = time.Unix(item.UpdatedAt, 0).UTC()
	}
	if item.ErrMsg != "" {
		jr.Err = errors.New(item.ErrMsg)
	}
	return jr
}

// Put implements Store.
func (s *DynamoDB) Put(ctx context.Context, jr mover.JobResult) error {
	if jr.Job.ID == "" {
		return errors.New("state: JobResult has empty Job.ID")
	}
	av, err := attributevalue.MarshalMap(toDBItem(jr))
	if err != nil {
		return fmt.Errorf("state: marshal item: %w", err)
	}
	_, err = s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item:      av,
	})
	if err != nil {
		return fmt.Errorf("state: PutItem: %w", err)
	}
	return nil
}

// Get implements Store.
func (s *DynamoDB) Get(ctx context.Context, id string) (mover.JobResult, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.tableName),
		Key:       map[string]ddbtypes.AttributeValue{"id": &ddbtypes.AttributeValueMemberS{Value: id}},
	})
	if err != nil {
		return mover.JobResult{}, fmt.Errorf("state: GetItem: %w", err)
	}
	if len(out.Item) == 0 {
		return mover.JobResult{}, ErrNotFound
	}
	var item dbItem
	if err := attributevalue.UnmarshalMap(out.Item, &item); err != nil {
		return mover.JobResult{}, fmt.Errorf("state: unmarshal item: %w", err)
	}
	return fromDBItem(item), nil
}

// GetMany implements Store using BatchGetItem. DynamoDB caps a single batch at
// 100 items per table — we chunk transparently. UnprocessedKeys are retried
// once before giving up; persistent throttling is the caller's problem to
// surface (the reconciler tolerates a transient state read failure as
// "snapshot stale, retry next tick").
func (s *DynamoDB) GetMany(ctx context.Context, ids []string) ([]mover.JobResult, error) {
	const batchSize = 100
	out := make([]mover.JobResult, 0, len(ids))

	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]

		keys := make([]map[string]ddbtypes.AttributeValue, len(chunk))
		for i, id := range chunk {
			keys[i] = map[string]ddbtypes.AttributeValue{"id": &ddbtypes.AttributeValueMemberS{Value: id}}
		}

		batch := map[string]ddbtypes.KeysAndAttributes{
			s.tableName: {Keys: keys},
		}
		for retry := 0; retry < 2; retry++ {
			resp, err := s.client.BatchGetItem(ctx, &dynamodb.BatchGetItemInput{RequestItems: batch})
			if err != nil {
				return nil, fmt.Errorf("state: BatchGetItem: %w", err)
			}
			if items, ok := resp.Responses[s.tableName]; ok {
				for _, raw := range items {
					var item dbItem
					if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
						return nil, fmt.Errorf("state: unmarshal item: %w", err)
					}
					out = append(out, fromDBItem(item))
				}
			}
			if len(resp.UnprocessedKeys) == 0 {
				break
			}
			batch = resp.UnprocessedKeys
		}
	}
	return out, nil
}

// Claim implements Store via a single ConditionExpression-guarded
// UpdateItem (PRD docs/04-prd-scale-out.md §6.6). Atomic: DynamoDB
// either fulfills the condition and applies the update, or rejects
// with ConditionalCheckFailedException — never partially.
//
// The condition is "no active claim AND not already terminal":
//
//   - claimed_by attribute_not_exists OR claimed_by = empty string
//     (first claim, or a row that has a JobResult but no claim yet)
//   - OR claimed_at < now - leaseSeconds (prior claim's lease expired)
//   - AND status NOT IN (Succeeded, Skipped) — terminal-resumable
//     rows are off-limits.
//
// On success, sets claimed_by, claimed_at, and status="InProgress".
func (s *DynamoDB) Claim(ctx context.Context, id, workerID string, leaseSeconds int, now func() time.Time) (bool, error) {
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
	t := now().Unix()
	cutoff := t - int64(leaseSeconds)

	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]ddbtypes.AttributeValue{
			"id": &ddbtypes.AttributeValueMemberS{Value: id},
		},
		UpdateExpression: aws.String(
			"SET claimed_by = :worker, claimed_at = :now, #st = :inprogress",
		),
		// `status` is a DynamoDB reserved word; alias via ExpressionAttributeNames.
		ExpressionAttributeNames: map[string]string{
			"#st": "status",
		},
		ConditionExpression: aws.String(
			// Two ways the row may be claimable:
			//   (a) no active claim:
			//        claimed_by attribute_not_exists OR claimed_by = ""
			//        OR claimed_at < cutoff (lease expired)
			//   (b) AND status is not terminal-resumable.
			"(attribute_not_exists(claimed_by) OR claimed_by = :empty OR claimed_at < :cutoff) " +
				"AND (attribute_not_exists(#st) OR (#st <> :succeeded AND #st <> :skipped))",
		),
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
			":worker":     &ddbtypes.AttributeValueMemberS{Value: workerID},
			":now":        &ddbtypes.AttributeValueMemberN{Value: fmt.Sprintf("%d", t)},
			":empty":      &ddbtypes.AttributeValueMemberS{Value: ""},
			":cutoff":     &ddbtypes.AttributeValueMemberN{Value: fmt.Sprintf("%d", cutoff)},
			":inprogress": &ddbtypes.AttributeValueMemberS{Value: "InProgress"},
			":succeeded":  &ddbtypes.AttributeValueMemberS{Value: string(mover.StatusSucceeded)},
			":skipped":    &ddbtypes.AttributeValueMemberS{Value: string(mover.StatusSkipped)},
		},
	})
	if err != nil {
		// ConditionalCheckFailedException means another worker holds
		// the lease (or the row is terminal). That's not an error in
		// the Go sense — it's a normal "no claim today" outcome.
		var ccfe *ddbtypes.ConditionalCheckFailedException
		if errors.As(err, &ccfe) {
			return false, nil
		}
		return false, fmt.Errorf("state: UpdateItem (claim): %w", err)
	}
	return true, nil
}

// List implements Store via a full table Scan. It exists for diagnostics and
// for tests that need to enumerate items; production hot paths must use
// GetMany. Pagination is handled here so callers see the whole table.
//
// Manifest rows (kind="manifest") are filtered out — they're scaffolding,
// not migration results, and would confuse callers expecting JobResults.
func (s *DynamoDB) List(ctx context.Context) ([]mover.JobResult, error) {
	var out []mover.JobResult
	var lastKey map[string]ddbtypes.AttributeValue
	for {
		resp, err := s.client.Scan(ctx, &dynamodb.ScanInput{
			TableName:         aws.String(s.tableName),
			ExclusiveStartKey: lastKey,
			FilterExpression: aws.String(
				"attribute_not_exists(kind) OR kind <> :manifest",
			),
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
				":manifest": &ddbtypes.AttributeValueMemberS{Value: "manifest"},
			},
		})
		if err != nil {
			return nil, fmt.Errorf("state: Scan: %w", err)
		}
		for _, raw := range resp.Items {
			var item dbItem
			if err := attributevalue.UnmarshalMap(raw, &item); err != nil {
				return nil, fmt.Errorf("state: unmarshal item: %w", err)
			}
			out = append(out, fromDBItem(item))
		}
		if len(resp.LastEvaluatedKey) == 0 {
			break
		}
		lastKey = resp.LastEvaluatedKey
	}
	return out, nil
}

// PutManifest implements Store.
//
// Manifest rows are stored with a separate PK shape (manifest:<migrationID>)
// and a `kind` attribute set to "manifest" so List filters them out. The
// Jobs themselves are JSON-marshaled and stored in the `jobs_json` binary
// attribute. DDB caps a single item at 400 KB; for typical 200-byte-per-Job
// JSON encodings that's about 2,000 jobs per row before chunking is
// required. Chunking is a v1.x follow-up (PRD §9.1); for now PutManifest
// returns an error if the encoded payload exceeds the cap.
//
// Idempotent: a second PutManifest for the same migrationID overwrites the
// prior list. This is what makes a re-plan after pause/unpause cheap.
func (s *DynamoDB) PutManifest(ctx context.Context, migrationID string, jobs []mover.Job) error {
	if migrationID == "" {
		return errors.New("state: PutManifest called with empty migrationID")
	}
	if len(jobs) == 0 {
		return errors.New("state: PutManifest called with empty jobs")
	}
	encoded, err := json.Marshal(jobs)
	if err != nil {
		return fmt.Errorf("state: marshal jobs for manifest: %w", err)
	}
	const ddbItemSizeCap = 400 * 1024
	if len(encoded) > ddbItemSizeCap {
		return fmt.Errorf(
			"state: manifest payload is %d bytes for %d jobs — exceeds the 400 KB DDB item cap; chunking is a v1.x ask (PRD §9.1)",
			len(encoded), len(jobs))
	}
	item := map[string]ddbtypes.AttributeValue{
		"id":           &ddbtypes.AttributeValueMemberS{Value: manifestPK(migrationID)},
		"kind":         &ddbtypes.AttributeValueMemberS{Value: "manifest"},
		"migration_id": &ddbtypes.AttributeValueMemberS{Value: migrationID},
		"jobs_json":    &ddbtypes.AttributeValueMemberB{Value: encoded},
		"updated_at":   &ddbtypes.AttributeValueMemberN{Value: fmt.Sprintf("%d", time.Now().Unix())},
	}
	if _, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item:      item,
	}); err != nil {
		return fmt.Errorf("state: PutItem (manifest): %w", err)
	}
	return nil
}

// GetManifest implements Store.
func (s *DynamoDB) GetManifest(ctx context.Context, migrationID string) ([]mover.Job, error) {
	if migrationID == "" {
		return nil, errors.New("state: GetManifest called with empty migrationID")
	}
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]ddbtypes.AttributeValue{
			"id": &ddbtypes.AttributeValueMemberS{Value: manifestPK(migrationID)},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("state: GetItem (manifest): %w", err)
	}
	if len(out.Item) == 0 {
		return nil, ErrNotFound
	}
	raw, ok := out.Item["jobs_json"].(*ddbtypes.AttributeValueMemberB)
	if !ok {
		return nil, errors.New("state: manifest row has no jobs_json blob")
	}
	var jobs []mover.Job
	if err := json.Unmarshal(raw.Value, &jobs); err != nil {
		return nil, fmt.Errorf("state: unmarshal jobs_json: %w", err)
	}
	return jobs, nil
}

// manifestPK is the partition key shape for manifest rows. The
// "manifest:" prefix isolates them from JobResult rows, which use the
// content-addressed Job.ID hash directly.
func manifestPK(migrationID string) string {
	return "manifest:" + migrationID
}
