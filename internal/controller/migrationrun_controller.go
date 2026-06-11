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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/plan"
	"github.com/jicowan/image-mover/pkg/mover/state"
	"github.com/jicowan/image-mover/pkg/mover/summary"
)

// Condition types the reconciler manages on .status.conditions.
const (
	ConditionPlanned = "Planned"
	ConditionRunning = "Running"
	ConditionPaused  = "Paused"
)

// MigrationRunReconciler reconciles a MigrationRun.
//
// Planner generates the plan from the spec; Runner executes it asynchronously
// and exposes progress via a RunHandle. Both are interfaces so tests can
// inject fakes; production wires NewKubePlanner and NewEngineRunner from
// cmd/main.go.
type MigrationRunReconciler struct {
	client.Client
	Scheme  *runtime.Scheme
	Planner Planner
	Runner  Runner

	// Metrics, when non-nil, is updated with image_mover_bulk_run_progress
	// per migration_id on every Running-phase snapshot. nil means metrics-off.
	Metrics *metrics.Collectors

	// Store, when non-nil, is read on terminal phase to build the run
	// summary artifact. Should be the same Store the EngineRunner writes to.
	Store state.Store

	// SummaryUploader, when non-nil, uploads the per-run CSV+JSON artifacts
	// to S3 on terminal phase. Pass nil to disable artifact upload.
	SummaryUploader *summary.Uploader

	// PollInterval is the requeue interval used while a run is in progress.
	// Defaults to 5s.
	PollInterval time.Duration

	// active tracks per-CR run handles + plans so we can translate snapshots
	// and decide phase transitions across reconciles.
	active *activeRuns
}

// +kubebuilder:rbac:groups=imagemover.example.com,resources=migrationruns,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=imagemover.example.com,resources=migrationruns/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imagemover.example.com,resources=migrationruns/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives the phase machine:
//
//	"" → Pending (one tick to settle observedGeneration)
//	Pending → Planning (run planner, persist totals.planned)
//	Planning → Running (start the engine in a goroutine)
//	Running → Succeeded|Failed (when the engine finishes, or all jobs are terminal)
//
// The Running phase is non-blocking: each Reconcile reads the engine's latest
// snapshot, updates Totals, and requeues until the run finishes.
func (r *MigrationRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.ensureActive()
	log := logf.FromContext(ctx).WithValues("migrationrun", req.NamespacedName)

	var mr imagemoverv1alpha1.MigrationRun
	if err := r.Get(ctx, req.NamespacedName, &mr); err != nil {
		if apierrors.IsNotFound(err) {
			r.active.drop(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Pause is the only field operators are allowed to flip post-creation.
	// Honor it from any non-terminal phase: transition to Paused (and cancel
	// any active engine handle); honor unpause by sending the CR back through
	// Pending to replan from the spec — the engine's idempotency check will
	// skip already-Succeeded/Skipped jobs via the shared state store.
	if mr.Spec.Pause && !isTerminalPhase(mr.Status.Phase) && mr.Status.Phase != imagemoverv1alpha1.PhasePaused {
		return r.transitionToPaused(ctx, &mr)
	}
	if !mr.Spec.Pause && mr.Status.Phase == imagemoverv1alpha1.PhasePaused {
		return r.resumeFromPaused(ctx, &mr)
	}

	switch mr.Status.Phase {
	case "":
		return r.transitionToPending(ctx, &mr)
	case imagemoverv1alpha1.PhasePending:
		return r.runPlanning(ctx, log, &mr)
	case imagemoverv1alpha1.PhasePlanning:
		return r.startRunning(ctx, log, &mr)
	case imagemoverv1alpha1.PhaseRunning:
		return r.observeRunning(ctx, log, &mr)
	case imagemoverv1alpha1.PhasePaused:
		// Paused is a steady state: just sit here until spec.pause flips back.
		// No requeue — a CR update will trigger a fresh Reconcile.
		return ctrl.Result{}, nil
	default:
		// Terminal phases: nothing to do.
		return ctrl.Result{}, nil
	}
}

func isTerminalPhase(p imagemoverv1alpha1.MigrationRunPhase) bool {
	return p == imagemoverv1alpha1.PhaseSucceeded || p == imagemoverv1alpha1.PhaseFailed
}

func (r *MigrationRunReconciler) transitionToPaused(ctx context.Context, mr *imagemoverv1alpha1.MigrationRun) (ctrl.Result, error) {
	// Cancelling the handle stops the worker pool from dispatching new jobs.
	// In-flight jobs continue per PRD §6.3 — the engine's per-job copy is
	// idempotent and writes to the state store on completion, so any work
	// completed before the cancel is durable.
	r.active.drop(client.ObjectKeyFromObject(mr))
	mr.Status.Phase = imagemoverv1alpha1.PhasePaused
	setCondition(mr, metav1.Condition{
		Type: ConditionPaused, Status: metav1.ConditionTrue,
		Reason: "OperatorPaused", Message: "spec.pause=true; new jobs not dispatched",
	})
	return ctrl.Result{}, r.Status().Update(ctx, mr)
}

func (r *MigrationRunReconciler) resumeFromPaused(ctx context.Context, mr *imagemoverv1alpha1.MigrationRun) (ctrl.Result, error) {
	mr.Status.Phase = imagemoverv1alpha1.PhasePending
	setCondition(mr, metav1.Condition{
		Type: ConditionPaused, Status: metav1.ConditionFalse,
		Reason: "OperatorResumed", Message: "spec.pause=false; replanning from spec",
	})
	return ctrl.Result{Requeue: true}, r.Status().Update(ctx, mr)
}

func (r *MigrationRunReconciler) ensureActive() {
	if r.active == nil {
		r.active = newActiveRuns()
	}
	if r.PollInterval == 0 {
		r.PollInterval = 5 * time.Second
	}
}

func (r *MigrationRunReconciler) transitionToPending(ctx context.Context, mr *imagemoverv1alpha1.MigrationRun) (ctrl.Result, error) {
	mr.Status.Phase = imagemoverv1alpha1.PhasePending
	mr.Status.ObservedGeneration = mr.Generation
	if err := r.Status().Update(ctx, mr); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

func (r *MigrationRunReconciler) runPlanning(ctx context.Context, log logr.Logger, mr *imagemoverv1alpha1.MigrationRun) (ctrl.Result, error) {
	if r.Planner == nil {
		log.Info("planner not configured; skipping plan")
		return ctrl.Result{}, nil
	}

	now := metav1.Now()
	if mr.Status.StartedAt == nil {
		mr.Status.StartedAt = &now
	}

	p, err := r.Planner.Plan(ctx, mr)
	if err != nil {
		log.Error(err, "planner failed")
		setCondition(mr, metav1.Condition{
			Type: ConditionPlanned, Status: metav1.ConditionFalse,
			Reason: "PlanFailed", Message: err.Error(),
		})
		mr.Status.Phase = imagemoverv1alpha1.PhaseFailed
		mr.Status.CompletedAt = &now
		if uerr := r.Status().Update(ctx, mr); uerr != nil {
			return ctrl.Result{}, uerr
		}
		return ctrl.Result{}, err
	}

	mr.Status.Totals.Planned = int64(len(p.Plan.Jobs))
	mr.Status.Phase = imagemoverv1alpha1.PhasePlanning
	mr.Status.ObservedGeneration = mr.Generation
	setCondition(mr, metav1.Condition{
		Type: ConditionPlanned, Status: metav1.ConditionTrue,
		Reason: "PlanComputed", Message: planSummary(p.Plan),
	})
	r.active.setPlan(client.ObjectKeyFromObject(mr), p)
	return ctrl.Result{Requeue: true}, r.Status().Update(ctx, mr)
}

func (r *MigrationRunReconciler) startRunning(ctx context.Context, log logr.Logger, mr *imagemoverv1alpha1.MigrationRun) (ctrl.Result, error) {
	key := client.ObjectKeyFromObject(mr)
	p := r.active.plan(key)
	if p == nil {
		// We're at Planning but lost the in-memory plan (controller restart).
		// Replan from the spec — this is the documented resumability path.
		log.Info("replanning after controller restart")
		mr.Status.Phase = imagemoverv1alpha1.PhasePending
		return ctrl.Result{Requeue: true}, r.Status().Update(ctx, mr)
	}

	if r.Runner == nil {
		log.Info("runner not configured; cannot start")
		return ctrl.Result{}, nil
	}

	// Detached parent context: the run must outlive a single Reconcile call.
	// We hold on to the cancel via the RunHandle.
	parent := context.Background()
	handle := r.Runner.Start(parent, p)
	r.active.setHandle(key, handle)

	mr.Status.Phase = imagemoverv1alpha1.PhaseRunning
	setCondition(mr, metav1.Condition{
		Type: ConditionRunning, Status: metav1.ConditionTrue,
		Reason: "Started", Message: fmt.Sprintf("dispatching %d jobs", len(p.Plan.Jobs)),
	})
	if err := r.Status().Update(ctx, mr); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.PollInterval}, nil
}

func (r *MigrationRunReconciler) observeRunning(ctx context.Context, log logr.Logger, mr *imagemoverv1alpha1.MigrationRun) (ctrl.Result, error) {
	key := client.ObjectKeyFromObject(mr)
	handle := r.active.handle(key)
	if handle == nil {
		// Controller restart between Running and observation: replan.
		log.Info("running CR has no handle; replanning")
		mr.Status.Phase = imagemoverv1alpha1.PhasePending
		return ctrl.Result{Requeue: true}, r.Status().Update(ctx, mr)
	}

	snap := handle.Snapshot()
	mr.Status.Totals.Succeeded = snap.Succeeded
	mr.Status.Totals.Skipped = snap.Skipped
	mr.Status.Totals.Failed = snap.Failed
	mr.Status.Totals.InProgress = snap.InProgress
	r.publishProgress(mr.Spec.MigrationID, snap)

	select {
	case <-handle.Done():
		now := metav1.Now()
		mr.Status.CompletedAt = &now
		if snap.Failed > 0 {
			mr.Status.Phase = imagemoverv1alpha1.PhaseFailed
			setCondition(mr, metav1.Condition{
				Type: ConditionRunning, Status: metav1.ConditionFalse,
				Reason: "JobFailures", Message: fmt.Sprintf("%d job(s) failed", snap.Failed),
			})
		} else {
			mr.Status.Phase = imagemoverv1alpha1.PhaseSucceeded
			setCondition(mr, metav1.Condition{
				Type: ConditionRunning, Status: metav1.ConditionFalse,
				Reason: "Completed", Message: fmt.Sprintf("%d succeeded, %d skipped", snap.Succeeded, snap.Skipped),
			})
		}
		if url := r.uploadSummary(ctx, log, mr); url != "" {
			mr.Status.SummaryArtifactURL = url
		}
		r.active.drop(key)
		return ctrl.Result{}, r.Status().Update(ctx, mr)
	default:
		return ctrl.Result{RequeueAfter: r.PollInterval}, r.Status().Update(ctx, mr)
	}
}

// uploadSummary builds the per-run CSV+JSON artifacts from the state store
// and uploads them to S3 via SummaryUploader. Returns the JSON URL on success
// or "" on failure (we never block the terminal transition on an upload
// failure — log it and continue).
func (r *MigrationRunReconciler) uploadSummary(ctx context.Context, log logr.Logger, mr *imagemoverv1alpha1.MigrationRun) string {
	if r.SummaryUploader == nil || r.Store == nil {
		return ""
	}
	planned := r.active.plan(client.ObjectKeyFromObject(mr))
	if planned == nil {
		return ""
	}
	ids := make([]string, 0, len(planned.Plan.Jobs))
	for _, j := range planned.Plan.Jobs {
		ids = append(ids, j.ID)
	}
	results, err := r.Store.GetMany(ctx, ids)
	if err != nil {
		log.Error(err, "summary: state read failed; skipping artifact upload")
		return ""
	}
	out, err := r.SummaryUploader.Upload(ctx, mr.Spec.MigrationID, results)
	if err != nil {
		log.Error(err, "summary: upload failed")
		return ""
	}
	log.Info("summary: artifact uploaded", "json", out.JSONURL, "csv", out.CSVURL)
	return out.JSONURL
}

// publishProgress updates image_mover_bulk_run_progress (0.0–1.0) from a snapshot.
// Skipped jobs count toward "done" since they're terminal — operators want to
// know the run is making progress, not whether layers were physically moved.
func (r *MigrationRunReconciler) publishProgress(migrationID string, s RunSnapshot) {
	if s.Planned <= 0 {
		return
	}
	terminals := s.Succeeded + s.Skipped + s.Failed
	r.Metrics.SetBulkRunProgress(migrationID, float64(terminals)/float64(s.Planned))
}

func planSummary(p *plan.Plan) string {
	return fmt.Sprintf(
		"planned %d jobs (scanned %d repos / %d tags; skipped %d at names, %d at metadata)",
		len(p.Jobs),
		p.Stats.RepositoriesScanned,
		p.Stats.TagsScanned,
		p.Stats.SkippedAtNames,
		p.Stats.SkippedAtMetadata,
	)
}

func setCondition(mr *imagemoverv1alpha1.MigrationRun, c metav1.Condition) {
	if c.LastTransitionTime.IsZero() {
		c.LastTransitionTime = metav1.Now()
	}
	for i, existing := range mr.Status.Conditions {
		if existing.Type == c.Type {
			if existing.Status == c.Status && existing.Reason == c.Reason && existing.Message == c.Message {
				return
			}
			mr.Status.Conditions[i] = c
			return
		}
	}
	mr.Status.Conditions = append(mr.Status.Conditions, c)
}

// SetupWithManager sets up the controller with the Manager.
func (r *MigrationRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&imagemoverv1alpha1.MigrationRun{}).
		Named("migrationrun").
		Complete(r)
}
