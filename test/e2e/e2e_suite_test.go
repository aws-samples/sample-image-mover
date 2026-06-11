//go:build e2e
// +build e2e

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

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/jicowan/image-mover/test/utils"
)

// E2E suite globals: image under test and whether this run installed cert-manager.
var (
	managerImage             = "example.com/image-mover:v0.0.1"
	shouldCleanupCertManager = false
)

// TestMain builds + loads the manager image and (optionally) installs cert-manager
// before the e2e tests run, and tears those down after. Driven by plain Go so the
// individual tests can use testing + testify.
//
// Skip cert-manager install with CERT_MANAGER_INSTALL_SKIP=true.
func TestMain(m *testing.M) {
	fmt.Fprintf(os.Stderr, "Starting image-mover e2e test suite\n")

	if err := buildAndLoadImage(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e setup failed: %v\n", err)
		os.Exit(1)
	}

	if err := setupCertManager(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e cert-manager setup failed: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()

	teardownCertManager()
	os.Exit(code)
}

func buildAndLoadImage() error {
	cmd := exec.Command("make", "docker-build", fmt.Sprintf("IMG=%s", managerImage))
	if _, err := utils.Run(cmd); err != nil {
		return fmt.Errorf("build manager image: %w", err)
	}
	if err := utils.LoadImageToKindClusterWithName(managerImage); err != nil {
		return fmt.Errorf("load image into kind: %w", err)
	}
	return nil
}

func setupCertManager() error {
	if os.Getenv("CERT_MANAGER_INSTALL_SKIP") == "true" {
		fmt.Fprintf(os.Stderr, "Skipping CertManager installation (CERT_MANAGER_INSTALL_SKIP=true)\n")
		return nil
	}
	if utils.IsCertManagerCRDsInstalled() {
		fmt.Fprintf(os.Stderr, "CertManager is already installed. Skipping installation.\n")
		return nil
	}
	shouldCleanupCertManager = true
	if err := utils.InstallCertManager(); err != nil {
		return fmt.Errorf("install cert-manager: %w", err)
	}
	return nil
}

func teardownCertManager() {
	if !shouldCleanupCertManager {
		fmt.Fprintf(os.Stderr, "Skipping CertManager cleanup (not installed by this suite)\n")
		return
	}
	utils.UninstallCertManager()
}
