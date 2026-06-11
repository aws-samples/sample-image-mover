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

package route

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"
)

// Destination is what a Resolver returns for a given source repository.
type Destination struct {
	// Account is the destination AWS account ID (12 digits, kept as a string
	// so leading zeros never get clipped).
	Account string

	// Region is the destination AWS region (e.g. "us-west-2").
	Region string

	// Repository is the rendered destination repository name (the result of
	// applying the matching rule's dest_repo_template to the source repo).
	Repository string

	// MatchedRule is the index of the rule that matched (-1 means the default).
	// Useful for audit/logging — the engine records this so operators can trace
	// "why did this image land in account X?" back to a specific rule.
	MatchedRule int
}

// File is the YAML on-disk shape: a default destination plus an ordered list
// of rules. First-match-wins; falls back to the default. dest_repo_template
// supports the placeholder "{source_repo}".
type File struct {
	Default Rule   `json:"default"`
	Rules   []Rule `json:"rules,omitempty"`
}

// Rule is one entry in either the default slot or the ordered rules list.
type Rule struct {
	// Match is a path.Match-style glob applied to the source repo path.
	// Required for entries in `rules`; ignored on the default entry.
	Match string `json:"match,omitempty"`

	Account string `json:"account"`
	Region  string `json:"region"`

	// DestRepoTemplate may contain "{source_repo}". If empty, defaults to
	// "{source_repo}" (i.e. the destination keeps the source path).
	DestRepoTemplate string `json:"dest_repo_template,omitempty"`
}

// Resolver maps source repository paths to destination ECR registries.
//
// Resolvers are safe for concurrent use; Reload swaps the rule set atomically
// so in-flight Resolve calls never see a half-loaded configuration.
type Resolver struct {
	path string

	mu   sync.RWMutex
	file File
}

// NewFromFile reads routes.yaml from disk and returns a Resolver bound to that path.
func NewFromFile(filePath string) (*Resolver, error) {
	r := &Resolver{path: filePath}
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// NewFromBytes builds a Resolver directly from YAML bytes. Useful for tests
// and for callers that mount the rules from a Kubernetes ConfigMap and want to
// pass the data in without writing it to a file.
func NewFromBytes(data []byte) (*Resolver, error) {
	var f File
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("route: parse YAML: %w", err)
	}
	if err := validate(&f); err != nil {
		return nil, err
	}
	return &Resolver{file: f}, nil
}

// Reload re-reads the file the Resolver was constructed with and atomically
// swaps in the new rule set. Returns an error without modifying the Resolver
// if the new file is missing, malformed, or invalid.
func (r *Resolver) Reload() error {
	if r.path == "" {
		return errors.New("route: Resolver was not constructed from a file; cannot Reload")
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		return fmt.Errorf("route: read %q: %w", r.path, err)
	}
	var f File
	if err := yaml.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("route: parse %q: %w", r.path, err)
	}
	if err := validate(&f); err != nil {
		return err
	}
	r.mu.Lock()
	r.file = f
	r.mu.Unlock()
	return nil
}

// Resolve returns the destination for a source repository. The first rule
// whose Match glob matches sourceRepo wins; if none match, the default applies.
func (r *Resolver) Resolve(sourceRepo string) (Destination, error) {
	if sourceRepo == "" {
		return Destination{}, errors.New("route: sourceRepo is empty")
	}

	r.mu.RLock()
	f := r.file
	r.mu.RUnlock()

	for i, rule := range f.Rules {
		ok, err := matchGlob(rule.Match, sourceRepo)
		if err != nil {
			return Destination{}, fmt.Errorf("route: rule %d match %q: %w", i, rule.Match, err)
		}
		if ok {
			return buildDest(rule, sourceRepo, i), nil
		}
	}
	return buildDest(f.Default, sourceRepo, -1), nil
}

func buildDest(rule Rule, sourceRepo string, ruleIdx int) Destination {
	tmpl := rule.DestRepoTemplate
	if tmpl == "" {
		tmpl = "{source_repo}"
	}
	return Destination{
		Account:     rule.Account,
		Region:      rule.Region,
		Repository:  strings.ReplaceAll(tmpl, "{source_repo}", sourceRepo),
		MatchedRule: ruleIdx,
	}
}

// matchGlob applies path.Match across path segments. path.Match treats "/"
// as a separator boundary that "*" cannot cross, which is what we want:
// "team-payments/*" should match "team-payments/api" but not "team-payments/api/v2".
// For prefix-style "team-*/**"-shaped patterns, callers can use multiple rules.
func matchGlob(pattern, value string) (bool, error) {
	if pattern == "" {
		return false, errors.New("empty match pattern")
	}
	ok, err := path.Match(pattern, value)
	if err != nil {
		return false, err
	}
	return ok, nil
}

// validate enforces the invariants the resolver depends on at runtime.
func validate(f *File) error {
	if f.Default.Account == "" || f.Default.Region == "" {
		return errors.New("route: default.account and default.region are required")
	}
	for i, rule := range f.Rules {
		if rule.Match == "" {
			return fmt.Errorf("route: rules[%d].match is required", i)
		}
		if _, err := path.Match(rule.Match, ""); err != nil {
			return fmt.Errorf("route: rules[%d].match %q is not a valid glob: %w", i, rule.Match, err)
		}
		if rule.Account == "" || rule.Region == "" {
			return fmt.Errorf("route: rules[%d].account and rules[%d].region are required", i, i)
		}
	}
	return nil
}
