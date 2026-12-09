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
	"net"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdPreparePrewrite           = "PreparingFence"
	mlmdStopLegacy                = "StoppingLegacy"
	mlmdFenceLegacy               = "Fencing"
	mlmdVerifyFence               = "VerifyingFence"
	mlmdBackupLegacy              = "BackingUp"
	mlmdBackupVerified            = "BackupVerified"
	mlmdRestorePrewrite           = "RestoringPrewrite"
	mlmdResumeLegacyAPI           = "RestoringLegacyAPI"
	mlmdWriterIsolationUnverified = "WriterIsolationUnverified"
)

type mlmdCutoverProfile struct {
	config *corev1.ConfigMap
	secret *corev1.Secret
	budget time.Duration
}

func (r *DSPAReconciler) readMLMDCutoverProfile(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (*mlmdCutoverProfile, error) {
	namespace := os.Getenv("DSPO_NAMESPACE")
	if namespace == "" || namespace == dspa.Namespace {
		return nil, nil
	}
	profile := &corev1.ConfigMap{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: "mlmd-cutover-" + string(dspa.UID)}, profile); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !ptr.Deref(profile.Immutable, false) || profile.UID == "" || profile.Data["inputFingerprint"] != attempt.InputFingerprint ||
		profile.Data["restoreQualification"] == "" || profile.Data["legacyWriter"] == "" || profile.Data["mlmdReader"] == "" ||
		profile.Data["legacyWriter"] == profile.Data["mlmdReader"] {
		return nil, nil
	}
	mlmdIdentity, err := hex.DecodeString(profile.Data["mlmdDatabaseIdentity"])
	if err != nil || len(mlmdIdentity) != sha256.Size {
		return nil, nil
	}
	if _, err := name.NewDigest(profile.Data["image"], name.StrictValidation); err != nil {
		return nil, nil
	}
	budget, err := strconv.ParseInt(profile.Data["prewriteSeconds"], 10, 32)
	if err != nil || budget < 60 || budget > 7200 || len(validation.IsDNS1123Subdomain(profile.Data["secret"])) != 0 {
		return nil, nil
	}
	secret := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: profile.Data["secret"]}, secret); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !ptr.Deref(secret.Immutable, false) || secret.UID == "" {
		return nil, nil
	}
	return &mlmdCutoverProfile{config: profile, secret: secret, budget: time.Duration(budget) * time.Second}, nil
}

func mlmdLegacyAPISpecDigest(api *appsv1.Deployment) (string, error) {
	spec := api.Spec.DeepCopy()
	spec.Replicas = nil
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func (r *DSPAReconciler) verifyMLMDCutoverAccounts(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, legacy *appsv1.Deployment, profile *mlmdCutoverProfile) (bool, error) {
	apiEnv := mlmdLiteralEnv(legacy.Spec.Template.Spec.Containers, mlmdAPIContainer)
	if apiEnv["DBCONFIG_MYSQLCONFIG_USER"] != profile.config.Data["legacyWriter"] {
		return false, nil
	}
	metadata := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: "ds-pipeline-metadata-grpc-" + dspa.Name}
	if err := r.liveReader().Get(ctx, key, metadata); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !ownedByThisDSPA(metadata, dspa) || !legacyAPIAvailable(metadata) {
		return false, nil
	}
	env := mlmdLiteralEnv(metadata.Spec.Template.Spec.Containers, "container")
	endpoint := net.JoinHostPort(env["MYSQL_HOST"], env["MYSQL_PORT"]) + "/" + env["MYSQL_DATABASE"]
	return env["DBCONFIG_USER"] == profile.config.Data["mlmdReader"] &&
		fmt.Sprintf("%x", sha256.Sum256([]byte(endpoint))) == profile.config.Data["mlmdDatabaseIdentity"], nil
}

func mlmdLiteralEnv(containers []corev1.Container, containerName string) map[string]string {
	contents := make(map[string]string)
	for _, container := range containers {
		if container.Name == containerName {
			for _, entry := range container.Env {
				if entry.ValueFrom == nil {
					contents[entry.Name] = entry.Value
				}
			}
			break
		}
	}
	return contents
}

func (r *DSPAReconciler) prepareMLMDPrewrite(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, legacy *appsv1.Deployment, status *dspav1.MLMDUpgradeStatus) error {
	attempt := status.Attempt
	profile, err := r.readMLMDCutoverProfile(ctx, dspa, attempt)
	if err != nil {
		return err
	}
	if profile == nil {
		mlmdBeginRestore(status, "BackupProfileUnavailable")
		return nil
	}
	if profile.config.Data["targetQualification"] != "" && attempt.Drain.HistoricalDigest == "" {
		inputs, err := r.readMLMDPostwriteInputs(ctx, dspa, attempt, profile)
		if err != nil {
			return err
		}
		if inputs == nil {
			mlmdBeginRestore(status, "TargetPrerequisitesUnavailable")
			return nil
		}
		result, err := r.mlmdProbe(ctx, dspa, attempt, &attempt.Drain.Check, inputs, "source", "source", mlmdServiceHTTPS(attempt.SourceAPI.Name, dspa.Namespace))
		if err != nil || result == nil {
			return err
		}
		attempt.Drain.Check = nil
		if !mlmdHistoryMatches(result, "source", result.Digest) {
			mlmdBeginRestore(status, "SourceHistoryUnverified")
			return nil
		}
		attempt.Drain.HistoricalDigest = result.Digest
	}
	boundaryVerified, err := r.mlmdPrewriteBoundary(ctx, dspa, attempt)
	if err != nil {
		return err
	}
	if !boundaryVerified {
		attempt.Step = mlmdObserveDrain
		status.Message = "Drain verified. Waiting for qualification of the legacy database writer boundary."
		return nil
	}
	accountsVerified, err := r.verifyMLMDCutoverAccounts(ctx, dspa, legacy, profile)
	if err != nil {
		return err
	}
	if !accountsVerified {
		mlmdBeginRestore(status, "BackupAccountsUnverified")
		return nil
	}
	readProfile, _, err := r.readMLMDProfile(ctx, os.Getenv("DSPO_NAMESPACE"), dspa, legacy, false)
	if err != nil {
		return err
	}
	if readProfile == nil || readProfile.fingerprint != attempt.InputFingerprint || readProfile.secret == profile.secret.Name ||
		attempt.SourceAPI.Replicas == 0 || ptr.Deref(legacy.Spec.Replicas, 1) != attempt.SourceAPI.Replicas {
		return fmt.Errorf("the approved source scale or independent check credentials are unavailable")
	}
	secret := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: profile.secret.Namespace, Name: readProfile.secret}, secret); err != nil {
		return err
	}
	if secret.UID == "" || !ptr.Deref(secret.Immutable, false) {
		return fmt.Errorf("cutover requires immutable independent database check credentials")
	}
	digest, err := mlmdLegacyAPISpecDigest(legacy)
	if err != nil {
		return err
	}
	attempt.Prewrite = &dspav1.MLMDPrewriteCheckpoint{
		Generation: dspa.Generation,
		ProfileUID: string(profile.config.UID), SecretUID: string(profile.secret.UID),
		ReadSecretUID: string(secret.UID), APISpecDigest: digest,
		Deadline: metav1.NewTime(time.Now().Add(profile.budget)),
	}
	mlmdSetPrewriteStep(status, mlmdPreparePrewrite, "Checking the database and recording the original writer account state.")
	return nil
}

func mlmdSetPrewriteStep(status *dspav1.MLMDUpgradeStatus, step, message string) {
	status.Attempt.Step = step
	status.Attempt.Prewrite.Job = nil
	status.Reason, status.Message = step, message
}

func mlmdBeginPrewriteRestore(status *dspav1.MLMDUpgradeStatus) {
	status.Attempt.Step = mlmdRestorePrewrite
	status.Attempt.Prewrite.HoldOnRestore = true
	status.Reason = mlmdRestorePrewrite
	status.Message = "Waiting for pre-write Jobs and restoring the original database and legacy API."
}

func (r *DSPAReconciler) reconcileMLMDPrewrite(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (ctrl.Result, bool, error) {
	status := dspa.Status.MLMDUpgrade.DeepCopy()
	attempt := status.Attempt
	outcome := ctrl.Result{RequeueAfter: mlmdPollInterval}
	if attempt.DSPAUID != string(dspa.UID) || attempt.Drain == nil || attempt.SourceAPI == nil || attempt.Scheduler == nil {
		return outcome, true, fmt.Errorf("MLMD pre-write status has no verified source")
	}
	if status.Phase != dspav1.MLMDUpgradeDraining {
		return outcome, true, fmt.Errorf("cannot run pre-write recovery from MLMD phase %q", status.Phase)
	}
	switch attempt.Step {
	case mlmdPreparePrewrite, mlmdStopLegacy, mlmdFenceLegacy, mlmdVerifyFence, mlmdBackupLegacy,
		mlmdBackupVerified, mlmdRestorePrewrite, mlmdResumeLegacyAPI:
	default:
		return outcome, true, fmt.Errorf("unrecognized pre-write step %q", attempt.Step)
	}
	restore := attempt.Step == mlmdRestorePrewrite || attempt.Step == mlmdResumeLegacyAPI
	if !restore {
		if dspa.Labels[mlmdDeferLabel] == "true" || dspa.DeletionTimestamp != nil ||
			(attempt.Prewrite.Generation != 0 && attempt.Prewrite.Generation != dspa.Generation) ||
			time.Now().After(attempt.Prewrite.Deadline.Time) || mlmdDatabaseIdentity(dspa) != attempt.DatabaseIdentity {
			mlmdBeginPrewriteRestore(status)
			if dspa.Labels[mlmdDeferLabel] == "true" || dspa.DeletionTimestamp != nil {
				attempt.Prewrite.HoldOnRestore = false
			}
		} else {
			ok, err := r.mlmdPrewriteBoundary(ctx, dspa, attempt)
			if err != nil {
				return outcome, true, err
			}
			if !ok {
				mlmdBeginPrewriteRestore(status)
			}
		}
		if status.Attempt.Step != dspa.Status.MLMDUpgrade.Attempt.Step {
			return outcome, true, r.commitMLMDStatus(ctx, dspa, status)
		}
	}
	if err := r.advanceMLMDPrewrite(ctx, dspa, status); err != nil {
		return outcome, true, err
	}
	return outcome, true, r.commitMLMDStatus(ctx, dspa, status)
}

func (r *DSPAReconciler) mlmdPrewriteBoundary(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (bool, error) {
	stage, err := r.mlmdRBACStage(ctx, dspa)
	if err != nil || stage != "enforce" {
		return false, err
	}
	aggregateRemoved, err := r.mlmdAggregateWritesRemoved(ctx)
	if err != nil || !aggregateRemoved {
		return false, err
	}
	fingerprint, err := r.mlmdTrafficFingerprint(ctx, dspa, attempt)
	if err != nil {
		return false, err
	}
	receipt, err := r.mlmdQualification(ctx, dspa, attempt, fingerprint)
	if err != nil || receipt == nil || string(receipt.UID) != attempt.Drain.QualificationUID ||
		receipt.Data["writerIsolationQualification"] == "" {
		return false, err
	}
	route, err := r.liveMLMDRoute(ctx, dspa)
	if err != nil {
		return false, err
	}
	if !equality.Semantic.DeepEqual(mlmdRouteCurrentBackend(route), mlmdMaintenanceBackend(dspa)) {
		return false, nil
	}
	stopped, err := r.mlmdSchedulerStillStopped(ctx, dspa, attempt.Scheduler)
	if err != nil || !stopped {
		return false, err
	}
	guarded, err := r.reconcileMLMDAdmission(ctx, dspa, attempt, false)
	if err != nil || !guarded {
		return false, err
	}
	return r.mlmdDenyProjectSubmissions(ctx, dspa)
}

func (r *DSPAReconciler) mlmdWriterIsolatedForRollback(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (bool, error) {
	verified, err := r.mlmdPrewriteBoundary(ctx, dspa, attempt)
	if err != nil || !verified {
		return false, err
	}
	reader := r.liveReader()
	scope := client.InNamespace(dspa.Namespace)
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.SourceAPI.Name}
	api := &appsv1.Deployment{}
	if err := reader.Get(ctx, key, api); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, err
		}
	} else if ptr.Deref(api.Spec.Replicas, 1) != 0 || api.Status.Replicas != 0 ||
		api.Status.ObservedGeneration < api.Generation {
		return false, nil
	}
	autoscalers := &autoscalingv2.HorizontalPodAutoscalerList{}
	if err := reader.List(ctx, autoscalers, scope); err != nil {
		return false, err
	}
	for _, hpa := range autoscalers.Items {
		if hpa.Spec.ScaleTargetRef.Kind == "Deployment" && hpa.Spec.ScaleTargetRef.Name == key.Name {
			return false, nil
		}
	}

	service := &corev1.Service{}
	if err := reader.Get(ctx, key, service); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if len(service.Spec.Selector) == 0 {
		return false, nil
	}
	selector := labels.SelectorFromSet(service.Spec.Selector)
	replicaSets := &appsv1.ReplicaSetList{}
	if err := reader.List(ctx, replicaSets, scope); err != nil {
		return false, err
	}
	writerReplicaSets := map[string]bool{}
	for i := range replicaSets.Items {
		replicaSet := &replicaSets.Items[i]
		owner := metav1.GetControllerOf(replicaSet)
		source := owner != nil && owner.Kind == "Deployment" &&
			(string(owner.UID) == attempt.SourceAPI.UID || (api.UID != "" && owner.UID == api.UID))
		if !source && !selector.Matches(labels.Set(replicaSet.Spec.Template.Labels)) {
			continue
		}
		if ptr.Deref(replicaSet.Spec.Replicas, 1) != 0 || replicaSet.Status.Replicas != 0 ||
			replicaSet.Status.ObservedGeneration < replicaSet.Generation {
			return false, nil
		}
		writerReplicaSets[string(replicaSet.UID)] = true
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, scope); err != nil {
		return false, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		owner := metav1.GetControllerOf(pod)
		if selector.Matches(labels.Set(pod.Labels)) ||
			(owner != nil && owner.Kind == "ReplicaSet" && writerReplicaSets[string(owner.UID)]) {
			return false, nil
		}
	}
	return true, nil
}

func (r *DSPAReconciler) advanceMLMDPrewrite(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus) error {
	attempt := status.Attempt
	checkpoint := attempt.Prewrite
	if attempt.Step == mlmdRestorePrewrite {
		return r.restoreMLMDDatabase(ctx, dspa, status)
	}
	legacy := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.SourceAPI.Name}, legacy); err != nil {
		if apierrors.IsNotFound(err) {
			if attempt.Step == mlmdResumeLegacyAPI {
				mlmdHoldLegacyAPIRecovery(status)
			} else {
				mlmdBeginPrewriteRestore(status)
			}
			return nil
		}
		return err
	}
	digest, err := mlmdLegacyAPISpecDigest(legacy)
	if err != nil {
		return err
	}
	if string(legacy.UID) != attempt.SourceAPI.UID || !ownedByThisDSPA(legacy, dspa) || digest != checkpoint.APISpecDigest {
		if attempt.Step == mlmdResumeLegacyAPI {
			mlmdHoldLegacyAPIRecovery(status)
		} else {
			mlmdBeginPrewriteRestore(status)
		}
		return nil
	}
	status.LegacyAPIServing = legacyAPIAvailable(legacy)

	if attempt.Step == mlmdResumeLegacyAPI {
		status.Reason = mlmdResumeLegacyAPI
		status.Message = "Restoring the saved legacy API replica count after database recovery."
		// Patch the version whose UID and spec were just checked.
		ready, err := r.scaleMLMDDeployment(ctx, dspa, legacy, attempt.SourceAPI.Replicas, attempt.SourceAPI.Replicas)
		if err != nil || !ready || !status.LegacyAPIServing {
			return err
		}
		if checkpoint.HoldOnRestore {
			status.FailedPrewriteProfileUID = checkpoint.ProfileUID
		}
		attempt.Prewrite = nil
		mlmdBeginRestore(status, "PrewriteRestored")
		return nil
	}

	profile, err := r.readMLMDCutoverProfile(ctx, dspa, attempt)
	if err != nil {
		return err
	}
	if profile == nil || string(profile.config.UID) != checkpoint.ProfileUID || string(profile.secret.UID) != checkpoint.SecretUID {
		mlmdBeginPrewriteRestore(status)
		return nil
	}
	accountsVerified, err := r.verifyMLMDCutoverAccounts(ctx, dspa, legacy, profile)
	if err != nil {
		return err
	}
	if !accountsVerified {
		mlmdBeginPrewriteRestore(status)
		return nil
	}

	switch attempt.Step {
	case mlmdPreparePrewrite:
		result, err := r.reconcileMLMDPrewriteJob(ctx, dspa, attempt, profile, "check")
		if err != nil || result == nil {
			return err
		}
		if !mlmdPrewriteResultMatches(attempt, result, "prepared") || !validMLMDMaintenanceArtifact(result.Artifact) {
			mlmdBeginPrewriteRestore(status)
			return nil
		}
		checkpoint.FenceSnapshot = result.Artifact
		mlmdSetPrewriteStep(status, mlmdStopLegacy, "Stopping the recorded legacy API Deployment.")
	case mlmdStopLegacy:
		ready, err := r.scaleMLMDDeployment(ctx, dspa, legacy, attempt.SourceAPI.Replicas, 0)
		if err != nil {
			mlmdBeginPrewriteRestore(status)
			return nil
		}
		if !ready {
			return nil
		}
		mlmdSetPrewriteStep(status, mlmdFenceLegacy, "Fencing the legacy MySQL writer.")
	case mlmdFenceLegacy, mlmdVerifyFence, mlmdBackupLegacy, mlmdBackupVerified:
		if ptr.Deref(legacy.Spec.Replicas, 1) != 0 || legacy.Status.ObservedGeneration < legacy.Generation {
			mlmdBeginPrewriteRestore(status)
			return nil
		}
		stopped, err := r.mlmdDeploymentPodsStopped(ctx, dspa, legacy)
		if err != nil || !stopped {
			return err
		}
		return r.advanceMLMDFenceAndBackup(ctx, dspa, status, profile)
	default:
		return fmt.Errorf("unrecognized pre-write step %q", attempt.Step)
	}
	return nil
}

func mlmdHoldLegacyAPIRecovery(status *dspav1.MLMDUpgradeStatus) {
	status.LegacyAPIServing = false
	status.Reason = "LegacyAPIRecoveryRequired"
	status.Message = "Database recovery is complete. The recorded legacy API Deployment is missing or changed. Maintenance remains active."
}

func (r *DSPAReconciler) restoreMLMDDatabase(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus) error {
	attempt := status.Attempt
	checkpoint := attempt.Prewrite
	if checkpoint.Job != nil && checkpoint.Job.Name != mlmdPrewriteJobName(attempt, "restore-fence") {
		finished, err := r.mlmdPrewriteJobQuiescent(ctx, attempt)
		if err != nil || !finished {
			return err
		}
		checkpoint.Job = nil
		return nil
	}
	if !checkpoint.FenceStarted {
		mlmdSetPrewriteStep(status, mlmdResumeLegacyAPI, "Restoring the saved legacy API replica count.")
		return nil
	}

	profile, err := r.readMLMDCutoverProfile(ctx, dspa, attempt)
	if err != nil {
		return err
	}
	if profile == nil || string(profile.config.UID) != checkpoint.ProfileUID ||
		string(profile.secret.UID) != checkpoint.SecretUID || !validMLMDMaintenanceArtifact(checkpoint.FenceSnapshot) {
		status.Reason = "DatabaseRecoveryRequired"
		status.Message = "The pinned maintenance profile, credentials, and writer snapshot are required to restore MySQL."
		return nil
	}
	result, err := r.reconcileMLMDPrewriteJob(ctx, dspa, attempt, profile, "restore-fence")
	if err != nil {
		return err
	}
	if result == nil {
		status.Reason = mlmdRestorePrewrite
		status.Message = "Waiting for the pre-write database rollback Job."
		return nil
	}
	if result.Status == mlmdWriterIsolationUnverified {
		status.Reason = mlmdWriterIsolationUnverified
		status.Message = "The writer fence remains in place because DSPO could not verify isolation of the legacy writer."
		return nil
	}
	if !mlmdPrewriteResultMatches(attempt, result, "restored") {
		status.Reason = "DatabaseRecoveryRequired"
		status.Message = "The database rollback Job did not verify restoration. Maintenance remains active."
		return nil
	}
	checkpoint.FenceStarted = false
	mlmdSetPrewriteStep(status, mlmdResumeLegacyAPI, "MySQL is restored. Verifying the recorded legacy API Deployment before restarting it.")
	return nil
}

func (r *DSPAReconciler) advanceMLMDFenceAndBackup(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus, profile *mlmdCutoverProfile) error {
	attempt := status.Attempt
	if !validMLMDMaintenanceArtifact(attempt.Prewrite.FenceSnapshot) {
		return fmt.Errorf("the original writer fence state is missing")
	}
	switch attempt.Step {
	case mlmdFenceLegacy:
		if attempt.Prewrite.Job == nil {
			// The next reconcile can start the fencing Job only after this commit.
			attempt.Prewrite.FenceStarted = true
		}
		result, err := r.reconcileMLMDPrewriteJob(ctx, dspa, attempt, profile, "fence")
		if err != nil || result == nil {
			return err
		}
		if !mlmdPrewriteResultMatches(attempt, result, "fenced") {
			mlmdBeginPrewriteRestore(status)
			return nil
		}
		mlmdSetPrewriteStep(status, mlmdVerifyFence, "Verifying the live writer fence through the KFP CLI.")
	case mlmdVerifyFence:
		result, err := r.reconcileMLMDPrewriteJob(ctx, dspa, attempt, profile, "verify-fence")
		if err != nil || result == nil {
			return err
		}
		if result.Status != "fenced" {
			mlmdBeginPrewriteRestore(status)
			return nil
		}
		mlmdSetPrewriteStep(status, mlmdBackupLegacy, "Taking and verifying the pre-write backup.")
	case mlmdBackupLegacy:
		result, err := r.reconcileMLMDPrewriteJob(ctx, dspa, attempt, profile, "backup")
		if err != nil || result == nil {
			return err
		}
		if !mlmdPrewriteResultMatches(attempt, result, "backed-up") || !validMLMDMaintenanceArtifact(result.Artifact) {
			mlmdBeginPrewriteRestore(status)
			return nil
		}
		attempt.Prewrite.Backup = result.Artifact
		mlmdSetPrewriteStep(status, mlmdBackupVerified, "The pre-write backup is verified. Migration writes are still disabled.")
	case mlmdBackupVerified:
		return r.reconcileMLMDWriteAuthorization(ctx, dspa, status, profile)
	}
	return nil
}

func validMLMDMaintenanceArtifact(artifact *dspav1.MLMDMaintenanceArtifact) bool {
	if artifact == nil || artifact.VersionID == "" || artifact.VersionID == "null" || len(artifact.VersionID) > 1024 {
		return false
	}
	digest, err := hex.DecodeString(artifact.Digest)
	return err == nil && len(digest) == sha256.Size
}

func mlmdPrewriteResultMatches(attempt *dspav1.MLMDUpgradeAttempt, result *mlmdDrainCheckResult, status string) bool {
	return result.Version == 1 && result.Status == status && result.AttemptID == attempt.ID &&
		result.DatabaseIdentity == attempt.DatabaseIdentity
}

func mlmdPrewriteJobName(attempt *dspav1.MLMDUpgradeAttempt, action string) string {
	return "mlmd-" + action + "-" + attempt.ID
}

func configureMLMDMaintenanceJob(job *batchv1.Job, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, profile *mlmdCutoverProfile, action string) {
	pod := &job.Spec.Template.Spec
	container := &pod.Containers[0]
	container.Command = []string{"/bin/mlmd-maintenance"}
	container.Args = []string{action, "--credentials=/credentials", "--scratch=/scratch",
		"--attempt=" + attempt.ID, "--database-identity=" + attempt.DatabaseIdentity, "--namespace=" + dspa.Namespace,
		"--api=" + attempt.SourceAPI.Name, "--api-uid=" + attempt.SourceAPI.UID,
		"--scheduler=" + attempt.Scheduler.Name, "--scheduler-uid=" + attempt.Scheduler.UID,
		"--legacy-writer=" + profile.config.Data["legacyWriter"], "--mlmd-reader=" + profile.config.Data["mlmdReader"],
		"--mlmd-database-identity=" + profile.config.Data["mlmdDatabaseIdentity"],
		"--minimum-retention=" + profile.budget.String(),
		"--result=/dev/termination-log",
	}
	pod.Volumes[0].Secret.Items = nil
}

func (r *DSPAReconciler) reconcileMLMDPrewriteJob(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, profile *mlmdCutoverProfile, action string) (*mlmdDrainCheckResult, error) {
	checkpoint := attempt.Prewrite
	jobName := mlmdPrewriteJobName(attempt, action)
	if checkpoint.Job == nil {
		checkpoint.Job = &dspav1.MLMDUpgradeJob{Name: jobName}
		return nil, nil
	}
	if checkpoint.Job.Name != jobName {
		return nil, fmt.Errorf("MLMD pre-write Job does not match its committed step")
	}
	namespace := profile.secret.Namespace
	checkAttempt := attempt.DeepCopy()
	checkAttempt.Job = checkpoint.Job
	job := mlmdPreflightJob(namespace, dspa, checkAttempt, &mlmdPreflightProfile{
		targetImage: profile.config.Data["image"], secret: profile.secret.Name, classify: true,
	})
	job.Labels[config.MLMDCheckLabel] = action
	job.Spec.TTLSecondsAfterFinished = nil
	job.Spec.ActiveDeadlineSeconds = ptr.To(int64(profile.budget / time.Second))
	pod := &job.Spec.Template.Spec
	container := &pod.Containers[0]
	if action == "verify-fence" {
		readProfile, _, err := r.readMLMDProfile(ctx, namespace, dspa, nil, true)
		if err != nil || readProfile == nil || readProfile.targetImage != attempt.TargetImage {
			if err != nil {
				return nil, err
			}
			return &mlmdDrainCheckResult{Status: "unverified"}, nil
		}
		readSecret := &corev1.Secret{}
		if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: readProfile.secret}, readSecret); err != nil {
			return nil, err
		}
		if string(readSecret.UID) != checkpoint.ReadSecretUID || !ptr.Deref(readSecret.Immutable, false) {
			return &mlmdDrainCheckResult{Status: "unverified"}, nil
		}
		job = mlmdPreflightJob(namespace, dspa, checkAttempt, readProfile)
		job.Labels[config.MLMDCheckLabel] = action
		pod = &job.Spec.Template.Spec
		pod.AutomountServiceAccountToken = ptr.To(true)
		pod.ServiceAccountName = attempt.Drain.CheckAccount
		container = &pod.Containers[0]
		container.Args = slices.DeleteFunc(container.Args, func(arg string) bool { return arg == "validate" || arg == "--source-only" })
		container.Args = append(container.Args, "--gate-only", "--namespace="+dspa.Namespace,
			"--deployment="+attempt.SourceAPI.Name, "--recurring-deployment="+attempt.Scheduler.Name)
	} else {
		configureMLMDMaintenanceJob(job, dspa, attempt, profile, action)
		if snapshot := checkpoint.FenceSnapshot; snapshot != nil {
			container.Args = append(container.Args, "--snapshot-version="+snapshot.VersionID, "--snapshot-sha256="+snapshot.Digest)
		}
	}
	live := &batchv1.Job{}
	err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(job), live)
	if apierrors.IsNotFound(err) {
		if checkpoint.Job.UID != "" {
			return nil, fmt.Errorf("the recorded pre-write Job disappeared; its outcome is unknown")
		}
		if action == "restore-fence" {
			isolated, err := r.mlmdWriterIsolatedForRollback(ctx, dspa, attempt)
			if err != nil {
				r.Log.Error(err, "Cannot verify legacy database writer isolation", "dspa", client.ObjectKeyFromObject(dspa))
			}
			if err != nil || !isolated {
				return &mlmdDrainCheckResult{Status: mlmdWriterIsolationUnverified}, nil
			}
		}
		return nil, r.ensureMLMDPreflightJob(ctx, job)
	}
	if err != nil {
		return nil, err
	}
	if !matchesMLMDPreflightJob(live, job) || (checkpoint.Job.UID != "" && checkpoint.Job.UID != string(live.UID)) {
		return nil, fmt.Errorf("the recorded pre-write Job could not be verified")
	}
	checkpoint.Job.UID = string(live.UID)
	if !mlmdJobFinished(live) {
		return nil, nil
	}
	if !slices.ContainsFunc(live.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Status == corev1.ConditionTrue && condition.Type == batchv1.JobComplete
	}) {
		return &mlmdDrainCheckResult{Status: "unverified"}, nil
	}
	return r.readMLMDDrainCheckResult(ctx, live)
}

func (r *DSPAReconciler) mlmdPrewriteJobQuiescent(ctx context.Context, attempt *dspav1.MLMDUpgradeAttempt) (bool, error) {
	record := attempt.Prewrite.Job
	live := &batchv1.Job{}
	err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: os.Getenv("DSPO_NAMESPACE"), Name: record.Name}, live)
	if apierrors.IsNotFound(err) && record.UID == "" {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if live.Labels[mlmdDSPAUIDLabel] != attempt.DSPAUID || (record.UID != "" && record.UID != string(live.UID)) {
		return false, fmt.Errorf("pre-write Job identity changed during restoration")
	}
	return mlmdJobFinished(live), nil
}
