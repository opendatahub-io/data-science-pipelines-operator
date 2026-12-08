//go:build test_all || test_unit

// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func mlmdPostwriteDSPA(now time.Time) *dspav1.DataSciencePipelinesApplication {
	dspa := &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: "pipelines", Namespace: "project", UID: "dspa-uid", Generation: 3},
		Spec: dspav1.DSPASpec{
			Database: &dspav1.Database{ExternalDB: &dspav1.ExternalDB{
				Host: "mysql.example", Port: "3306", DBName: "pipelines", Username: "legacy",
				PasswordSecret: &dspav1.SecretKeyValue{Name: "old", Key: "password"},
			}},
		},
	}
	artifact := &dspav1.MLMDMaintenanceArtifact{VersionID: "retained-version", Digest: strings.Repeat("a", 64)}
	dspa.Status.MLMDUpgrade = &dspav1.MLMDUpgradeStatus{
		Phase: dspav1.MLMDUpgradeDraining,
		Attempt: &dspav1.MLMDUpgradeAttempt{
			ID: "attempt", DSPAUID: string(dspa.UID), Step: mlmdBackupVerified, DatabaseIdentity: mlmdDatabaseIdentity(dspa),
			TargetImage: "quay.io/example/apiserver@sha256:" + strings.Repeat("c", 64),
			SourceAPI:   &dspav1.MLMDUpgradeDeployment{Name: "ds-pipeline-pipelines", UID: "api-uid"},
			Scheduler:   &dspav1.MLMDUpgradeDeployment{Name: "ds-pipeline-scheduledworkflow-pipelines", UID: "scheduler-uid"},
			Drain:       &dspav1.MLMDDrainCheckpoint{CheckAccount: "cutover-check", HistoricalDigest: artifact.Digest},
			Prewrite: &dspav1.MLMDPrewriteCheckpoint{ProfileUID: "profile-uid", Generation: dspa.Generation,
				Deadline: metav1.NewTime(now.Add(time.Minute)), Backup: artifact, FenceSnapshot: artifact,
			},
		},
	}
	return dspa
}

func TestMLMDWriteAuthorizationUsesLatestDSPA(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	dspa := mlmdPostwriteDSPA(now)
	scheme := runtime.NewScheme()
	require.NoError(t, dspav1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(dspa).WithObjects(dspa).Build()
	r := &DSPAReconciler{Client: kube}
	inputs := &mlmdPostwriteInputs{
		migration: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{UID: "migrate"}},
		runtime:   &corev1.Secret{ObjectMeta: metav1.ObjectMeta{UID: "runtime"}},
	}
	live := dspa.DeepCopy()
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(dspa), live))
	authorized := mlmdAuthorizeWrites(live, now, inputs)
	require.NotNil(t, authorized)
	require.Equal(t, dspav1.MLMDUpgradeMigrating, authorized.Phase)
	require.Equal(t, "mlmd-migrate-attempt", authorized.Attempt.Postwrite.Migration.Name)
	require.Nil(t, live.Status.MLMDUpgrade.Attempt.Postwrite)

	deferred := live.DeepCopy()
	deferred.Labels = map[string]string{mlmdDeferLabel: "true"}
	require.NoError(t, kube.Update(ctx, deferred))
	require.True(t, apierrors.IsConflict(r.commitMLMDStatus(ctx, live, authorized)))
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(dspa), deferred))
	require.Nil(t, mlmdAuthorizeWrites(deferred, now, inputs))
	require.Nil(t, deferred.Status.MLMDUpgrade.Attempt.Postwrite)
	require.Nil(t, mlmdAuthorizeWrites(live, now.Add(2*time.Minute), inputs))
	live.Generation++
	require.Nil(t, mlmdAuthorizeWrites(live, now, inputs))
}

func TestMLMDMigrationJobAdoptionChecksInputs(t *testing.T) {
	dspa := mlmdPostwriteDSPA(time.Now())
	attempt := dspa.Status.MLMDUpgrade.Attempt
	inputs := &mlmdPostwriteInputs{
		profile: &mlmdCutoverProfile{budget: time.Minute,
			config: &corev1.ConfigMap{Data: map[string]string{"image": "maintenance-image"}},
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fence-admin"}},
		},
		migration: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "migrate-only", Namespace: "operator"}},
	}
	ref := &dspav1.MLMDUpgradeJob{Name: mlmdPrewriteJobName(attempt, "migrate")}
	expected := mlmdPostwriteJob(dspa, attempt, ref, inputs, "migrate")
	require.Equal(t, []string{mlmdMigrationJobFinalizer}, expected.Finalizers)
	require.Equal(t, int32(2), *expected.Spec.BackoffLimit)
	require.True(t, matchesMLMDPostwriteJob(expected.DeepCopy(), expected))
	pod := expected.Spec.Template.Spec
	require.Equal(t, "migrate-only", pod.Volumes[0].Secret.SecretName)
	require.Equal(t, []corev1.KeyToPath{{Key: "profile.json", Path: "profile.json"}}, pod.Volumes[2].Projected.Sources[0].Secret.Items)
	for _, change := range []func(*batchv1.Job){
		func(j *batchv1.Job) { j.Spec.Template.Spec.InitContainers[0].Args = nil },
		func(j *batchv1.Job) { j.Spec.Template.Spec.ServiceAccountName = "default" },
		func(j *batchv1.Job) { j.Spec.Template.Spec.Containers[0].Image = "unapproved" },
		func(j *batchv1.Job) { j.Spec.Template.Spec.Volumes[0].Secret.SecretName = "replacement" },
		func(j *batchv1.Job) { j.Spec.BackoffLimit = ptr.To(int32(9)) },
	} {
		changed := expected.DeepCopy()
		change(changed)
		require.False(t, matchesMLMDPostwriteJob(changed, expected))
	}
}

func TestMLMDMigrationJobResumeUsesRecordedUID(t *testing.T) {
	ctx := context.Background()
	dspa := mlmdPostwriteDSPA(time.Now())
	attempt := dspa.Status.MLMDUpgrade.Attempt
	inputs := &mlmdPostwriteInputs{
		profile: &mlmdCutoverProfile{
			budget: time.Minute,
			config: &corev1.ConfigMap{Data: map[string]string{"image": "maintenance-image"}},
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fence-admin"}},
		},
		migration: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "migrate-only", Namespace: "operator"}},
	}
	ref := &dspav1.MLMDUpgradeJob{Name: mlmdPrewriteJobName(attempt, "migrate")}
	job := mlmdPostwriteJob(dspa, attempt, ref, inputs, "migrate")
	job.UID = "original-job"
	kube := fake.NewClientBuilder().WithObjects(job).Build()
	r := &DSPAReconciler{Client: kube}
	result, err := r.reconcileMLMDPostwriteJob(ctx, dspa, attempt, &ref, inputs, "migrate")
	require.NoError(t, err)
	require.Nil(t, result)
	require.Equal(t, "original-job", ref.UID)
	live := &batchv1.Job{}
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(job), live))
	live.Finalizers = nil
	require.NoError(t, kube.Update(ctx, live))
	require.NoError(t, kube.Delete(ctx, live))
	result, err = r.reconcileMLMDPostwriteJob(ctx, dspa, attempt, &ref, inputs, "migrate")
	require.True(t, apierrors.IsNotFound(err))
	require.Nil(t, result)
	require.True(t, apierrors.IsNotFound(kube.Get(ctx, client.ObjectKeyFromObject(job), live)))
}

func TestMLMDCompletedRuntimeDatabaseNeverUsesLegacyBinding(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	ctx := context.Background()
	now := time.Now()
	dspa := mlmdPostwriteDSPA(now)
	profile := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "operator", Name: "mlmd-cutover-dspa-uid", UID: "profile-uid"},
		Immutable: ptr.To(true), Data: map[string]string{"runtimeUsername": "native", "runtimeSecret": "native-db", "runtimePasswordKey": "password"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: dspa.Namespace, Name: "native-db", UID: "native-secret"},
		Immutable: ptr.To(true), Data: map[string][]byte{"password": []byte("native-password")}}
	dspa.Status.MLMDUpgrade = mlmdAuthorizeWrites(dspa, now, &mlmdPostwriteInputs{migration: &corev1.Secret{}, runtime: secret})
	dspa.Status.MLMDUpgrade.Phase = dspav1.MLMDUpgradeComplete
	dspa.Generation++
	r := &DSPAReconciler{Client: fake.NewClientBuilder().WithObjects(profile, secret).Build()}
	binding, err := r.mlmdRuntimeDatabase(ctx, dspa)
	require.NoError(t, err)
	require.Equal(t, "native", binding.Username)
	require.Equal(t, "native-db", binding.PasswordSecret.Name)
	require.Equal(t, "legacy", dspa.Spec.Database.ExternalDB.Username)
	dspa.Spec.Database.ExternalDB.Host = "other.example"
	binding, err = r.mlmdRuntimeDatabase(ctx, dspa)
	require.Error(t, err)
	require.Nil(t, binding)
}
