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

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

// ScaleoutEngineRunner is the Runner used in --execution-mode=scaleout
// (PRD docs/04-prd-scale-out.md §6.2). On Start it:
//
//  1. Writes the run's planned Jobs to the DDB manifest row
//     (state.Store.PutManifest).
//  2. Creates a ConfigMap in the operator namespace holding the
//     worker's run-config YAML.
//  3. Creates a batch/v1 Job with parallelism=spec.concurrency.workers,
//     pod anti-affinity on hostname, and an ownerRef from the
//     ConfigMap to the Job so K8s GC handles cleanup.
//
// The reconciler keeps polling DDB via the existing snapshot loop,
// the same shape it does in --execution-mode=in-pod.
type ScaleoutEngineRunner struct {
	// Client is the controller-runtime client used to create
	// ConfigMap + Job objects.
	Client ctrlclient.Client

	// Store is the same Store the workers will read manifest +
	// JobResult rows from.
	Store state.Store

	// Namespace is the operator namespace where the K8s Job and
	// ConfigMap are created. Workers always run in the same
	// namespace as the operator.
	Namespace string

	// WorkerImage is the container image to run for worker pods.
	// In v1 the operator and worker share the same image; the
	// difference is the entrypoint (the chart sets ENTRYPOINT
	// /worker for the worker pod template).
	WorkerImage string

	// WorkerImagePullPolicy mirrors the chart's image.pullPolicy
	// for the worker pod. Defaults to "IfNotPresent".
	WorkerImagePullPolicy corev1.PullPolicy

	// WorkerServiceAccountName is the SA the worker pods use.
	// Reuses the operator's SA in v1 — same Pod Identity
	// association → same IAM role → same ECR/DDB access.
	WorkerServiceAccountName string

	// PushgatewayURL is forwarded to each worker via the run-config
	// ConfigMap so workers know where to push their metrics.
	// Empty disables Pushgateway in the worker (the in-pod path).
	PushgatewayURL string

	// SourceCredsSecretName / SourceCredsSecretKeys gives workers a
	// Secret to mount at /etc/source-creds. The reconciler doesn't
	// own the Secret — operators provide it via spec.source.authSecretRef
	// — but it does refer to it in the worker pod template.
	// SourceCredsSecretName is set per-Start from PlannedRun.

	// StateBackend / StateTable controls the worker's state.Store
	// configuration. Mirrors the operator's --state-backend /
	// --state-table flags.
	StateBackend string
	StateTable   string

	// ECRRoleName is the per-account role name workers AssumeRole
	// into for ECR auth (e.g. "image-mover"). Identical to the
	// operator's --ecr-role-name flag.
	ECRRoleName string

	BaseLogger logr.Logger

	// Metrics records job-level counters. The worker pods own the
	// happy-path RecordJob calls (Succeeded/Skipped/Failed for jobs
	// that actually ran), but a run that fails during *setup* —
	// PutManifest / ConfigMap / Job create errors — never starts a
	// worker, so without this the failure would be invisible to
	// Prometheus (it'd only show up in the CR status). failRun uses
	// this to emit image_mover_jobs_total{status="Failed"} for every
	// planned job so the analytics error-rate reflects setup failures
	// too. Nil-safe: RecordJob no-ops on a nil receiver.
	Metrics *metrics.Collectors

	// PollInterval controls how often the snapshot goroutine
	// reads DDB. Mirrors EngineRunner's tick. Zero falls back to
	// a sensible default.
	PollInterval time.Duration

	// WorkerResources is the ResourceRequirements applied to the
	// worker container. Empty fields fall back to the documented
	// defaults: 500m/256Mi requests, 2/1Gi limits. Operators with
	// large images (≥1 GiB layers) typically bump the memory limit
	// to 2 GiB so go-containerregistry's parallel layer-upload
	// buffers don't push the worker into OOM territory.
	WorkerResources corev1.ResourceRequirements
}

// Start implements Runner.
func (r *ScaleoutEngineRunner) Start(parent context.Context, planned *PlannedRun) RunHandle {
	ctx, cancel := context.WithCancel(parent)
	jobs := planned.Plan.Jobs
	h := &inMemoryHandle{
		done:      make(chan struct{}),
		cancelCtx: cancel,
		snap:      translateResult(int64(len(jobs)), 0, 0, 0),
	}

	log := r.BaseLogger.WithValues("migration_id", planned.MigrationID)

	// 1. Write the manifest. Without this the worker's GetManifest
	// returns ErrNotFound and the K8s Job's pods would no-op.
	if err := r.Store.PutManifest(ctx, planned.MigrationID, jobs); err != nil {
		log.Error(err, "scaleout: PutManifest failed")
		go r.failRun(h, jobs)
		return h
	}

	// 1a. Resumability short-circuit. If every job in the plan is
	// already in a terminal Succeeded/Skipped state from a prior
	// run, there's no work for workers to do — Store.Claim would
	// reject every row (terminal status is off-limits) and the
	// pods would exit completed=0. Skip the Job creation entirely,
	// immediately mark the run as Skipped (the snapshot translator
	// already reclassifies pre-run Succeeded as this-run Skipped),
	// and close the done channel so the reconciler transitions to
	// terminal phase on its next reconcile.
	//
	// This saves: 4+ pod-schedules per run (Karpenter often spins up
	// fresh nodes to satisfy hostname anti-affinity), N×workers DDB
	// Claim conditional-write attempts that all fail, and the
	// per-instance metric noise from workers walking an empty queue.
	if r.allJobsAlreadyTerminal(ctx, jobIDsFromPlan(jobs)) {
		log.Info("scaleout: all planned jobs already terminal — short-circuiting (no Job creation)")
		go r.shortCircuitRun(h, len(jobs))
		return h
	}

	// 2. Create the run-config ConfigMap.
	cm, err := r.buildRunConfig(planned)
	if err != nil {
		log.Error(err, "scaleout: build run-config")
		go r.failRun(h, jobs)
		return h
	}
	if err := r.Client.Create(ctx, cm); err != nil && !apierrors.IsAlreadyExists(err) {
		log.Error(err, "scaleout: Create ConfigMap")
		go r.failRun(h, jobs)
		return h
	}

	// 3. Create the K8s Job with ownerRef from the ConfigMap to the Job.
	//
	// On a successful Create, the apiserver mutates `job` in place with
	// the assigned UID — no re-Get needed. We only fall back to Get on
	// AlreadyExists (idempotent re-reconcile of the same plan). A
	// previous version always re-Got the Job here, which raced against
	// the controller-runtime cache: Create returns 200 but the cached
	// list watch hadn't observed the object yet, so Get returned
	// NotFound and we tripped failRun even though the K8s Job ran fine
	// and workers persisted Succeeded JobResults to DDB. Use the UID
	// from Create directly to avoid the cache lag.
	job := r.buildJob(planned, cm.Name)
	switch err := r.Client.Create(ctx, job); {
	case err == nil:
		// job.UID is now populated.
	case apierrors.IsAlreadyExists(err):
		// Re-reconcile of the same plan; pull the existing Job's UID
		// for the ConfigMap ownerRef. A Get failure here is treated
		// the same as an Update failure below — non-fatal; the run
		// proceeds without the ConfigMap-→-Job ownerRef.
		if gerr := r.Client.Get(ctx, ctrlclient.ObjectKeyFromObject(job), job); gerr != nil {
			log.Error(gerr, "scaleout: Get existing Job for ownerRef (non-fatal)")
		}
	default:
		log.Error(err, "scaleout: Create Job")
		go r.failRun(h, jobs)
		return h
	}
	if job.UID != "" {
		cm.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "batch/v1",
			Kind:       "Job",
			Name:       job.Name,
			UID:        job.UID,
			Controller: ptrTrue(),
		}}
		if err := r.Client.Update(ctx, cm); err != nil {
			log.Error(err, "scaleout: Update ConfigMap ownerRef")
			// Non-fatal — the run will work, the ConfigMap just won't
			// GC with the Job. Operators can clean it up by hand.
		}
	}

	// Snapshot loop: same shape as EngineRunner. Workers write
	// JobResults to DDB; we poll GetMany on the plan IDs and
	// translate counts. We capture the run's start time here (on the
	// first goroutine tick we'd already have lost a few ms of races
	// with worker writes) so refreshSnapshot can distinguish
	// "succeeded by THIS run" from "succeeded by an earlier run we
	// short-circuited via the resumability fast path."
	runStartedAt := time.Now()
	go func() {
		defer close(h.done)
		t := time.NewTicker(pollInterval(r.PollInterval))
		defer t.Stop()
		ids := jobIDsFromPlan(jobs)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if r.refreshSnapshot(ctx, h, ids, len(jobs), runStartedAt) {
					return
				}
			}
		}
	}()

	return h
}

// refreshSnapshot updates h.snap from DDB. Returns true when every
// Job has reached a terminal state (Succeeded+Skipped+Failed ==
// planned), at which point the snapshot loop exits.
//
// runStartedAt is when this run's snapshot loop began. JobResults
// whose UpdatedAt predates it must have been written by an earlier
// run (cross-product idempotency or a re-applied CR with the same
// plan) — this run's workers got Claim-rejected on those rows and
// skipped them, not migrated them. Counting them as Skipped for
// THIS run keeps `kubectl get migrationrun` honest about what the
// current run actually did. The underlying JobResult is unchanged;
// `image-mover-bulk report` and the S3 summary artifact still see
// the canonical Succeeded record.
func (r *ScaleoutEngineRunner) refreshSnapshot(ctx context.Context, h *inMemoryHandle, ids []string, planned int, runStartedAt time.Time) bool {
	results, err := r.Store.GetMany(ctx, ids)
	if err != nil {
		return false
	}
	var succ, skip, fail int64
	for _, jr := range results {
		switch jr.Status {
		case mover.StatusSucceeded:
			if !jr.UpdatedAt.IsZero() && jr.UpdatedAt.Before(runStartedAt) {
				skip++
			} else {
				succ++
			}
		case mover.StatusSkipped:
			skip++
		case mover.StatusFailed:
			fail++
		}
	}
	h.update(translateResult(int64(planned), succ, skip, fail))
	return int(succ+skip+fail) >= planned
}

// failRun marks every job as Failed in the snapshot and closes the
// done channel. Used when the K8s/DDB setup fails before any worker
// has had a chance to run.
//
// It also emits one image_mover_jobs_total{status="Failed"} per
// planned job, attributed to each job's dest account. Without this
// the failure is only visible in the CR status — no worker ran, so
// no RecordJob fired — and the analytics error-rate (which reads the
// jobs counter) would under-count setup failures. The metric carries
// no migration_id label (the controller's /metrics is scraped, not
// pushed per-run), which is fine: the analytics error-rate is
// operator-wide.
func (r *ScaleoutEngineRunner) failRun(h *inMemoryHandle, jobs []mover.Job) {
	for _, j := range jobs {
		// bytes=0, duration=0: a setup failure moved no data and has
		// no meaningful per-job latency.
		r.Metrics.RecordJob(string(mover.StatusFailed), j.DestAccount, 0, 0)
	}
	h.update(RunSnapshot{Planned: int64(len(jobs)), Failed: int64(len(jobs))})
	close(h.done)
}

// allJobsAlreadyTerminal returns true when every Job.ID in ids has a
// JobResult in the store with terminal Succeeded or Skipped status.
// Treats any read error or any non-terminal/missing row as "not all
// terminal" — the safe answer is "go ahead and run workers" because
// Store.Claim is the canonical gate against double-copies.
//
// Empty ids returns false because a zero-job run isn't really a
// short-circuit candidate (and would otherwise short-circuit the
// "you submitted a CR with an empty plan" bug into a silent
// Succeeded, which would be confusing).
func (r *ScaleoutEngineRunner) allJobsAlreadyTerminal(ctx context.Context, ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	results, err := r.Store.GetMany(ctx, ids)
	if err != nil {
		return false
	}
	if len(results) < len(ids) {
		return false
	}
	terminal := 0
	for _, jr := range results {
		switch jr.Status {
		case mover.StatusSucceeded, mover.StatusSkipped:
			terminal++
		}
	}
	return terminal == len(ids)
}

// shortCircuitRun marks every job as Skipped in the snapshot and
// closes the done channel. Used when allJobsAlreadyTerminal returned
// true so we skip Job creation entirely. The reconciler's next tick
// reads `succ+skip+fail >= planned` and transitions the CR to
// Succeeded, populating the summary artifact from the existing
// JobResults. No K8s Job, no worker pods, no DDB write churn.
func (r *ScaleoutEngineRunner) shortCircuitRun(h *inMemoryHandle, planned int) {
	h.update(RunSnapshot{Planned: int64(planned), Skipped: int64(planned)})
	close(h.done)
}

// buildRunConfig produces the ConfigMap that workers mount as their
// run config. The schema is the cmd/worker/main.go runConfig struct;
// any change there must round-trip through this code.
func (r *ScaleoutEngineRunner) buildRunConfig(planned *PlannedRun) (*corev1.ConfigMap, error) {
	type retriesConfig struct {
		MaxAttempts  int    `json:"maxAttempts"`
		InitialDelay string `json:"initialDelay"`
		MaxDelay     string `json:"maxDelay"`
	}
	type stateConfig struct {
		Backend string `json:"backend"`
		Table   string `json:"table,omitempty"`
	}
	type runConfig struct {
		MigrationID                string         `json:"migrationId"`
		SourceURL                  string         `json:"sourceURL"`
		SourceInsecure             bool           `json:"sourceInsecure,omitempty"`
		SourceCredsPath            string         `json:"sourceCredsPath"`
		ECRRoleName                string         `json:"ecrRoleName"`
		DisableReferrers           bool           `json:"disableReferrers,omitempty"`
		PerDestAccountPushesPerSec int            `json:"perDestAccountPushesPerSec,omitempty"`
		PerSourcePullsPerSec       int            `json:"perSourcePullsPerSec,omitempty"`
		Retries                    *retriesConfig `json:"retries,omitempty"`
		State                      stateConfig    `json:"state"`
		PushgatewayURL             string         `json:"pushgatewayURL,omitempty"`
	}

	cfg := runConfig{
		MigrationID:                planned.MigrationID,
		SourceURL:                  planned.SourceURL,
		SourceInsecure:             planned.SourceInsecure,
		SourceCredsPath:            "/etc/source-creds",
		ECRRoleName:                r.ECRRoleName,
		DisableReferrers:           planned.DisableReferrers,
		PerDestAccountPushesPerSec: planned.PerDestAccountPushesPerSec,
		PerSourcePullsPerSec:       planned.PerSourcePullsPerSec,
		State: stateConfig{
			Backend: r.StateBackend,
			Table:   r.StateTable,
		},
		PushgatewayURL: r.PushgatewayURL,
	}

	out, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal run config: %w", err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runConfigCMName(planned.MigrationID),
			Namespace: r.Namespace,
			Labels: map[string]string{
				labelMigrationID: planned.MigrationID,
				labelComponent:   "worker-runconfig",
			},
		},
		Data: map[string]string{
			"runconfig.yaml": string(out),
		},
	}, nil
}

// buildJob produces the batch/v1 Job that runs the workers. Pod
// anti-affinity on hostname is hard-required (PRD §6.10): two
// workers on the same node share the NIC and give zero scale-out.
func (r *ScaleoutEngineRunner) buildJob(planned *PlannedRun, cmName string) *batchv1.Job {
	parallelism := int32(planned.Workers)
	if parallelism < 1 {
		parallelism = 1
	}
	// completions = parallelism (the "indefinite work queue" pattern,
	// K8s Jobs guide §"job-patterns"). Each pod claims work from the
	// DDB manifest until the queue drains, then exits 0; the Job is
	// done when every parallel pod has succeeded once. Setting
	// completions = len(jobs) would cause K8s to keep starting fresh
	// pods after the queue drains (each pod's exit 0 only counts as
	// one completion), wasting scheduling budget against an empty
	// queue until the count rolls up to len(jobs).
	completions := parallelism

	pullPolicy := r.WorkerImagePullPolicy
	if pullPolicy == "" {
		pullPolicy = corev1.PullIfNotPresent
	}

	srcSecretName := planned.SourceAuthSecretName
	if srcSecretName == "" {
		// Defensive: planner should always populate this. We keep
		// the run going (the Secret mount will fail on the worker
		// pod's PodCondition and surface as a pending pod), but
		// the operator log line below names the gap.
		srcSecretName = "image-mover-source-creds"
	}

	// 0o444 (world-readable) so the worker container's non-root UID
	// (65532, set by the distroless image) can read the mounted Secret.
	// Secret volumes mount as root:root regardless of the pod's
	// runAsUser, so 0o400 (root-only) blocks the worker from loading
	// source-creds and the run aborts immediately.
	mode := int32(0o444)

	pod := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				labelAppName:     "image-mover-worker",
				labelMigrationID: planned.MigrationID,
				labelComponent:   "worker",
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:      corev1.RestartPolicyOnFailure,
			ServiceAccountName: r.WorkerServiceAccountName,
			// Hard anti-affinity on hostname (§6.10). Two workers
			// on the same node share NIC bandwidth; co-located
			// pods give zero scale-out. The labelSelector is
			// scoped to this migrationID so concurrent runs can
			// share nodes.
			Affinity: &corev1.Affinity{
				PodAntiAffinity: &corev1.PodAntiAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								labelAppName:     "image-mover-worker",
								labelMigrationID: planned.MigrationID,
							},
						},
						TopologyKey: "kubernetes.io/hostname",
					}},
				},
			},
			Containers: []corev1.Container{{
				Name:            "worker",
				Image:           r.WorkerImage,
				ImagePullPolicy: pullPolicy,
				// The image's worker entrypoint is /worker (S4
				// chart wires this); we override here for clarity
				// and so an in-pod-mode operator running the same
				// image in the cluster doesn't accidentally
				// inherit the worker entrypoint.
				Command: []string{"/worker"},
				Env: []corev1.EnvVar{{
					Name: "HOSTNAME",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
					},
				}},
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      "run-config",
						MountPath: "/etc/run-config",
						ReadOnly:  true,
					},
					{
						Name:      "source-creds",
						MountPath: "/etc/source-creds",
						ReadOnly:  true,
					},
				},
				Resources: r.workerResources(),
			}},
			Volumes: []corev1.Volume{
				{
					Name: "run-config",
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: cmName},
						},
					},
				},
				{
					Name: "source-creds",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName:  srcSecretName,
							DefaultMode: &mode,
						},
					},
				},
			},
		},
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workerJobName(planned.MigrationID),
			Namespace: r.Namespace,
			Labels: map[string]string{
				labelAppName:     "image-mover-worker",
				labelMigrationID: planned.MigrationID,
				labelComponent:   "worker",
			},
		},
		Spec: batchv1.JobSpec{
			Parallelism: &parallelism,
			// completions = total job count; Indexed mode is overkill
			// for our claim-driven model where each pod claims its
			// own work. Use NonIndexed so the K8s Job machinery
			// doesn't try to bind specific completions to specific
			// pods.
			Completions:             &completions,
			BackoffLimit:            ptrInt32(0), // pod-level retries handled by claim-lease re-grant
			TTLSecondsAfterFinished: ptrInt32(3600),
			CompletionMode:          completionModePtr(batchv1.NonIndexedCompletion),
			Template:                pod,
		},
	}
}

const (
	labelAppName     = "app.kubernetes.io/name"
	labelMigrationID = "imagemover.example.com/migration-id"
	labelComponent   = "app.kubernetes.io/component"
)

func runConfigCMName(migrationID string) string {
	return "image-mover-run-" + sanitize(migrationID)
}

func workerJobName(migrationID string) string {
	return "image-mover-worker-" + sanitize(migrationID)
}

// sanitize converts a migration_id (which can be any string the
// operator chose) into a K8s-name-safe lowercase label fragment.
// We use a conservative subset; collisions are the operator's
// responsibility because two CRs with the same MigrationID would
// already conflict at the state-store level.
func sanitize(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+32)
		case c == '-' || c == '.':
			out = append(out, c)
		default:
			out = append(out, '-')
		}
	}
	if len(out) > 63 {
		out = out[:63]
	}
	return string(out)
}

func jobIDsFromPlan(jobs []mover.Job) []string {
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	return ids
}

func ptrTrue() *bool                                                    { b := true; return &b }
func ptrInt32(v int32) *int32                                           { return &v }
func completionModePtr(m batchv1.CompletionMode) *batchv1.CompletionMode { return &m }

// workerResources returns the per-worker container resource requirements,
// merging operator-supplied overrides over conservative defaults. The
// defaults were validated against typical-shape OCI images (≤500 MiB
// layers); operators copying ≥1 GiB layers should bump the memory limit
// (PRD docs/04-prd-scale-out.md §7 NFR table; USER_GUIDE "Tuning worker
// resources for large images").
//
// Per-field merge: any field the operator left unset falls through to
// the default. This lets operators override just memory.limits without
// having to spell out the CPU values too.
func (r *ScaleoutEngineRunner) workerResources() corev1.ResourceRequirements {
	defaults := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}
	merge := func(dst, src corev1.ResourceList) corev1.ResourceList {
		out := corev1.ResourceList{}
		for k, v := range dst {
			out[k] = v
		}
		for k, v := range src {
			out[k] = v
		}
		return out
	}
	return corev1.ResourceRequirements{
		Requests: merge(defaults.Requests, r.WorkerResources.Requests),
		Limits:   merge(defaults.Limits, r.WorkerResources.Limits),
	}
}

func pollInterval(d time.Duration) time.Duration {
	if d <= 0 {
		return 2 * time.Second
	}
	return d
}
