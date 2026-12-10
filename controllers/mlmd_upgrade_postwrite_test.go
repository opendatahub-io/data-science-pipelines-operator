//go:build test_all || test_unit

// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
		preparation: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{UID: "preparation"}},
		migration:   &corev1.Secret{ObjectMeta: metav1.ObjectMeta{UID: "migrate"}},
		runtime:     &corev1.Secret{ObjectMeta: metav1.ObjectMeta{UID: "runtime"}},
	}
	live := dspa.DeepCopy()
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(dspa), live))
	authorized, err := mlmdAuthorizeWrites(live, now, inputs)
	require.NoError(t, err)
	require.NotNil(t, authorized)
	require.Equal(t, dspav1.MLMDUpgradeMigrating, authorized.Phase)
	require.Equal(t, "mlmd-migrate-attempt", authorized.Attempt.Postwrite.Migration.Name)
	require.Equal(t, "preparation", authorized.Attempt.Postwrite.ApprovedInputs.PreparationUID)
	require.Nil(t, live.Status.MLMDUpgrade.Attempt.Postwrite)

	deferred := live.DeepCopy()
	deferred.Labels = map[string]string{mlmdDeferLabel: "true"}
	require.NoError(t, kube.Update(ctx, deferred))
	require.True(t, apierrors.IsConflict(r.commitMLMDStatus(ctx, live, authorized)))
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(dspa), deferred))
	next, err := mlmdAuthorizeWrites(deferred, now, inputs)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Nil(t, deferred.Status.MLMDUpgrade.Attempt.Postwrite)
	next, err = mlmdAuthorizeWrites(live, now.Add(2*time.Minute), inputs)
	require.NoError(t, err)
	require.Nil(t, next)
	live.Generation++
	next, err = mlmdAuthorizeWrites(live, now, inputs)
	require.NoError(t, err)
	require.Nil(t, next)
}

func TestMLMDApprovedInputsAllowExactReversionAndPreparationMetadataEdits(t *testing.T) {
	dspa := mlmdPostwriteDSPA(time.Now())
	prepared := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{UID: "preparation", ResourceVersion: "1"},
		Data:       map[string]string{"targetImage": "approved"},
		BinaryData: map[string][]byte{"extra": {1}},
	}
	approved, err := mlmdSnapshotApprovedInputs(dspa, prepared)
	require.NoError(t, err)
	checkpoint := &dspav1.MLMDPostwriteCheckpoint{Generation: dspa.Generation, ApprovedInputs: approved}

	original := dspa.Spec.Database.ExternalDB.Username
	dspa.Spec.Database.ExternalDB.Username = "changed"
	dspa.Generation++
	match, err := mlmdApprovedDSPASpecMatches(dspa, checkpoint)
	require.NoError(t, err)
	require.False(t, match)
	dspa.Spec.Database.ExternalDB.Username = original
	dspa.Generation++
	match, err = mlmdApprovedDSPASpecMatches(dspa, checkpoint)
	require.NoError(t, err)
	require.True(t, match)

	prepared.Annotations = map[string]string{"note": "metadata only"}
	prepared.ResourceVersion = "2"
	match, err = mlmdApprovedPreparationMatches(prepared, "1", checkpoint)
	require.NoError(t, err)
	require.True(t, match)
	for _, change := range []func(*corev1.ConfigMap){
		func(copy *corev1.ConfigMap) { copy.UID = "replacement" },
		func(copy *corev1.ConfigMap) { copy.DeletionTimestamp = ptr.To(metav1.Now()) },
		func(copy *corev1.ConfigMap) { copy.Data["unused"] = "changed" },
		func(copy *corev1.ConfigMap) { copy.BinaryData["extra"] = []byte{2} },
	} {
		copy := prepared.DeepCopy()
		change(copy)
		match, err = mlmdApprovedPreparationMatches(copy, "1", checkpoint)
		require.NoError(t, err)
		require.False(t, match)
	}
}

func TestMLMDBackfillsApprovedInputsOnlyFromOriginalRevisions(t *testing.T) {
	for _, drift := range []string{"none", "DSPA generation", "preparation resource version"} {
		t.Run(drift, func(t *testing.T) {
			r, dspa, prepared := mlmdLegacyApprovedInputsFixture(t)
			ctx := t.Context()
			key := client.ObjectKeyFromObject(dspa)
			stale := dspa.DeepCopy()
			if drift == "DSPA generation" {
				dspa.Generation++
			}
			dspa.Annotations = map[string]string{"note": "concurrent DSPA update"}
			require.NoError(t, r.Update(ctx, dspa))
			if drift == "preparation resource version" {
				prepared.Annotations = map[string]string{"note": "no original baseline available"}
				require.NoError(t, r.Update(ctx, prepared))
			}
			if drift == "none" {
				_, _, err := r.reconcileMLMDPostwrite(ctx, stale)
				require.True(t, apierrors.IsConflict(err), "%v", err)
				require.NoError(t, r.Get(ctx, key, dspa))
				require.Nil(t, dspa.Status.MLMDUpgrade.Attempt.Postwrite.ApprovedInputs)
			}
			_, held, err := r.reconcileMLMDPostwrite(ctx, dspa)
			require.NoError(t, err)
			require.True(t, held)
			require.NoError(t, r.Get(ctx, key, dspa))
			status := dspa.Status.MLMDUpgrade
			require.Equal(t, mlmdMigrating, status.Attempt.Step)
			if drift == "none" {
				require.NotNil(t, status.Attempt.Postwrite.ApprovedInputs)
				require.Equal(t, string(prepared.UID), status.Attempt.Postwrite.ApprovedInputs.PreparationUID)
			} else {
				require.Nil(t, status.Attempt.Postwrite.ApprovedInputs)
				require.Equal(t, "CutoverRecoveryRequired", status.Reason)
			}
			jobs := &batchv1.JobList{}
			require.NoError(t, r.List(ctx, jobs))
			require.Empty(t, jobs.Items)
		})
	}
}

func mlmdLegacyApprovedInputsFixture(t *testing.T) (*DSPAReconciler, *dspav1.DataSciencePipelinesApplication, *corev1.ConfigMap) {
	t.Helper()
	t.Setenv("DSPO_NAMESPACE", "operator")
	ctx := t.Context()
	r := NewFakeController()
	dspa := mlmdPostwriteDSPA(time.Now())
	status := dspa.Status.MLMDUpgrade
	attempt := status.Attempt
	secret := func(namespace, name string, data map[string][]byte) *corev1.Secret {
		object := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Immutable: ptr.To(true), Data: data}
		object.UID = types.UID("uid-" + object.Name)
		require.NoError(t, r.Create(ctx, object))
		return object
	}
	dsn := func(user string) []byte { return []byte(user + ":password@tcp(mysql.example:3306)/pipelines?tls=true") }
	fence := secret("operator", "fence", map[string][]byte{"profile.json": []byte(`{"serverUUID":"server"}`), "mysql-fence-dsn": dsn("fence"), "mysql-backup-dsn": dsn("backup")})
	read := secret("operator", "reader", map[string][]byte{"mysql-dsn": dsn("reader")})
	migrate := secret("operator", "migration", map[string][]byte{"mysql-dsn": dsn("migration"), "runtime-dsn": dsn("native")})
	runtime := secret(dspa.Namespace, "native", map[string][]byte{"password": []byte("password")})
	probe := secret("operator", "probe", map[string][]byte{"token": {1}, "denied-token": {2}, "fixture.json": {3}, "ca.crt": {4}})
	data := map[string]string{}
	setMLMDTestTargetImages(dspa, attempt, data)
	prepared := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "mlmd-upgrade-" + string(dspa.UID), Namespace: "operator", UID: "preparation-uid"},
		Data: map[string]string{"targetImage": attempt.TargetImage, "preflightSecret": read.Name, "mlmdAddress": "mlmd.example:8080", "availableBytes": "1000", "mlmdDatabaseBytes": "500"}}
	require.NoError(t, r.Create(ctx, prepared))
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: dspa.Namespace, Name: "candidate", UID: "policy-uid"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": mlmdCandidateName(attempt)}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}}},
		}}
	require.NoError(t, r.Create(ctx, policy))
	data["image"], data["prewriteSeconds"], data["restoreQualification"] = attempt.TargetImage, "600", "qualified"
	data["mlmdDatabaseIdentity"], data["legacyWriter"], data["mlmdReader"] = strings.Repeat("a", 64), "legacy", "metadata"
	data["secret"], data["sourceMode"], data["preparationResourceVersion"] = fence.Name, "single-user", prepared.ResourceVersion
	data["candidateNetworkPolicy"], data["candidateNetworkPolicyUID"] = policy.Name, string(policy.UID)
	data["migrationSecret"], data["migrationSecretUID"] = migrate.Name, string(migrate.UID)
	data["runtimeSecret"], data["runtimeSecretUID"], data["runtimeUsername"], data["runtimePasswordKey"] = runtime.Name, string(runtime.UID), "native", "password"
	data["probeSecret"], data["probeSecretUID"] = probe.Name, string(probe.UID)
	profile := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "mlmd-cutover-" + string(dspa.UID), Namespace: "operator", UID: "profile-uid"}, Immutable: ptr.To(true), Data: data}
	require.NoError(t, r.Create(ctx, profile))
	attempt.Prewrite.SecretUID, attempt.Prewrite.ReadSecretUID = string(fence.UID), string(read.UID)
	attempt.Step, status.Phase = mlmdMigrating, dspav1.MLMDUpgradeMigrating
	attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{
		AuthorizedAt: metav1.Now(), Generation: dspa.Generation, MigrationSecretUID: string(migrate.UID), RuntimeSecretUID: string(runtime.UID),
	}
	require.NoError(t, r.Create(ctx, dspa))
	return r, dspa, prepared
}

func TestMLMDWriteAuthorizationRestoresLegacyWhenManagedRuntimeIsDisabled(t *testing.T) {
	for _, tc := range []struct {
		disabled string
		reason   string
	}{
		{disabled: "scheduler", reason: mlmdSchedulerDeploymentRequired},
		{disabled: "persistence", reason: mlmdPersistenceDeploymentRequired},
	} {
		t.Run(tc.disabled, func(t *testing.T) {
			r, dspa, _, status := mlmdPrewriteTestFixture(t)
			ctx := t.Context()
			dspa.Spec.ScheduledWorkflow = &dspav1.ScheduledWorkflow{Deploy: tc.disabled != "scheduler"}
			dspa.Spec.PersistenceAgent = &dspav1.PersistenceAgent{Deploy: tc.disabled != "persistence"}
			status.Attempt.Step = mlmdBackupVerified
			status.Attempt.Prewrite.FenceStarted = true
			profile, err := r.readMLMDCutoverProfile(ctx, dspa, status.Attempt)
			require.NoError(t, err)
			require.NotNil(t, profile)

			require.NoError(t, r.reconcileMLMDWriteAuthorization(ctx, dspa, status, profile))
			require.Equal(t, mlmdRestorePrewrite, status.Attempt.Step)
			require.Equal(t, tc.reason, status.Reason)
			require.Nil(t, status.Attempt.Postwrite)
			require.Nil(t, status.Attempt.Prewrite.Job)
			require.True(t, status.Attempt.Prewrite.FenceStarted)
		})
	}
}

func setMLMDTestTargetImages(dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, profile map[string]string) {
	image := func(operand, digit string) string {
		return "registry.example.test/" + operand + "@sha256:" + strings.Repeat(digit, 64)
	}
	attempt.TargetImage = image("api", "a")
	profile["targetQualification"] = "qualified-release"
	profile["persistenceImage"], profile["schedulerImage"] = image("persistence", "b"), image("scheduler", "c")
	profile["driverImage"], profile["launcherImage"] = image("driver", "d"), image("launcher", "e")
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true, EnableRoute: true,
		Image: attempt.TargetImage, ArgoDriverImage: profile["driverImage"], ArgoLauncherImage: profile["launcherImage"]}
	dspa.Spec.PersistenceAgent = &dspav1.PersistenceAgent{Deploy: true, Image: profile["persistenceImage"]}
	dspa.Spec.ScheduledWorkflow = &dspav1.ScheduledWorkflow{Deploy: true, Image: profile["schedulerImage"]}
}

func TestMLMDTargetImagesMatchReleaseAndOrdinaryReconcile(t *testing.T) {
	dspa := mlmdPostwriteDSPA(time.Now())
	attempt := dspa.Status.MLMDUpgrade.Attempt
	profile := &mlmdCutoverProfile{config: &corev1.ConfigMap{Data: make(map[string]string)}}
	setMLMDTestTargetImages(dspa, attempt, profile.config.Data)
	configPath := config.PersistenceAgentImagePath
	previous := viper.Get(configPath)
	t.Cleanup(func() { viper.Set(configPath, previous) })
	viper.Set(configPath, profile.config.Data["persistenceImage"])
	dspa.Spec.PersistenceAgent.Image = ""
	require.Empty(t, mlmdTargetImageMismatch(dspa, attempt, profile))

	dspa.Spec.PersistenceAgent.Image = strings.Replace(profile.config.Data["persistenceImage"], "registry.example.test", "mirror.example.test", 1)
	require.Empty(t, mlmdTargetImageMismatch(dspa, attempt, profile))

	viper.Set(configPath, "registry.example.test/persistence@sha256:"+strings.Repeat("f", 64))
	require.Contains(t, mlmdTargetImageMismatch(dspa, attempt, profile), "operator's release digest")

	viper.Set(configPath, "registry.example.test/persistence:development")
	require.Empty(t, mlmdTargetImageMismatch(dspa, attempt, profile))
	dspa.Spec.PersistenceAgent.Image = ""
	require.Contains(t, mlmdTargetImageMismatch(dspa, attempt, profile), "Ordinary reconciliation")

	dspa.Spec.PersistenceAgent.Image = profile.config.Data["persistenceImage"]
	attempt.ManagedDatabaseImage = "registry.example.test/mariadb-105@sha256:" + strings.Repeat("a", 64)
	dspa.Spec.Database = &dspav1.Database{MariaDB: &dspav1.MariaDB{Deploy: true, Image: attempt.ManagedDatabaseImage}}
	require.Empty(t, mlmdTargetImageMismatch(dspa, attempt, profile))
	dspa.Spec.Database.MariaDB.Image = strings.Replace(attempt.ManagedDatabaseImage, "registry.example.test", "mirror.example.test", 1)
	require.Contains(t, mlmdTargetImageMismatch(dspa, attempt, profile), "managed MariaDB image reference")
}

func TestMLMDTargetPodRequiresCurrentRevisionAndPinnedPodSpec(t *testing.T) {
	r := NewFakeController()
	ctx := t.Context()
	dspa, deployment := legacyMLMDTestDSPA()
	attempt := &dspav1.MLMDUpgradeAttempt{}
	data := map[string]string{}
	setMLMDTestTargetImages(dspa, attempt, data)
	data["image"] = attempt.TargetImage
	inputs := &mlmdPostwriteInputs{profile: &mlmdCutoverProfile{config: &corev1.ConfigMap{Data: data}}}

	const revision = "deployment.kubernetes.io/revision"
	deployment.Annotations = map[string]string{revision: "2"}
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{
		Name: mlmdAPIContainer, Image: attempt.TargetImage,
		Env: []corev1.EnvVar{{Name: "V2_DRIVER_IMAGE", Value: data["driverImage"]}, {Name: "V2_LAUNCHER_IMAGE", Value: data["launcherImage"]}},
	}}
	deployment.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "verify-mlmd-egress", Image: data["image"]}}
	deployment.Status.UpdatedReplicas, deployment.Status.ReadyReplicas = 1, 1
	replicaSet := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "target-rs", Namespace: deployment.Namespace, UID: "target-rs",
			Labels: deployment.Spec.Selector.MatchLabels, Annotations: map[string]string{revision: "1"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		},
		Spec: appsv1.ReplicaSetSpec{Template: *deployment.Spec.Template.DeepCopy()},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "target-pod", Namespace: deployment.Namespace, UID: "target-pod", Labels: deployment.Spec.Selector.MatchLabels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Spec: *deployment.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: mlmdAPIContainer, Ready: true,
				ImageID: "containerd://sha256:" + strings.Repeat("f", 64)}},
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "verify-mlmd-egress",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}},
		},
	}
	require.NoError(t, r.Create(ctx, replicaSet))
	require.NoError(t, r.Create(ctx, pod))

	uid, err := r.mlmdTargetPod(ctx, deployment, attempt, inputs)
	require.NoError(t, err)
	require.Empty(t, uid)
	replicaSet.Annotations[revision] = "2"
	require.NoError(t, r.Update(ctx, replicaSet))

	uid, err = r.mlmdTargetPod(ctx, deployment, attempt, inputs)
	require.NoError(t, err)
	require.Equal(t, string(pod.UID), uid, "the runtime's resolved ID can differ from the pinned manifest index")

	pod.Spec.Containers[0].Image = "registry.example.test/api:unqualified"
	require.NoError(t, r.Update(ctx, pod))
	uid, err = r.mlmdTargetPod(ctx, deployment, attempt, inputs)
	require.ErrorIs(t, err, errMLMDTargetImageMismatch)
	require.Empty(t, uid)
}

func TestMLMDReopeningVerifiesImagesBeforeRestoringAccess(t *testing.T) {
	for _, tc := range []struct {
		name, initialStep, wantStep string
		routeOpen, wrongAPIImage    bool
		wantProbe                   bool
	}{
		{name: "scheduler mismatch blocks grants and scale", initialStep: mlmdReopenScheduler, wantStep: mlmdReopenScheduler},
		{name: "public probe proceeds during rollout", initialStep: mlmdVerifyReopened, wantStep: mlmdVerifyReopened, routeOpen: true, wantProbe: true},
		{name: "public image mismatch commits closure", initialStep: mlmdVerifyReopened, wantStep: mlmdCloseFailedReopen, routeOpen: true, wrongAPIImage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, dspa, api, status := mlmdPrewriteTestFixture(t)
			ctx := t.Context()
			attempt := status.Attempt
			attempt.Step, attempt.Scheduler.Replicas = tc.initialStep, 1
			attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{}
			status.Phase, status.MaintenanceActive = dspav1.MLMDUpgradeReopening, true
			data := map[string]string{}
			setMLMDTestTargetImages(dspa, attempt, data)
			data["image"] = attempt.TargetImage
			inputs := &mlmdPostwriteInputs{profile: &mlmdCutoverProfile{config: &corev1.ConfigMap{Data: data}}}
			route := prepareMLMDWriterIsolation(t, r, dspa, attempt, "qualified")
			require.NoError(t, r.Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: mlmdCandidateName(attempt), Namespace: dspa.Namespace, UID: "candidate-uid",
				OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
			}}))
			if tc.routeOpen {
				snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
				require.NoError(t, err)
				require.NoError(t, r.patchMLMDRouteBackend(ctx, route, snapshot.RouteUID, snapshot.Host, mlmdMaintenanceBackend(dspa), snapshot.Original))
				image := attempt.TargetImage
				if tc.wrongAPIImage {
					image = "registry.example.test/api:unexpected"
				}
				api.Spec.Template.Spec.Containers = []corev1.Container{{Name: mlmdAPIContainer, Image: image,
					Env: []corev1.EnvVar{{Name: "V2_DRIVER_IMAGE", Value: data["driverImage"]}, {Name: "V2_LAUNCHER_IMAGE", Value: data["launcherImage"]}},
				}}
				api.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "verify-mlmd-egress", Image: data["image"]}}
				require.NoError(t, r.Update(ctx, api))
			}

			require.NoError(t, r.advanceMLMDTarget(ctx, dspa, status, inputs))
			require.Equal(t, tc.wantStep, attempt.Step)
			if tc.wantProbe {
				require.NotNil(t, attempt.Postwrite.Check)
				require.Equal(t, mlmdPrewriteJobName(attempt, "reopened"), attempt.Postwrite.Check.Name)
			} else {
				require.Nil(t, attempt.Postwrite.Check)
			}
			require.Equal(t, !tc.routeOpen, status.MaintenanceActive)
			if !tc.routeOpen {
				scheduler := &appsv1.Deployment{}
				require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.Scheduler.Name}, scheduler))
				require.Zero(t, ptr.Deref(scheduler.Spec.Replicas, 1))
				require.Contains(t, status.Message, "scheduler template")
			}
		})
	}
}

func TestMLMDReopenDeadlineSurvivesRestartAndClosesWithoutValidationInputs(t *testing.T) {
	r, dspa, _, status := mlmdPrewriteTestFixture(t)
	ctx := t.Context()
	attempt := status.Attempt
	attempt.Step = mlmdVerifyReopened
	dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
	attempt.DatabaseIdentity = mlmdDatabaseIdentity(dspa)
	attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{AuthorizedAt: metav1.Now(), Generation: dspa.Generation}
	status.Phase, status.MaintenanceActive = dspav1.MLMDUpgradeReopening, true
	dspa.Status.MLMDUpgrade = status
	route := prepareMLMDWriterIsolation(t, r, dspa, attempt, "qualified")
	snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
	require.NoError(t, err)
	require.NoError(t, r.patchMLMDRouteBackend(ctx, route, snapshot.RouteUID, snapshot.Host, mlmdMaintenanceBackend(dspa), snapshot.Original))
	profile := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "mlmd-cutover-" + string(dspa.UID), Namespace: "operator"}}
	require.NoError(t, r.Delete(ctx, profile))
	receipt := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "mlmd-drain-qualified-" + string(dspa.UID), Namespace: "operator"}}
	require.NoError(t, r.Delete(ctx, receipt))

	reconcile := func() *dspav1.MLMDUpgradeStatus {
		t.Helper()
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
		_, held, err := r.reconcileMLMDPostwrite(ctx, dspa)
		require.NoError(t, err)
		require.True(t, held)
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(route), route))
		return dspa.Status.MLMDUpgrade
	}
	current := reconcile()
	require.NotNil(t, current.Attempt.Postwrite.ReopenDeadline)
	require.False(t, current.MaintenanceActive)
	require.Equal(t, snapshot.Original, mlmdRouteCurrentBackend(route))
	deadline := current.Attempt.Postwrite.ReopenDeadline.DeepCopy()
	current = reconcile()
	require.Equal(t, deadline, current.Attempt.Postwrite.ReopenDeadline)
	require.Equal(t, "The approved cutover profile is unavailable.", current.Message)

	current.Attempt.Postwrite.ReopenDeadline = ptr.To(metav1.NewTime(time.Now().Add(-time.Minute)))
	require.NoError(t, r.Status().Update(ctx, dspa))
	current = reconcile()
	require.Equal(t, mlmdCloseFailedReopen, current.Attempt.Step)
	require.Equal(t, mlmdReopenVerificationExpired, current.Reason)
	require.Equal(t, snapshot.Original, mlmdRouteCurrentBackend(route), "commit the close before patching the Route")

	_, held, err := r.reconcileMLMDPostwrite(ctx, dspa)
	require.Error(t, err, "admission still requires the qualification receipt")
	require.True(t, held)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(route), route))
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
	current = dspa.Status.MLMDUpgrade
	require.Equal(t, mlmdMaintenanceBackend(dspa), mlmdRouteCurrentBackend(route))
	require.True(t, current.MaintenanceActive)
	require.Equal(t, mlmdReopenVerificationExpired, current.Reason)
	require.NotNil(t, current.Attempt.Postwrite)
}

func TestMLMDRevertedSpecDoesNotResumeExpiredReopening(t *testing.T) {
	r, dspa, prepared := mlmdLegacyApprovedInputsFixture(t)
	ctx := t.Context()
	status := dspa.Status.MLMDUpgrade
	checkpoint := status.Attempt.Postwrite
	approved, err := mlmdSnapshotApprovedInputs(dspa, prepared)
	require.NoError(t, err)
	checkpoint.ApprovedInputs = approved
	checkpoint.ReopenDeadline = ptr.To(metav1.NewTime(time.Now().Add(-time.Minute)))
	status.Attempt.Step, status.Phase = mlmdVerifyReopened, dspav1.MLMDUpgradeReopening
	require.NoError(t, r.Status().Update(ctx, dspa))
	dspa.Generation += 2 // An edit and exact reversion restored the approved spec.
	require.NoError(t, r.Update(ctx, dspa))

	_, held, err := r.reconcileMLMDPostwrite(ctx, dspa)
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
	require.Equal(t, mlmdCloseFailedReopen, dspa.Status.MLMDUpgrade.Attempt.Step)
	require.Equal(t, mlmdReopenVerificationExpired, dspa.Status.MLMDUpgrade.Reason)
}

func TestMLMDReopenDeadlineBoundsVerificationAndRetriesCloseCheckpoint(t *testing.T) {
	dspa := mlmdPostwriteDSPA(time.Now())
	attempt := dspa.Status.MLMDUpgrade.Attempt
	attempt.Step = mlmdVerifyReopened
	attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{AuthorizedAt: metav1.Now(), Generation: dspa.Generation}
	statusErr := errors.New("status temporarily unavailable")
	var requestDeadline time.Time
	var closeAttempted bool
	r := NewFakeController()
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			requestDeadline, _ = ctx.Deadline()
			<-ctx.Done()
			return ctx.Err()
		},
		SubResourcePatch: func(_ context.Context, _ client.Client, subresource string, object client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			require.Equal(t, "status", subresource)
			require.Equal(t, mlmdCloseFailedReopen, object.(*dspav1.DataSciencePipelinesApplication).Status.MLMDUpgrade.Attempt.Step)
			closeAttempted = true
			return statusErr
		},
	})
	r.APIReader = r.Client
	t.Setenv("DSPO_NAMESPACE", "operator")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	attempt.Postwrite.ReopenDeadline = ptr.To(metav1.NewTime(time.Now().Add(200 * time.Millisecond)))

	result, held, err := r.reconcileMLMDPostwrite(ctx, dspa)
	require.NoError(t, err)
	require.True(t, held)
	require.Equal(t, attempt.Postwrite.ReopenDeadline.Time, requestDeadline)
	require.NoError(t, ctx.Err(), "verification must return before the parent context expires")
	require.Equal(t, time.Second, result.RequeueAfter)
	require.False(t, closeAttempted)

	result, held, err = r.reconcileMLMDPostwrite(ctx, dspa)
	require.NoError(t, err)
	require.True(t, held)
	require.True(t, closeAttempted)
	require.Equal(t, time.Second, result.RequeueAfter)
}

func TestMLMDCloseReopenRestoresScopedGuardsDespitePeerAndStatusError(t *testing.T) {
	r, dspa, _, status := mlmdPrewriteTestFixture(t)
	ctx := t.Context()
	attempt := status.Attempt
	attempt.Step, attempt.Scheduler.Replicas = mlmdCloseFailedReopen, 1
	attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{AuthorizedAt: metav1.Now()}
	status.Phase, status.Reason = dspav1.MLMDUpgradeReopening, mlmdReopenVerificationExpired
	dspa.Status.MLMDUpgrade = status
	route := prepareMLMDWriterIsolation(t, r, dspa, attempt, "qualified")
	snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
	require.NoError(t, err)
	require.NoError(t, r.patchMLMDRouteBackend(ctx, route, snapshot.RouteUID, snapshot.Host, mlmdMaintenanceBackend(dspa), snapshot.Original))
	require.NoError(t, r.removeMLMDAdmission(ctx, dspa, attempt))
	require.NoError(t, r.Create(ctx, &dspav1.DataSciencePipelinesApplication{ObjectMeta: metav1.ObjectMeta{
		Name: "peer", Namespace: dspa.Namespace, UID: "peer-uid",
	}}))
	scheduler := &appsv1.Deployment{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.Scheduler.Name}, scheduler))
	scheduler.Spec.Replicas = ptr.To(int32(1))
	require.NoError(t, r.Update(ctx, scheduler))
	statusErr := errors.New("status patch failed")
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			return statusErr
		},
	})

	_, held, err := r.reconcileMLMDPostwrite(ctx, dspa)
	require.ErrorIs(t, err, statusErr)
	require.True(t, held)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(route), route))
	require.Equal(t, mlmdMaintenanceBackend(dspa), mlmdRouteCurrentBackend(route))
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(scheduler), scheduler))
	require.Zero(t, ptr.Deref(scheduler.Spec.Replicas, 1))
	policy := &admissionv1.ValidatingAdmissionPolicy{}
	require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKey{Name: "mlmd-drain-" + attempt.ID}, policy)))
}

func TestMLMDReopenRecordsDeadlineBeforeChangingRoute(t *testing.T) {
	r, dspa, api, status := mlmdPrewriteTestFixture(t)
	ctx := t.Context()
	attempt := status.Attempt
	attempt.Step = mlmdVerifyReopened
	attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{AuthorizedAt: metav1.Now()}
	status.Phase, status.MaintenanceActive = dspav1.MLMDUpgradeReopening, true
	data := map[string]string{}
	setMLMDTestTargetImages(dspa, attempt, data)
	data["image"] = attempt.TargetImage
	inputs := &mlmdPostwriteInputs{profile: &mlmdCutoverProfile{config: &corev1.ConfigMap{Data: data}}}
	route := prepareMLMDWriterIsolation(t, r, dspa, attempt, "qualified")
	require.NoError(t, r.Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: mlmdCandidateName(attempt), Namespace: dspa.Namespace, UID: "candidate-uid",
		OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
	}}))

	scheduler := &appsv1.Deployment{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.Scheduler.Name}, scheduler))
	scheduler.Spec.Template.Spec.Containers = []corev1.Container{{Name: "ds-pipeline-scheduledworkflow", Image: data["schedulerImage"]}}
	require.NoError(t, r.Update(ctx, scheduler))
	readyPod := func(deployment *appsv1.Deployment, containerName string, init []corev1.ContainerStatus) {
		t.Helper()
		const revision = "deployment.kubernetes.io/revision"
		deployment.Annotations = map[string]string{revision: "1"}
		require.NoError(t, r.Update(ctx, deployment))
		deployment.Status.ObservedGeneration = deployment.Generation
		deployment.Status.ReadyReplicas, deployment.Status.UpdatedReplicas = 1, 1
		require.NoError(t, r.Status().Update(ctx, deployment))
		labels := deployment.Spec.Selector.MatchLabels
		replicaSet := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: deployment.Name + "-rs", Namespace: dspa.Namespace,
				UID: deployment.UID + "-rs", Labels: labels, Annotations: deployment.Annotations,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
			Spec: appsv1.ReplicaSetSpec{Template: *deployment.Spec.Template.DeepCopy()},
		}
		require.NoError(t, r.Create(ctx, replicaSet))
		require.NoError(t, r.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: deployment.Name + "-pod", Namespace: dspa.Namespace, UID: deployment.UID + "-pod", Labels: labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
			Spec: *deployment.Spec.Template.Spec.DeepCopy(),
			Status: corev1.PodStatus{
				Conditions:            []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses:     []corev1.ContainerStatus{{Name: containerName, ImageID: "resolved", Ready: true}},
				InitContainerStatuses: init,
			},
		}))
	}
	api.Spec.Template.Spec.Containers = []corev1.Container{{Name: mlmdAPIContainer, Image: attempt.TargetImage,
		Env: []corev1.EnvVar{{Name: "V2_DRIVER_IMAGE", Value: data["driverImage"]}, {Name: "V2_LAUNCHER_IMAGE", Value: data["launcherImage"]}},
	}}
	api.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "verify-mlmd-egress", Image: data["image"]}}
	readyPod(api, mlmdAPIContainer, []corev1.ContainerStatus{{Name: "verify-mlmd-egress", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}})
	const persistence = "ds-pipeline-persistenceagent"
	agent := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: persistenceAgentDefaultResourceNamePrefix + dspa.Name, Namespace: dspa.Namespace,
			UID: "persistence-uid", OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": persistence}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: persistence, Image: data["persistenceImage"]}}}},
		},
	}
	require.NoError(t, r.Create(ctx, agent))
	readyPod(agent, persistence, nil)

	require.NoError(t, r.advanceMLMDTarget(ctx, dspa, status, inputs))
	require.NotNil(t, attempt.Postwrite.ReopenDeadline)
	require.Nil(t, attempt.Postwrite.Check)
	require.True(t, status.MaintenanceActive)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(route), route))
	require.Equal(t, mlmdMaintenanceBackend(dspa), mlmdRouteCurrentBackend(route))
}

func TestMLMDQualifiesSchedulerAtSavedZeroReplicas(t *testing.T) {
	r := NewFakeController()
	ctx := t.Context()
	dspa, _ := legacyMLMDTestDSPA()
	image := "registry.example.test/scheduler@sha256:" + strings.Repeat("d", 64)
	ref := &dspav1.MLMDUpgradeDeployment{Name: "scheduler", UID: "scheduler-uid"}
	const container = "ds-pipeline-scheduledworkflow"
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: dspa.Namespace, UID: "scheduler-uid",
			OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)}},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(0)),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: container, Image: image}}}},
		},
	}
	require.NoError(t, r.Create(ctx, deployment))
	ready, err := r.mlmdTargetOperandReady(ctx, dspa, ref, container, image)
	require.NoError(t, err)
	require.True(t, ready)

	ready, err = r.mlmdTargetOperandReady(ctx, dspa, ref, container, "registry.example.test/scheduler:unqualified")
	require.NoError(t, err)
	require.False(t, ready)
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
	authorized, err := mlmdAuthorizeWrites(dspa, now, &mlmdPostwriteInputs{
		preparation: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{UID: "preparation"}}, migration: &corev1.Secret{}, runtime: secret,
	})
	require.NoError(t, err)
	require.NotNil(t, authorized)
	dspa.Status.MLMDUpgrade = authorized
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

func TestMLMDMigrationRetentionRequiresCompletedCutoverAndVerifiedReceipt(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	for _, scenario := range []string{"complete", "already released", "still validating", "failed Job", "replaced Job", "missing result", "mismatched receipt"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			r := NewFakeController()
			dspa := mlmdPostwriteDSPA(time.Now())
			status := dspa.Status.MLMDUpgrade
			status.Phase = dspav1.MLMDUpgradeComplete
			attempt := status.Attempt
			attempt.Step = string(dspav1.MLMDUpgradeComplete)
			attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{
				Migration: dspav1.MLMDUpgradeJob{Name: mlmdPrewriteJobName(attempt, "migrate"), UID: "migration-uid"},
			}
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
				Namespace: "operator", Name: attempt.Postwrite.Migration.Name, UID: "migration-uid",
				Labels:      map[string]string{config.MLMDCheckLabel: "migrate", mlmdDSPAUIDLabel: string(dspa.UID)},
				Annotations: map[string]string{mlmdDSPAName: dspa.Name, mlmdDSPANamespace: dspa.Namespace},
				Finalizers:  []string{mlmdMigrationJobFinalizer},
			}}
			if scenario == "already released" {
				job.Finalizers = nil
			}
			if scenario == "still validating" {
				status.Phase, attempt.Step = dspav1.MLMDUpgradeValidating, mlmdStageCandidate
			}
			if scenario == "replaced Job" {
				job.UID = "replacement-uid"
			}
			jobKey := client.ObjectKeyFromObject(job)
			receiptKey := client.ObjectKey{Namespace: job.Namespace, Name: mlmdPrewriteJobName(attempt, "migration-result")}
			receipt := &corev1.ConfigMap{}
			require.NoError(t, r.Create(ctx, job))
			switch scenario {
			case "failed Job":
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				require.NoError(t, r.Status().Update(ctx, job))
			case "missing result":
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
				require.NoError(t, r.Status().Update(ctx, job))
			default:
				finishMLMDTestJob(t, r, job, `{"version":1,"status":"complete"}`)
			}
			if scenario == "mismatched receipt" {
				require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Namespace: receiptKey.Namespace, Name: receiptKey.Name},
					Immutable:  ptr.To(true), Data: map[string]string{"jobUID": "different-job"},
				}))
			}

			if scenario == "complete" {
				failPatch := true
				r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*batchv1.Job); ok && failPatch {
							failPatch = false
							require.NoError(t, cl.Get(ctx, receiptKey, receipt), "retain evidence before enabling expiry")
							return errors.New("temporary Job patch failure")
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
				})
				require.ErrorContains(t, r.reconcileCompletedMLMDMigrationRetention(ctx, dspa), "temporary Job patch failure")
				require.NoError(t, r.Get(ctx, jobKey, job))
				require.Nil(t, job.Spec.TTLSecondsAfterFinished)
				require.Contains(t, job.Finalizers, mlmdMigrationJobFinalizer)
			}

			err := r.reconcileCompletedMLMDMigrationRetention(ctx, dspa)
			require.NoError(t, r.Get(ctx, jobKey, job))
			switch scenario {
			case "complete", "already released":
				require.NoError(t, err)
				require.Equal(t, ptr.To(mlmdCompletedMigrationTTL), job.Spec.TTLSecondsAfterFinished)
				require.NotContains(t, job.Finalizers, mlmdMigrationJobFinalizer)
				require.NoError(t, r.Get(ctx, receiptKey, receipt))
				require.True(t, *receipt.Immutable)
				require.Empty(t, receipt.OwnerReferences)
				require.Equal(t, "migration-uid", receipt.Data["jobUID"])
				require.Equal(t, attempt.DatabaseIdentity, receipt.Data["databaseIdentity"])
				require.NoError(t, r.reconcileCompletedMLMDMigrationRetention(ctx, dspa))
				require.NoError(t, r.Delete(ctx, job))
				require.NoError(t, r.reconcileCompletedMLMDMigrationRetention(ctx, dspa))
				require.NoError(t, r.Get(ctx, receiptKey, receipt))
			case "still validating":
				require.NoError(t, err)
				require.Nil(t, job.Spec.TTLSecondsAfterFinished)
				require.True(t, apierrors.IsNotFound(r.Get(ctx, receiptKey, receipt)))
			default:
				require.Error(t, err)
				require.Nil(t, job.Spec.TTLSecondsAfterFinished)
				require.Contains(t, job.Finalizers, mlmdMigrationJobFinalizer)
			}
		})
	}
}

func TestMLMDRuntimeCredentialRotation(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	for _, scenario := range []string{"verified", "failed", "wrong database", "same Secret name", "replaced Secret", "expired result", "before completion"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			dspa := mlmdPostwriteDSPA(time.Now())
			status := dspa.Status.MLMDUpgrade
			status.Phase = dspav1.MLMDUpgradeComplete
			status.Attempt.Step = string(dspav1.MLMDUpgradeComplete)
			status.Attempt.Prewrite.SecretUID = "maintenance-uid"
			status.Attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{RuntimeSecretUID: "native-uid"}
			profile := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "mlmd-cutover-dspa-uid", Namespace: "operator", UID: "profile-uid"},
				Immutable:  ptr.To(true), Data: map[string]string{
					"inputFingerprint": status.Attempt.InputFingerprint, "restoreQualification": "qualified", "secret": "maintenance",
					"prewriteSeconds": "600", "legacyWriter": "legacy", "mlmdReader": "reader", "mlmdDatabaseIdentity": strings.Repeat("d", 64),
					"image":           "quay.io/example/maintenance@sha256:" + strings.Repeat("e", 64),
					"runtimeUsername": "native", "runtimeSecret": "native-db", "runtimePasswordKey": "password",
				},
			}
			maintenance := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "maintenance", Namespace: "operator", UID: "maintenance-uid"},
				Immutable: ptr.To(true), Data: map[string][]byte{"profile.json": []byte(`{"serverUUID":"original-server"}`)}}
			active := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "native-db", Namespace: dspa.Namespace, UID: "native-uid"},
				Immutable: ptr.To(true), Data: map[string][]byte{"password": []byte("old-password")}}
			replacement := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "replacement-db", Namespace: dspa.Namespace, UID: "replacement-uid"},
				Immutable: ptr.To(true), Data: map[string][]byte{"password": []byte("replacement-password")}}
			request := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: mlmdRuntimeRequestPrefix + string(dspa.UID), Namespace: "operator", UID: "request-uid"},
				Immutable:  ptr.To(true), Data: map[string][]byte{
					"secretName": []byte(replacement.Name), "secretUID": []byte(replacement.UID),
					"mysql-dsn": []byte("native:replacement-password@tcp(mysql.example:3306)/pipelines?tls=true"),
				},
			}
			if scenario == "wrong database" {
				request.Data["mysql-dsn"] = []byte("native:replacement-password@tcp(other.example:3306)/pipelines?tls=true")
			}
			if scenario == "same Secret name" {
				request.Data["secretName"] = []byte(active.Name)
			}
			if scenario == "before completion" {
				status.Phase = dspav1.MLMDUpgradeReopening
			}
			r := NewFakeController()
			for _, obj := range []client.Object{dspa, profile, maintenance, active, request, replacement} {
				require.NoError(t, r.Create(ctx, obj))
			}
			assertBinding := func(name string) {
				t.Helper()
				binding, err := r.mlmdRuntimeDatabase(ctx, dspa)
				require.NoError(t, err)
				require.Equal(t, name, binding.PasswordSecret.Name)
				require.Equal(t, "native", binding.Username)
			}
			assertBinding(active.Name)
			result, err := r.reconcileMLMDRuntimeRotation(ctx, dspa)
			jobs := &batchv1.JobList{}
			require.NoError(t, r.List(ctx, jobs))
			switch scenario {
			case "wrong database", "same Secret name", "before completion":
				switch scenario {
				case "wrong database":
					require.ErrorContains(t, err, "approved runtime account and database")
				case "same Secret name":
					require.ErrorContains(t, err, "different name")
				default:
					require.NoError(t, err)
				}
				require.Empty(t, jobs.Items)
				return
			}
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Len(t, jobs.Items, 1)
			job := &jobs.Items[0]
			require.Equal(t, "operator", job.Namespace)
			require.Contains(t, job.Spec.Template.Spec.Containers[0].Args, "verify-database")
			require.Equal(t, "mysql-dsn", job.Spec.Template.Spec.Volumes[0].Projected.Sources[1].Secret.Items[0].Key)
			job.UID = "verification-job"
			require.NoError(t, r.Update(ctx, job))
			assertBinding(active.Name)
			if scenario == "failed" {
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
			} else {
				finishMLMDTestJob(t, r, job, fmt.Sprintf(`{"version":1,"status":"database-verified","attemptID":"attempt","databaseIdentity":%q}`, status.Attempt.DatabaseIdentity))
				completed := metav1.Now()
				if scenario == "expired result" {
					completed = metav1.NewTime(time.Now().Add(-time.Hour))
				}
				job.Status.CompletionTime = &completed
			}
			require.NoError(t, r.Status().Update(ctx, job))
			if scenario == "replaced Secret" {
				require.NoError(t, r.Delete(ctx, replacement))
				replacement.ResourceVersion, replacement.UID = "", "other-uid"
				require.NoError(t, r.Create(ctx, replacement))
			}
			result, err = r.reconcileMLMDRuntimeRotation(ctx, dspa)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
			if scenario != "verified" {
				require.Error(t, err)
				require.Nil(t, dspa.Status.MLMDUpgrade.Attempt.Postwrite.RuntimeCredential)
				assertBinding(active.Name)
				return
			}
			require.NoError(t, err)
			require.True(t, result.Requeue)
			require.Equal(t, string(active.UID), dspa.Status.MLMDUpgrade.Attempt.Postwrite.RuntimeSecretUID)
			require.NoError(t, r.Delete(ctx, request))
			require.NoError(t, r.Delete(ctx, active))
			assertBinding(replacement.Name)
		})
	}
}
