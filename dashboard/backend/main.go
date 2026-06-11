/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

// Command image-mover-dashboard is the backend for the v1 dashboard
// described in docs/06-prd-dashboard.md.
//
// It exposes a small JSON HTTP API over MigrationRun CRs and the
// operator's Prometheus metrics, plus an SSE stream for live run-list
// updates. There is no authentication in v1; the only deployment path
// is `kubectl port-forward` (see PRD §6.6 + §6.7).
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	authzv1 "k8s.io/api/authorization/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// version is stamped at link time via -ldflags. The Makefile wires
// it from the dashboard chart's appVersion. Empty in dev builds —
// the version endpoint reports it as "dev" in that case so we don't
// pretend to be a tagged release.
var version = ""

func main() {
	var (
		listenAddr    string
		configMapNS   string
		prometheusURL string
		summaryRegion string
		kubeconfig    string
		staticDir     string
		jobsAPIURL    string
	)
	flag.StringVar(&listenAddr, "listen", ":8080", "address the HTTP server listens on")
	flag.StringVar(&configMapNS, "configmap-namespace", "image-mover",
		"namespace where routes ConfigMaps live; the dashboard's RBAC is scoped to this namespace")
	flag.StringVar(&prometheusURL, "prometheus-url", "",
		"base URL of an in-cluster Prometheus (e.g. http://prometheus-server.prometheus.svc:80). "+
			"Empty disables the metrics passthrough; the UI degrades to K8s-API-only.")
	flag.StringVar(&summaryRegion, "summary-region", "",
		"AWS region of the operator's S3 summary bucket. Used by the frontend to "+
			"construct region-qualified AWS console deep-links from the operator's "+
			"raw `s3://...` summaryArtifactURL. Empty falls back to a region-less link.")
	flag.StringVar(&kubeconfig, "kubeconfig", "",
		"path to kubeconfig for out-of-cluster runs; empty uses in-cluster config")
	flag.StringVar(&staticDir, "static-dir", "",
		"directory of frontend assets to serve at /; empty disables the static handler")
	flag.StringVar(&jobsAPIURL, "jobs-api-url", "",
		"base URL of the operator's read-only jobs API (PRD docs/04-prd-scale-out.md §6.11). "+
			"Used by the dashboard's job-state heatmap. Empty disables the heatmap; the panel "+
			"renders an explanatory note in that case.")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if err := imagemoverv1alpha1.AddToScheme(scheme.Scheme); err != nil {
		logger.Error("register CRD scheme", "err", err)
		os.Exit(1)
	}
	if err := authzv1.AddToScheme(scheme.Scheme); err != nil {
		logger.Error("register authorization scheme", "err", err)
		os.Exit(1)
	}

	cfg, err := loadKubeconfig(kubeconfig)
	if err != nil {
		logger.Error("load kubeconfig", "err", err)
		os.Exit(1)
	}

	k8s, err := ctrlclient.New(cfg, ctrlclient.Options{Scheme: scheme.Scheme})
	if err != nil {
		logger.Error("build k8s client", "err", err)
		os.Exit(1)
	}

	// Backend's own Prometheus collectors. PRD §7 NFR table requires
	// /metrics on the backend itself so operators can monitor request
	// counts, watch reconnects, and Prometheus query latency.
	reg := prometheus.NewRegistry()
	metrics := newBackendMetrics()
	metrics.MustRegister(reg)

	srv := &server{
		k8s:           k8s,
		configMapNS:   configMapNS,
		prometheusURL: prometheusURL,
		summaryRegion: summaryRegion,
		jobsAPIURL:    jobsAPIURL,
		version:       resolvedVersion(),
		logger:        logger,
		metrics:       metrics,
		hub:           newHub(logger),
	}

	mux := http.NewServeMux()
	srv.routes(mux)
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}))
	if staticDir != "" {
		mux.Handle("/", spaFallbackHandler(staticDir))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Start the watch goroutine that drives the SSE hub. A failure to
	// start the watch isn't fatal — the K8s-API-driven endpoints fall
	// back to on-demand list. SSE clients see the watch error in their
	// "live connection lost" UI banner.
	go srv.runWatchLoop(ctx)

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           withSecurityHeaders(withRequestLogging(logger, metrics, mux)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	logger.Info("starting dashboard backend",
		"listen", listenAddr,
		"prometheus_url", prometheusURL,
		"configmap_ns", configMapNS,
		"static_dir", staticDir)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("http server", "err", err)
		utilruntime.HandleError(err)
		os.Exit(1)
	}
}

// resolvedVersion returns the link-time `version` value, or "dev"
// when nothing was injected. Operators reading the dashboard footer
// see "dev" → "this is a hand-built binary" and "0.1.0" → "this is
// release X".
func resolvedVersion() string {
	if version == "" {
		return "dev"
	}
	return version
}

// loadKubeconfig prefers in-cluster config when kubeconfigPath is
// empty. This keeps the same binary usable from a developer laptop
// (`-kubeconfig $HOME/.kube/config`) and inside a pod (default).
func loadKubeconfig(kubeconfigPath string) (*rest.Config, error) {
	if kubeconfigPath != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	}
	cfg, err := rest.InClusterConfig()
	if err == nil {
		return cfg, nil
	}
	// Fall back to the default kubeconfig discovery (KUBECONFIG env or
	// ~/.kube/config) so `go run ./dashboard/backend` works locally
	// without flags.
	loader := clientcmd.NewDefaultClientConfigLoadingRules()
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loader, &clientcmd.ConfigOverrides{}).ClientConfig()
}
