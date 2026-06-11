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

// image-mover-bulk is the operator-side CLI for the bulk migration product.
//
// At M1 it implements only `plan` (read migration.yaml, walk the source registry,
// apply filters and routes, emit CSV+JSON). `apply`, `status`, and `report` will
// land in subsequent milestones.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jicowan/image-mover/internal/bulkcli"
)

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch sub {
	case "plan":
		err = runPlan(ctx, args)
	case "apply":
		err = runApply(ctx, args)
	case "status":
		err = runStatus(ctx, args)
	case "report":
		err = runReport(ctx, args)
	case "-h", "--help", "help":
		usage(os.Stdout)
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		usage(os.Stderr)
		os.Exit(2)
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		if errors.Is(err, context.Canceled) {
			os.Exit(130) // 128 + SIGINT
		}
		fmt.Fprintf(os.Stderr, "image-mover-bulk: %v\n", err)
		os.Exit(1)
	}
}

func runPlan(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	var configPath, outDir, format string
	var includeRepos, includeTags, excludeRepos, excludeTags string
	fs.StringVar(&configPath, "f", "", "path to migration.yaml (required)")
	fs.StringVar(&outDir, "out", "", "directory to write plan.csv and plan.json (default: stdout, format selectable with --format)")
	fs.StringVar(&format, "format", "csv", "output format when writing to stdout: csv|json")
	fs.StringVar(&includeRepos, "filters.include_repos", "", "override migration.yaml filters.includeRepos (comma-separated)")
	fs.StringVar(&excludeRepos, "filters.exclude_repos", "", "override migration.yaml filters.excludeRepos (comma-separated)")
	fs.StringVar(&includeTags, "filters.include_tags", "", "override migration.yaml filters.includeTags (comma-separated)")
	fs.StringVar(&excludeTags, "filters.exclude_tags", "", "override migration.yaml filters.excludeTags (comma-separated)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if configPath == "" {
		return errors.New("--f path/to/migration.yaml is required")
	}

	cfg, err := bulkcli.LoadConfig(configPath)
	if err != nil {
		return err
	}
	applyFilterOverrides(&cfg, includeRepos, excludeRepos, includeTags, excludeTags)

	p, err := bulkcli.RunPlan(ctx, cfg)
	if err != nil {
		return err
	}

	if outDir != "" {
		return bulkcli.WriteArtifacts(outDir, p)
	}
	return writeStdout(format, os.Stdout, p)
}

func applyFilterOverrides(cfg *bulkcli.Config, includeRepos, excludeRepos, includeTags, excludeTags string) {
	if includeRepos != "" {
		cfg.Filters.IncludeRepos = splitCSV(includeRepos)
	}
	if excludeRepos != "" {
		cfg.Filters.ExcludeRepos = splitCSV(excludeRepos)
	}
	if includeTags != "" {
		cfg.Filters.IncludeTags = splitCSV(includeTags)
	}
	if excludeTags != "" {
		cfg.Filters.ExcludeTags = splitCSV(excludeTags)
	}
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func writeStdout(format string, w io.Writer, p *bulkcli.Plan) error {
	switch format {
	case "csv":
		return bulkcli.WriteCSV(w, p)
	case "json":
		return bulkcli.WriteJSON(w, p)
	default:
		return fmt.Errorf("unknown --format %q (want csv or json)", format)
	}
}

func runApply(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	var configPath, kubeconfig string
	var watch bool
	fs.StringVar(&configPath, "f", "", "path to migration.yaml (required)")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "kubeconfig path (default: $KUBECONFIG or ~/.kube/config)")
	fs.BoolVar(&watch, "watch", false, "follow status until the run reaches a terminal phase; non-zero exit on Failed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if configPath == "" {
		return errors.New("--f path/to/migration.yaml is required")
	}

	cfg, err := bulkcli.LoadConfig(configPath)
	if err != nil {
		return err
	}
	return bulkcli.Apply(ctx, cfg, kubeconfig, watch, os.Stdout)
}

func runStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	var migrationID, namespace, kubeconfig string
	fs.StringVar(&migrationID, "migration_id", "", "MigrationRun name (required)")
	fs.StringVar(&namespace, "namespace", "", "namespace (default: image-mover)")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "kubeconfig path (default: $KUBECONFIG or ~/.kube/config)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if migrationID == "" && fs.NArg() > 0 {
		migrationID = fs.Arg(0)
	}
	return bulkcli.Status(ctx, migrationID, namespace, kubeconfig, os.Stdout)
}

func runReport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	opts := bulkcli.ReportOptions{}
	fs.StringVar(&opts.MigrationID, "migration_id", "", "MigrationRun name (required)")
	fs.StringVar(&opts.Namespace, "namespace", "", "namespace (default: image-mover)")
	fs.StringVar(&opts.Kubeconfig, "kubeconfig", "", "kubeconfig path (default: $KUBECONFIG or ~/.kube/config)")
	fs.StringVar(&opts.StateTable, "state-table", "image-mover-state", "DynamoDB state table name")
	fs.StringVar(&opts.OutDir, "out", "", "output directory; default: stdout")
	fs.StringVar(&opts.Format, "format", "csv", "stdout format: csv|json")
	fs.BoolVar(&opts.FullTable, "full-table", false, "scan the entire state table rather than just this CR's plan IDs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if opts.MigrationID == "" && fs.NArg() > 0 {
		opts.MigrationID = fs.Arg(0)
	}
	return bulkcli.Report(ctx, opts, os.Stdout)
}

func usage(w io.Writer) {
	fmt.Fprintln(w, `image-mover-bulk - operator CLI for the bulk migration product

Usage:
  image-mover-bulk <subcommand> [flags]

Subcommands:
  plan    Generate a migration plan (CSV + JSON) without submitting a CR.
  apply   Submit a MigrationRun CR to the cluster (optionally --watch).
  status  Print the latest status of a MigrationRun (alias for kubectl describe migrationrun).
  report  Read engine state and emit summary CSV+JSON for a finished run.

Run 'image-mover-bulk <subcommand> -h' for per-subcommand flags.`)
}
