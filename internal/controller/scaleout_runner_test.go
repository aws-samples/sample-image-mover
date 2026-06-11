/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/plan"
	"github.com/jicowan/image-mover/pkg/mover/state"
)

func newScaleoutTestRunner(t *testing.T) (*ScaleoutEngineRunner, *fake.ClientBuilder) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	cb := fake.NewClientBuilder().WithScheme(scheme)

	r := &ScaleoutEngineRunner{
		Client:                   cb.Build(),
		Store:                    state.NewMemory(),
		Namespace:                "image-mover",
		WorkerImage:              "ghcr.io/jicowan/image-mover-worker:test",
		WorkerServiceAccountName: "image-mover-operator",
		PushgatewayURL:           "http://prometheus-pushgateway.prometheus.svc:9091",
		StateBackend:             "dynamodb",
		StateTable:               "image-mover-state",
		ECRRoleName:              "image-mover",
		BaseLogger:               logf.Log.WithName("test"),
		Metrics:                  metrics.New(),
		PollInterval:             10 * time.Millisecond,
	}
	return r, cb
}

func plannedRunForScaleout(jobs ...mover.Job) *PlannedRun {
	return &PlannedRun{
		Plan: &plan.Plan{Jobs: jobs},
		// Source* + workers come from the planner; populate the
		// fields the scaleout runner reads.
		SourceURL:                  "https://registry.example.test",
		SourceAuthSecretName:       "source-creds",
		MigrationID:                "test-run",
		Workers:                    3,
		PerDestAccountPushesPerSec: 8,
	}
}

func mkJob(id string) mover.Job {
	return mover.Job{
		ID:          id,
		Source:      mover.ImageRef{Registry: "src", Repository: "team/" + id, Reference: "v1"},
		Dest:        mover.ImageRef{Registry: "111.dkr.ecr.us-west-2.amazonaws.com", Repository: "team/" + id, Reference: "v1"},
		DestAccount: "111111111111",
	}
}

func TestScaleoutRunner_Start_CreatesManifestConfigMapAndJob(t *testing.T) {
	logf.SetLogger(zap.New(zap.UseDevMode(true)))

	r, _ := newScaleoutTestRunner(t)
	planned := plannedRunForScaleout(mkJob("a"), mkJob("b"), mkJob("c"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := r.Start(ctx, planned)
	require.NotNil(t, h)
	defer h.Cancel()

	// 1. Manifest in DDB-equivalent (Memory).
	jobs, err := r.Store.GetManifest(ctx, planned.MigrationID)
	require.NoError(t, err)
	assert.Len(t, jobs, 3, "manifest contains all planned jobs")

	// 2. ConfigMap exists with the run-config YAML.
	var cm corev1.ConfigMap
	err = r.Client.Get(ctx, types.NamespacedName{
		Namespace: r.Namespace,
		Name:      runConfigCMName(planned.MigrationID),
	}, &cm)
	require.NoError(t, err)
	require.Contains(t, cm.Data, "runconfig.yaml")

	var got map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(cm.Data["runconfig.yaml"]), &got))
	assert.Equal(t, "test-run", got["migrationId"])
	assert.Equal(t, "https://registry.example.test", got["sourceURL"])
	assert.Equal(t, "/etc/source-creds", got["sourceCredsPath"])
	assert.Equal(t, "image-mover", got["ecrRoleName"])
	assert.Equal(t, "http://prometheus-pushgateway.prometheus.svc:9091", got["pushgatewayURL"])

	// 3. K8s Job exists with parallelism + anti-affinity.
	var job batchv1.Job
	err = r.Client.Get(ctx, types.NamespacedName{
		Namespace: r.Namespace,
		Name:      workerJobName(planned.MigrationID),
	}, &job)
	require.NoError(t, err)
	require.NotNil(t, job.Spec.Parallelism)
	assert.Equal(t, int32(3), *job.Spec.Parallelism, "parallelism = spec.concurrency.workers")
	require.NotNil(t, job.Spec.Completions)
	assert.Equal(t, int32(3), *job.Spec.Completions,
		"completions = parallelism (work-queue pattern); not len(jobs), "+
			"otherwise K8s keeps starting pods after the queue drains")

	// 4. Pod anti-affinity on hostname (PRD §6.10).
	require.NotNil(t, job.Spec.Template.Spec.Affinity)
	require.NotNil(t, job.Spec.Template.Spec.Affinity.PodAntiAffinity)
	terms := job.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	require.Len(t, terms, 1, "exactly one anti-affinity term")
	assert.Equal(t, "kubernetes.io/hostname", terms[0].TopologyKey)
	require.NotNil(t, terms[0].LabelSelector)
	assert.Equal(t, planned.MigrationID, terms[0].LabelSelector.MatchLabels[labelMigrationID],
		"anti-affinity scoped to this MigrationID; concurrent runs can share nodes")

	// 5. Pod template uses the configured SA + image + entrypoint.
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	c := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "ghcr.io/jicowan/image-mover-worker:test", c.Image)
	assert.Equal(t, []string{"/worker"}, c.Command)
	assert.Equal(t, "image-mover-operator", job.Spec.Template.Spec.ServiceAccountName)

	// 5a. Resource defaults when WorkerResources is unset (i.e. the
	// chart didn't override anything).
	assert.Equal(t, "500m", c.Resources.Requests.Cpu().String())
	assert.Equal(t, "256Mi", c.Resources.Requests.Memory().String())
	assert.Equal(t, "2", c.Resources.Limits.Cpu().String())
	assert.Equal(t, "1Gi", c.Resources.Limits.Memory().String())

	// 6. Source-creds Secret mounted at /etc/source-creds.
	var hasSourceMount, hasRunConfigMount bool
	for _, m := range c.VolumeMounts {
		if m.MountPath == "/etc/source-creds" {
			hasSourceMount = true
		}
		if m.MountPath == "/etc/run-config" {
			hasRunConfigMount = true
		}
	}
	assert.True(t, hasSourceMount, "source-creds volume mount expected")
	assert.True(t, hasRunConfigMount, "run-config volume mount expected")
}

func TestScaleoutRunner_Start_FailsRunWhenManifestPutFails(t *testing.T) {
	r, _ := newScaleoutTestRunner(t)
	r.Store = &failingStore{Store: r.Store}

	planned := plannedRunForScaleout(mkJob("a"))
	h := r.Start(context.Background(), planned)
	defer h.Cancel()

	// failRun closes done immediately and reports all-failed.
	select {
	case <-h.Done():
	case <-time.After(time.Second):
		t.Fatal("Done() never closed after failRun")
	}
	snap := h.Snapshot()
	assert.Equal(t, int64(1), snap.Failed, "all jobs reported Failed when setup fails")

	// A setup failure runs no worker, so the only place the failure
	// becomes visible to Prometheus is failRun emitting a Failed job
	// metric per planned job, attributed to the job's dest account.
	// mkJob uses dest account 111111111111.
	assert.Equal(t, 1.0,
		testutil.ToFloat64(r.Metrics.JobsTotal.WithLabelValues("Failed", "111111111111")),
		"failRun should emit one Failed job metric per planned job")
}

// failingStore wraps a Store and forces PutManifest to error.
type failingStore struct {
	state.Store
}

func (f *failingStore) PutManifest(_ context.Context, _ string, _ []mover.Job) error {
	return assertErrManifestPutFailed
}

var assertErrManifestPutFailed = &storeError{msg: "synthetic manifest put failure"}

type storeError struct{ msg string }

func (e *storeError) Error() string { return e.msg }

func TestScaleoutRunner_WorkerResources_OverridePerField(t *testing.T) {
	// PRD-USER_GUIDE flow: operator wants to bump only memory.limits
	// (e.g. for 1 GiB images). They shouldn't have to spell out CPU or
	// the requests side too — the merge backfills from defaults.
	r, _ := newScaleoutTestRunner(t)
	r.WorkerResources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: apiresource.MustParse("4Gi"),
		},
	}
	planned := plannedRunForScaleout(mkJob("a"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := r.Start(ctx, planned)
	defer h.Cancel()

	var job batchv1.Job
	require.NoError(t, r.Client.Get(ctx, types.NamespacedName{
		Namespace: r.Namespace,
		Name:      workerJobName(planned.MigrationID),
	}, &job))
	c := job.Spec.Template.Spec.Containers[0]

	// Override took effect.
	assert.Equal(t, "4Gi", c.Resources.Limits.Memory().String(),
		"explicit memory.limits override applies")
	// Per-field merge: CPU limit stays at default.
	assert.Equal(t, "2", c.Resources.Limits.Cpu().String(),
		"unset cpu.limit falls through to default")
	// Requests are completely untouched by the override.
	assert.Equal(t, "500m", c.Resources.Requests.Cpu().String())
	assert.Equal(t, "256Mi", c.Resources.Requests.Memory().String())
}

func TestScaleoutRunner_Start_ShortCircuitsWhenAllJobsAlreadyTerminal(t *testing.T) {
	// All three planned jobs are already Succeeded in the store
	// from a prior run. The runner must NOT create a worker Job —
	// every Claim would be rejected anyway, the pods would exit
	// completed=0, and we'd burn schedule + DDB + metric churn for
	// nothing. Instead the runner should mark the snapshot
	// Skipped=N and close the done channel immediately.
	r, _ := newScaleoutTestRunner(t)
	jobs := []mover.Job{mkJob("a"), mkJob("b"), mkJob("c")}
	for _, j := range jobs {
		require.NoError(t, r.Store.Put(context.Background(), mover.JobResult{
			Job: j, Status: mover.StatusSucceeded,
		}))
	}
	planned := plannedRunForScaleout(jobs...)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := r.Start(ctx, planned)
	require.NotNil(t, h)
	defer h.Cancel()

	// Done should fire essentially immediately.
	select {
	case <-h.Done():
	case <-time.After(time.Second):
		t.Fatal("Done() never closed; runner failed to short-circuit")
	}

	// Snapshot reflects this run as a no-op via Skipped accounting.
	snap := h.Snapshot()
	assert.Equal(t, int64(3), snap.Planned)
	assert.Equal(t, int64(3), snap.Skipped)
	assert.Equal(t, int64(0), snap.Succeeded)
	assert.Equal(t, int64(0), snap.Failed)

	// Critical: NO K8s Job was created.
	var job batchv1.Job
	err := r.Client.Get(ctx, types.NamespacedName{
		Namespace: r.Namespace,
		Name:      workerJobName(planned.MigrationID),
	}, &job)
	require.Error(t, err, "no Job should be created when every plan job is already terminal")
	assert.True(t, apierrors.IsNotFound(err),
		"expected NotFound on the worker Job; got %v", err)

	// And no run-config ConfigMap either — operators don't need
	// to clean up after a no-op run.
	var cm corev1.ConfigMap
	err = r.Client.Get(ctx, types.NamespacedName{
		Namespace: r.Namespace,
		Name:      runConfigCMName(planned.MigrationID),
	}, &cm)
	assert.True(t, apierrors.IsNotFound(err),
		"expected NotFound on the run-config CM; got %v", err)

	// Manifest is still written so the dashboard's heatmap can
	// render this run's planned IDs.
	manifest, err := r.Store.GetManifest(ctx, planned.MigrationID)
	require.NoError(t, err)
	assert.Len(t, manifest, 3)
}

func TestScaleoutRunner_Start_DoesNotShortCircuitOnPartialPriorState(t *testing.T) {
	// 2 of 3 jobs are already Succeeded; the third has no row.
	// The runner must run workers normally — short-circuiting here
	// would silently skip the third job.
	r, _ := newScaleoutTestRunner(t)
	jobs := []mover.Job{mkJob("a"), mkJob("b"), mkJob("c")}
	for _, j := range jobs[:2] {
		require.NoError(t, r.Store.Put(context.Background(), mover.JobResult{
			Job: j, Status: mover.StatusSucceeded,
		}))
	}
	planned := plannedRunForScaleout(jobs...)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := r.Start(ctx, planned)
	defer h.Cancel()

	// Job and ConfigMap should be created (normal scaleout path).
	var job batchv1.Job
	require.NoError(t, r.Client.Get(ctx, types.NamespacedName{
		Namespace: r.Namespace,
		Name:      workerJobName(planned.MigrationID),
	}, &job), "Job should be created when not every plan job is terminal")
}

func TestScaleoutRunner_Start_DoesNotShortCircuitOnFailedPriorState(t *testing.T) {
	// One job's prior state is Failed (not terminal-resumable).
	// The runner must run workers — Failed rows are reclaimable for
	// retry by Store.Claim semantics, so short-circuiting would
	// abandon a job that should be retried.
	r, _ := newScaleoutTestRunner(t)
	jobs := []mover.Job{mkJob("a"), mkJob("b")}
	require.NoError(t, r.Store.Put(context.Background(), mover.JobResult{
		Job: jobs[0], Status: mover.StatusSucceeded,
	}))
	require.NoError(t, r.Store.Put(context.Background(), mover.JobResult{
		Job: jobs[1], Status: mover.StatusFailed,
	}))
	planned := plannedRunForScaleout(jobs...)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := r.Start(ctx, planned)
	defer h.Cancel()

	var job batchv1.Job
	require.NoError(t, r.Client.Get(ctx, types.NamespacedName{
		Namespace: r.Namespace,
		Name:      workerJobName(planned.MigrationID),
	}, &job), "Job should be created when any prior state is Failed (retriable)")
}

func TestScaleoutRunner_RefreshSnapshot_ReclassifiesPreRunSucceededAsSkipped(t *testing.T) {
	// Resumability story: a prior run already migrated these jobs and
	// wrote Succeeded JobResults. This run's plan covers the same
	// IDs, the workers Claim-reject because the rows are terminal,
	// and the snapshot must report Skipped for THIS run rather than
	// inheriting the prior run's Succeeded count.
	r, _ := newScaleoutTestRunner(t)
	ctx := context.Background()

	// Seed three Succeeded JobResults from a "prior run" — UpdatedAt
	// well in the past.
	priorTime := time.Now().Add(-1 * time.Hour)
	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, r.Store.Put(ctx, mover.JobResult{
			Job:       mover.Job{ID: id},
			Status:    mover.StatusSucceeded,
			UpdatedAt: priorTime,
		}))
	}

	h := &inMemoryHandle{
		done:      make(chan struct{}),
		cancelCtx: func() {},
	}
	runStart := time.Now()
	terminal := r.refreshSnapshot(ctx, h, []string{"a", "b", "c"}, 3, runStart)
	assert.True(t, terminal, "all rows are terminal; loop should exit")

	snap := h.Snapshot()
	assert.Equal(t, int64(3), snap.Planned)
	assert.Equal(t, int64(0), snap.Succeeded,
		"pre-run Succeeded rows should not count as this run's successes")
	assert.Equal(t, int64(3), snap.Skipped,
		"pre-run Succeeded rows count as Skipped for this run")
	assert.Equal(t, int64(0), snap.Failed)
}

func TestScaleoutRunner_RefreshSnapshot_FreshSucceededCountsAsSucceeded(t *testing.T) {
	// Inverse of the above: rows written *during* this run (UpdatedAt
	// after runStart) are this run's actual work.
	r, _ := newScaleoutTestRunner(t)
	ctx := context.Background()

	runStart := time.Now()
	freshTime := runStart.Add(5 * time.Second)
	for _, id := range []string{"x", "y"} {
		require.NoError(t, r.Store.Put(ctx, mover.JobResult{
			Job:       mover.Job{ID: id},
			Status:    mover.StatusSucceeded,
			UpdatedAt: freshTime,
		}))
	}

	h := &inMemoryHandle{
		done:      make(chan struct{}),
		cancelCtx: func() {},
	}
	terminal := r.refreshSnapshot(ctx, h, []string{"x", "y"}, 2, runStart)
	assert.True(t, terminal)

	snap := h.Snapshot()
	assert.Equal(t, int64(2), snap.Succeeded)
	assert.Equal(t, int64(0), snap.Skipped)
}

func TestScaleoutRunner_Sanitize(t *testing.T) {
	cases := []struct{ in, want string }{
		{"cutover-2026-q2", "cutover-2026-q2"},
		{"Cutover_2026/Q2", "cutover-2026-q2"},
		{"with spaces and !@#", "with-spaces-and----"},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			assert.Equal(t, c.want, sanitize(c.in))
		})
	}
}

// keep go imports happy when only some helpers are used
var _ metav1.Time
