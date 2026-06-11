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
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	"github.com/jicowan/image-mover/pkg/mover"
	"github.com/jicowan/image-mover/pkg/mover/plan"
	"github.com/jicowan/image-mover/pkg/mover/state"
	"github.com/jicowan/image-mover/pkg/mover/summary"
)

// fakePlanner returns canned plans without contacting a registry. The
// reconciler tests use this so they don't need an in-memory Distribution
// running inside envtest.
type fakePlanner struct {
	jobs  int
	skips int
	err   error
	calls int
}

func (f *fakePlanner) Plan(_ context.Context, _ *imagemoverv1alpha1.MigrationRun) (*PlannedRun, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	p := &plan.Plan{}
	for i := 0; i < f.jobs; i++ {
		p.Jobs = append(p.Jobs, mover.Job{ID: "job-" + string(rune('a'+i)), Source: mover.ImageRef{Repository: "x"}})
	}
	p.Stats.RepositoriesScanned = 1
	p.Stats.TagsScanned = f.jobs + f.skips
	p.Stats.SkippedAtNames = f.skips
	return &PlannedRun{Plan: p}, nil
}

// fakeRunner returns a canned RunSnapshot from Snapshot, fires Done
// immediately on completion, and supports Cancel.
type fakeRunner struct {
	calls       int
	completeNow bool // if true, the run is already done before Reconcile observes it
	finalSnap   RunSnapshot
}

func (f *fakeRunner) Start(_ context.Context, planned *PlannedRun) RunHandle {
	f.calls++
	h := &fakeHandle{
		done: make(chan struct{}),
		snap: RunSnapshot{Planned: int64(len(planned.Plan.Jobs))},
	}
	if f.completeNow {
		h.snap = f.finalSnap
		close(h.done)
	}
	return h
}

type fakeHandle struct {
	done chan struct{}
	snap RunSnapshot
}

func (h *fakeHandle) Snapshot() RunSnapshot { return h.snap }
func (h *fakeHandle) Done() <-chan struct{} { return h.done }
func (h *fakeHandle) Cancel()               {}

func newMigrationRun(t *testing.T, name string) *imagemoverv1alpha1.MigrationRun {
	t.Helper()
	return &imagemoverv1alpha1.MigrationRun{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: imagemoverv1alpha1.MigrationRunSpec{
			MigrationID: name,
			Source: imagemoverv1alpha1.SourceSpec{
				URL:           "https://registry.internal.example.com",
				AuthSecretRef: imagemoverv1alpha1.SecretRef{Name: "source-creds", Namespace: "default"},
			},
			RoutesConfigMapRef: imagemoverv1alpha1.ConfigMapRef{Name: "routes", Namespace: "default"},
		},
	}
}

func reconcileUntilSettled(t *testing.T, r *MigrationRunReconciler, key types.NamespacedName) {
	t.Helper()
	for i := 0; i < 5; i++ {
		res, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: key})
		require.NoError(t, err)
		if !res.Requeue && res.RequeueAfter == 0 {
			return
		}
	}
	t.Fatalf("reconciler did not settle after 5 iterations")
}

func TestReconcile_NotFoundIsNoOp(t *testing.T) {
	r := &MigrationRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	_, err := r.Reconcile(testCtx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "missing", Namespace: "default"},
	})
	require.NoError(t, err)
}

func TestReconcile_EmptyPhaseTransitionsToPending(t *testing.T) {
	mr := newMigrationRun(t, "phase-empty")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	r := &MigrationRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	res, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)
	assert.True(t, res.Requeue)

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhasePending, got.Status.Phase)
}

func TestReconcile_PendingRunsPlanner(t *testing.T) {
	mr := newMigrationRun(t, "plan-success")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 7, skips: 3}
	r := &MigrationRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Planner: planner}

	reconcileUntilSettled(t, r, client.ObjectKeyFromObject(mr))

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))

	assert.Equal(t, 1, planner.calls, "planner should run once for Pending→Planning")
	assert.Equal(t, imagemoverv1alpha1.PhasePlanning, got.Status.Phase)
	assert.Equal(t, int64(7), got.Status.Totals.Planned)
	require.NotNil(t, got.Status.StartedAt)

	cond := findCondition(got.Status.Conditions, ConditionPlanned)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, "PlanComputed", cond.Reason)
	assert.Contains(t, cond.Message, "planned 7 jobs")
}

func TestReconcile_PlannerErrorMarksFailed(t *testing.T) {
	mr := newMigrationRun(t, "plan-failure")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{err: errors.New("boom")}
	r := &MigrationRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Planner: planner}

	// First reconcile transitions to Pending.
	res, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)
	require.True(t, res.Requeue)

	// Second reconcile runs the planner and fails.
	_, err = r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.Error(t, err)

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseFailed, got.Status.Phase)

	cond := findCondition(got.Status.Conditions, ConditionPlanned)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "PlanFailed", cond.Reason)
	assert.Contains(t, cond.Message, "boom")
}

func TestReconcile_PlanningPhaseIsTerminalAtM1(t *testing.T) {
	mr := newMigrationRun(t, "plan-terminal")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 1}
	r := &MigrationRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Planner: planner}

	reconcileUntilSettled(t, r, client.ObjectKeyFromObject(mr))
	require.Equal(t, 1, planner.calls)

	// Reconciling again at Planning phase must not re-run the planner.
	_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)
	assert.Equal(t, 1, planner.calls, "planner must not run again at Planning phase")
}

func findCondition(cs []metav1.Condition, typ string) *metav1.Condition {
	for i := range cs {
		if cs[i].Type == typ {
			return &cs[i]
		}
	}
	return nil
}

func TestReconcile_PlanningStartsRunner(t *testing.T) {
	mr := newMigrationRun(t, "run-start")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 3}
	runner := &fakeRunner{}
	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: planner,
		Runner:  runner,
	}

	// empty → Pending
	_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)
	// Pending → Planning
	_, err = r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)
	// Planning → Running
	_, err = r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)

	assert.Equal(t, 1, runner.calls)

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseRunning, got.Status.Phase)
	assert.Equal(t, int64(3), got.Status.Totals.Planned)

	cond := findCondition(got.Status.Conditions, ConditionRunning)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, "Started", cond.Reason)
}

func TestReconcile_RunningCompletesSucceeded(t *testing.T) {
	mr := newMigrationRun(t, "run-success")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 3}
	runner := &fakeRunner{
		completeNow: true,
		finalSnap:   RunSnapshot{Planned: 3, Succeeded: 2, Skipped: 1},
	}
	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: planner,
		Runner:  runner,
	}

	// empty → Pending → Planning → Running → Succeeded
	for i := 0; i < 6; i++ {
		_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
		require.NoError(t, err)
	}

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseSucceeded, got.Status.Phase)
	assert.Equal(t, int64(2), got.Status.Totals.Succeeded)
	assert.Equal(t, int64(1), got.Status.Totals.Skipped)
	assert.Equal(t, int64(0), got.Status.Totals.Failed)
	require.NotNil(t, got.Status.CompletedAt)

	cond := findCondition(got.Status.Conditions, ConditionRunning)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "Completed", cond.Reason)
}

func TestReconcile_RunningCompletesFailed(t *testing.T) {
	mr := newMigrationRun(t, "run-fail")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 3}
	runner := &fakeRunner{
		completeNow: true,
		finalSnap:   RunSnapshot{Planned: 3, Succeeded: 1, Failed: 2},
	}
	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: planner,
		Runner:  runner,
	}

	for i := 0; i < 6; i++ {
		_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
		require.NoError(t, err)
	}

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseFailed, got.Status.Phase)
	assert.Equal(t, int64(2), got.Status.Totals.Failed)

	cond := findCondition(got.Status.Conditions, ConditionRunning)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "JobFailures", cond.Reason)
}

func TestReconcile_RunningInProgressUpdatesTotals(t *testing.T) {
	mr := newMigrationRun(t, "run-progress")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 5}
	runner := &fakeRunner{} // Done channel never closes; in-progress
	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: planner,
		Runner:  runner,
	}

	for i := 0; i < 4; i++ {
		_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
		require.NoError(t, err)
	}

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseRunning, got.Status.Phase)
	assert.Equal(t, int64(5), got.Status.Totals.Planned)

	// Bump fakeHandle to a partial-progress snapshot and reconcile again.
	h := r.active.handle(client.ObjectKeyFromObject(mr)).(*fakeHandle)
	h.snap = RunSnapshot{Planned: 5, Succeeded: 2, InProgress: 3}
	_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, int64(2), got.Status.Totals.Succeeded)
	assert.Equal(t, int64(3), got.Status.Totals.InProgress)
}

func TestReconcile_TranslateResultInProgress(t *testing.T) {
	// Whitebox: ensure InProgress = Planned - terminals.
	s := translateResult(10, 4, 1, 2)
	assert.Equal(t, int64(10), s.Planned)
	assert.Equal(t, int64(3), s.InProgress)
}

// fakeS3 captures PutObject calls so we can verify the reconciler uploaded.
type fakeS3 struct {
	mu    sync.Mutex
	calls int
}

func (f *fakeS3) PutObject(_ context.Context, _ *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return &s3.PutObjectOutput{}, nil
}

func TestReconcile_TerminalUploadsSummary(t *testing.T) {
	mr := newMigrationRun(t, "summary-upload")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 2}
	runner := &fakeRunner{
		completeNow: true,
		finalSnap:   RunSnapshot{Planned: 2, Succeeded: 2},
	}

	store := state.NewMemory()
	for _, id := range []string{"job-a", "job-b"} {
		require.NoError(t, store.Put(testCtx, mover.JobResult{Job: mover.Job{ID: id}, Status: mover.StatusSucceeded, Bytes: 1024}))
	}

	fs := &fakeS3{}
	uploader, err := summary.NewUploader(fs, "test-bucket")
	require.NoError(t, err)

	r := &MigrationRunReconciler{
		Client:          k8sClient,
		Scheme:          k8sClient.Scheme(),
		Planner:         planner,
		Runner:          runner,
		Store:           store,
		SummaryUploader: uploader,
	}

	for i := 0; i < 6; i++ {
		_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
		require.NoError(t, err)
	}

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseSucceeded, got.Status.Phase)
	assert.Equal(t, "s3://test-bucket/image-mover/summary-upload/summary.json", got.Status.SummaryArtifactURL)
	assert.Equal(t, 2, fs.calls, "JSON + CSV upload")
}

func TestReconcile_PauseFromRunningStopsDispatch(t *testing.T) {
	mr := newMigrationRun(t, "pause-running")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	planner := &fakePlanner{jobs: 5}
	runner := &fakeRunner{} // Done never fires; emulates a long-running migration
	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: planner,
		Runner:  runner,
	}

	// "" → Pending → Planning → Running.
	for i := 0; i < 4; i++ {
		_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
		require.NoError(t, err)
	}

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	require.Equal(t, imagemoverv1alpha1.PhaseRunning, got.Status.Phase)

	// Operator flips spec.pause=true.
	got.Spec.Pause = true
	require.NoError(t, k8sClient.Update(testCtx, &got))

	_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&got)})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(&got), &got))
	assert.Equal(t, imagemoverv1alpha1.PhasePaused, got.Status.Phase)

	// Run handle should be dropped.
	assert.Nil(t, r.active.handle(client.ObjectKeyFromObject(&got)))

	cond := findCondition(got.Status.Conditions, ConditionPaused)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, "OperatorPaused", cond.Reason)
}

func TestReconcile_PausedStaysPaused(t *testing.T) {
	mr := newMigrationRun(t, "pause-steady")
	mr.Status.Phase = imagemoverv1alpha1.PhasePaused
	require.NoError(t, k8sClient.Create(testCtx, mr))
	require.NoError(t, k8sClient.Status().Update(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	mr.Spec.Pause = true
	require.NoError(t, k8sClient.Update(testCtx, mr))

	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: &fakePlanner{jobs: 1},
		Runner:  &fakeRunner{},
	}

	res, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)
	assert.False(t, res.Requeue)
	assert.Zero(t, res.RequeueAfter)

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhasePaused, got.Status.Phase)
}

func TestReconcile_UnpauseResumesViaPending(t *testing.T) {
	mr := newMigrationRun(t, "pause-resume")
	mr.Spec.Pause = true
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	mr.Status.Phase = imagemoverv1alpha1.PhasePaused
	require.NoError(t, k8sClient.Status().Update(testCtx, mr))

	planner := &fakePlanner{jobs: 2}
	runner := &fakeRunner{completeNow: true, finalSnap: RunSnapshot{Planned: 2, Succeeded: 2}}
	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: planner,
		Runner:  runner,
	}

	// Operator unpauses.
	mr.Spec.Pause = false
	require.NoError(t, k8sClient.Update(testCtx, mr))

	for i := 0; i < 6; i++ {
		_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
		require.NoError(t, err)
	}

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseSucceeded, got.Status.Phase, "resume should replan and run to completion")
	assert.GreaterOrEqual(t, planner.calls, 1)

	// Resumed condition flipped back to False.
	cond := findCondition(got.Status.Conditions, ConditionPaused)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "OperatorResumed", cond.Reason)
}

func TestReconcile_PauseAfterTerminalIsNoop(t *testing.T) {
	mr := newMigrationRun(t, "pause-terminal")
	mr.Spec.Pause = true
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })
	mr.Status.Phase = imagemoverv1alpha1.PhaseSucceeded
	require.NoError(t, k8sClient.Status().Update(testCtx, mr))

	r := &MigrationRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
	require.NoError(t, err)

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseSucceeded, got.Status.Phase, "Succeeded must not be flipped back to Paused")
}

func TestReconcile_TerminalSkipsUploadWhenDisabled(t *testing.T) {
	mr := newMigrationRun(t, "summary-disabled")
	require.NoError(t, k8sClient.Create(testCtx, mr))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, mr) })

	r := &MigrationRunReconciler{
		Client:  k8sClient,
		Scheme:  k8sClient.Scheme(),
		Planner: &fakePlanner{jobs: 1},
		Runner:  &fakeRunner{completeNow: true, finalSnap: RunSnapshot{Planned: 1, Succeeded: 1}},
		// Store and SummaryUploader intentionally nil.
	}

	for i := 0; i < 6; i++ {
		_, err := r.Reconcile(testCtx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mr)})
		require.NoError(t, err)
	}

	var got imagemoverv1alpha1.MigrationRun
	require.NoError(t, k8sClient.Get(testCtx, client.ObjectKeyFromObject(mr), &got))
	assert.Equal(t, imagemoverv1alpha1.PhaseSucceeded, got.Status.Phase)
	assert.Empty(t, got.Status.SummaryArtifactURL)
}
