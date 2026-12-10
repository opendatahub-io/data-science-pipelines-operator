//go:build test_all || test_unit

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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestMLMDStopsAndRestoresLegacyAPIBeforeFence(t *testing.T) {
	r, dspa, legacy, status := mlmdPrewriteTestFixture(t)
	ctx := t.Context()

	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.Equal(t, mlmdStopLegacy, status.Attempt.Step)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))
	require.Zero(t, *legacy.Spec.Replicas)
	legacy.Status = appsv1.DeploymentStatus{ObservedGeneration: legacy.Generation}
	require.NoError(t, r.Status().Update(ctx, legacy))

	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.Equal(t, mlmdFenceLegacy, status.Attempt.Step)
	require.False(t, status.Attempt.Prewrite.FenceStarted)
	require.Nil(t, status.Attempt.Prewrite.Job)

	mlmdBeginPrewriteRestore(status)
	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.Equal(t, mlmdResumeLegacyAPI, status.Attempt.Step)
	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))
	require.Equal(t, int32(1), *legacy.Spec.Replicas)
	require.Equal(t, mlmdResumeLegacyAPI, status.Attempt.Step)

	legacy.Status = appsv1.DeploymentStatus{
		ObservedGeneration: legacy.Generation, ReadyReplicas: 1, AvailableReplicas: 1,
		Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
	}
	require.NoError(t, r.Status().Update(ctx, legacy))
	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.Equal(t, mlmdRestoreDrain, status.Attempt.Step)
	require.Nil(t, status.Attempt.Prewrite)
	require.Equal(t, "cutover-profile-uid", status.FailedPrewriteProfileUID)
}

func TestMLMDDrainRestoresLegacyWhenBackupProfileIsUnavailable(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	dspa, legacy := legacyMLMDTestDSPA()
	status := &dspav1.MLMDUpgradeStatus{Attempt: &dspav1.MLMDUpgradeAttempt{Step: mlmdDrainVerified, Drain: &dspav1.MLMDDrainCheckpoint{}}}
	require.NoError(t, r.prepareMLMDPrewrite(t.Context(), dspa, legacy, status))
	require.Nil(t, status.Attempt.Prewrite)
	require.Equal(t, mlmdRestoreDrain, status.Attempt.Step)
	require.Equal(t, "BackupProfileUnavailable", status.Reason)
	require.Equal(t, int32(1), *legacy.Spec.Replicas)
}

func TestMLMDTerminatingBackupInputsBlockDrainButRemainReadableForRecovery(t *testing.T) {
	for _, kind := range []string{"profile", "credentials"} {
		t.Run(kind, func(t *testing.T) {
			r, dspa, legacy, status := mlmdPrewriteTestFixture(t)
			ctx := t.Context()
			profile, err := r.readMLMDCutoverProfile(ctx, dspa, status.Attempt)
			require.NoError(t, err)
			require.NotNil(t, profile)
			var input client.Object = profile.config
			if kind == "credentials" {
				input = profile.secret
			}
			input.SetFinalizers([]string{"test.example/retain"})
			require.NoError(t, r.Update(ctx, input))
			require.NoError(t, r.Delete(ctx, input))

			readable, err := r.readMLMDCutoverProfile(ctx, dspa, status.Attempt)
			require.NoError(t, err)
			require.NotNil(t, readable)
			require.Equal(t, profile.config.UID, readable.config.UID)
			require.Equal(t, profile.secret.UID, readable.secret.UID)
			ready, err := r.checkMLMDDrainReadiness(ctx, dspa, legacy, status)
			require.NoError(t, err)
			require.False(t, ready)
			require.Equal(t, "BackupProfileUnavailable", status.Reason)
			require.Nil(t, status.Attempt.Drain.Check)
		})
	}
}

func TestMLMDFenceJobRequiresCheckpointAndRollbackWaits(t *testing.T) {
	r, dspa, legacy, status := mlmdPrewriteTestFixture(t)
	ctx := t.Context()
	legacy.Spec.Replicas = ptr.To(int32(0))
	require.NoError(t, r.Update(ctx, legacy))
	legacy.Status = appsv1.DeploymentStatus{ObservedGeneration: legacy.Generation}
	require.NoError(t, r.Status().Update(ctx, legacy))
	status.Attempt.Step = mlmdFenceLegacy

	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	checkpoint := status.Attempt.Prewrite
	require.True(t, checkpoint.FenceStarted)
	require.NotNil(t, checkpoint.Job)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	require.Empty(t, jobs.Items)

	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	job := &batchv1.Job{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "operator", Name: checkpoint.Job.Name}, job))
	require.Equal(t, "fence", job.Labels[config.MLMDCheckLabel])
	require.Equal(t, []string{"/bin/mlmd-maintenance"}, job.Spec.Template.Spec.Containers[0].Command)
	require.Contains(t, job.Spec.Template.Spec.Containers[0].Args, "--snapshot-version=account-state")
	require.False(t, *job.Spec.Template.Spec.AutomountServiceAccountToken)

	mlmdBeginPrewriteRestore(status)
	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.Equal(t, job.Name, checkpoint.Job.Name)
	require.Equal(t, mlmdRestorePrewrite, status.Attempt.Step)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, r.Status().Update(ctx, job))
	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.Nil(t, checkpoint.Job)
	require.NoError(t, r.advanceMLMDPrewrite(ctx, dspa, status))
	require.Equal(t, mlmdPrewriteJobName(status.Attempt, "restore-fence"), checkpoint.Job.Name)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))
	require.Zero(t, *legacy.Spec.Replicas, "keep the API stopped until the fence is restored")
}

func TestMLMDBackupCheckpointRequiresAttemptBoundResult(t *testing.T) {
	r, dspa, _, status := mlmdPrewriteTestFixture(t)
	ctx := t.Context()
	attempt := status.Attempt
	attempt.Step = mlmdBackupLegacy
	profile, err := r.readMLMDCutoverProfile(ctx, dspa, attempt)
	require.NoError(t, err)
	require.NoError(t, r.advanceMLMDFenceAndBackup(ctx, dspa, status, profile))
	require.NoError(t, r.advanceMLMDFenceAndBackup(ctx, dspa, status, profile))
	job := &batchv1.Job{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "operator", Name: attempt.Prewrite.Job.Name}, job))
	digest := strings.Repeat("e", 64)
	finishMLMDTestJob(t, r, job, fmt.Sprintf(
		`{"version":1,"status":"backed-up","attemptID":%q,"databaseIdentity":%q,"artifact":{"versionID":"backup-version","digest":%q}}`,
		attempt.ID, attempt.DatabaseIdentity, digest))
	require.NoError(t, r.advanceMLMDFenceAndBackup(ctx, dspa, status, profile))
	require.Equal(t, mlmdBackupVerified, attempt.Step)
	require.Equal(t, &dspav1.MLMDMaintenanceArtifact{VersionID: "backup-version", Digest: digest}, attempt.Prewrite.Backup)
	require.Nil(t, attempt.Prewrite.Job)
	require.False(t, mlmdPrewriteResultMatches(attempt, &mlmdDrainCheckResult{
		Version: 1, Status: "backed-up", AttemptID: "other-attempt", DatabaseIdentity: attempt.DatabaseIdentity,
	}, "backed-up"))
}

func TestMLMDDatabaseRollbackRetry(t *testing.T) {
	for _, scenario := range []string{"success", "failed retry", "missing original", "deleting unrecorded retry", "missing retry"} {
		t.Run(scenario, func(t *testing.T) {
			r, dspa, legacy, status := mlmdPrewriteTestFixture(t)
			ctx := t.Context()
			status.Phase, status.MaintenanceActive = dspav1.MLMDUpgradeDraining, true
			mlmdBeginPrewriteRestore(status)
			status.Attempt.Prewrite.FenceStarted = true
			legacy.Spec.Replicas = ptr.To(int32(0))
			require.NoError(t, r.Update(ctx, legacy))
			legacy.Status = appsv1.DeploymentStatus{ObservedGeneration: legacy.Generation}
			require.NoError(t, r.Status().Update(ctx, legacy))
			prepareMLMDWriterIsolation(t, r, dspa, status.Attempt, "qualified")
			dspa.Status.MLMDUpgrade = status
			require.NoError(t, r.Status().Update(ctx, dspa))

			reconcile := func() (*dspav1.MLMDUpgradeStatus, error) {
				t.Helper()
				_, held, err := r.reconcileMLMDPrewrite(ctx, dspa)
				require.True(t, held)
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
				return dspa.Status.MLMDUpgrade, err
			}
			reconcileOK := func() *dspav1.MLMDUpgradeStatus {
				t.Helper()
				current, err := reconcile()
				require.NoError(t, err)
				return current
			}
			originalKey := client.ObjectKey{Namespace: "operator", Name: reconcileOK().Attempt.Prewrite.Job.Name}
			reconcileOK()
			original := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, originalKey, original))
			original.UID = "original-rollback"
			original.Annotations[mlmdRestoreRetryAnnotation] = "wrong-uid"
			require.NoError(t, r.Update(ctx, original))
			original.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
			require.NoError(t, r.Status().Update(ctx, original))
			current := reconcileOK()
			require.Equal(t, "DatabaseRecoveryRequired", current.Reason)
			require.Equal(t, string(original.UID), current.Attempt.Prewrite.Job.UID)
			require.Nil(t, current.Attempt.Prewrite.RestoreRetry)

			original.Annotations[mlmdRestoreRetryAnnotation] = string(original.UID)
			require.NoError(t, r.Update(ctx, original))
			previousPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "original-pod", Namespace: "operator",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(original, batchv1.SchemeGroupVersion.WithKind("Job"))},
			}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			require.NoError(t, r.Create(ctx, previousPod))
			require.Nil(t, reconcileOK().Attempt.Prewrite.RestoreRetry)
			previousPod.Status.Phase = corev1.PodFailed
			require.NoError(t, r.Status().Update(ctx, previousPod))

			current = reconcileOK()
			retryRecord := current.Attempt.Prewrite.RestoreRetry
			require.NotNil(t, retryRecord)
			require.Equal(t, original.Name+"-retry", retryRecord.Name)
			retryKey := client.ObjectKey{Namespace: original.Namespace, Name: retryRecord.Name}
			retry := &batchv1.Job{}
			require.True(t, apierrors.IsNotFound(r.Get(ctx, retryKey, retry)), "commit retry before creating a Job")
			beforeRetry := dspa.DeepCopy()

			if scenario == "missing original" {
				require.NoError(t, r.Delete(ctx, original))
				_, err := reconcile()
				require.ErrorContains(t, err, "verify the failed rollback Job before retrying")
				require.True(t, apierrors.IsNotFound(r.Get(ctx, retryKey, retry)))
				return
			}

			writer := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "replacement-writer", Namespace: dspa.Namespace, Labels: map[string]string{"app": "legacy-api"},
			}}
			require.NoError(t, r.Create(ctx, writer))
			current = reconcileOK()
			require.Equal(t, mlmdWriterIsolationUnverified, current.Reason)
			require.Contains(t, current.Message, "the database state is unverified")
			require.True(t, current.MaintenanceActive)
			require.True(t, apierrors.IsNotFound(r.Get(ctx, retryKey, retry)))
			require.NoError(t, r.Delete(ctx, writer))
			reconcileOK()
			require.NoError(t, r.Get(ctx, retryKey, retry))
			require.Zero(t, *retry.Spec.BackoffLimit)
			require.Nil(t, retry.Spec.TTLSecondsAfterFinished)
			require.Equal(t, original.Spec.Template.Spec.Containers[0].Args, retry.Spec.Template.Spec.Containers[0].Args)
			retry.UID = "retry-rollback"
			require.NoError(t, r.Update(ctx, retry))
			require.Contains(t, retry.Finalizers, mlmdMigrationJobFinalizer)
			if scenario == "deleting unrecorded retry" {
				require.NoError(t, r.Delete(ctx, retry))
				current = reconcileOK()
				require.Equal(t, "DatabaseRecoveryRequired", current.Reason)
				require.Equal(t, string(retry.UID), current.Attempt.Prewrite.RestoreRetry.UID)
				require.NoError(t, r.Get(ctx, retryKey, retry))
				require.NotNil(t, retry.DeletionTimestamp)
				retry.Finalizers = nil
				require.NoError(t, r.Update(ctx, retry))
				_, err := reconcile()
				require.ErrorContains(t, err, "its outcome is unknown")
				return
			}
			require.Equal(t, string(retry.UID), reconcileOK().Attempt.Prewrite.RestoreRetry.UID)
			reconcileOK()
			require.NoError(t, r.Get(ctx, retryKey, retry))
			require.NotContains(t, retry.Finalizers, mlmdMigrationJobFinalizer)

			switch scenario {
			case "missing retry":
				require.NoError(t, r.Delete(ctx, retry))
				require.Empty(t, beforeRetry.Status.MLMDUpgrade.Attempt.Prewrite.RestoreRetry.UID)
				_, held, err := r.reconcileMLMDPrewrite(ctx, beforeRetry)
				require.True(t, held)
				require.ErrorContains(t, err, "the DSPA changed before rollback retry creation")
				require.True(t, apierrors.IsNotFound(r.Get(ctx, retryKey, retry)), "a stale checkpoint must not recreate the Job")
				_, err = reconcile()
				require.ErrorContains(t, err, "its outcome is unknown")
				require.True(t, apierrors.IsNotFound(r.Get(ctx, retryKey, retry)))
			case "failed retry":
				retry.Annotations[mlmdRestoreRetryAnnotation] = string(retry.UID)
				require.NoError(t, r.Update(ctx, retry))
				retry.Status.Conditions = original.Status.Conditions
				require.NoError(t, r.Status().Update(ctx, retry))
				require.Equal(t, "DatabaseRecoveryRequired", reconcileOK().Reason)
				require.Equal(t, string(retry.UID), reconcileOK().Attempt.Prewrite.RestoreRetry.UID)
				jobs := &batchv1.JobList{}
				require.NoError(t, r.List(ctx, jobs))
				require.Len(t, jobs.Items, 2)
			case "success":
				finishMLMDTestJob(t, r, retry, `{"version":1,"status":"restored","attemptID":"attempt","databaseIdentity":"database"}`)
				current = reconcileOK()
				require.Equal(t, mlmdResumeLegacyAPI, current.Attempt.Step)
				require.False(t, current.Attempt.Prewrite.FenceStarted)
				require.True(t, current.MaintenanceActive)
				require.NoError(t, r.Get(ctx, originalKey, original))
				reconcileOK()
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))
				require.Equal(t, int32(1), *legacy.Spec.Replicas)
			}
		})
	}
}

func TestMLMDDatabaseRollbackAfterSourceDeploymentDrift(t *testing.T) {
	for _, tc := range []struct {
		name              string
		keepReplacement   bool
		replacementScale  int32
		keepOldReplicaSet bool
		qualification     string
		wantRestore       bool
	}{
		{name: "source missing", qualification: "qualified", wantRestore: true},
		{name: "stopped replacement", keepReplacement: true, qualification: "qualified", wantRestore: true},
		{name: "running replacement", keepReplacement: true, replacementScale: 1, qualification: "qualified"},
		{name: "orphaned original replica set", keepOldReplicaSet: true, qualification: "qualified"},
		{name: "writer isolation not qualified", keepReplacement: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, dspa, legacy, status := mlmdPrewriteTestFixture(t)
			ctx := t.Context()
			attempt := status.Attempt
			status.Phase, status.MaintenanceActive = dspav1.MLMDUpgradeDraining, true
			attempt.Prewrite.FenceStarted = true
			attempt.Step = mlmdBackupVerified
			route := prepareMLMDWriterIsolation(t, r, dspa, attempt, tc.qualification)

			require.NoError(t, r.Delete(ctx, legacy))
			if tc.keepReplacement {
				replacement := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: legacy.Name, Namespace: legacy.Namespace, UID: "replacement"},
					Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(tc.replacementScale)},
				}
				require.NoError(t, r.Create(ctx, replacement))
			}
			if tc.keepOldReplicaSet {
				replicaSet := &appsv1.ReplicaSet{
					ObjectMeta: metav1.ObjectMeta{
						Name: "orphaned-source", Namespace: dspa.Namespace, UID: "orphaned-source-uid",
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(legacy, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
					},
					Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To(int32(1))},
				}
				require.NoError(t, r.Create(ctx, replicaSet))
			}
			dspa.Status.MLMDUpgrade = status
			require.NoError(t, r.Status().Update(ctx, dspa))
			reconcile := func() *dspav1.MLMDUpgradeStatus {
				t.Helper()
				_, held, err := r.reconcileMLMDPrewrite(ctx, dspa)
				require.NoError(t, err)
				require.True(t, held)
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
				return dspa.Status.MLMDUpgrade
			}
			require.Equal(t, mlmdRestorePrewrite, reconcile().Attempt.Step)
			reconcile() // Record the Job name.
			current := reconcile()
			key := client.ObjectKey{Namespace: "operator", Name: current.Attempt.Prewrite.Job.Name}
			job := &batchv1.Job{}
			if !tc.wantRestore {
				require.Equal(t, mlmdWriterIsolationUnverified, current.Reason)
				require.True(t, current.Attempt.Prewrite.FenceStarted)
				require.True(t, apierrors.IsNotFound(r.Get(ctx, key, job)))
				return
			}
			require.NoError(t, r.Get(ctx, key, job))
			require.Equal(t, "restore-fence", job.Labels[config.MLMDCheckLabel])
			finishMLMDTestJob(t, r, job, `{"version":1,"status":"restored","attemptID":"attempt","databaseIdentity":"database"}`)
			current = reconcile()
			require.Equal(t, mlmdResumeLegacyAPI, current.Attempt.Step)
			require.False(t, current.Attempt.Prewrite.FenceStarted)
			current = reconcile()
			require.Equal(t, "LegacyAPIRecoveryRequired", current.Reason)
			require.True(t, current.MaintenanceActive)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(route), route))
			require.Equal(t, mlmdMaintenanceBackend(dspa), mlmdRouteCurrentBackend(route))
			if tc.keepReplacement {
				replacement := &appsv1.Deployment{}
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(legacy), replacement))
				require.Equal(t, "replacement", string(replacement.UID))
				require.Equal(t, tc.replacementScale, *replacement.Spec.Replicas)
			}
		})
	}
}

func prepareMLMDWriterIsolation(t *testing.T, r *DSPAReconciler, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, qualification string) *routev1.Route {
	t.Helper()
	ctx := t.Context()
	metadata := metav1.ObjectMeta{
		Name: attempt.SourceAPI.Name, Namespace: dspa.Namespace,
		OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
	}
	route := &routev1.Route{
		ObjectMeta: *metadata.DeepCopy(),
		Spec: routev1.RouteSpec{
			Host: "pipelines.example.test", To: routev1.RouteTargetReference{Kind: "Service", Name: metadata.Name},
			TLS: &routev1.TLSConfig{Termination: routev1.TLSTerminationReencrypt},
		},
	}
	route.UID = "source-route"
	require.NoError(t, r.Create(ctx, dspa))
	for _, object := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dspa.Namespace, UID: "project-uid"}},
		&corev1.Service{ObjectMeta: metadata, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "legacy-api"}}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: attempt.Scheduler.Name, Namespace: dspa.Namespace, UID: "scheduler-uid",
				OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
			},
			Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(0))},
		},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "admin"}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "edit"}},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: mlmdRBACReleaseConfig, Namespace: "operator"},
			Data:       map[string]string{"stage": "enforce"},
		},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "drain-check", Namespace: "operator", UID: "check-account-uid"}},
		route,
	} {
		require.NoError(t, r.Create(ctx, object))
	}
	fingerprint, err := r.mlmdTrafficFingerprint(ctx, dspa, nil)
	require.NoError(t, err)
	require.NotEmpty(t, fingerprint)
	original := mlmdRouteCurrentBackend(route)
	snapshot, err := json.Marshal(mlmdDrainSnapshot{RouteUID: string(route.UID), Host: route.Spec.Host, Original: original})
	require.NoError(t, err)
	key := mlmdDrainSnapshotKey(attempt)
	require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: "route-snapshot",
			Labels: map[string]string{mlmdDSPAUIDLabel: string(dspa.UID)}},
		Immutable: ptr.To(true), Data: map[string]string{"route": string(snapshot)},
	}))
	require.NoError(t, r.patchMLMDRouteBackend(ctx, route, string(route.UID), route.Spec.Host, original, mlmdMaintenanceBackend(dspa)))
	writers := "system:serviceaccount:operator:workflow-controller"
	attempt.Drain.QualificationUID = "qualification-uid"
	require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "mlmd-drain-qualified-" + string(dspa.UID), Namespace: "operator", UID: "qualification-uid"},
		Immutable:  ptr.To(true),
		Data: map[string]string{
			"inputFingerprint": attempt.InputFingerprint, "sourceAPIUID": attempt.SourceAPI.UID,
			"schedulerUID": attempt.Scheduler.UID, "trafficFingerprint": fingerprint,
			"qualificationRun": "test-run", "writerIsolationQualification": qualification,
			"checkServiceAccount": "drain-check", "checkServiceAccountUID": "check-account-uid",
			"maintenanceImage":       "registry.example.test/dspo@sha256:" + strings.Repeat("a", 64),
			"trustedWorkflowWriters": writers,
		},
	}))
	policy, binding := mlmdAdmissionResources(dspa, attempt, []string{writers})
	require.NoError(t, r.Create(ctx, policy))
	require.NoError(t, r.Create(ctx, binding))
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, kube client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if probe, ok := obj.(*unstructured.Unstructured); ok && probe.GetKind() == "Workflow" {
				return apierrors.NewForbidden(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"},
					probe.GetGenerateName(), errors.New(mlmdAdmissionMessage(attempt)))
			}
			return kube.Create(ctx, obj, opts...)
		},
	})
	return route
}

func mlmdPrewriteTestFixture(t *testing.T) (*DSPAReconciler, *dspav1.DataSciencePipelinesApplication, *appsv1.Deployment, *dspav1.MLMDUpgradeStatus) {
	t.Helper()
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	dspa, legacy := legacyMLMDTestDSPA()
	legacy.Spec.Template.Spec.Containers[0].Env = append(legacy.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "DBCONFIG_MYSQLCONFIG_USER", Value: "legacy"})
	require.NoError(t, r.Create(t.Context(), legacy))
	metadata := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ds-pipeline-metadata-grpc-" + dspa.Name, Namespace: dspa.Namespace,
			OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
		},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "container", Env: []corev1.EnvVar{
				{Name: "DBCONFIG_USER", Value: "metadata"},
				{Name: "MYSQL_HOST", Value: "mysql.example.test"},
				{Name: "MYSQL_PORT", Value: "3306"},
				{Name: "MYSQL_DATABASE", Value: "legacy_mlmd"},
			},
		}}}}},
		Status: legacy.Status,
	}
	require.NoError(t, r.Create(t.Context(), metadata))
	require.NoError(t, r.Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "mlmd-cutover-" + string(dspa.UID), Namespace: "operator", UID: "cutover-profile-uid"},
		Immutable:  ptr.To(true),
		Data: map[string]string{
			"inputFingerprint": "source", "restoreQualification": "disposable-restore",
			"image":           "registry.example.test/maintenance@sha256:" + strings.Repeat("a", 64),
			"prewriteSeconds": "600", "secret": "credentials",
			"legacyWriter": "legacy", "mlmdReader": "metadata",
			"mlmdDatabaseIdentity": fmt.Sprintf("%x", sha256.Sum256([]byte("mysql.example.test:3306/legacy_mlmd"))),
		},
	}))
	require.NoError(t, r.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "operator", UID: "credential-uid"},
		Immutable:  ptr.To(true),
	}))
	digest, err := mlmdLegacyAPISpecDigest(legacy)
	require.NoError(t, err)
	return r, dspa, legacy, &dspav1.MLMDUpgradeStatus{Attempt: &dspav1.MLMDUpgradeAttempt{
		ID: "attempt", DSPAUID: string(dspa.UID), Step: mlmdStopLegacy,
		InputFingerprint: "source", DatabaseIdentity: "database",
		SourceAPI: &dspav1.MLMDUpgradeDeployment{Name: legacy.Name, UID: string(legacy.UID), Replicas: 1},
		Scheduler: &dspav1.MLMDUpgradeDeployment{Name: "scheduler", UID: "scheduler-uid"},
		Drain:     &dspav1.MLMDDrainCheckpoint{SnapshotUID: "route-snapshot"},
		Prewrite: &dspav1.MLMDPrewriteCheckpoint{
			ProfileUID: "cutover-profile-uid", SecretUID: "credential-uid", APISpecDigest: digest,
			Deadline:      metav1.NewTime(time.Now().Add(time.Minute)),
			FenceSnapshot: &dspav1.MLMDMaintenanceArtifact{VersionID: "account-state", Digest: strings.Repeat("d", 64)},
		},
	}}
}
