/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stagedStaticDir creates a temp directory with a fake SPA layout
// (index.html + an asset file). Returns the path; cleanup is wired
// to t.Cleanup so individual tests don't have to remember.
func stagedStaticDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "index.html"),
		[]byte("<html><body>SPA</body></html>"),
		0o644,
	))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "assets", "app.js"),
		[]byte("// asset"),
		0o644,
	))
	return dir
}

func TestSPAFallback_ServesIndexAtRoot(t *testing.T) {
	h := spaFallbackHandler(stagedStaticDir(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "SPA")
}

func TestSPAFallback_ServesRealAssets(t *testing.T) {
	h := spaFallbackHandler(stagedStaticDir(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "// asset")
}

func TestSPAFallback_FallsBackToIndexForRouterPaths(t *testing.T) {
	// React Router URL shapes that should all serve index.html when
	// the underlying file doesn't exist.
	cases := []string{
		"/runs/image-mover/cutover-2026-q2",
		"/analytics",
		"/runs/image-mover/some-cr/extra/segments",
	}
	h := spaFallbackHandler(stagedStaticDir(t))
	for _, p := range cases {
		t.Run(p, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Contains(t, rec.Body.String(), "SPA",
				"router path should fall back to index.html")
		})
	}
}

func TestSPAFallback_404sBackendPaths(t *testing.T) {
	// Backend paths must NOT fall back to index.html — that would
	// hide bugs by serving HTML where the API consumer wants JSON.
	cases := []string{
		"/api/migrationruns",
		"/api/anything",
		"/healthz",
		"/readyz",
		"/metrics",
	}
	h := spaFallbackHandler(stagedStaticDir(t))
	for _, p := range cases {
		t.Run(p, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			assert.Equal(t, http.StatusNotFound, rec.Code)
		})
	}
}
