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

package filter

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

// Candidate is the input each predicate sees. It's intentionally small and
// independent of go-containerregistry types so callers can test the filter
// chain without touching a real registry.
//
// CreatedAt is the manifest config `created` field (the image's build
// timestamp). LastPullAt is sourced from Distribution access logs, not the
// /metrics endpoint — see docs/03-shared-engine.md.
//
// A nil CreatedAt or LastPullAt means "no signal available". The age and
// last-pull predicates degrade to admit-with-reason in that case so a missing
// log pipeline doesn't cause the planner to drop everything on the floor.
type Candidate struct {
	Repository string
	Tag        string
	Digest     string
	CreatedAt  *time.Time
	LastPullAt *time.Time
}

// Decision is the outcome of running a predicate (or a Chain of predicates).
//
// Reason is filled in for both Admit=true and Admit=false so the planner can
// log "admitted because matched team-*/*" alongside "skipped because tag did
// not match include list". This is what feeds Job.Filters in the audit trail.
type Decision struct {
	Admit  bool
	Reason string
}

// Predicate is the unit a Chain composes. Returning the predicate's name as
// part of the Decision.Reason lets the engine emit the
// `image_mover_filter_skipped_total{filter}` metric without extra glue.
type Predicate interface {
	// Name uniquely identifies the predicate for metrics and logs.
	Name() string
	// Eval inspects c and returns the decision.
	Eval(c Candidate) Decision
}

// Chain runs predicates in order and short-circuits on the first rejection.
// An empty Chain admits everything.
type Chain struct {
	predicates []Predicate
}

// NewChain constructs a Chain in the order given. The order matters for two
// reasons: (1) cheap predicates (name globs) should run before expensive ones
// (those that require a manifest fetch), and (2) the first rejection wins, so
// the most informative reason for a skip should fire first.
func NewChain(p ...Predicate) *Chain { return &Chain{predicates: p} }

// Eval runs the chain, returning the first rejection or an admit with the
// last predicate's reason if every predicate admits.
func (ch *Chain) Eval(c Candidate) Decision {
	if len(ch.predicates) == 0 {
		return Decision{Admit: true, Reason: "no filters configured"}
	}
	last := Decision{Admit: true}
	for _, p := range ch.predicates {
		d := p.Eval(c)
		if !d.Admit {
			return Decision{Admit: false, Reason: p.Name() + ": " + d.Reason}
		}
		last = Decision{Admit: true, Reason: p.Name() + ": " + d.Reason}
	}
	return last
}

// Names returns the predicate names in chain order. The planner uses this to
// populate Job.Filters for audit ("which filters admitted this job").
func (ch *Chain) Names() []string {
	out := make([]string, 0, len(ch.predicates))
	for _, p := range ch.predicates {
		out = append(out, p.Name())
	}
	return out
}

// repoGlob filters on the repository path.
type repoGlob struct {
	include []string
	exclude []string
}

// RepoGlob admits a candidate when its repository matches at least one
// include pattern (an empty include slice means "match all") and matches no
// exclude pattern. Patterns are path.Match-style globs, so "*" does not cross
// "/" — see docs/03-shared-engine.md for the routing-side rationale.
func RepoGlob(include, exclude []string) (Predicate, error) {
	if err := validateGlobs("include_repos", include); err != nil {
		return nil, err
	}
	if err := validateGlobs("exclude_repos", exclude); err != nil {
		return nil, err
	}
	return &repoGlob{include: include, exclude: exclude}, nil
}

func (p *repoGlob) Name() string { return "repo_glob" }

func (p *repoGlob) Eval(c Candidate) Decision {
	if c.Repository == "" {
		return Decision{Admit: false, Reason: "candidate has no repository"}
	}
	if len(p.include) > 0 {
		matched, pat := matchAny(p.include, c.Repository)
		if !matched {
			return Decision{Admit: false, Reason: fmt.Sprintf("repo %q matched no include pattern", c.Repository)}
		}
		_ = pat
	}
	if matched, pat := matchAny(p.exclude, c.Repository); matched {
		return Decision{Admit: false, Reason: fmt.Sprintf("repo %q matched exclude pattern %q", c.Repository, pat)}
	}
	return Decision{Admit: true, Reason: fmt.Sprintf("repo %q admitted", c.Repository)}
}

// tagGlob filters on the tag string.
type tagGlob struct {
	include []string
	exclude []string
}

// TagGlob is the tag-name equivalent of RepoGlob. Empty include means "all tags".
func TagGlob(include, exclude []string) (Predicate, error) {
	if err := validateGlobs("include_tags", include); err != nil {
		return nil, err
	}
	if err := validateGlobs("exclude_tags", exclude); err != nil {
		return nil, err
	}
	return &tagGlob{include: include, exclude: exclude}, nil
}

func (p *tagGlob) Name() string { return "tag_glob" }

func (p *tagGlob) Eval(c Candidate) Decision {
	if c.Tag == "" {
		return Decision{Admit: false, Reason: "candidate has no tag"}
	}
	if len(p.include) > 0 {
		if matched, _ := matchAny(p.include, c.Tag); !matched {
			return Decision{Admit: false, Reason: fmt.Sprintf("tag %q matched no include pattern", c.Tag)}
		}
	}
	if matched, pat := matchAny(p.exclude, c.Tag); matched {
		return Decision{Admit: false, Reason: fmt.Sprintf("tag %q matched exclude pattern %q", c.Tag, pat)}
	}
	return Decision{Admit: true, Reason: fmt.Sprintf("tag %q admitted", c.Tag)}
}

// maxAge admits images whose CreatedAt is within the last N days.
//
// MaxAgeDays of 0 disables the filter. A nil CreatedAt is admitted with a
// "no signal" reason so a registry that doesn't surface manifest config dates
// (e.g., signature/SBOM artifacts that lack the field) doesn't cause the run
// to drop everything.
type maxAge struct {
	days int
	now  func() time.Time
}

// MaxAge admits when CreatedAt is at most `days` ago. days <= 0 returns nil
// (no predicate added).
func MaxAge(days int) Predicate {
	if days <= 0 {
		return nil
	}
	return &maxAge{days: days, now: time.Now}
}

func (p *maxAge) Name() string { return "max_age" }

func (p *maxAge) Eval(c Candidate) Decision {
	if c.CreatedAt == nil {
		return Decision{Admit: true, Reason: "no created timestamp; admitting"}
	}
	age := p.now().Sub(*c.CreatedAt)
	cutoff := time.Duration(p.days) * 24 * time.Hour
	if age > cutoff {
		return Decision{Admit: false, Reason: fmt.Sprintf("image is %s old (> %d days)", age.Truncate(time.Hour), p.days)}
	}
	return Decision{Admit: true, Reason: fmt.Sprintf("image is %s old (<= %d days)", age.Truncate(time.Hour), p.days)}
}

// minLastPull admits images pulled within the last N days.
//
// As with MaxAge, a nil LastPullAt is admitted with a warning-style reason so
// the planner can log it but won't refuse to migrate. This is the documented
// degradation when the Distribution access log pipeline is unavailable.
type minLastPull struct {
	days int
	now  func() time.Time
}

// MinLastPull admits when LastPullAt is at most `days` ago. days <= 0 returns nil.
func MinLastPull(days int) Predicate {
	if days <= 0 {
		return nil
	}
	return &minLastPull{days: days, now: time.Now}
}

func (p *minLastPull) Name() string { return "min_last_pull" }

func (p *minLastPull) Eval(c Candidate) Decision {
	if c.LastPullAt == nil {
		return Decision{Admit: true, Reason: "no last-pull signal; admitting (warning)"}
	}
	age := p.now().Sub(*c.LastPullAt)
	cutoff := time.Duration(p.days) * 24 * time.Hour
	if age > cutoff {
		return Decision{Admit: false, Reason: fmt.Sprintf("last pulled %s ago (> %d days)", age.Truncate(time.Hour), p.days)}
	}
	return Decision{Admit: true, Reason: fmt.Sprintf("last pulled %s ago (<= %d days)", age.Truncate(time.Hour), p.days)}
}

// referrerTagSkip rejects tags shaped like cosign / OCI 1.1 referrer
// artifacts so the planner doesn't migrate them as top-level images.
//
// Two tag shapes are matched:
//   - "sha256-<hex>"            — the OCI 1.1 fallback tag (cosign 2.x,
//     oras attach, etc.) holds an image index
//     that lists every referrer for the parent.
//   - "sha256-<hex>.{sig,sbom,att}" — legacy cosign suffix tags.
//
// The engine's referrer-copy path discovers and migrates these as children
// of their parent image; without this filter the planner would also create
// a top-level Job for each one, double-migrating them under the wrong
// relationship and surfacing zero referrers for the parent.
type referrerTagSkip struct{}

// SkipReferrerTags returns the predicate above. It's always-on by default
// in the planner; users opt out via spec.includeReferrerTags=true.
func SkipReferrerTags() Predicate { return &referrerTagSkip{} }

func (p *referrerTagSkip) Name() string { return "referrer_tag_skip" }

func (p *referrerTagSkip) Eval(c Candidate) Decision {
	if isReferrerTag(c.Tag) {
		return Decision{Admit: false, Reason: fmt.Sprintf("tag %q is a referrer artifact (set spec.includeReferrerTags=true to override)", c.Tag)}
	}
	return Decision{Admit: true, Reason: "tag is not a referrer artifact"}
}

// isReferrerTag returns true for the OCI 1.1 fallback tag and the three
// legacy cosign suffix tags. Anything else is a normal image tag.
func isReferrerTag(tag string) bool {
	if !strings.HasPrefix(tag, "sha256-") {
		return false
	}
	// sha256- prefix + 64 hex chars is the bare fallback tag.
	// sha256- prefix + 64 hex chars + ".sig" / ".sbom" / ".att" is legacy cosign.
	const minLen = len("sha256-") + 64
	if len(tag) < minLen {
		return false
	}
	rest := tag[len("sha256-"):]
	// Take the first 64 chars and check they're hex.
	if len(rest) < 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := rest[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	suffix := rest[64:]
	switch suffix {
	case "", ".sig", ".sbom", ".att":
		return true
	}
	return false
}

// matchAny returns (true, pattern) for the first pattern that matches value.
func matchAny(patterns []string, value string) (bool, string) {
	for _, pat := range patterns {
		ok, err := path.Match(pat, value)
		if err == nil && ok {
			return true, pat
		}
	}
	return false, ""
}

func validateGlobs(field string, patterns []string) error {
	for i, pat := range patterns {
		if pat == "" {
			return fmt.Errorf("filter: %s[%d] is empty", field, i)
		}
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("filter: %s[%d]=%q is not a valid glob: %w", field, i, pat, err)
		}
	}
	return nil
}

// ErrInvalidPattern is returned by RepoGlob/TagGlob when a pattern is not a
// valid path.Match glob. Exposed so the controller can surface CRD validation
// problems with a useful error type.
var ErrInvalidPattern = errors.New("filter: invalid glob pattern")
