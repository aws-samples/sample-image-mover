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

package metrics

import (
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// Collectors is the set of Prometheus collectors the engine emits.
//
// The shape mirrors docs/03-shared-engine.md §Observability. Both products
// instantiate one Collectors via New() and register it; bulk and self-service
// add their own product-specific collectors on top.
//
// Methods on Collectors are nil-safe so call sites can pass a *Collectors that
// hasn't been wired in tests without sprinkling guard checks at every record
// site. A nil receiver is the documented "metrics off" mode.
type Collectors struct {
	JobsTotal              *prometheus.CounterVec
	BytesCopiedTotal       *prometheus.CounterVec
	JobDurationSeconds     *prometheus.HistogramVec
	FilterSkippedTotal     *prometheus.CounterVec
	ThrottleTotal          *prometheus.CounterVec
	DestAuthRefreshTotal   *prometheus.CounterVec
	ReferrersTotal         *prometheus.CounterVec
	ReferrerDiscoveryTotal *prometheus.CounterVec
	BulkRunProgress        *prometheus.GaugeVec
	RateLimitedTotal       *prometheus.CounterVec
}

// New constructs a fresh, unregistered Collectors. Callers are responsible
// for registering it (typically with controller-runtime's metrics registry,
// which is what scrapers reach via /metrics).
//
// Histogram buckets for JobDurationSeconds match the rough distribution we
// expect (small images <5s, large images <60s, occasional outliers up to ~5min).
func New() *Collectors {
	return &Collectors{
		JobsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_jobs_total",
				Help: "Number of image-copy jobs by terminal status and destination account.",
			},
			[]string{"status", "dest_account"},
		),
		BytesCopiedTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_bytes_copied_total",
				Help: "Bytes transferred per destination account.",
			},
			[]string{"dest_account"},
		),
		JobDurationSeconds: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "image_mover_job_duration_seconds",
				Help:    "Per-job copy duration (excludes idempotency-skip jobs).",
				Buckets: []float64{0.5, 1, 2, 5, 10, 30, 60, 120, 300},
			},
			[]string{"status"},
		),
		FilterSkippedTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_filter_skipped_total",
				Help: "Candidates rejected by a filter, labelled by the rejecting predicate name.",
			},
			[]string{"filter"},
		),
		ThrottleTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_throttle_total",
				Help: "ECR or source registry rate-limit (429) responses observed per destination account.",
			},
			[]string{"dest_account"},
		),
		DestAuthRefreshTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_destination_auth_refresh_total",
				Help: "ECR auth token refresh attempts per (account, result).",
			},
			[]string{"account", "result"},
		),
		ReferrersTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_referrers_total",
				Help: "Referrer copy outcomes by kind (signature/sbom/attestation/other) and status.",
			},
			[]string{"kind", "status"},
		),
		ReferrerDiscoveryTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_referrer_discovery_total",
				Help: "Referrer discovery attempts by method (referrers_api, tag_scheme, none).",
			},
			[]string{"method"},
		),
		BulkRunProgress: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "image_mover_bulk_run_progress",
				Help: "Fraction (0.0–1.0) of planned jobs that have reached a terminal state, per migration_id.",
			},
			[]string{"migration_id"},
		),
		RateLimitedTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "image_mover_rate_limited_total",
				Help: "Worker-side rate-limit waits by kind (dest, source) and destination account. Distinct from throttle_total, which counts 429 responses observed from upstream registries.",
			},
			[]string{"kind", "dest_account"},
		),
	}
}

// Collectors returns every collector as a slice for batch registration.
// Use it like:
//
//	for _, c := range cols.Collectors() { reg.MustRegister(c) }
func (c *Collectors) Collectors() []prometheus.Collector {
	if c == nil {
		return nil
	}
	return []prometheus.Collector{
		c.JobsTotal,
		c.BytesCopiedTotal,
		c.JobDurationSeconds,
		c.FilterSkippedTotal,
		c.ThrottleTotal,
		c.DestAuthRefreshTotal,
		c.ReferrersTotal,
		c.ReferrerDiscoveryTotal,
		c.BulkRunProgress,
		c.RateLimitedTotal,
	}
}

// MustRegister registers every collector with reg. Panics on duplicate
// registration — that's a programming error, the same behavior as
// prometheus.Registry.MustRegister.
func (c *Collectors) MustRegister(reg prometheus.Registerer) {
	if c == nil {
		return
	}
	for _, col := range c.Collectors() {
		reg.MustRegister(col)
	}
}

// RecordJob is the single entry point engine code calls after a job reaches
// a terminal state. It updates jobs_total, bytes_copied_total, and the
// duration histogram in one shot so callers don't have to remember three
// separate increments.
//
// status should be one of "Succeeded", "Skipped", "Failed". durationSeconds
// is recorded into the histogram only for non-Skipped jobs (skipped jobs
// don't represent meaningful copy work).
func (c *Collectors) RecordJob(status, destAccount string, bytes int64, durationSeconds float64) {
	if c == nil {
		return
	}
	c.JobsTotal.WithLabelValues(status, destAccount).Inc()
	if bytes > 0 {
		c.BytesCopiedTotal.WithLabelValues(destAccount).Add(float64(bytes))
	}
	if status != "Skipped" {
		c.JobDurationSeconds.WithLabelValues(status).Observe(durationSeconds)
	}
}

// RecordFilterSkip increments the filter-skipped counter. The `filter`
// label should be the predicate's Name() (e.g. "repo_glob", "max_age").
func (c *Collectors) RecordFilterSkip(filter string) {
	if c == nil {
		return
	}
	c.FilterSkippedTotal.WithLabelValues(filter).Inc()
}

// RecordThrottle increments the per-account throttle counter.
func (c *Collectors) RecordThrottle(destAccount string) {
	if c == nil {
		return
	}
	c.ThrottleTotal.WithLabelValues(destAccount).Inc()
}

// RecordDestAuthRefresh records one ECR token refresh attempt.
// result should be "ok" or "error".
func (c *Collectors) RecordDestAuthRefresh(account, result string) {
	if c == nil {
		return
	}
	c.DestAuthRefreshTotal.WithLabelValues(account, result).Inc()
}

// RecordReferrer records a single referrer-copy outcome. kind is derived
// from the cosign tag suffix or the manifest media type via ReferrerKind;
// status is "copied", "skipped", or "failed".
func (c *Collectors) RecordReferrer(kind, status string) {
	if c == nil {
		return
	}
	c.ReferrersTotal.WithLabelValues(kind, status).Inc()
}

// RecordReferrerDiscovery counts how a referrer was discovered. method is
// "referrers_api", "tag_scheme", or "none".
func (c *Collectors) RecordReferrerDiscovery(method string) {
	if c == nil {
		return
	}
	c.ReferrerDiscoveryTotal.WithLabelValues(method).Inc()
}

// RecordRateLimited increments the rate-limit wait counter. kind is "dest"
// (per-account ECR push limiter) or "source" (per-source pull limiter); the
// dest_account label is set even on source-side waits so operators can group
// the two together for a given destination.
func (c *Collectors) RecordRateLimited(kind, destAccount string) {
	if c == nil {
		return
	}
	c.RateLimitedTotal.WithLabelValues(kind, destAccount).Inc()
}

// SetBulkRunProgress publishes a 0.0–1.0 progress gauge for one MigrationRun.
// Bulk-only; self-service callers should not record this metric.
func (c *Collectors) SetBulkRunProgress(migrationID string, progress float64) {
	if c == nil {
		return
	}
	c.BulkRunProgress.WithLabelValues(migrationID).Set(progress)
}

// ReferrerKind classifies a referrer by its destination tag (cosign convention)
// or media type so RecordReferrer can apply a consistent label.
func ReferrerKind(tag, mediaType string) string {
	switch {
	case strings.HasSuffix(tag, ".sig"):
		return "signature"
	case strings.HasSuffix(tag, ".sbom"):
		return "sbom"
	case strings.HasSuffix(tag, ".att"):
		return "attestation"
	}
	if mediaType != "" {
		// Cosign sigs have application/vnd.dev.cosign.simplesigning.v1+json layers,
		// SBOMs/attestations vary; absent a clear match, label as "other".
		switch {
		case strings.Contains(mediaType, "cosign"):
			return "signature"
		case strings.Contains(mediaType, "sbom"):
			return "sbom"
		case strings.Contains(mediaType, "in-toto"), strings.Contains(mediaType, "attestation"):
			return "attestation"
		}
	}
	return "other"
}
