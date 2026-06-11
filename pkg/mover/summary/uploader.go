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

package summary

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jicowan/image-mover/pkg/mover"
)

// S3API is the subset of *s3.Client the uploader uses. Defining the interface
// lets tests substitute a fake without standing up a real S3 endpoint.
type S3API interface {
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// Uploader writes the per-run summary artifacts (CSV + JSON) to S3.
type Uploader struct {
	client S3API
	bucket string
}

// NewUploader returns an Uploader writing into the given bucket. Both args
// must be non-empty/non-nil; production callers build the s3.Client from the
// pod's AWS credentials chain.
func NewUploader(client S3API, bucket string) (*Uploader, error) {
	if client == nil {
		return nil, errors.New("summary: S3 client is nil")
	}
	if bucket == "" {
		return nil, errors.New("summary: bucket is empty")
	}
	return &Uploader{client: client, bucket: bucket}, nil
}

// UploadResult is what Upload returns: the s3:// URL of the JSON artifact
// (which the controller writes into status.summaryArtifactURL) plus the CSV
// URL for completeness. We expose the JSON URL because dashboards and CI
// checks parse JSON; the CSV is the human-readable companion.
type UploadResult struct {
	JSONURL string
	CSVURL  string
}

// Upload writes both the CSV and JSON artifact to S3 and returns their URLs.
// The keys are derived from migrationID via FormatPrefix.
func (u *Uploader) Upload(ctx context.Context, migrationID string, results []mover.JobResult) (UploadResult, error) {
	if migrationID == "" {
		return UploadResult{}, errors.New("summary: migrationID is empty")
	}
	prefix := FormatPrefix(migrationID)

	jsonKey := prefix + "/summary.json"
	csvKey := prefix + "/summary.csv"

	var jsonBuf bytes.Buffer
	if err := WriteJSON(&jsonBuf, migrationID, results); err != nil {
		return UploadResult{}, fmt.Errorf("summary: build JSON: %w", err)
	}
	var csvBuf bytes.Buffer
	if err := WriteCSV(&csvBuf, results); err != nil {
		return UploadResult{}, fmt.Errorf("summary: build CSV: %w", err)
	}

	if err := u.put(ctx, jsonKey, jsonBuf.Bytes(), "application/json"); err != nil {
		return UploadResult{}, err
	}
	if err := u.put(ctx, csvKey, csvBuf.Bytes(), "text/csv"); err != nil {
		return UploadResult{}, err
	}

	return UploadResult{
		JSONURL: u.urlFor(jsonKey),
		CSVURL:  u.urlFor(csvKey),
	}, nil
}

func (u *Uploader) put(ctx context.Context, key string, body []byte, contentType string) error {
	_, err := u.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(u.bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(body),
		ContentType: aws.String(contentType),
	})
	if err != nil {
		return fmt.Errorf("summary: PutObject %s: %w", key, err)
	}
	return nil
}

func (u *Uploader) urlFor(key string) string {
	return fmt.Sprintf("s3://%s/%s", u.bucket, key)
}
