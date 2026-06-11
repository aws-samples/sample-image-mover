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

package plan

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover/filter"
)

func TestWriteCSV_HeaderAndRows(t *testing.T) {
	src := newFakeSource()
	src.addRepo("team-payments/api", "v1")
	src.addRepo("vendor/thing", "latest")

	names, err := filter.RepoGlob([]string{"team-*/*"}, nil)
	require.NoError(t, err)

	p, err := Generate(context.Background(), src, fakeRouter{}, Options{
		SourceRegistry: "src.example.com",
		NamesFilter:    filter.NewChain(names),
	})
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, WriteCSV(&buf, p))

	rows, err := csv.NewReader(&buf).ReadAll()
	require.NoError(t, err)
	require.Equal(t, csvHeader, rows[0])
	require.Len(t, rows, 3) // header + 2 outcomes

	// Find the admitted row — easier than relying on Outcomes ordering.
	var admitted, skipped []string
	for _, r := range rows[1:] {
		switch r[1] {
		case StageAdmitted:
			admitted = r
		case StageNames:
			skipped = r
		}
	}

	require.NotNil(t, admitted)
	assert.NotEmpty(t, admitted[0], "admitted row has job_id")
	assert.Equal(t, "team-payments/api", admitted[2])
	assert.Equal(t, "v1", admitted[3])
	assert.Equal(t, "222222222222", admitted[5])
	assert.Equal(t, "us-east-1", admitted[6])

	require.NotNil(t, skipped)
	assert.Empty(t, skipped[0], "skipped row has no job_id")
	assert.Equal(t, "vendor/thing", skipped[2])
	assert.Contains(t, skipped[8], "include")
}

func TestWriteJSON_StatsAndJobs(t *testing.T) {
	src := newFakeSource()
	src.addRepo("infra/golang", "1.22")
	src.addRepo("vendor/thing", "latest")

	names, err := filter.RepoGlob([]string{"infra/*"}, nil)
	require.NoError(t, err)
	p, err := Generate(context.Background(), src, fakeRouter{}, Options{
		SourceRegistry: "src.example.com",
		NamesFilter:    filter.NewChain(names),
	})
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, WriteJSON(&buf, p))

	var got jsonArtifact
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))

	require.Len(t, got.Jobs, 1)
	assert.Equal(t, "infra/golang", got.Jobs[0].Source.Repository)
	assert.Equal(t, "1.22", got.Jobs[0].Dest.Reference)
	assert.NotEmpty(t, got.Jobs[0].ID)

	require.Len(t, got.Skips, 1)
	assert.Equal(t, StageNames, got.Skips[0].Stage)
	assert.Equal(t, "vendor/thing", got.Skips[0].Repository)

	assert.Equal(t, 2, got.Stats.RepositoriesScanned)
	assert.Equal(t, 1, got.Stats.SkippedAtNames)
}

func TestWriteJSON_IsIndented(t *testing.T) {
	p := &Plan{}
	var buf bytes.Buffer
	require.NoError(t, WriteJSON(&buf, p))
	// Indented output starts with "{\n  " — picky but cheap to verify.
	assert.True(t, strings.HasPrefix(buf.String(), "{\n  "), "want indented JSON, got %q", buf.String())
}

func TestWriteCSV_NilPlan(t *testing.T) {
	require.Error(t, WriteCSV(&bytes.Buffer{}, nil))
}
