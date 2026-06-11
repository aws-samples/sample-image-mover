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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"k8s.io/apimachinery/pkg/types"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/state"
	"github.com/jicowan/image-mover/pkg/mover/summary"
)

// ReportOptions controls Report.
//
// Selecting jobs by Plan IDs requires a kubeconfig (we use it to fetch the
// MigrationRun and its plan via the controller's spec). Selecting all rows
// in the state table is also supported — useful when the CR has been deleted
// post-run and the operator only needs the historical record.
type ReportOptions struct {
	MigrationID string
	Namespace   string
	Kubeconfig  string

	// StateTable is the DynamoDB table backing the engine state.
	StateTable string

	// OutDir, when set, writes summary.csv and summary.json there. When empty,
	// the report is written to stdout in the format chosen by Format ("csv" or "json").
	OutDir string
	Format string

	// FullTable, when true, scans the entire state table (sorted output is
	// keyed by job_id). When false (default), the CR's planned job IDs are
	// resolved via the API server, then the matching rows are batch-fetched.
	FullTable bool
}

// Report reads the engine state and writes summary artifacts.
func Report(ctx context.Context, opts ReportOptions, stdout io.Writer) error {
	if opts.StateTable == "" {
		return errors.New("--state-table is required")
	}
	store, err := openDynamoDBStore(ctx, opts.StateTable)
	if err != nil {
		return err
	}
	return ReportWithStore(ctx, opts, store, stdout)
}

// ReportWithStore is the testable form: caller supplies the Store.
func ReportWithStore(ctx context.Context, opts ReportOptions, store state.Store, stdout io.Writer) error {
	if opts.MigrationID == "" {
		return errors.New("migration_id is required")
	}
	results, err := selectResults(ctx, opts, store)
	if err != nil {
		return err
	}
	if opts.OutDir != "" {
		return writeSummaryArtifacts(opts.OutDir, opts.MigrationID, results)
	}
	switch opts.Format {
	case "csv", "":
		return summary.WriteCSV(stdout, results)
	case "json":
		return summary.WriteJSON(stdout, opts.MigrationID, results)
	default:
		return fmt.Errorf("unknown --format %q (want csv or json)", opts.Format)
	}
}

// openDynamoDBStore builds the production DynamoDB-backed Store.
func openDynamoDBStore(ctx context.Context, tableName string) (state.Store, error) {
	cfg, err := awsConfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	return state.NewDynamoDB(dynamodb.NewFromConfig(cfg), tableName)
}

func selectResults(ctx context.Context, opts ReportOptions, store state.Store) ([]mover.JobResult, error) {
	if opts.FullTable {
		return store.List(ctx)
	}
	c, err := buildClient(opts.Kubeconfig)
	if err != nil {
		return nil, err
	}
	ns := opts.Namespace
	if ns == "" {
		ns = defaultApplyNamespace
	}
	var mr imagemoverv1alpha1.MigrationRun
	key := types.NamespacedName{Name: opts.MigrationID, Namespace: ns}
	if err := c.Get(ctx, key, &mr); err != nil {
		return nil, fmt.Errorf("get %s: %w", key, err)
	}
	// We don't have the plan here (it's in-memory in the controller). Operator
	// CLI workflow: the user runs `report` after the controller has uploaded
	// the artifact to S3 — but the spec PRD also says `report` re-derives from
	// state. Without the plan, full-table is the only correct option here;
	// instruct the user.
	return nil, errors.New(
		"report without --full-table is not implemented yet; pass --full-table to scan the whole state table " +
			"(or download the controller-uploaded summary artifact from S3)",
	)
}

func writeSummaryArtifacts(outDir, migrationID string, results []mover.JobResult) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %q: %w", outDir, err)
	}
	jsonPath := filepath.Join(outDir, "summary.json")
	csvPath := filepath.Join(outDir, "summary.csv")
	if err := writeFile(jsonPath, func(w io.Writer) error { return summary.WriteJSON(w, migrationID, results) }); err != nil {
		return err
	}
	return writeFile(csvPath, func(w io.Writer) error { return summary.WriteCSV(w, results) })
}
