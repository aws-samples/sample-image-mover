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

// Command image-mover-worker is the standalone worker binary for
// scale-out execution mode (PRD docs/04-prd-scale-out.md §6.3).
//
// One pod per Kubernetes Job, one job per worker pod, anti-affinity
// pinning workers to distinct nodes (§6.10). The reconciler creates
// one batch/v1 Job per MigrationRun with parallelism=spec.concurrency.workers.
//
// The worker reads its run config from a mounted ConfigMap, claims
// jobs from DynamoDB via state.Store.Claim, runs each through
// run.RunOne, and pushes metrics to the Pushgateway every 10s + on
// exit. When a full pass over the manifest yields zero claims, the
// worker exits 0 and the K8s Job tallies completion.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/google/go-containerregistry/pkg/authn"
	"sigs.k8s.io/yaml"

	"github.com/jicowan/image-mover/pkg/mover/copy"
	"github.com/jicowan/image-mover/pkg/mover/dest"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/referrers"
	"github.com/jicowan/image-mover/pkg/mover/run"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// runConfig is the YAML shape mounted at the path passed via
// --config-path (default /etc/run-config/runconfig.yaml). Reconciler
// writes this when it creates the K8s Job; the schema is owned by
// internal/controller and tested for round-trip there.
type runConfig struct {
	MigrationID                string         `json:"migrationId"`
	SourceURL                  string         `json:"sourceURL"`
	SourceInsecure             bool           `json:"sourceInsecure,omitempty"`
	SourceCredsPath            string         `json:"sourceCredsPath"`
	ECRRoleName                string         `json:"ecrRoleName"`
	DisableReferrers           bool           `json:"disableReferrers,omitempty"`
	PerDestAccountPushesPerSec int            `json:"perDestAccountPushesPerSec,omitempty"`
	PerSourcePullsPerSec       int            `json:"perSourcePullsPerSec,omitempty"`
	Retries                    *retriesConfig `json:"retries,omitempty"`
	State                      stateConfig    `json:"state"`
	PushgatewayURL             string         `json:"pushgatewayURL,omitempty"`
}

type retriesConfig struct {
	MaxAttempts  int    `json:"maxAttempts"`
	InitialDelay string `json:"initialDelay"`
	MaxDelay     string `json:"maxDelay"`
}

type stateConfig struct {
	Backend string `json:"backend"`         // "dynamodb" | "memory" (memory is for tests)
	Table   string `json:"table,omitempty"` // DynamoDB table name
}

func main() {
	var (
		configPath string
		workerID   string
	)
	flag.StringVar(&configPath, "config-path", "/etc/run-config/runconfig.yaml",
		"path to the worker's run-config YAML (typically a mounted ConfigMap key).")
	flag.StringVar(&workerID, "worker-id", "",
		"identifier for this worker. Empty falls back to the HOSTNAME env var (the pod name in K8s).")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if workerID == "" {
		workerID = os.Getenv("HOSTNAME")
	}
	if workerID == "" {
		logger.Error("worker-id is empty and HOSTNAME is unset")
		os.Exit(1)
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		logger.Error("load run config", "err", err, "path", configPath)
		os.Exit(1)
	}
	logger = logger.With("migration_id", cfg.MigrationID, "worker_id", workerID)
	logger.Info("worker starting",
		"source_url", cfg.SourceURL,
		"state_backend", cfg.State.Backend,
		"pushgateway_url", cfg.PushgatewayURL,
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := buildStore(ctx, cfg.State)
	if err != nil {
		logger.Error("build state store", "err", err)
		os.Exit(1)
	}

	jobs, err := store.GetManifest(ctx, cfg.MigrationID)
	if err != nil {
		logger.Error("read manifest", "err", err, "migration_id", cfg.MigrationID)
		os.Exit(1)
	}
	logger.Info("manifest loaded", "count", len(jobs))

	srcAuth, err := loadSourceAuth(cfg.SourceCredsPath)
	if err != nil {
		logger.Error("load source-creds", "err", err, "path", cfg.SourceCredsPath)
		os.Exit(1)
	}

	awsCfg, err := awsConfig.LoadDefaultConfig(ctx)
	if err != nil {
		logger.Error("load AWS config", "err", err)
		os.Exit(1)
	}
	tokenProvider, err := dest.NewAssumeRoleProvider(ctx, cfg.ECRRoleName)
	if err != nil {
		logger.Error("build ECR token provider", "err", err)
		os.Exit(1)
	}
	keychain := dest.NewKeychain(tokenProvider, 15*time.Minute)
	_ = awsCfg // captured indirectly by the dynamodb client below; keep here for symmetry with operator main

	copier := &copy.Copier{
		SourceAuth:   srcAuth,
		DestKeychain: keychain,
		Insecure:     cfg.SourceInsecure,
	}
	var disc run.Discoverer
	if !cfg.DisableReferrers {
		disc = &referrers.Discoverer{Auth: srcAuth, Insecure: cfg.SourceInsecure}
	}

	cols := metrics.New()

	pusher, err := run.NewPusher(run.PusherConfig{
		URL:         cfg.PushgatewayURL,
		MigrationID: cfg.MigrationID,
		WorkerID:    workerID,
		Collectors:  cols,
		Logger:      logger,
	})
	if err != nil {
		logger.Error("build pushgateway pusher", "err", err)
		os.Exit(1)
	}
	if err := pusher.Start(ctx); err != nil {
		logger.Error("start pushgateway pusher", "err", err)
		os.Exit(1)
	}
	defer func() {
		// Final push so the last few seconds of work make it to
		// the gateway. Use a short, fresh context — the parent
		// may have been canceled already.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := pusher.Push(shutdownCtx); err != nil {
			logger.Warn("final pushgateway push failed", "err", err)
		}
	}()

	deps := &run.RunOneDeps{
		Copier:                     copier,
		Store:                      store,
		Discoverer:                 disc,
		Metrics:                    cols,
		Retry:                      retryFromConfig(cfg.Retries),
		PerDestAccountPushesPerSec: cfg.PerDestAccountPushesPerSec,
		PerSourcePullsPerSec:       cfg.PerSourcePullsPerSec,
	}

	completed, err := run.WorkerLoop(ctx, run.WorkerLoopConfig{
		WorkerID: workerID,
		Jobs:     jobs,
		Store:    store,
		Deps:     deps,
	})
	if err != nil {
		logger.Error("worker loop", "err", err)
		os.Exit(1)
	}
	logger.Info("worker done", "completed", completed)
}

func loadConfig(path string) (*runConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg runConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.MigrationID == "" {
		return nil, errors.New("migrationId is required")
	}
	if cfg.SourceURL == "" {
		return nil, errors.New("sourceURL is required")
	}
	if cfg.State.Backend == "" {
		return nil, errors.New("state.backend is required (dynamodb or memory)")
	}
	return &cfg, nil
}

// loadSourceAuth reads the source registry credentials from a
// mounted Secret directory. Recognized layouts:
//
//	{username, password}: basic auth
//	{token}            : pre-issued bearer
//
// Mirrors the planner's secret parser in internal/controller/planner.go
// so a Secret that works with the in-pod operator works unchanged
// with the worker.
func loadSourceAuth(dir string) (authn.Authenticator, error) {
	read := func(name string) (string, bool) {
		b, err := os.ReadFile(dir + "/" + name)
		if err != nil {
			return "", false
		}
		return strings.TrimRight(string(b), "\r\n"), true
	}
	if u, ok := read("username"); ok {
		pw, _ := read("password")
		return &authn.Basic{Username: u, Password: pw}, nil
	}
	if t, ok := read("token"); ok {
		return &authn.Bearer{Token: t}, nil
	}
	return nil, fmt.Errorf("source-creds dir %s has neither username/password nor token", dir)
}

func buildStore(ctx context.Context, sc stateConfig) (state.Store, error) {
	switch sc.Backend {
	case "memory":
		return state.NewMemory(), nil
	case "dynamodb":
		if sc.Table == "" {
			return nil, errors.New("state.table is required when backend=dynamodb")
		}
		cfg, err := awsConfig.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("load AWS config: %w", err)
		}
		return state.NewDynamoDB(dynamodb.NewFromConfig(cfg), sc.Table)
	default:
		return nil, fmt.Errorf("unknown state backend %q", sc.Backend)
	}
}

func retryFromConfig(rc *retriesConfig) run.RetryPolicy {
	if rc == nil {
		return run.DefaultRetryPolicy()
	}
	out := run.DefaultRetryPolicy()
	if rc.MaxAttempts > 0 {
		out.MaxAttempts = rc.MaxAttempts
	}
	if d, err := time.ParseDuration(rc.InitialDelay); err == nil && d > 0 {
		out.InitialDelay = d
	}
	if d, err := time.ParseDuration(rc.MaxDelay); err == nil && d > 0 {
		out.MaxDelay = d
	}
	return out
}
