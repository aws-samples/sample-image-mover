/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"github.com/prometheus/client_golang/prometheus"
)

// backendMetrics is the dashboard backend's own self-observability
// surface (PRD §7: "Dashboard exposes its own /metrics — request
// counts, watch reconnect counts, Prometheus query latency").
type backendMetrics struct {
	httpRequestsTotal       *prometheus.CounterVec
	httpRequestDurationSec  *prometheus.HistogramVec
	watchReconnectsTotal    prometheus.Counter
	sseClientsCurrent       prometheus.Gauge
	prometheusQueryDuration prometheus.Histogram
	prometheusQueryErrors   prometheus.Counter
}

func newBackendMetrics() *backendMetrics {
	return &backendMetrics{
		httpRequestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "dashboard_http_requests_total",
				Help: "HTTP requests handled by the dashboard backend, labelled by route and status class.",
			},
			[]string{"route", "status"},
		),
		httpRequestDurationSec: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "dashboard_http_request_duration_seconds",
				Help:    "HTTP request duration in seconds, labelled by route.",
				Buckets: []float64{0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
			},
			[]string{"route"},
		),
		watchReconnectsTotal: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "dashboard_watch_reconnects_total",
				Help: "MigrationRun watch loop reconnect attempts. Climbing rate suggests API server flakiness.",
			},
		),
		sseClientsCurrent: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "dashboard_sse_clients_current",
				Help: "Currently-connected SSE clients receiving live MigrationRun updates.",
			},
		),
		prometheusQueryDuration: prometheus.NewHistogram(
			prometheus.HistogramOpts{
				Name:    "dashboard_prometheus_query_duration_seconds",
				Help:    "Latency of upstream Prometheus query proxy calls.",
				Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5},
			},
		),
		prometheusQueryErrors: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "dashboard_prometheus_query_errors_total",
				Help: "Failed Prometheus query proxy calls (non-2xx upstream or transport error).",
			},
		),
	}
}

func (m *backendMetrics) MustRegister(r prometheus.Registerer) {
	r.MustRegister(
		m.httpRequestsTotal,
		m.httpRequestDurationSec,
		m.watchReconnectsTotal,
		m.sseClientsCurrent,
		m.prometheusQueryDuration,
		m.prometheusQueryErrors,
	)
}
