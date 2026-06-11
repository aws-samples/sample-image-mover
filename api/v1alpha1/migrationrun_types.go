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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MigrationRunSpec defines the desired state of MigrationRun.
//
// Spec is immutable after creation except for the `pause` field. The controller
// regenerates the plan from this spec; it does not trust a plan supplied externally.
type MigrationRunSpec struct {
	// MigrationID groups state-store entries for this run. Required, immutable.
	// +kubebuilder:validation:MinLength=1
	MigrationID string `json:"migrationId"`

	// Source describes the Distribution registry to read from.
	// +required
	Source SourceSpec `json:"source"`

	// RoutesConfigMapRef references a ConfigMap containing the routes.yaml
	// that maps source repositories to destination ECR registries.
	// +required
	RoutesConfigMapRef ConfigMapRef `json:"routesConfigMapRef"`

	// Filters select which (repo, tag) pairs participate in this run.
	// +optional
	Filters Filters `json:"filters,omitempty"`

	// Concurrency tunes the engine's worker pool and rate limiters.
	// +optional
	Concurrency Concurrency `json:"concurrency,omitempty"`

	// Retries controls per-job retry behavior on transient failures.
	// +optional
	Retries Retries `json:"retries,omitempty"`

	// DryRun, when true, computes the plan and reports it without copying.
	// +optional
	DryRun bool `json:"dryRun,omitempty"`

	// DisableReferrers, when true, skips copying signatures, SBOMs, and attestations
	// alongside each image. Default is false. Only set this for debugging or when
	// stripping signatures is intentional — confirm the security implications first.
	// +optional
	DisableReferrers bool `json:"disableReferrers,omitempty"`

	// IncludeReferrerTags, when true, disables the planner's default skip of
	// tags shaped like cosign/OCI 1.1 referrer artifacts (sha256-<hex> and
	// sha256-<hex>.{sig,sbom,att}). The default (false) skips those tags
	// because they're side-channel storage for referrers — the engine
	// discovers and copies them automatically as children of their parent
	// image. Setting this to true makes the planner treat them as top-level
	// migration candidates, which is rarely what you want.
	// +optional
	IncludeReferrerTags bool `json:"includeReferrerTags,omitempty"`

	// Pause, when true, halts dispatch of new jobs. In-flight jobs run to completion.
	// This is the only field the controller honors as mutable post-creation.
	// +optional
	Pause bool `json:"pause,omitempty"`
}

// SourceSpec describes how to reach the source Distribution registry.
type SourceSpec struct {
	// URL of the source registry, e.g. "https://registry.internal.example.com".
	// +kubebuilder:validation:Pattern=`^https?://`
	URL string `json:"url"`

	// AuthSecretRef points at a Secret containing basic-auth or bearer credentials.
	// +required
	AuthSecretRef SecretRef `json:"authSecretRef"`
}

// SecretRef is a typed namespaced reference to a corev1.Secret.
type SecretRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// ConfigMapRef is a typed namespaced reference to a corev1.ConfigMap.
type ConfigMapRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// Filters narrow which images the controller plans for this run.
//
// Repo and tag patterns use glob semantics (`*`, `?`, `[abc]`). Includes are applied
// before excludes. An empty IncludeRepos / IncludeTags slice means "match all".
type Filters struct {
	// +optional
	IncludeRepos []string `json:"includeRepos,omitempty"`
	// +optional
	ExcludeRepos []string `json:"excludeRepos,omitempty"`
	// +optional
	IncludeTags []string `json:"includeTags,omitempty"`
	// +optional
	ExcludeTags []string `json:"excludeTags,omitempty"`

	// MaxAgeDays skips images whose manifest config `created` field is older than N days.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxAgeDays int32 `json:"maxAgeDays,omitempty"`

	// MinLastPullDays skips images not pulled in the last N days. Sourced from the
	// Distribution access logs; if that pipeline is unavailable, the filter degrades
	// to "admit all" with a warning.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinLastPullDays int32 `json:"minLastPullDays,omitempty"`
}

// Concurrency caps in the worker pool and rate limiters.
type Concurrency struct {
	// +kubebuilder:validation:Minimum=1
	// +optional
	Workers int32 `json:"workers,omitempty"`

	// +kubebuilder:validation:Minimum=1
	// +optional
	PerDestAccountPushesPerSec int32 `json:"perDestAccountPushesPerSec,omitempty"`

	// +kubebuilder:validation:Minimum=1
	// +optional
	PerSourcePullsPerSec int32 `json:"perSourcePullsPerSec,omitempty"`
}

// BackoffStrategy enumerates retry backoff strategies the controller understands.
// +kubebuilder:validation:Enum=exponential;constant
type BackoffStrategy string

const (
	BackoffExponential BackoffStrategy = "exponential"
	BackoffConstant    BackoffStrategy = "constant"
)

// Retries controls per-job retry behavior.
type Retries struct {
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxAttempts int32 `json:"maxAttempts,omitempty"`

	// +optional
	Backoff BackoffStrategy `json:"backoff,omitempty"`

	// InitialDelay is parsed as a Go duration string (e.g. "5s").
	// +optional
	InitialDelay string `json:"initialDelay,omitempty"`

	// MaxDelay is parsed as a Go duration string (e.g. "5m").
	// +optional
	MaxDelay string `json:"maxDelay,omitempty"`
}

// MigrationRunPhase enumerates the high-level phases of a run.
// +kubebuilder:validation:Enum=Pending;Planning;Running;Succeeded;Failed;Paused
type MigrationRunPhase string

const (
	PhasePending   MigrationRunPhase = "Pending"
	PhasePlanning  MigrationRunPhase = "Planning"
	PhaseRunning   MigrationRunPhase = "Running"
	PhaseSucceeded MigrationRunPhase = "Succeeded"
	PhaseFailed    MigrationRunPhase = "Failed"
	PhasePaused    MigrationRunPhase = "Paused"
)

// Totals summarize per-job counters for the whole run.
type Totals struct {
	Planned    int64 `json:"planned"`
	Succeeded  int64 `json:"succeeded"`
	Skipped    int64 `json:"skipped"`
	Failed     int64 `json:"failed"`
	InProgress int64 `json:"inProgress"`
}

// MigrationRunStatus is the observed state of a MigrationRun.
type MigrationRunStatus struct {
	// Phase is the run's current high-level state.
	// +optional
	Phase MigrationRunPhase `json:"phase,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// +optional
	Totals Totals `json:"totals,omitempty"`

	// SummaryArtifactURL is set on terminal phases to the location (typically s3://)
	// where the run's CSV + JSON summary was written.
	// +optional
	SummaryArtifactURL string `json:"summaryArtifactURL,omitempty"`

	// ObservedGeneration is the most recent .metadata.generation the controller has acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions follow the standard Kubernetes condition convention.
	// Common types: "Planned", "Progressing", "Succeeded", "Failed".
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mr
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Planned",type="integer",JSONPath=".status.totals.planned"
// +kubebuilder:printcolumn:name="Succeeded",type="integer",JSONPath=".status.totals.succeeded"
// +kubebuilder:printcolumn:name="Failed",type="integer",JSONPath=".status.totals.failed"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// MigrationRun is the Schema for the migrationruns API.
type MigrationRun struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec MigrationRunSpec `json:"spec"`

	// +optional
	Status MigrationRunStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// MigrationRunList contains a list of MigrationRun.
type MigrationRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []MigrationRun `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MigrationRun{}, &MigrationRunList{})
}
