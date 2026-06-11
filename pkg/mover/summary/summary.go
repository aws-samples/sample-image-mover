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
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"

	"github.com/jicowan/image-mover/pkg/mover"
)

// CSV columns. Frozen — operators, auditors, and downstream pipelines depend
// on this column order.
var csvHeader = []string{
	"job_id",
	"status",
	"source_registry",
	"source_repo",
	"source_ref",
	"dest_registry",
	"dest_repo",
	"dest_ref",
	"dest_account",
	"dest_region",
	"bytes",
	"duration_seconds",
	"attempt",
	"referrers_found",
	"referrers_copied",
	"referrers_skipped",
	"referrers_failed",
	"error",
}

// Totals tallies a list of JobResults by status. The values map cleanly to
// MigrationRunStatus.Totals, so callers can publish the same numbers to the
// CR status and the summary artifact without recomputing.
type Totals struct {
	Total      int `json:"total"`
	Succeeded  int `json:"succeeded"`
	Skipped    int `json:"skipped"`
	Failed     int `json:"failed"`
	InProgress int `json:"in_progress"`
}

// Compute walks results and returns the per-status counters.
func Compute(results []mover.JobResult) Totals {
	t := Totals{Total: len(results)}
	for _, jr := range results {
		switch jr.Status {
		case mover.StatusSucceeded:
			t.Succeeded++
		case mover.StatusSkipped:
			t.Skipped++
		case mover.StatusFailed:
			t.Failed++
		case mover.StatusInProgress:
			t.InProgress++
		}
	}
	return t
}

// WriteCSV writes header + one row per JobResult, sorted by job_id for
// determinism.
func WriteCSV(w io.Writer, results []mover.JobResult) error {
	sorted := append([]mover.JobResult(nil), results...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Job.ID < sorted[j].Job.ID })

	cw := csv.NewWriter(w)
	if err := cw.Write(csvHeader); err != nil {
		return err
	}
	for _, jr := range sorted {
		row := []string{
			jr.Job.ID,
			string(jr.Status),
			jr.Job.Source.Registry, jr.Job.Source.Repository, jr.Job.Source.Reference,
			jr.Job.Dest.Registry, jr.Job.Dest.Repository, jr.Job.Dest.Reference,
			jr.Job.DestAccount, jr.Job.DestRegion,
			strconv.FormatInt(jr.Bytes, 10),
			strconv.FormatFloat(jr.Duration.Seconds(), 'f', 3, 64),
			strconv.Itoa(jr.AttemptNum),
			strconv.Itoa(jr.ReferrersFound),
			strconv.Itoa(jr.ReferrersCopied),
			strconv.Itoa(jr.ReferrersSkipped),
			strconv.Itoa(jr.ReferrersFailed),
			errString(jr.Err),
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// jsonArtifact is the on-disk JSON shape. We mirror selectively (rather than
// dumping mover.JobResult directly) so tag drift in the engine doesn't break
// the audit format.
type jsonArtifact struct {
	MigrationID string      `json:"migration_id"`
	Totals      Totals      `json:"totals"`
	Jobs        []jsonEntry `json:"jobs"`
}

type jsonEntry struct {
	ID              string  `json:"id"`
	Status          string  `json:"status"`
	Source          jsonRef `json:"source"`
	Dest            jsonRef `json:"dest"`
	DestAccount     string  `json:"dest_account"`
	DestRegion      string  `json:"dest_region"`
	Bytes           int64   `json:"bytes"`
	DurationSeconds float64 `json:"duration_seconds"`
	Attempt         int     `json:"attempt"`
	ReferrersFound  int     `json:"referrers_found"`
	ReferrersCopied int     `json:"referrers_copied"`
	ReferrersFailed int     `json:"referrers_failed"`
	Error           string  `json:"error,omitempty"`
}

type jsonRef struct {
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	Reference  string `json:"reference"`
}

// WriteJSON writes the indented JSON artifact for migrationID and results.
func WriteJSON(w io.Writer, migrationID string, results []mover.JobResult) error {
	sorted := append([]mover.JobResult(nil), results...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Job.ID < sorted[j].Job.ID })

	out := jsonArtifact{
		MigrationID: migrationID,
		Totals:      Compute(sorted),
		Jobs:        make([]jsonEntry, 0, len(sorted)),
	}
	for _, jr := range sorted {
		out.Jobs = append(out.Jobs, jsonEntry{
			ID:              jr.Job.ID,
			Status:          string(jr.Status),
			Source:          jsonRef{Registry: jr.Job.Source.Registry, Repository: jr.Job.Source.Repository, Reference: jr.Job.Source.Reference},
			Dest:            jsonRef{Registry: jr.Job.Dest.Registry, Repository: jr.Job.Dest.Repository, Reference: jr.Job.Dest.Reference},
			DestAccount:     jr.Job.DestAccount,
			DestRegion:      jr.Job.DestRegion,
			Bytes:           jr.Bytes,
			DurationSeconds: jr.Duration.Seconds(),
			Attempt:         jr.AttemptNum,
			ReferrersFound:  jr.ReferrersFound,
			ReferrersCopied: jr.ReferrersCopied,
			ReferrersFailed: jr.ReferrersFailed,
			Error:           errString(jr.Err),
		})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// FormatPrefix returns the standard S3 key prefix for a migration_id. We keep
// the path human-friendly so operators can navigate it in the AWS console.
func FormatPrefix(migrationID string) string {
	return fmt.Sprintf("image-mover/%s", migrationID)
}
