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

package bulkcli

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

func seedStore(t *testing.T) state.Store {
	t.Helper()
	s := state.NewMemory()
	for _, jr := range []mover.JobResult{
		{Job: mover.Job{ID: "a", Source: mover.ImageRef{Repository: "r"}, Dest: mover.ImageRef{Repository: "r", Reference: "v1"}, DestAccount: "111"}, Status: mover.StatusSucceeded, Bytes: 1024, Duration: 2 * time.Second},
		{Job: mover.Job{ID: "b"}, Status: mover.StatusSkipped},
	} {
		require.NoError(t, s.Put(context.Background(), jr))
	}
	return s
}

func TestReport_FullTable_CSV(t *testing.T) {
	store := seedStore(t)

	var buf bytes.Buffer
	err := ReportWithStore(context.Background(), ReportOptions{
		MigrationID: "x",
		StateTable:  "ignored-because-store-injected",
		FullTable:   true,
		Format:      "csv",
	}, store, &buf)
	require.NoError(t, err)

	rows, err := csv.NewReader(&buf).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 3) // header + 2 records
	assert.Equal(t, "a", rows[1][0])
	assert.Equal(t, "Succeeded", rows[1][1])
}

func TestReport_FullTable_JSON(t *testing.T) {
	store := seedStore(t)

	var buf bytes.Buffer
	err := ReportWithStore(context.Background(), ReportOptions{
		MigrationID: "bulk-2026-05",
		StateTable:  "ignored",
		FullTable:   true,
		Format:      "json",
	}, store, &buf)
	require.NoError(t, err)

	var got struct {
		MigrationID string `json:"migration_id"`
		Totals      struct {
			Total int `json:"total"`
		} `json:"totals"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	assert.Equal(t, "bulk-2026-05", got.MigrationID)
	assert.Equal(t, 2, got.Totals.Total)
}

func TestReport_OutDir_WritesArtifacts(t *testing.T) {
	store := seedStore(t)
	dir := t.TempDir()

	err := ReportWithStore(context.Background(), ReportOptions{
		MigrationID: "x",
		StateTable:  "ignored",
		FullTable:   true,
		OutDir:      dir,
	}, store, &bytes.Buffer{})
	require.NoError(t, err)

	for _, name := range []string{"summary.json", "summary.csv"} {
		st, err := os.Stat(filepath.Join(dir, name))
		require.NoError(t, err, "missing %s", name)
		assert.Greater(t, st.Size(), int64(0))
	}
}

func TestReport_RequiresMigrationID(t *testing.T) {
	store := seedStore(t)
	err := ReportWithStore(context.Background(), ReportOptions{
		StateTable: "x",
		FullTable:  true,
	}, store, &bytes.Buffer{})
	require.Error(t, err)
}

func TestReport_BadFormat(t *testing.T) {
	store := seedStore(t)
	err := ReportWithStore(context.Background(), ReportOptions{
		MigrationID: "x",
		StateTable:  "x",
		FullTable:   true,
		Format:      "xml",
	}, store, &bytes.Buffer{})
	require.Error(t, err)
}

func TestReport_NonFullTableTellsUserToUseFullTable(t *testing.T) {
	store := seedStore(t)
	// Note: we don't pass a kubeconfig; selectResults short-circuits with
	// the "use --full-table" error before any API call.
	err := ReportWithStore(context.Background(), ReportOptions{
		MigrationID: "x",
		StateTable:  "x",
		FullTable:   false,
		Kubeconfig:  "", // would attempt default kubeconfig; skip with FullTable
	}, store, &bytes.Buffer{})
	require.Error(t, err)
}
