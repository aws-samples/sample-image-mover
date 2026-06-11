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
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
)

func sampleResults() []mover.JobResult {
	return []mover.JobResult{
		{
			Job:        mover.Job{ID: "b", Source: mover.ImageRef{Registry: "src", Repository: "team/api", Reference: "sha256:def"}, Dest: mover.ImageRef{Registry: "dst", Repository: "team/api", Reference: "v2"}, DestAccount: "111", DestRegion: "us-west-2"},
			Status:     mover.StatusSucceeded,
			Bytes:      2048,
			Duration:   3 * time.Second,
			AttemptNum: 1,
		},
		{
			Job:    mover.Job{ID: "a", Source: mover.ImageRef{Registry: "src", Repository: "team/api", Reference: "sha256:abc"}, Dest: mover.ImageRef{Registry: "dst", Repository: "team/api", Reference: "v1"}, DestAccount: "111", DestRegion: "us-west-2"},
			Status: mover.StatusFailed,
			Err:    errors.New("auth denied"),
		},
		{Job: mover.Job{ID: "c"}, Status: mover.StatusSkipped},
	}
}

func TestCompute(t *testing.T) {
	t1 := Compute(sampleResults())
	assert.Equal(t, 3, t1.Total)
	assert.Equal(t, 1, t1.Succeeded)
	assert.Equal(t, 1, t1.Failed)
	assert.Equal(t, 1, t1.Skipped)
}

func TestWriteCSV_HeaderAndOrder(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteCSV(&buf, sampleResults()))

	rows, err := csv.NewReader(&buf).ReadAll()
	require.NoError(t, err)
	assert.Equal(t, csvHeader, rows[0])
	require.Len(t, rows, 4) // header + 3 records

	// Sorted by job_id alphabetically: a, b, c
	assert.Equal(t, "a", rows[1][0])
	assert.Equal(t, "b", rows[2][0])
	assert.Equal(t, "c", rows[3][0])
	assert.Equal(t, "auth denied", rows[1][len(csvHeader)-1], "error column carries the message")
	assert.Equal(t, "Succeeded", rows[2][1])
}

func TestWriteJSON(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteJSON(&buf, "bulk-2026-05", sampleResults()))

	var got jsonArtifact
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	assert.Equal(t, "bulk-2026-05", got.MigrationID)
	assert.Equal(t, 3, got.Totals.Total)
	require.Len(t, got.Jobs, 3)
	assert.Equal(t, "a", got.Jobs[0].ID, "JSON jobs are sorted by id")
	assert.Equal(t, "auth denied", got.Jobs[0].Error)
}

func TestFormatPrefix(t *testing.T) {
	assert.Equal(t, "image-mover/bulk-2026-05", FormatPrefix("bulk-2026-05"))
}

// fakeS3 captures PutObject calls so we can assert payload + content type.
type fakeS3 struct {
	mu    sync.Mutex
	calls []s3Call
	err   error
}

type s3Call struct {
	Bucket, Key, ContentType string
	Body                     []byte
}

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	body, _ := io.ReadAll(in.Body)
	f.calls = append(f.calls, s3Call{
		Bucket:      *in.Bucket,
		Key:         *in.Key,
		ContentType: derefString(in.ContentType),
		Body:        body,
	})
	return &s3.PutObjectOutput{}, nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestUploader_Upload(t *testing.T) {
	fs := &fakeS3{}
	u, err := NewUploader(fs, "platform-image-mover")
	require.NoError(t, err)

	res, err := u.Upload(context.Background(), "bulk-2026-05", sampleResults())
	require.NoError(t, err)
	assert.Equal(t, "s3://platform-image-mover/image-mover/bulk-2026-05/summary.json", res.JSONURL)
	assert.Equal(t, "s3://platform-image-mover/image-mover/bulk-2026-05/summary.csv", res.CSVURL)

	require.Len(t, fs.calls, 2)

	// Validate content types and that each body is non-empty + parses correctly.
	byKey := map[string]s3Call{}
	for _, c := range fs.calls {
		byKey[c.Key] = c
	}

	jsonCall := byKey["image-mover/bulk-2026-05/summary.json"]
	assert.Equal(t, "application/json", jsonCall.ContentType)
	var got jsonArtifact
	require.NoError(t, json.Unmarshal(jsonCall.Body, &got))
	assert.Equal(t, "bulk-2026-05", got.MigrationID)

	csvCall := byKey["image-mover/bulk-2026-05/summary.csv"]
	assert.Equal(t, "text/csv", csvCall.ContentType)
	rows, err := csv.NewReader(bytes.NewReader(csvCall.Body)).ReadAll()
	require.NoError(t, err)
	assert.Equal(t, csvHeader, rows[0])
}

func TestUploader_RequiresArgs(t *testing.T) {
	_, err := NewUploader(nil, "b")
	require.Error(t, err)
	_, err = NewUploader(&fakeS3{}, "")
	require.Error(t, err)
}

func TestUploader_Upload_RejectsEmptyMigrationID(t *testing.T) {
	u, _ := NewUploader(&fakeS3{}, "b")
	_, err := u.Upload(context.Background(), "", nil)
	require.Error(t, err)
}

func TestUploader_PropagatesS3Error(t *testing.T) {
	fs := &fakeS3{err: errors.New("AccessDenied")}
	u, _ := NewUploader(fs, "b")
	_, err := u.Upload(context.Background(), "x", sampleResults())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AccessDenied")
}
