/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// withSecurityHeaders sets the CSP + companion headers required by
// PRD §7 ("Dashboard pod runs non-root, read-only root filesystem,
// no hostPath mounts. CSP header forbids unsafe-inline script.").
//
// The CSP is intentionally restrictive: only same-origin scripts +
// stylesheets, only inline styles (Tailwind's atomic class output
// uses style attributes; allowing 'unsafe-inline' for *style* is the
// standard concession), no objects, no plugins, no framing. SSE is
// same-origin so connect-src 'self' covers it.
//
// Headers land on every response, including 4xx/5xx. We don't want
// a misconfigured cluster to lose CSP just because the API server
// returned a 503 to readyz.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy",
			"default-src 'self'; "+
				"script-src 'self'; "+
				// Tailwind emits style attributes for shimmer/animation widths;
				// 'unsafe-inline' on style is the conventional allowance.
				"style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data:; "+
				"font-src 'self'; "+
				"connect-src 'self'; "+
				"object-src 'none'; "+
				"frame-ancestors 'none'; "+
				"base-uri 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// Permissions-Policy: deny everything we don't explicitly use.
		// The dashboard doesn't ask for camera, mic, geolocation, etc.
		h.Set("Permissions-Policy",
			"accelerometer=(), camera=(), geolocation=(), gyroscope=(), "+
				"magnetometer=(), microphone=(), payment=(), usb=()")
		next.ServeHTTP(w, r)
	})
}

// withRequestLogging emits one structured log line per HTTP request
// and updates the backend's request counters/histograms.
func withRequestLogging(logger *slog.Logger, m *backendMetrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		dur := time.Since(start)

		route := routeLabel(r.URL.Path)
		m.httpRequestsTotal.WithLabelValues(route, statusClass(rec.status)).Inc()
		m.httpRequestDurationSec.WithLabelValues(route).Observe(dur.Seconds())

		logger.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", dur.Milliseconds(),
			"remote", r.RemoteAddr,
		)
	})
}

// statusRecorder captures the response status for logging without
// breaking http.Flusher semantics that SSE depends on.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush forwards Flush() so SSE handlers can stream incrementally.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// routeLabel collapses paths to a low-cardinality label. Without this
// every CR namespace/name pair would be its own label value, blowing
// up Prometheus's series count.
func routeLabel(path string) string {
	switch {
	case path == "/healthz":
		return "/healthz"
	case path == "/readyz":
		return "/readyz"
	case path == "/metrics":
		return "/metrics"
	case path == "/api/config":
		return "/api/config"
	case path == "/api/permissions":
		return "/api/permissions"
	case path == "/api/migrationruns":
		return "/api/migrationruns"
	case strings.HasPrefix(path, "/api/migrationruns/") && strings.HasSuffix(path, "/pause"):
		return "/api/migrationruns/{ns}/{name}/pause"
	case strings.HasPrefix(path, "/api/migrationruns/"):
		return "/api/migrationruns/{ns}/{name}"
	case path == "/api/stream":
		return "/api/stream"
	case path == "/api/metrics/query":
		return "/api/metrics/query"
	case path == "/api/metrics/query_range":
		return "/api/metrics/query_range"
	case strings.HasPrefix(path, "/api/configmaps/"):
		return "/api/configmaps/{name}"
	default:
		return "other"
	}
}

func statusClass(code int) string {
	return fmt.Sprintf("%dxx", code/100)
}
