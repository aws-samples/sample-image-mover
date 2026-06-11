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
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
)

// CSV columns. Frozen — auditors and downstream tooling depend on this order.
var csvHeader = []string{
	"job_id",
	"stage",
	"source_repo",
	"tag",
	"digest",
	"dest_account",
	"dest_region",
	"dest_repo",
	"reason",
}

// WriteCSV emits one row per outcome (admitted, names-rejected, metadata-rejected).
//
// We include rejected rows because the artifact's primary purpose is human
// review before `apply`: the operator wants to see what was filtered out, not
// just what's left. The `stage` column lets a reviewer pivot quickly.
func WriteCSV(w io.Writer, p *Plan) error {
	if p == nil {
		return fmt.Errorf("plan: WriteCSV: nil plan")
	}
	cw := csv.NewWriter(w)
	if err := cw.Write(csvHeader); err != nil {
		return err
	}
	for _, o := range p.Outcomes {
		row := []string{
			"", // job_id (empty for skipped)
			o.Stage,
			o.Repository,
			o.Tag,
			o.Digest,
			"", "", "", // dest fields filled in only for admitted
			o.Reason,
		}
		if o.Job != nil {
			row[0] = o.Job.ID
			row[5] = o.Job.DestAccount
			row[6] = o.Job.DestRegion
			row[7] = o.Job.Dest.Repository
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// jsonArtifact is the on-disk JSON shape. Mirrored intentionally instead of
// dumping internal types so renames in Plan/Outcome don't break the contract.
type jsonArtifact struct {
	Stats Stats         `json:"stats"`
	Jobs  []jsonJob     `json:"jobs"`
	Skips []jsonOutcome `json:"skipped"`
}

type jsonJob struct {
	ID          string   `json:"id"`
	Source      jsonRef  `json:"source"`
	Dest        jsonRef  `json:"dest"`
	DestAccount string   `json:"dest_account"`
	DestRegion  string   `json:"dest_region"`
	Filters     []string `json:"filters,omitempty"`
}

type jsonRef struct {
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	Reference  string `json:"reference"`
}

type jsonOutcome struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Digest     string `json:"digest,omitempty"`
	Stage      string `json:"stage"`
	Reason     string `json:"reason"`
}

// WriteJSON emits the plan as a single JSON document.
//
// Indented (2 spaces) — these artifacts are meant to be diffed by humans
// between dry-run and apply. Compactness loses to readability here.
func WriteJSON(w io.Writer, p *Plan) error {
	if p == nil {
		return fmt.Errorf("plan: WriteJSON: nil plan")
	}
	out := jsonArtifact{Stats: p.Stats}
	for _, j := range p.Jobs {
		out.Jobs = append(out.Jobs, jsonJob{
			ID:          j.ID,
			Source:      jsonRef{Registry: j.Source.Registry, Repository: j.Source.Repository, Reference: j.Source.Reference},
			Dest:        jsonRef{Registry: j.Dest.Registry, Repository: j.Dest.Repository, Reference: j.Dest.Reference},
			DestAccount: j.DestAccount,
			DestRegion:  j.DestRegion,
			Filters:     j.Filters,
		})
	}
	for _, o := range p.Outcomes {
		if o.Stage == StageAdmitted {
			continue
		}
		out.Skips = append(out.Skips, jsonOutcome{
			Repository: o.Repository,
			Tag:        o.Tag,
			Digest:     o.Digest,
			Stage:      o.Stage,
			Reason:     o.Reason,
		})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
