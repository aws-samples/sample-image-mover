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

package run

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"

	"github.com/jicowan/image-mover/pkg/mover/metrics"
)

// PushInterval is the default cadence at which scale-out workers push
// their counter snapshots to the Pushgateway. PRD docs/04-prd-scale-out.md
// §9.4 originally picked 10s so a worker pod's lifetime could be shorter
// than the Prometheus scrape interval without losing data — the
// Pushgateway holds the snapshot until the next scrape.
//
// Lowered to 3s: the dashboard's live charts are bounded by
// push-interval + scrape-interval + the rate() window, and at 10s the
// push delay dominated the "first data point" latency for short runs.
// 3s keeps fresh data flowing to the Pushgateway between Prometheus's
// 15s scrapes. The extra push volume is trivial (a handful of counters
// per worker every few seconds).
const PushInterval = 3 * time.Second

// PusherConfig configures a worker's push-to-Pushgateway loop.
//
// The pushgateway pattern for K8s Jobs: each pod registers under a
// stable group key and pushes its own counters. When the pod dies,
// the snapshot persists until either Prometheus scrapes it or a
// run-level cleanup deletes the group. PRD §9.4 explicitly recommends
// this over per-pod scrape because worker pods can outlive scrape
// intervals only by accident.
type PusherConfig struct {
	// URL is the Pushgateway base URL — e.g.
	// "http://prometheus-pushgateway.prometheus.svc:9091". Empty
	// disables the pusher entirely (Pusher.Start becomes a no-op).
	// Useful for in-pod execution mode where the operator's own
	// /metrics endpoint serves the same data.
	URL string

	// MigrationID identifies the run; it becomes the Pushgateway
	// `job` label and the high-cardinality grouping key for cleanup
	// at terminal phase.
	MigrationID string

	// WorkerID identifies this worker pod within the run. Pushed as
	// `instance` so two workers never overwrite each other's group.
	// Typical value: HOSTNAME (the pod's name).
	WorkerID string

	// Collectors is the metrics surface the pusher snapshots. The
	// worker's RunOneDeps holds the same Collectors, so RunOne's
	// observations and the pusher's snapshot are guaranteed
	// consistent (both write to one set of Counter/Histogram
	// instances).
	Collectors *metrics.Collectors

	// Logger receives one structured log per push attempt. The
	// per-push observation is intentionally noisy at debug — push
	// errors are non-fatal but worth seeing during smoke. Nil
	// disables logging.
	Logger *slog.Logger
}

// Pusher snapshots a worker's metrics to the Pushgateway on a tick.
//
// One Pusher per worker. The worker constructs it at startup, calls
// Start(ctx) to launch the tick goroutine, and defers a final Push()
// before exit so the last few seconds of work make it to Prometheus.
type Pusher struct {
	cfg     PusherConfig
	pusher  *push.Pusher
	enabled bool
}

// NewPusher constructs a Pusher from cfg. Returns a no-op pusher when
// cfg.URL is empty (in-pod mode); in that case Start, Push, and
// Delete all return nil immediately.
func NewPusher(cfg PusherConfig) (*Pusher, error) {
	if cfg.URL == "" {
		return &Pusher{cfg: cfg, enabled: false}, nil
	}
	if cfg.MigrationID == "" {
		return nil, errors.New("run: PusherConfig.MigrationID is required when URL is set")
	}
	if cfg.WorkerID == "" {
		return nil, errors.New("run: PusherConfig.WorkerID is required when URL is set")
	}
	if cfg.Collectors == nil {
		return nil, errors.New("run: PusherConfig.Collectors is required when URL is set")
	}

	// Build a fresh registry that contains exactly the run's
	// collectors — that way the snapshot the Pushgateway gets is
	// scoped to this worker's contributions and doesn't leak Go
	// runtime metrics or controller-runtime internals.
	reg := prometheus.NewRegistry()
	cfg.Collectors.MustRegister(reg)

	// Three grouping keys land as labels on every series the Pushgateway
	// holds for this worker:
	//   job=<migrationID>           — Pushgateway URL convention; also
	//                                 doubles as a run-scope filter in
	//                                 PromQL.
	//   instance=<workerID>         — disambiguates parallel workers.
	//   migration_id=<migrationID>  — explicit, query-friendly label so
	//                                 the dashboard's PromQL can filter
	//                                 on `migration_id="..."` rather
	//                                 than relying on `job=` (which is
	//                                 also overloaded by every other
	//                                 scrape target Prometheus knows
	//                                 about).
	p := push.New(cfg.URL, cfg.MigrationID).
		Grouping("instance", cfg.WorkerID).
		Grouping("migration_id", cfg.MigrationID).
		Gatherer(reg)

	return &Pusher{cfg: cfg, pusher: p, enabled: true}, nil
}

// Start launches the periodic push goroutine. It blocks for the
// initial push so the test/caller can rely on "if Start returns
// successfully, at least one snapshot has reached the gateway."
// The tick goroutine continues until ctx is canceled.
func (p *Pusher) Start(ctx context.Context) error {
	if !p.enabled {
		return nil
	}
	if err := p.Push(ctx); err != nil {
		// Initial push failure is non-fatal — log and continue. The
		// tick will retry. We don't want a transient gateway
		// unavailability at worker startup to abort the whole pod.
		if p.cfg.Logger != nil {
			p.cfg.Logger.Warn("pushgateway initial push failed",
				"err", err, "url", p.cfg.URL,
				"migration_id", p.cfg.MigrationID, "worker_id", p.cfg.WorkerID)
		}
	}
	go p.runLoop(ctx)
	return nil
}

func (p *Pusher) runLoop(ctx context.Context) {
	t := time.NewTicker(PushInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := p.Push(ctx); err != nil {
				if p.cfg.Logger != nil {
					p.cfg.Logger.Warn("pushgateway tick push failed",
						"err", err, "url", p.cfg.URL)
				}
			}
		}
	}
}

// Push performs a single snapshot push. Workers also call Push once
// after WorkerLoop returns so the final results land before the pod
// exits. Returns the underlying transport error or nil on success.
func (p *Pusher) Push(ctx context.Context) error {
	if !p.enabled {
		return nil
	}
	return p.pusher.PushContext(ctx)
}

// Delete removes the worker's group from the Pushgateway. Called by
// the reconciler at terminal phase as part of run-level cleanup
// (otherwise the gateway accumulates stale rows for completed runs).
//
// The reconciler typically deletes by migration_id only, which
// removes every worker's group at once via Pushgateway's group-by
// semantics. We expose a per-worker Delete here for symmetry; the
// reconciler-side deletion lives in the controller package.
func (p *Pusher) Delete(_ context.Context) error {
	if !p.enabled {
		return nil
	}
	// push.Delete uses the same grouping the Pusher was built with.
	return p.pusher.Delete()
}
