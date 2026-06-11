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

package bulkcli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"sigs.k8s.io/yaml"
)

// Config is migration.yaml as the bulk CLI consumes it.
//
// The shape parallels MigrationRunSpec but stays decoupled: `plan` runs
// locally and needs auth_file / routes_file to talk to source/registries
// directly, while `apply` submits a CR and references a Secret + ConfigMap
// that already exist in the cluster. The CLI maps each path at command time.
type Config struct {
	MigrationID string `json:"migration_id" yaml:"migration_id"`

	Source     SourceConfig `json:"source" yaml:"source"`
	RoutesFile string       `json:"routes_file" yaml:"routes_file"`

	Filters Filters `json:"filters,omitempty" yaml:"filters,omitempty"`

	DryRun bool `json:"dry_run,omitempty" yaml:"dry_run,omitempty"`

	// Apply scopes how the CR is submitted: it names the in-cluster Secret
	// and ConfigMap the controller should read. These are only required for
	// `apply`; `plan` ignores them.
	Apply ApplyConfig `json:"apply,omitempty" yaml:"apply,omitempty"`
}

// ApplyConfig is the apply-specific subset of the YAML.
type ApplyConfig struct {
	// Namespace the MigrationRun (and its referenced Secret/ConfigMap) live in.
	// Defaults to "image-mover" when empty.
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`

	// SourceAuthSecret is the name of an existing Secret with username/password
	// or token keys. Required by `apply`.
	SourceAuthSecret string `json:"source_auth_secret,omitempty" yaml:"source_auth_secret,omitempty"`

	// RoutesConfigMap is the name of an existing ConfigMap with a routes.yaml
	// key. Required by `apply`.
	RoutesConfigMap string `json:"routes_config_map,omitempty" yaml:"routes_config_map,omitempty"`
}

// SourceConfig describes how to reach the source Distribution registry from
// the laptop/bastion the CLI is running on.
//
// AuthFile points at a file with one of:
//
//	user:password           (basic auth)
//	bearer:<token>          (pre-issued bearer token)
//
// AuthEnv reads the same value from an environment variable. AuthFile wins
// over AuthEnv if both are set. If neither is set, the source is contacted
// anonymously.
type SourceConfig struct {
	URL      string `json:"url" yaml:"url"`
	AuthFile string `json:"auth_file,omitempty" yaml:"auth_file,omitempty"`
	AuthEnv  string `json:"auth_env,omitempty" yaml:"auth_env,omitempty"`
}

// Filters mirrors the CRD filters but uses int instead of int32 since this
// struct never round-trips through Kubernetes.
type Filters struct {
	IncludeRepos    []string `json:"include_repos,omitempty" yaml:"include_repos,omitempty"`
	ExcludeRepos    []string `json:"exclude_repos,omitempty" yaml:"exclude_repos,omitempty"`
	IncludeTags     []string `json:"include_tags,omitempty" yaml:"include_tags,omitempty"`
	ExcludeTags     []string `json:"exclude_tags,omitempty" yaml:"exclude_tags,omitempty"`
	MaxAgeDays      int      `json:"max_age_days,omitempty" yaml:"max_age_days,omitempty"`
	MinLastPullDays int      `json:"min_last_pull_days,omitempty" yaml:"min_last_pull_days,omitempty"`
}

// LoadConfig reads, parses, and validates a migration.yaml from disk.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read %q: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return Config{}, fmt.Errorf("parse %q: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// Validate checks the invariants the planner relies on.
func (c Config) Validate() error {
	if c.MigrationID == "" {
		return errors.New("migration_id is required")
	}
	if c.Source.URL == "" {
		return errors.New("source.url is required")
	}
	if !strings.HasPrefix(c.Source.URL, "http://") && !strings.HasPrefix(c.Source.URL, "https://") {
		return fmt.Errorf("source.url %q must start with http:// or https://", c.Source.URL)
	}
	if c.RoutesFile == "" {
		return errors.New("routes_file is required")
	}
	return nil
}

// ValidateForApply enforces the additional `apply` requirements.
func (c Config) ValidateForApply() error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.Apply.SourceAuthSecret == "" {
		return errors.New("apply.source_auth_secret is required for `apply`")
	}
	if c.Apply.RoutesConfigMap == "" {
		return errors.New("apply.routes_config_map is required for `apply`")
	}
	return nil
}
