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
	"os"
	"path/filepath"
)

// spaFallbackHandler serves files out of staticDir, falling back to
// index.html for any path that doesn't exist on disk and isn't an
// /api/* route. Without this, React Router URLs like
// /runs/<ns>/<name> 404 on a hard reload because the static server
// has nothing at that path.
//
// We deliberately don't fall back for paths starting with "/api/"
// or "/healthz"/"/readyz"/"/metrics" — those are backend routes and
// the mux dispatch happens before us, so this is defense in depth
// for the case where someone re-orders the registrations.
func spaFallbackHandler(staticDir string) http.Handler {
	indexPath := filepath.Join(staticDir, "index.html")
	fileServer := http.FileServer(http.Dir(staticDir))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isBackendPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}

		// If the requested path resolves to a real file under
		// staticDir, serve it directly. Anything else is a SPA route;
		// serve index.html so React Router can take over on the
		// client. This is the standard SPA-on-a-static-server pattern.
		full := filepath.Join(staticDir, filepath.Clean(r.URL.Path))
		if info, err := os.Stat(full); err == nil && !info.IsDir() {
			fileServer.ServeHTTP(w, r)
			return
		}
		// "/" hits the file server too so its index handling kicks in.
		if r.URL.Path == "/" {
			fileServer.ServeHTTP(w, r)
			return
		}
		http.ServeFile(w, r, indexPath)
	})
}

func isBackendPath(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/metrics":
		return true
	}
	if len(path) >= 5 && path[:5] == "/api/" {
		return true
	}
	return false
}
