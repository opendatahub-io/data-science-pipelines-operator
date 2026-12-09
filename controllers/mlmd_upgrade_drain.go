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

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/uuid"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const mlmdBackupReadiness = "backup-readiness"

const (
	mlmdPrepareDrain   = "PreparingDrain"
	mlmdRouteDrain     = "RoutingMaintenance"
	mlmdRestrictDrain  = "RestrictingWrites"
	mlmdPauseScheduler = "PausingScheduler"
	mlmdCheckBaseline  = "CheckingScheduleBaseline"
	mlmdObserveDrain   = "Draining"
	mlmdVerifyBaseline = "VerifyingScheduleBaseline"
	mlmdFinalDrain     = "VerifyingDrain"
	mlmdDrainVerified  = "DrainVerified"
	mlmdRestoreDrain   = "RestoringLegacy"
	mlmdRestoreAccess  = "RestoringLegacyAccess"
	mlmdRestoreScale   = "WaitingForScheduleRecovery"
)

type mlmdDrainSnapshot struct {
	RouteUID, Host string
	Original       mlmdRouteBackend
	RoleUID        string
	OriginalRules  []rbacv1.PolicyRule
}

type mlmdDrainCheckResult struct {
	Version          int                             `json:"version"`
	Status           string                          `json:"status"`
	Schema           string                          `json:"schema,omitempty"`
	Digest           string                          `json:"digest"`
	ActiveRuns       *int32                          `json:"activeRuns"`
	AttemptID        string                          `json:"attemptID"`
	DatabaseIdentity string                          `json:"databaseIdentity"`
	Artifact         *dspav1.MLMDMaintenanceArtifact `json:"artifact"`
}

func (r *DSPAReconciler) mlmdQualification(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, trafficFingerprint string) (*corev1.ConfigMap, error) {
	if attempt == nil || attempt.SourceAPI == nil || attempt.Scheduler == nil {
		return nil, nil
	}
	namespace := os.Getenv("DSPO_NAMESPACE")
	if namespace == "" || namespace == dspa.Namespace {
		return nil, nil
	}
	contract := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: namespace, Name: "mlmd-drain-qualified-" + string(dspa.UID)}
	if err := r.liveReader().Get(ctx, key, contract); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	// The release qualification publishes this receipt only after testing
	// trusted reporting and denial on direct and pre-existing connections.
	// A receipt binds the tested topology to the current source evidence.
	if !compatibleMLMDTrafficReceipt(contract, trafficFingerprint) || contract.Data["inputFingerprint"] != attempt.InputFingerprint ||
		contract.Data["sourceAPIUID"] != attempt.SourceAPI.UID ||
		contract.Data["schedulerUID"] != attempt.Scheduler.UID || contract.Data["qualificationRun"] == "" ||
		contract.Data["checkServiceAccount"] == "" || contract.Data["checkServiceAccount"] == "default" ||
		len(mlmdTrustedWorkflowWriters(contract.Data["trustedWorkflowWriters"])) == 0 {
		return nil, nil
	}
	dedicated, err := r.mlmdHasDedicatedNamespace(ctx, dspa)
	if err != nil || !dedicated {
		return nil, err
	}
	if _, err := name.NewDigest(contract.Data["maintenanceImage"], name.StrictValidation); err != nil {
		return nil, nil
	}
	account := &corev1.ServiceAccount{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: contract.Data["checkServiceAccount"]}, account); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if account.UID == "" || string(account.UID) != contract.Data["checkServiceAccountUID"] {
		return nil, nil
	}
	return contract, nil
}

func (r *DSPAReconciler) prepareMLMDDrain(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus) (ctrl.Result, error) {
	slow := ctrl.Result{RequeueAfter: mlmdHeldRequeue}
	stage, err := r.mlmdRBACStage(ctx, dspa)
	if err != nil || stage == "" {
		return slow, err
	}
	fingerprint, err := r.mlmdTrafficFingerprint(ctx, dspa, nil)
	if err != nil {
		return slow, err
	}
	status.TrafficFingerprint = fingerprint
	if stage != "enforce" {
		return slow, nil
	}
	aggregateRemoved, err := r.mlmdAggregateWritesRemoved(ctx)
	if err != nil || !aggregateRemoved {
		return slow, err
	}
	evidence, err := r.mlmdQualification(ctx, dspa, status.Attempt, fingerprint)
	if err != nil || evidence == nil {
		return slow, err
	}
	if status.FailedPrewriteProfileUID != "" {
		profile, err := r.readMLMDCutoverProfile(ctx, dspa, status.Attempt)
		if err != nil {
			return slow, err
		}
		if profile == nil || string(profile.config.UID) == status.FailedPrewriteProfileUID {
			status.Reason = "PrewriteRecoveryRequired"
			status.Message = "Legacy service was restored. Review the pre-write failure before supplying a new cutover profile."
			return slow, nil
		}
		status.FailedPrewriteProfileUID = ""
	}
	status.Attempt.Step = mlmdPrepareDrain
	status.Attempt.Drain = &dspav1.MLMDDrainCheckpoint{
		QualificationUID: string(evidence.UID), MaintenanceImage: evidence.Data["maintenanceImage"],
		CheckAccount: evidence.Data["checkServiceAccount"],
	}
	status.Phase = dspav1.MLMDUpgradeQueued
	status.Reason = "PreparingDrain"
	status.Message = "Checking recurring schedules and preparing the maintenance endpoint."
	return ctrl.Result{RequeueAfter: mlmdPollInterval}, nil
}

func (r *DSPAReconciler) reconcileMLMDDrain(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (ctrl.Result, bool, error) {
	next := dspa.Status.MLMDUpgrade.DeepCopy()
	attempt := next.Attempt
	slow := ctrl.Result{RequeueAfter: mlmdHeldRequeue}
	if attempt.Drain == nil || attempt.Scheduler == nil || attempt.SourceAPI == nil || attempt.DSPAUID != string(dspa.UID) {
		return slow, true, nil
	}
	switch attempt.Step {
	case mlmdPrepareDrain, mlmdRouteDrain, mlmdRestrictDrain, mlmdPauseScheduler, mlmdCheckBaseline,
		mlmdObserveDrain, mlmdVerifyBaseline, mlmdFinalDrain, mlmdDrainVerified:
		if dspa.Labels[mlmdDeferLabel] == "true" {
			mlmdBeginRestore(next, "DeferredByLabel")
		}
	case mlmdRestoreDrain, mlmdRestoreAccess, mlmdRestoreScale:
	default:
		return slow, true, nil
	}
	prepareDatabase := attempt.Step == mlmdPrepareDrain && attempt.ManagedDatabaseBinding != ""
	if !mlmdIsRestoring(attempt.Step) {
		if !prepareDatabase {
			matches, err := r.mlmdManagedDatabaseBindingMatches(ctx, dspa, attempt)
			if err != nil {
				return ctrl.Result{}, true, err
			}
			if !matches {
				mlmdBeginRestore(next, "ManagedDatabaseBindingChanged")
				return ctrl.Result{RequeueAfter: time.Second}, true, r.commitMLMDStatus(ctx, dspa, next)
			}
		}
		fingerprint, err := r.mlmdTrafficFingerprint(ctx, dspa, attempt)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		evidence, err := r.mlmdQualification(ctx, dspa, attempt, fingerprint)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		ready, err := r.mlmdAggregateWritesRemoved(ctx)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		stage, err := r.mlmdRBACStage(ctx, dspa)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		if evidence == nil || string(evidence.UID) != attempt.Drain.QualificationUID || !ready || stage != "enforce" ||
			evidence.Data["maintenanceImage"] != attempt.Drain.MaintenanceImage ||
			evidence.Data["checkServiceAccount"] != attempt.Drain.CheckAccount {
			mlmdBeginRestore(next, "DrainBoundaryChanged")
		}
	}
	if attempt.Step != dspa.Status.MLMDUpgrade.Attempt.Step {
		return ctrl.Result{RequeueAfter: time.Second}, true, r.commitMLMDStatus(ctx, dspa, next)
	}
	if prepareDatabase {
		ready, bound, err := r.prepareMLMDManagedDatabaseReadiness(ctx, dspa, attempt)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		if !bound {
			mlmdBeginRestore(next, "ManagedDatabaseBindingChanged")
			return ctrl.Result{RequeueAfter: mlmdPollInterval}, true, r.commitMLMDStatus(ctx, dspa, next)
		}
		if !ready {
			next.Reason = "PreparingManagedDatabaseReadiness"
			next.Message = "Waiting for the verified MariaDB Deployment and Service to become ready with a TCP probe."
			return ctrl.Result{RequeueAfter: mlmdPollInterval}, true, r.commitMLMDStatus(ctx, dspa, next)
		}
	}
	if err := r.advanceMLMDDrain(ctx, dspa, next); err != nil {
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{RequeueAfter: mlmdPollInterval}, true, r.commitMLMDStatus(ctx, dspa, next)
}

func mlmdIsRestoring(step string) bool {
	return step == mlmdRestoreDrain || step == mlmdRestoreAccess || step == mlmdRestoreScale
}

func mlmdIsReversibleDrain(step string) bool {
	switch step {
	case mlmdPrepareDrain, mlmdRouteDrain, mlmdRestrictDrain, mlmdPauseScheduler, mlmdCheckBaseline,
		mlmdObserveDrain, mlmdVerifyBaseline, mlmdFinalDrain, mlmdDrainVerified, mlmdRestoreDrain, mlmdRestoreAccess, mlmdRestoreScale:
		return true
	default:
		return false
	}
}

func mlmdBeginRestore(status *dspav1.MLMDUpgradeStatus, reason string) {
	status.Attempt.Step = mlmdRestoreDrain
	status.Attempt.Drain.Check = nil
	status.Reason = reason
	status.Message = "Restoring the verified legacy API and scheduling configuration."
}

func (r *DSPAReconciler) advanceMLMDDrain(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus) error {
	attempt := status.Attempt
	drain := attempt.Drain
	legacy := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.SourceAPI.Name}, legacy); err != nil {
		return err
	}
	if string(legacy.UID) != attempt.SourceAPI.UID || !ownedByThisDSPA(legacy, dspa) || !apiDeploymentUsesMLMD(legacy) {
		return fmt.Errorf("the recorded legacy API Deployment changed during drain")
	}
	status.LegacyAPIServing = legacyAPIAvailable(legacy)

	if !mlmdIsRestoring(attempt.Step) {
		profile, _, err := r.readMLMDProfile(ctx, os.Getenv("DSPO_NAMESPACE"), dspa, legacy, false)
		if err != nil {
			return err
		}
		if profile == nil || profile.fingerprint != attempt.InputFingerprint {
			mlmdBeginRestore(status, "DrainInputsChanged")
			return nil
		}
		if (attempt.Step == mlmdPrepareDrain || attempt.Step == mlmdRouteDrain) &&
			profile.scheduler.Replicas != attempt.Scheduler.Replicas {
			mlmdBeginRestore(status, "SchedulerIntentChanged")
			return nil
		}
	}
	switch attempt.Step {
	case mlmdPauseScheduler, mlmdCheckBaseline, mlmdObserveDrain, mlmdVerifyBaseline, mlmdFinalDrain, mlmdDrainVerified:
		snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
		if err != nil {
			return err
		}
		route, err := r.liveMLMDRoute(ctx, dspa)
		if err != nil {
			return err
		}
		if string(route.UID) != snapshot.RouteUID || route.Spec.Host != snapshot.Host ||
			!equality.Semantic.DeepEqual(mlmdRouteCurrentBackend(route), mlmdMaintenanceBackend(dspa)) {
			mlmdBeginRestore(status, "DrainBoundaryChanged")
			return nil
		}
		guarded, err := r.reconcileMLMDAdmission(ctx, dspa, attempt, false)
		if err != nil {
			return err
		}
		if !guarded {
			mlmdBeginRestore(status, "DrainBoundaryChanged")
			return nil
		}
		if err := r.reconcileMLMDWriteBinding(ctx, dspa, true); err != nil {
			return err
		}
		if err := r.applyMLMDLegacyScheduleRestriction(ctx, dspa, snapshot, false); err != nil {
			return err
		}
		denied, err := r.mlmdDenyProjectSubmissions(ctx, dspa)
		if err != nil {
			return err
		}
		if !denied {
			mlmdBeginRestore(status, "DrainBoundaryChanged")
			return nil
		}
	}
	switch attempt.Step {
	case mlmdCheckBaseline, mlmdObserveDrain, mlmdVerifyBaseline, mlmdFinalDrain, mlmdDrainVerified:
		stopped, err := r.mlmdSchedulerStillStopped(ctx, dspa, attempt.Scheduler)
		if err != nil {
			return err
		}
		if !stopped {
			mlmdBeginRestore(status, "SchedulerResumedDuringDrain")
			return nil
		}
	}

	switch attempt.Step {
	case mlmdPrepareDrain:
		ready, err := r.ensureMLMDResponder(ctx, dspa, drain.MaintenanceImage)
		if err != nil || !ready {
			return err
		}
		result, err := r.reconcileMLMDDrainCheck(ctx, dspa, legacy, attempt, "schedule-inventory")
		if err != nil || result == nil {
			return err
		}
		if !validMLMDScheduleResult(result) {
			mlmdBeginRestore(status, "ScheduleStateMismatch")
			return nil
		}
		snapshot, err := r.ensureMLMDDrainSnapshot(ctx, dspa, attempt)
		if err != nil {
			return err
		}
		drain.SnapshotUID = string(snapshot.UID)
		// Keep the preflight digest for deferral before a post-pause baseline exists.
		drain.ScheduleDigest = result.Digest
		attempt.Step, drain.Check = mlmdRouteDrain, nil
		status.Phase, status.Reason = dspav1.MLMDUpgradeQueued, "CheckingBackupReadiness"
		status.Message = "Checking backup readiness before putting the public API into maintenance."
	case mlmdRouteDrain:
		return r.advanceMLMDRouteDrain(ctx, dspa, legacy, status)
	case mlmdRestrictDrain:
		guarded, err := r.reconcileMLMDAdmission(ctx, dspa, attempt, true)
		if err != nil || !guarded {
			return err
		}
		snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
		if err != nil {
			return err
		}
		if err := r.applyMLMDLegacyScheduleRestriction(ctx, dspa, snapshot, false); err != nil {
			return err
		}
		if err := r.reconcileMLMDWriteBinding(ctx, dspa, true); err != nil {
			return err
		}
		denied, err := r.mlmdDenyProjectSubmissions(ctx, dspa)
		if err != nil {
			return err
		}
		if !denied {
			mlmdBeginRestore(status, "DrainBoundaryChanged")
			return nil
		}
		attempt.Step = mlmdPauseScheduler
		drain.SchedulerPaused = true
		status.Reason = "PausingScheduler"
	case mlmdPauseScheduler:
		ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, attempt.Scheduler, 0)
		if err != nil || !ready {
			return err
		}
		attempt.Step = mlmdCheckBaseline
	case mlmdCheckBaseline:
		result, err := r.reconcileMLMDDrainCheck(ctx, dspa, legacy, attempt, "schedule-inventory")
		if err != nil || result == nil {
			return err
		}
		if !validMLMDScheduleResult(result) {
			mlmdBeginRestore(status, "ScheduleStateMismatch")
			return nil
		}
		drain.ScheduleDigest = result.Digest
		drain.NextCheckAt = ptr.To(metav1.NewTime(time.Now().Add(mlmdPollInterval)))
		attempt.Step, drain.Check = mlmdObserveDrain, nil
		status.Reason = "WaitingForTerminalReports"
		status.Message = "Waiting for existing runs and Workflows to finish and report."
	case mlmdObserveDrain:
		if drain.Check == nil && drain.NextCheckAt != nil && time.Now().Before(drain.NextCheckAt.Time) {
			return nil
		}
		result, err := r.reconcileMLMDDrainCheck(ctx, dspa, legacy, attempt, "drain-check")
		if err != nil || result == nil {
			return err
		}
		drain.Check = nil
		drain.NextCheckAt = ptr.To(metav1.NewTime(time.Now().Add(mlmdPollInterval)))
		if result.Version == 1 && result.ActiveRuns != nil &&
			(result.Status == "blocked" && *result.ActiveRuns >= 0 ||
				result.Status == "drained" && *result.ActiveRuns == 0) {
			status.ActiveRunCount = result.ActiveRuns
			status.ActiveRunCountObservedAt = ptr.To(metav1.Now())
			if result.Status == "drained" {
				attempt.Step = mlmdVerifyBaseline
			}
		}
	case mlmdVerifyBaseline:
		result, err := r.reconcileMLMDDrainCheck(ctx, dspa, legacy, attempt, "schedule-inventory")
		if err != nil || result == nil {
			return err
		}
		drain.Check = nil
		if !validMLMDScheduleResult(result) || result.Digest != drain.ScheduleDigest {
			mlmdBeginRestore(status, "ScheduleStateMismatch")
			return nil
		}
		attempt.Step = mlmdFinalDrain
	case mlmdFinalDrain:
		result, err := r.reconcileMLMDDrainCheck(ctx, dspa, legacy, attempt, "validate-drain")
		if err != nil || result == nil {
			return err
		}
		drain.Check = nil
		if result.Status != "validated" {
			attempt.Step = mlmdObserveDrain
			return nil
		}
		attempt.Step = mlmdDrainVerified
		status.Reason = "DrainVerified"
		status.Message = "The legacy stack has drained. Migration writes are still disabled."
	case mlmdDrainVerified:
		return r.prepareMLMDPrewrite(ctx, dspa, legacy, status)
	case mlmdRestoreDrain:
		if drain.Check == nil {
			pending, err := r.stopMLMDReadChecks(ctx, dspa)
			if err != nil || pending {
				return err
			}
		}
		if drain.SnapshotUID == "" {
			if err := r.removeMLMDResponder(ctx, dspa); err != nil {
				return err
			}
			r.finishMLMDDeferral(dspa, status)
			return nil
		}
		// Restore scale only when the owned schedule inventory still matches.
		if !drain.SchedulerPaused {
			attempt.Step = mlmdRestoreAccess
			return nil
		}
		if !status.LegacyAPIServing {
			return nil
		}
		result, err := r.reconcileMLMDDrainCheck(ctx, dspa, legacy, attempt, "schedule-inventory")
		if err != nil || result == nil {
			return err
		}
		if !validMLMDScheduleResult(result) || result.Digest != drain.ScheduleDigest {
			ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, attempt.Scheduler, 0)
			if err != nil || !ready {
				return err
			}
			status.Reason = "ScheduleStateMismatch"
		} else {
			ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, attempt.Scheduler, attempt.Scheduler.Replicas)
			if err != nil || !ready {
				return err
			}
		}
		attempt.Step, drain.Check = mlmdRestoreAccess, nil
	case mlmdRestoreAccess:
		if !status.LegacyAPIServing {
			return nil
		}
		snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
		if err != nil {
			return err
		}
		route, err := r.liveMLMDRoute(ctx, dspa)
		if err != nil {
			return err
		}
		if err := r.applyMLMDLegacyScheduleRestriction(ctx, dspa, snapshot, true); err != nil {
			return err
		}
		if err := r.reconcileMLMDWriteBinding(ctx, dspa, false); err != nil {
			return err
		}
		if err := r.patchMLMDRouteBackend(ctx, route, snapshot.RouteUID, snapshot.Host, mlmdMaintenanceBackend(dspa), snapshot.Original); err != nil {
			return err
		}
		if err := r.probeMLMDLegacyRoute(ctx, dspa, snapshot.Host); err != nil {
			return fmt.Errorf("verify restored legacy Route: %w", err)
		}
		if err := r.removeMLMDAdmission(ctx, dspa, attempt); err != nil {
			return err
		}
		if err := r.removeMLMDResponder(ctx, dspa); err != nil {
			return err
		}
		r.finishMLMDDeferral(dspa, status)
	case mlmdRestoreScale:
		if !status.LegacyAPIServing {
			return nil
		}
		if err := r.reconcileMLMDWriteBinding(ctx, dspa, false); err != nil {
			return err
		}
		if drain.Check == nil && drain.NextCheckAt != nil && time.Now().Before(drain.NextCheckAt.Time) {
			return nil
		}
		result, err := r.reconcileMLMDDrainCheck(ctx, dspa, legacy, attempt, "schedule-inventory")
		if err != nil || result == nil {
			return err
		}
		if !validMLMDScheduleResult(result) || result.Digest != drain.ScheduleDigest {
			drain.Check = nil
			drain.NextCheckAt = ptr.To(metav1.NewTime(time.Now().Add(mlmdHeldRequeue)))
			return nil
		}
		ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, attempt.Scheduler, attempt.Scheduler.Replicas)
		if err != nil || !ready {
			return err
		}
		drain.SchedulerPaused = false
		status.Reason = "LegacyServiceRestored"
		r.finishMLMDDeferral(dspa, status)
	}
	return nil
}

func (r *DSPAReconciler) finishMLMDDeferral(dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus) {
	status.MaintenanceActive = false
	status.ActiveRunCount, status.ActiveRunCountObservedAt = nil, nil
	status.Phase = dspav1.MLMDUpgradePreflightBlocked
	if dspa.Labels[mlmdDeferLabel] == "true" {
		status.Phase = dspav1.MLMDUpgradeDeferred
	}
	if status.Reason == "ScheduleStateMismatch" {
		status.Message = "Legacy API access was restored. Verify schedule intent before restoring scheduler replicas."
		if status.Attempt.Drain.SchedulerPaused {
			status.Attempt.Step = mlmdRestoreScale
			return
		}
	} else {
		status.Message = "Legacy API access was restored."
	}
	status.Attempt = nil
}

func (r *DSPAReconciler) reconcileMLMDDeploymentScale(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, source *dspav1.MLMDUpgradeDeployment, desired int32) (bool, error) {
	deployment := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: source.Name}, deployment); err != nil {
		return false, err
	}
	if string(deployment.UID) != source.UID || !ownedByThisDSPA(deployment, dspa) {
		return false, fmt.Errorf("recorded Deployment identity changed")
	}
	return r.scaleMLMDDeployment(ctx, dspa, deployment, source.Replicas, desired)
}

func (r *DSPAReconciler) scaleMLMDDeployment(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, deployment *appsv1.Deployment, original, desired int32) (bool, error) {
	if desired == 0 {
		autoscalers := &autoscalingv2.HorizontalPodAutoscalerList{}
		if err := r.liveReader().List(ctx, autoscalers, client.InNamespace(dspa.Namespace)); err != nil {
			return false, err
		}
		for _, autoscaler := range autoscalers.Items {
			if autoscaler.Spec.ScaleTargetRef.Kind == "Deployment" && autoscaler.Spec.ScaleTargetRef.Name == deployment.Name {
				return false, fmt.Errorf("an autoscaler owns the recorded Deployment scale")
			}
		}
	}
	current := ptr.Deref(deployment.Spec.Replicas, 1)
	if current != desired {
		if current != original && current != 0 {
			return false, fmt.Errorf("the recorded Deployment was scaled by a different actor")
		}
		base := deployment.DeepCopy()
		deployment.Spec.Replicas = ptr.To(desired)
		return false, r.Patch(ctx, deployment, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	}
	if deployment.Status.ObservedGeneration < deployment.Generation {
		return false, nil
	}
	if desired > 0 {
		return deployment.Status.ReadyReplicas >= desired, nil
	}
	return r.mlmdDeploymentPodsStopped(ctx, dspa, deployment)
}

func (r *DSPAReconciler) mlmdSchedulerStillStopped(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, source *dspav1.MLMDUpgradeDeployment) (bool, error) {
	deployment := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: source.Name}, deployment); err != nil {
		return false, err
	}
	if string(deployment.UID) != source.UID || !ownedByThisDSPA(deployment, dspa) ||
		ptr.Deref(deployment.Spec.Replicas, 1) != 0 || deployment.Status.ObservedGeneration < deployment.Generation {
		return false, nil
	}
	return r.mlmdDeploymentPodsStopped(ctx, dspa, deployment)
}

func (r *DSPAReconciler) mlmdDeploymentPodsStopped(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, deployment *appsv1.Deployment) (bool, error) {
	if deployment.Status.Replicas != 0 {
		return false, nil
	}
	// Count actual owned Pods because the Deployment's status can lag removal.
	replicaSets := &appsv1.ReplicaSetList{}
	if err := r.liveReader().List(ctx, replicaSets, client.InNamespace(dspa.Namespace)); err != nil {
		return false, err
	}
	pods := &corev1.PodList{}
	if err := r.liveReader().List(ctx, pods, client.InNamespace(dspa.Namespace)); err != nil {
		return false, err
	}
	for i := range replicaSets.Items {
		rs := &replicaSets.Items[i]
		if !metav1.IsControlledBy(rs, deployment) {
			continue
		}
		for j := range pods.Items {
			pod := &pods.Items[j]
			if metav1.IsControlledBy(pod, rs) && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
				return false, nil
			}
		}
	}
	return true, nil
}

func validMLMDScheduleResult(result *mlmdDrainCheckResult) bool {
	digest, err := hex.DecodeString(result.Digest)
	return result.Version == 1 && result.Status == "matched" && err == nil && len(digest) == 32
}

func mlmdDrainSnapshotKey(attempt *dspav1.MLMDUpgradeAttempt) client.ObjectKey {
	return client.ObjectKey{Namespace: os.Getenv("DSPO_NAMESPACE"), Name: "mlmd-drain-" + attempt.ID}
}

func (r *DSPAReconciler) ensureMLMDDrainSnapshot(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (*corev1.ConfigMap, error) {
	route, err := r.liveMLMDRoute(ctx, dspa)
	if err != nil {
		return nil, err
	}
	if route.Spec.To.Name != apiServerDefaultResourceNamePrefix+dspa.Name {
		return nil, fmt.Errorf("the original DSPA Route does not target the legacy API Service")
	}
	key := mlmdDrainSnapshotKey(attempt)
	if key.Namespace == "" || key.Namespace == dspa.Namespace {
		return nil, fmt.Errorf("a protected namespace is required for the original Route snapshot")
	}
	role, err := r.loadMLMDLegacyRole(ctx, dspa)
	if err != nil {
		return nil, err
	}
	if _, err := restrictMLMDLegacyScheduleRules(role.Rules); err != nil {
		return nil, err
	}
	original := mlmdDrainSnapshot{
		RouteUID: string(route.UID), Host: route.Spec.Host, Original: mlmdRouteCurrentBackend(route),
		RoleUID: string(role.UID), OriginalRules: role.Rules,
	}
	data, err := json.Marshal(original)
	if err != nil {
		return nil, err
	}
	existing := &corev1.ConfigMap{}
	err = r.liveReader().Get(ctx, key, existing)
	if err == nil {
		if existing.Labels[mlmdDSPAUIDLabel] != string(dspa.UID) || !ptr.Deref(existing.Immutable, false) || existing.Data["route"] != string(data) {
			return nil, fmt.Errorf("the saved Route snapshot conflicts with the live source")
		}
		return existing, nil
	}
	if !apierrs.IsNotFound(err) {
		return nil, err
	}
	record := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{mlmdDSPAUIDLabel: string(dspa.UID)}},
		Immutable:  ptr.To(true), Data: map[string]string{"route": string(data)},
	}
	return record, r.Create(ctx, record)
}

func (r *DSPAReconciler) applyMLMDLegacyScheduleRestriction(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, snapshot mlmdDrainSnapshot, restore bool) error {
	role, err := r.loadMLMDLegacyRole(ctx, dspa)
	if err != nil {
		return err
	}
	restricted, err := restrictMLMDLegacyScheduleRules(snapshot.OriginalRules)
	if err != nil {
		return err
	}
	if restore {
		return r.patchMLMDLegacyRole(ctx, role, snapshot.RoleUID, restricted, snapshot.OriginalRules)
	}
	return r.patchMLMDLegacyRole(ctx, role, snapshot.RoleUID, snapshot.OriginalRules, restricted)
}

func (r *DSPAReconciler) readMLMDDrainSnapshot(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (mlmdDrainSnapshot, error) {
	record := &corev1.ConfigMap{}
	if err := r.liveReader().Get(ctx, mlmdDrainSnapshotKey(attempt), record); err != nil {
		return mlmdDrainSnapshot{}, err
	}
	var snapshot mlmdDrainSnapshot
	if string(record.UID) != attempt.Drain.SnapshotUID || record.Labels[mlmdDSPAUIDLabel] != string(dspa.UID) ||
		!ptr.Deref(record.Immutable, false) || json.Unmarshal([]byte(record.Data["route"]), &snapshot) != nil {
		return mlmdDrainSnapshot{}, fmt.Errorf("cannot verify the original Route snapshot")
	}
	return snapshot, nil
}

func (r *DSPAReconciler) advanceMLMDRouteDrain(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, legacy *appsv1.Deployment, status *dspav1.MLMDUpgradeStatus) error {
	attempt := status.Attempt
	snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
	if err != nil {
		return err
	}
	route, err := r.liveMLMDRoute(ctx, dspa)
	if err != nil {
		return err
	}
	// A previous reconcile may have patched the Route before persisting status.
	if equality.Semantic.DeepEqual(mlmdRouteCurrentBackend(route), snapshot.Original) {
		ready, err := r.checkMLMDDrainReadiness(ctx, dspa, legacy, status)
		if err != nil || !ready {
			return err
		}
	}
	if err := r.routeMLMDMaintenance(ctx, dspa, route, snapshot); err != nil {
		return err
	}
	status.Phase, status.MaintenanceActive = dspav1.MLMDUpgradeDraining, true
	attempt.Step, attempt.Drain.Check = mlmdRestrictDrain, nil
	status.Reason = "RestrictingWrites"
	status.Message = "The public API is in maintenance. Restricting submissions before drain."
	return nil
}

func (r *DSPAReconciler) checkMLMDDrainReadiness(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, legacy *appsv1.Deployment, status *dspav1.MLMDUpgradeStatus) (bool, error) {
	status.Phase = dspav1.MLMDUpgradePreflightBlocked
	if reason, message := mlmdManagedRuntimeRequirement(dspa); reason != "" {
		status.Reason, status.Message = reason, message
		return false, nil
	}
	attempt := status.Attempt
	profile, err := r.readMLMDCutoverProfile(ctx, dspa, attempt)
	if err != nil {
		return false, err
	}
	if profile == nil || profile.config.DeletionTimestamp != nil || profile.secret.DeletionTimestamp != nil {
		status.Reason = "BackupProfileUnavailable"
		status.Message = "The qualified fence and backup profile must be available before maintenance."
		return false, nil
	}
	if message := mlmdTargetImageMismatch(dspa, attempt, profile); message != "" {
		status.Reason, status.Message = "TargetImagesUnqualified", message
		return false, nil
	}
	accountsVerified, err := r.verifyMLMDCutoverAccounts(ctx, dspa, legacy, profile)
	if err != nil {
		return false, err
	}
	if !accountsVerified {
		status.Reason = "BackupAccountsUnverified"
		status.Message = "The legacy writer and independent MLMD reader must match the backup profile."
		return false, nil
	}
	status.Phase, status.Reason = dspav1.MLMDUpgradeQueued, "CheckingBackupReadiness"
	status.Message = "Checking backup readiness before putting the public API into maintenance."

	// Replacing either immutable input invalidates previous Job evidence.
	inputs := sha256.Sum256([]byte(attempt.ID + "/" + string(profile.config.UID) + "/" + string(profile.secret.UID)))
	jobName := fmt.Sprintf("mlmd-ready-%x", inputs[:24])
	if attempt.Drain.Check == nil || attempt.Drain.Check.Name != jobName {
		attempt.Drain.Check = &dspav1.MLMDUpgradeJob{Name: jobName}
		return false, nil
	}
	checkAttempt := attempt.DeepCopy()
	checkAttempt.Job = attempt.Drain.Check
	job := mlmdPreflightJob(profile.secret.Namespace, dspa, checkAttempt, &mlmdPreflightProfile{
		targetImage: profile.config.Data["image"], secret: profile.secret.Name, classify: true,
	})
	job.Labels[config.MLMDCheckLabel] = mlmdBackupReadiness
	job.Spec.TTLSecondsAfterFinished = ptr.To(int32(300))
	configureMLMDMaintenanceJob(job, dspa, attempt, profile, mlmdBackupReadiness)
	result, err := r.observeMLMDDrainCheck(ctx, attempt.Drain, job)
	if err != nil || result == nil {
		return false, err
	}
	if !mlmdPrewriteResultMatches(attempt, result, "backup-ready") {
		status.Phase, status.Reason = dspav1.MLMDUpgradePreflightBlocked, "BackupReadinessUnverified"
		status.Message = "The backup readiness Job could not verify the required accounts and storage. Inspect the Job in the operator namespace."
		return false, nil
	}
	return true, nil
}

func (r *DSPAReconciler) reconcileMLMDDrainCheck(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, legacy *appsv1.Deployment, attempt *dspav1.MLMDUpgradeAttempt, mode string) (*mlmdDrainCheckResult, error) {
	if attempt.Drain.Check == nil {
		attempt.Drain.Check = &dspav1.MLMDUpgradeJob{Name: "mlmd-check-" + uuid.NewString()}
		return nil, nil
	}
	profile, _, err := r.readMLMDProfile(ctx, os.Getenv("DSPO_NAMESPACE"), dspa, legacy, false)
	if err != nil {
		return nil, err
	}
	if mlmdIsRestoring(attempt.Step) {
		// A refreshed read-only profile may verify the saved inventory after
		// deferral, provided it still identifies the same database and CLI.
		if profile == nil || profile.targetImage != attempt.TargetImage || mlmdDatabaseIdentity(dspa) != attempt.DatabaseIdentity {
			return &mlmdDrainCheckResult{Status: "unverified"}, nil
		}
	} else if profile == nil || profile.fingerprint != attempt.InputFingerprint {
		return nil, fmt.Errorf("the preflight inputs changed during drain")
	}
	checkAttempt := attempt.DeepCopy()
	checkAttempt.Job = attempt.Drain.Check
	job := mlmdPreflightJob(os.Getenv("DSPO_NAMESPACE"), dspa, checkAttempt, profile)
	job.Labels[config.MLMDCheckLabel] = mode
	job.Spec.TTLSecondsAfterFinished = ptr.To(int32(300))
	pod := &job.Spec.Template.Spec
	pod.AutomountServiceAccountToken = ptr.To(true)
	pod.ServiceAccountName = attempt.Drain.CheckAccount
	container := &pod.Containers[0]
	container.Args = slices.DeleteFunc(container.Args, func(arg string) bool {
		return arg == "--source-only"
	})
	container.Args = append(container.Args, "--namespace="+dspa.Namespace, "--deployment="+attempt.SourceAPI.Name)
	switch mode {
	case "schedule-inventory", "drain-check":
		container.Args = slices.DeleteFunc(container.Args, func(arg string) bool { return arg == "validate" })
		container.Args = append(container.Args, "--"+mode)
	}
	return r.observeMLMDDrainCheck(ctx, attempt.Drain, job)
}

func (r *DSPAReconciler) observeMLMDDrainCheck(ctx context.Context, drain *dspav1.MLMDDrainCheckpoint, job *batchv1.Job) (*mlmdDrainCheckResult, error) {
	live := &batchv1.Job{}
	err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(job), live)
	if apierrs.IsNotFound(err) {
		if drain.Check.UID != "" {
			drain.Check = nil
			return nil, nil
		}
		return nil, r.ensureMLMDPreflightJob(ctx, job)
	}
	if err != nil {
		return nil, err
	}
	if !matchesMLMDPreflightJob(live, job) || (drain.Check.UID != "" && string(live.UID) != drain.Check.UID) {
		return nil, fmt.Errorf("the recorded drain check Job could not be verified")
	}
	drain.Check.UID = string(live.UID)
	if live.DeletionTimestamp != nil || !mlmdJobFinished(live) {
		return nil, nil
	}
	if job.Labels[config.MLMDCheckLabel] == mlmdBackupReadiness && !slices.ContainsFunc(live.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Status == corev1.ConditionTrue && condition.Type == batchv1.JobComplete
	}) {
		return &mlmdDrainCheckResult{Status: "unverified"}, nil
	}
	return r.readMLMDDrainCheckResult(ctx, live)
}

func (r *DSPAReconciler) readMLMDDrainCheckResult(ctx context.Context, job *batchv1.Job) (*mlmdDrainCheckResult, error) {
	pods := &corev1.PodList{}
	if err := r.liveReader().List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.ControllerUidLabel: string(job.UID)}); err != nil {
		return nil, err
	}
	for _, pod := range pods.Items {
		owner := metav1.GetControllerOf(&pod)
		if owner == nil || owner.Kind != "Job" || owner.UID != job.UID {
			continue
		}
		for _, container := range pod.Status.ContainerStatuses {
			terminated := container.State.Terminated
			if container.Name != "preflight" || terminated == nil {
				continue
			}
			var result mlmdDrainCheckResult
			err := json.Unmarshal([]byte(terminated.Message), &result)
			if err == nil && (terminated.ExitCode == 0 || result.Status == "blocked") {
				return &result, nil
			}
		}
	}
	return &mlmdDrainCheckResult{Status: "unverified"}, nil
}
