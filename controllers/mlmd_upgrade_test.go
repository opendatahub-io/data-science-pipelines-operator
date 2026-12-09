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
	"encoding/json"
	"strings"
	"testing"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestGetComponentsAlwaysIncludesMLMDProxy(t *testing.T) {
	reconciler := NewFakeController()
	dspa := &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: "testdspa", Namespace: "testnamespace"},
	}
	status := reconciler.GetComponents(t.Context(), dspa)
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"mlmdProxy":{}`)
}

func TestComponentStatusAlwaysIncludesMLMDProxy(t *testing.T) {
	status := dspav1.DSPAStatus{
		Components: dspav1.ComponentStatus{
			APIServer: dspav1.ComponentDetailStatus{Url: "http://api"},
		},
	}
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"mlmdProxy":{}`)
	assert.NotContains(t, string(raw), `"mlmdProxy":{"url"`)
}

func TestAPIServerOmitsMetadataEnv(t *testing.T) {
	expiry := 60
	params := &DSPAParams{
		Name:                         "testdspa",
		Namespace:                    "testnamespace",
		PodToPodTLS:                  true,
		APIServerDefaultResourceName: "ds-pipeline-testdspa",
		APIServerServiceDNSName:      "ds-pipeline-testdspa.testnamespace.svc.cluster.local",
		APIServer: &dspav1.APIServer{
			Image:                          "api:test",
			ArgoLauncherImage:              "launcher:test",
			ArgoDriverImage:                "driver:test",
			ArtifactSignedURLExpirySeconds: &expiry,
			CacheEnabled:                   ptr.To(false),
			Resources:                      &dspav1.ResourceRequirements{},
			CustomServerConfig: &dspav1.ScriptConfigMap{
				Name: "server-config",
				Key:  "config.json",
			},
		},
		DBConnection: DBConnection{
			Host:     "mariadb",
			Port:     "3306",
			Username: "mlpipeline",
			DBName:   "mlpipeline",
			CredentialsSecret: &dspav1.SecretKeyValue{
				Name: "db-secret",
				Key:  "password",
			},
		},
		ObjectStorageConnection: ObjectStorageConnection{
			Bucket: "mlpipeline",
			Region: "minio",
			Host:   "minio",
			Port:   "9000",
			Secure: ptr.To(false),
		},
	}

	src, err := config.PathTemplateSource("../config/internal/apiserver/default/deployment.yaml.tmpl", params)
	require.NoError(t, err)
	objs, err := src.Parse()
	require.NoError(t, err)
	require.Len(t, objs, 1)

	raw, err := json.Marshal(objs[0].Object)
	require.NoError(t, err)
	rendered := string(raw)
	for _, name := range []string{
		"METADATA_TLS_ENABLED",
		"METADATA_SERVICE_NAME",
		"METADATA_GRPC_SERVICE_SERVICE_HOST",
		"METADATA_GRPC_SERVICE_SERVICE_PORT",
	} {
		assert.NotContains(t, rendered, name)
	}
}

func dspaOwnerRef(dspa *dspav1.DataSciencePipelinesApplication) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: dspav1.GroupVersion.String(),
		Kind:       "DataSciencePipelinesApplication",
		Name:       dspa.Name,
		UID:        dspa.UID,
	}
}

func legacyMLMDTestDSPA() (*dspav1.DataSciencePipelinesApplication, *appsv1.Deployment) {
	dspa := &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "test", UID: "dspa-uid"},
		Spec:       dspav1.DSPASpec{DSPVersion: "v2"},
	}
	api := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ds-pipeline-legacy", Namespace: dspa.Namespace, UID: "legacy-api-uid",
			OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "legacy-api"}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "ds-pipeline-api-server", Image: "registry.example.test/kfp:3.6",
				Env: []corev1.EnvVar{
					{Name: "METADATA_GRPC_SERVICE_SERVICE_HOST", Value: "ds-pipeline-metadata-grpc-legacy.test.svc.cluster.local"},
					{Name: "METADATA_GRPC_SERVICE_SERVICE_PORT", Value: "8080"},
					{Name: "DBCONFIG_MYSQLCONFIG_HOST", Value: "mysql.example.test"},
					{Name: "DBCONFIG_MYSQLCONFIG_PORT", Value: "3306"},
					{Name: "DBCONFIG_MYSQLCONFIG_DBNAME", Value: "pipelines"},
				},
			}}}},
		},
		Status: appsv1.DeploymentStatus{
			AvailableReplicas: 1,
			Conditions:        []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		},
	}
	return dspa, api
}

func TestMLMDUpgradeHoldsLegacyBeforeApplyingOperands(t *testing.T) {
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, dspa))
	require.NoError(t, r.Create(ctx, api))
	metadata := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: dspa.Namespace, Name: "ds-pipeline-metadata-grpc-legacy",
		OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
	}}
	require.NoError(t, r.Create(ctx, metadata))

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dspa)}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, req.NamespacedName, dspa))
	require.NotNil(t, dspa.Status.MLMDUpgrade)
	assert.Equal(t, dspav1.MLMDUpgradePreflightBlocked, dspa.Status.MLMDUpgrade.Phase)
	assert.True(t, dspa.Status.MLMDUpgrade.LegacyAPIServing)
	assert.False(t, dspa.Status.MLMDUpgrade.MaintenanceActive)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(metadata), metadata))
	live := &appsv1.Deployment{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(api), live))
	assert.Equal(t, api.Spec, live.Spec)
}

func TestMLMDUpgradeHoldsMixedAPIRollout(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		desired  int32
		actual   int32
		foreign  bool
		wantHold bool
	}{
		{name: "active legacy revision", desired: 1, actual: 1, wantHold: true},
		{name: "legacy revision still scaled up", desired: 1, wantHold: true},
		{name: "legacy replica still running after scale-down", actual: 1, wantHold: true},
		{name: "inactive legacy revision"},
		{name: "legacy revision owned by another deployment", desired: 1, actual: 1, foreign: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			r := NewFakeController()
			dspa, api := legacyMLMDTestDSPA()
			legacyTemplate := api.Spec.Template.DeepCopy()
			api.Spec.Template.Spec.Containers[0].Image = "registry.example.test/kfp:target"
			api.Spec.Template.Spec.Containers[0].Env = nil

			owner := metav1.NewControllerRef(api, appsv1.SchemeGroupVersion.WithKind("Deployment"))
			if scenario.foreign {
				owner.UID = "foreign-deployment"
			}
			replicaSet := &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: api.Name + "-legacy", Namespace: api.Namespace,
					Labels:          api.Spec.Selector.MatchLabels,
					OwnerReferences: []metav1.OwnerReference{*owner},
				},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: ptr.To(scenario.desired),
					Template: *legacyTemplate,
				},
				Status: appsv1.ReplicaSetStatus{Replicas: scenario.actual},
			}
			require.NoError(t, r.Create(ctx, dspa))
			require.NoError(t, r.Create(ctx, api))
			require.NoError(t, r.Create(ctx, replicaSet))
			require.NoError(t, r.Status().Update(ctx, replicaSet))

			key := client.ObjectKeyFromObject(dspa)
			if !scenario.wantHold {
				_, held, err := r.reconcileMLMDUpgrade(ctx, dspa)
				require.NoError(t, err)
				require.False(t, held)
				require.NoError(t, r.Get(ctx, key, dspa))
				require.Nil(t, dspa.Status.MLMDUpgrade)
				return
			}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, key, dspa))
			liveAPI := &appsv1.Deployment{}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(api), liveAPI))
			assert.Equal(t, api.Spec, liveAPI.Spec)
			require.NotNil(t, dspa.Status.MLMDUpgrade)
			assert.Equal(t, dspav1.MLMDUpgradePreflightBlocked, dspa.Status.MLMDUpgrade.Phase)
			assert.Equal(t, "SourceIdentityUnknown", dspa.Status.MLMDUpgrade.Reason)
			assert.Nil(t, dspa.Status.MLMDUpgrade.Attempt)
			assert.False(t, dspa.Status.MLMDUpgrade.MaintenanceActive)
		})
	}
}

func TestUnsupportedDSPAStartsNoMLMDWork(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	for _, stage := range []string{"seed", "enforce"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			r := NewFakeController()
			dspa, api := legacyMLMDTestDSPA()
			dspa.Spec.DSPVersion = "unsupported"
			require.NoError(t, r.Create(ctx, dspa))
			require.NoError(t, r.Create(ctx, api))
			require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: mlmdRBACReleaseConfig, Namespace: "operator"},
				Data:       map[string]string{"stage": stage},
			}))
			require.NoError(t, r.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "project-edit", Namespace: dspa.Namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "edit"},
				Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "editor"}},
			}))

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dspa)}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, req.NamespacedName, dspa))
			condition := apimeta.FindStatusCondition(dspa.Status.Conditions, config.CrReady)
			require.NotNil(t, condition)
			assert.Equal(t, config.UnsupportedVersion, condition.Reason)
			assert.Nil(t, apimeta.FindStatusCondition(dspa.Status.Conditions, mlmdWriteGrantSeeded))
			assert.Nil(t, dspa.Status.MLMDUpgrade)
			assert.NotContains(t, dspa.Finalizers, finalizerName)
			grant := client.ObjectKey{Namespace: dspa.Namespace, Name: "ds-pipeline-api-write-" + dspa.Name}
			assert.True(t, apierrs.IsNotFound(r.Get(ctx, grant, &rbacv1.Role{})))
			assert.True(t, apierrs.IsNotFound(r.Get(ctx, grant, &rbacv1.RoleBinding{})))
		})
	}
}

func TestUnsupportedDSPAPreservesActiveMLMDCutover(t *testing.T) {
	for _, tc := range []struct {
		name       string
		phase      dspav1.MLMDUpgradePhase
		step       string
		postwrite  *dspav1.MLMDPostwriteCheckpoint
		wantStep   string
		wantReason string
	}{
		{
			name: "reversible drain can enter restoration", phase: dspav1.MLMDUpgradeDraining,
			step: mlmdRouteDrain, wantStep: mlmdRestoreDrain, wantReason: "DeferredByLabel",
		},
		{
			name: "authorized attempt retains its recovery hold", phase: dspav1.MLMDUpgradeMigrating,
			step: mlmdMigrating, wantStep: mlmdMigrating, wantReason: "CutoverRecoveryRequired",
			postwrite: &dspav1.MLMDPostwriteCheckpoint{AuthorizedAt: metav1.Now(), Generation: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r := NewFakeController()
			dspa, _ := legacyMLMDTestDSPA()
			dspa.Spec.DSPVersion = "unsupported"
			dspa.Generation = 2
			dspa.Labels = map[string]string{mlmdDeferLabel: "true"}
			dspa.Finalizers = []string{finalizerName}
			dspa.Status.MLMDUpgrade = &dspav1.MLMDUpgradeStatus{
				Phase: tc.phase, MaintenanceActive: true,
				Attempt: &dspav1.MLMDUpgradeAttempt{
					DSPAUID: string(dspa.UID), Step: tc.step, Drain: &dspav1.MLMDDrainCheckpoint{},
					SourceAPI: &dspav1.MLMDUpgradeDeployment{}, Scheduler: &dspav1.MLMDUpgradeDeployment{},
					Postwrite: tc.postwrite,
				},
			}
			require.NoError(t, r.Create(ctx, dspa))
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dspa)}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, req.NamespacedName, dspa))
			status := dspa.Status.MLMDUpgrade
			require.NotNil(t, status.Attempt)
			assert.Equal(t, tc.wantReason, status.Reason)
			assert.Equal(t, tc.wantStep, status.Attempt.Step)
			assert.True(t, status.MaintenanceActive)
			assert.Equal(t, tc.postwrite != nil, status.Attempt.Postwrite != nil)
			assert.Contains(t, dspa.Finalizers, finalizerName)
		})
	}
}

func prepareMLMDProfile(t *testing.T, r *DSPAReconciler, api *appsv1.Deployment) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "mlmd-upgrade-dspa-uid", Namespace: "operator"},
		Data: map[string]string{
			"sourceImage":       api.Spec.Template.Spec.Containers[0].Image,
			"sourceImageDigest": "sha256:" + strings.Repeat("b", 64),
			"targetImage":       "registry.example.test/kfp@sha256:" + strings.Repeat("a", 64),
			"mlmdAddress":       "ds-pipeline-metadata-grpc-legacy.test.svc.cluster.local:8080", "preflightSecret": "mysql-readonly",
			"availableBytes": "10000000", "mlmdDatabaseBytes": "100000",
		},
	}))
	require.NoError(t, r.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mysql-readonly", Namespace: "operator"},
		Data:       map[string][]byte{"mysql-dsn": []byte("reader:password@tcp(mysql.example.test:3306)/pipelines?tls=true")},
	}))

}

func prepareMLMDLegacyOperands(t *testing.T, r *DSPAReconciler, dspa *dspav1.DataSciencePipelinesApplication, api *appsv1.Deployment) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, api))
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "legacy-api-rs", Namespace: dspa.Namespace, UID: "rs-uid", Labels: api.Spec.Selector.MatchLabels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(api, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	require.NoError(t, r.Create(ctx, rs))
	require.NoError(t, r.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "legacy-api-pod", Namespace: dspa.Namespace, Labels: api.Spec.Selector.MatchLabels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: mlmdAPIContainer, Ready: true, ImageID: "registry.example.test/kfp@sha256:" + strings.Repeat("b", 64),
		}}},
	}))
	md := metav1.ObjectMeta{
		Name: "ds-pipeline-metadata-grpc-legacy", Namespace: dspa.Namespace,
		OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
	}
	require.NoError(t, r.Create(ctx, &corev1.Service{
		ObjectMeta: *md.DeepCopy(),
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "legacy-mlmd"},
			Ports:    []corev1.ServicePort{{Name: "grpc-api", Port: 8080}},
		},
	}))
	require.NoError(t, r.Create(ctx, &appsv1.Deployment{
		ObjectMeta: md,
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "legacy-mlmd"}}},
		},
	}))
	require.NoError(t, r.Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: scheduledWorkflowDefaultResourceNamePrefix + dspa.Name, Namespace: dspa.Namespace, UID: "scheduler-uid",
			OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
		},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(0))},
	}))
}

func TestMLMDPreflightCommitsAndAdoptsOneJob(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, dspa))
	prepareMLMDProfile(t, r, api)
	prepareMLMDLegacyOperands(t, r, dspa, api)

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dspa)}
	step := func() {
		t.Helper()
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, req.NamespacedName, dspa))
	}
	jobs := &batchv1.JobList{}
	step()
	require.NotNil(t, dspa.Status.MLMDUpgrade.Attempt)
	require.NotNil(t, dspa.Status.MLMDUpgrade.Attempt.Scheduler)
	assert.Equal(t, int32(0), dspa.Status.MLMDUpgrade.Attempt.Scheduler.Replicas)
	jobName := dspa.Status.MLMDUpgrade.Attempt.Job.Name
	require.NoError(t, r.List(ctx, jobs))
	assert.Empty(t, jobs.Items, "preflight identity must be committed before creating a Job")
	step()
	require.NoError(t, r.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)
	job := &jobs.Items[0]
	assert.Equal(t, jobName, job.Name)
	assert.NotContains(t, strings.Join(job.Spec.Template.Spec.Containers[0].Args, " "), "password")
	assert.False(t, ptr.Deref(job.Spec.Template.Spec.AutomountServiceAccountToken, true))
	job.UID = types.UID("preflight-job-uid")
	require.NoError(t, r.Update(ctx, job))
	step()
	assert.Equal(t, string(job.UID), dspa.Status.MLMDUpgrade.Attempt.Job.UID)
	require.NoError(t, r.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)

	finishMLMDTestJob(t, r, job, `{"version":1,"status":"validated","schema":"migrationRequired"}`)
	step()
	assert.Equal(t, "DrainBoundaryUnqualified", dspa.Status.MLMDUpgrade.Reason)
	assert.False(t, dspa.Status.MLMDUpgrade.MaintenanceActive)
	assert.Equal(t, jobName, dspa.Status.MLMDUpgrade.Attempt.Job.Name)
}

func TestMLMDPreflightRequiresVerifiedMySQLTLS(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	for _, mode := range []struct {
		name, step string
	}{
		{name: "classify", step: mlmdClassifyStep},
		{name: "legacy source", step: mlmdPreflightStep},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := t.Context()
			r := NewFakeController()
			dspa, api := legacyMLMDTestDSPA()
			dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
			require.NoError(t, r.Create(ctx, dspa))
			prepareMLMDProfile(t, r, api)
			if mode.step == mlmdPreflightStep {
				prepareMLMDLegacyOperands(t, r, dspa, api)
			}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dspa)}
			reconcile := func() {
				t.Helper()
				_, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				require.NoError(t, r.Get(ctx, req.NamespacedName, dspa))
			}
			secret := &corev1.Secret{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "operator", Name: "mysql-readonly"}, secret))
			const datasource = "reader:preflight-fixture-password@tcp(mysql.example.test:3306)/pipelines"
			for _, options := range []string{"", "?tls=false", "?tls=preferred", "?tls=skip-verify", "?tls=true&allowFallbackToPlaintext=true"} {
				secret.Data["mysql-dsn"] = []byte(datasource + options)
				require.NoError(t, r.Update(ctx, secret))
				reconcile()
				status := dspa.Status.MLMDUpgrade
				require.NotNil(t, status)
				assert.Equal(t, dspav1.MLMDUpgradePreflightBlocked, status.Phase, "%q", options)
				assert.Equal(t, "PreflightTLSRequired", status.Reason, "%q", options)
				assert.NotContains(t, status.Message, "preflight-fixture-password")
				assert.Nil(t, status.Attempt, "%q", options)
			}
			jobs := &batchv1.JobList{}
			require.NoError(t, r.List(ctx, jobs, client.InNamespace("operator")))
			require.Empty(t, jobs.Items)

			secret.Data["mysql-dsn"] = []byte(datasource + "?tls=true")
			secret.Data["ca.crt"] = []byte("test-mysql-ca")
			require.NoError(t, r.Update(ctx, secret))
			reconcile()
			attempt := dspa.Status.MLMDUpgrade.Attempt
			require.NotNil(t, attempt)
			require.Equal(t, mode.step, attempt.Step)
			reconcile()
			job := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "operator", Name: attempt.Job.Name}, job))
			pod := job.Spec.Template.Spec
			assert.Contains(t, pod.Containers[0].Env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/credentials/ca.crt"})
			require.NotNil(t, pod.Volumes[0].Secret)
			assert.Contains(t, pod.Volumes[0].Secret.Items, corev1.KeyToPath{Key: "ca.crt", Path: "ca.crt"})
		})
	}
}

func TestMLMDLegacyPreflightRequiresManagedRuntime(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	for _, tc := range []struct {
		name              string
		missingScheduler  bool
		deployScheduler   bool
		deployPersistence bool
		reason, message   string
	}{
		{name: "missing source scheduler", missingScheduler: true, deployScheduler: true, deployPersistence: true,
			reason: mlmdSchedulerDeploymentRequired, message: "requires an existing scheduler Deployment"},
		{name: "target scheduler disabled", deployPersistence: true,
			reason: mlmdSchedulerDeploymentRequired, message: "requires scheduledWorkflow.deploy to be enabled"},
		{name: "target persistence disabled", deployScheduler: true,
			reason: mlmdPersistenceDeploymentRequired, message: "requires persistenceAgent.deploy to be enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r := NewFakeController()
			dspa, api := legacyMLMDTestDSPA()
			dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
			dspa.Spec.ScheduledWorkflow = &dspav1.ScheduledWorkflow{Deploy: tc.deployScheduler}
			dspa.Spec.PersistenceAgent = &dspav1.PersistenceAgent{Deploy: tc.deployPersistence}
			require.NoError(t, r.Create(ctx, dspa))
			prepareMLMDProfile(t, r, api)
			prepareMLMDLegacyOperands(t, r, dspa, api)
			key := client.ObjectKey{Namespace: dspa.Namespace, Name: scheduledWorkflowDefaultResourceNamePrefix + dspa.Name}
			scheduler := &appsv1.Deployment{}
			require.NoError(t, r.Get(ctx, key, scheduler))
			if tc.missingScheduler {
				require.NoError(t, r.Delete(ctx, scheduler))
			}

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dspa)}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, req.NamespacedName, dspa))
			status := dspa.Status.MLMDUpgrade
			assert.Equal(t, dspav1.MLMDUpgradePreflightBlocked, status.Phase)
			assert.Equal(t, tc.reason, status.Reason)
			assert.Contains(t, status.Message, tc.message)
			assert.True(t, status.LegacyAPIServing)
			assert.Nil(t, status.Attempt)

			if tc.missingScheduler {
				scheduler.ResourceVersion = ""
				require.NoError(t, r.Create(ctx, scheduler))
			} else {
				dspa.Spec.ScheduledWorkflow.Deploy = true
				dspa.Spec.PersistenceAgent.Deploy = true
				require.NoError(t, r.Update(ctx, dspa))
			}
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, req.NamespacedName, dspa))
			attempt := dspa.Status.MLMDUpgrade.Attempt
			require.NotNil(t, attempt)
			require.NotNil(t, attempt.Scheduler)
			assert.Equal(t, mlmdPreflightStep, attempt.Step)
			assert.Equal(t, int32(0), attempt.Scheduler.Replicas)
		})
	}
}

func finishMLMDTestJob(t *testing.T, r *DSPAReconciler, job *batchv1.Job, result string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: job.Name + "-pod", Namespace: job.Namespace,
			Labels: map[string]string{batchv1.ControllerUidLabel: string(job.UID)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: ptr.To(true),
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "preflight",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Message: result,
				}},
			}},
		},
	}))
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, r.Status().Update(ctx, job))
}

func TestMLMDPreflightCheckpointRejectsConcurrentDeferLabel(t *testing.T) {
	r := NewFakeController()
	dspa, _ := legacyMLMDTestDSPA()
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, dspa))
	stale := dspa.DeepCopy()
	dspa.Labels = map[string]string{mlmdDeferLabel: "true"}
	require.NoError(t, r.Update(ctx, dspa))
	err := r.commitMLMDStatus(ctx, stale, &dspav1.MLMDUpgradeStatus{Phase: dspav1.MLMDUpgradeQueued})
	assert.True(t, apierrs.IsConflict(err), "%v", err)
}

func TestMLMDUpgradeCompleteLeavesLegacyEvidenceIntact(t *testing.T) {
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
	api.Spec.Template.Spec.Containers[0].Env = nil
	dspa.Status.MLMDUpgrade = &dspav1.MLMDUpgradeStatus{
		Phase:   dspav1.MLMDUpgradeComplete,
		Attempt: &dspav1.MLMDUpgradeAttempt{DatabaseIdentity: mlmdDatabaseIdentity(dspa)},
	}
	require.NoError(t, r.Create(t.Context(), api))
	_, held, err := r.reconcileMLMDUpgrade(t.Context(), dspa)
	require.NoError(t, err)
	assert.False(t, held)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(api), api))
}

func TestMLMDMissingAPIRequiresSchemaEvidence(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	for _, tc := range []struct {
		name, schema, reason string
		held                 bool
	}{
		{"native database releases a historical hold", "native", "NativeSchemaConfirmed", false},
		{"legacy database with missing operands stays held", "migrationRequired", "SourceIdentityUnknown", true},
		{"partially migrated database stays held", "cleanupPending", "SourceIdentityUnknown", true},
		{"empty database cannot replace an existing installation", "fresh", "SourceIdentityUnknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewFakeController()
			dspa, api := legacyMLMDTestDSPA()
			dspa.Status.Components.APIServer.Url = "https://legacy.example.test"
			dspa.Spec.ScheduledWorkflow = &dspav1.ScheduledWorkflow{Deploy: false}
			dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
			ctx := t.Context()
			require.NoError(t, r.Create(ctx, dspa))
			key := client.ObjectKeyFromObject(dspa)
			step := func() bool {
				t.Helper()
				_, held, err := r.reconcileMLMDUpgrade(ctx, dspa)
				require.NoError(t, err)
				require.NoError(t, r.Get(ctx, key, dspa))
				return held
			}
			require.True(t, step(), "a previously serving DSPA with no API Deployment is ambiguous")
			require.Equal(t, "PreflightProfileUnavailable", dspa.Status.MLMDUpgrade.Reason)
			prepareMLMDProfile(t, r, api)
			require.True(t, step())
			require.Equal(t, mlmdClassifyStep, dspa.Status.MLMDUpgrade.Attempt.Step)
			require.True(t, step())
			job := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "operator", Name: dspa.Status.MLMDUpgrade.Attempt.Job.Name}, job))
			container := job.Spec.Template.Spec.Containers[0]
			assert.Contains(t, container.Args, "--source-only")
			assert.NotContains(t, strings.Join(container.Args, " "), "--mlmd-address")
			assert.Contains(t, container.Env, corev1.EnvVar{Name: "KFP_MLMD_ADDRESS", Value: ""})
			job.UID = "classify-job-uid"
			require.NoError(t, r.Update(ctx, job))
			finishMLMDTestJob(t, r, job, `{"version":1,"status":"classified","schema":"`+tc.schema+`"}`)
			require.True(t, step())
			assert.Equal(t, tc.reason, dspa.Status.MLMDUpgrade.Reason)
			assert.Equal(t, tc.held, step())
		})
	}
}

func TestMLMDCompletedStatusCannotAuthorizeDifferentDatabase(t *testing.T) {
	r := NewFakeController()
	dspa, _ := legacyMLMDTestDSPA()
	dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
	dspa.Status.MLMDUpgrade = &dspav1.MLMDUpgradeStatus{
		Phase:   dspav1.MLMDUpgradeComplete,
		Attempt: &dspav1.MLMDUpgradeAttempt{DatabaseIdentity: mlmdDatabaseIdentity(dspa)},
	}
	dspa.Spec.Database.ExternalDB.DBName = "different-schema"
	require.NoError(t, r.Create(t.Context(), dspa))
	_, held, err := r.reconcileMLMDUpgrade(t.Context(), dspa)
	require.NoError(t, err)
	assert.True(t, held)
}

func TestMLMDFreshPreflightRecoversAfterProfileCorrectionAndJobExpiry(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, dspa))
	prepareMLMDProfile(t, r, api)
	secret := &corev1.Secret{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "operator", Name: "mysql-readonly"}, secret))
	validDSN := secret.Data["mysql-dsn"]
	secret.Data["mysql-dsn"] = []byte("invalid DSN")
	require.NoError(t, r.Update(ctx, secret))

	step := func() bool {
		t.Helper()
		_, held, err := r.reconcileMLMDUpgrade(ctx, dspa)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
		return held
	}
	require.True(t, step())
	require.Equal(t, "PreflightProfileUnavailable", dspa.Status.MLMDUpgrade.Reason)
	require.Nil(t, dspa.Status.MLMDUpgrade.Attempt)
	require.True(t, dspa.Status.MLMDUpgrade.FreshCandidate)

	secret.Data["mysql-dsn"] = validDSN
	require.NoError(t, r.Update(ctx, secret))
	startJob := func(uid types.UID) *batchv1.Job {
		t.Helper()
		require.True(t, step())
		attempt := dspa.Status.MLMDUpgrade.Attempt
		require.NotNil(t, attempt)
		require.Equal(t, mlmdClassifyStep, attempt.Step)
		require.True(t, step())
		job := &batchv1.Job{}
		require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: "operator", Name: attempt.Job.Name}, job))
		job.UID = uid
		require.NoError(t, r.Update(ctx, job))
		require.True(t, step())
		require.Equal(t, string(uid), dspa.Status.MLMDUpgrade.Attempt.Job.UID)
		return job
	}
	expiredJob := startJob("expired-classify-job")
	require.NoError(t, r.Delete(ctx, expiredJob))
	require.True(t, step())
	require.Nil(t, dspa.Status.MLMDUpgrade.Attempt)
	require.True(t, dspa.Status.MLMDUpgrade.FreshCandidate)

	job := startJob("replacement-classify-job")
	require.NotEqual(t, expiredJob.Name, job.Name)
	finishMLMDTestJob(t, r, job, `{"version":1,"status":"classified","schema":"fresh"}`)
	require.True(t, step())
	assert.Equal(t, "FreshSchemaConfirmed", dspa.Status.MLMDUpgrade.Reason)
	assert.False(t, dspa.Status.MLMDUpgrade.FreshCandidate)
	assert.False(t, step())
}

func TestMLMDFreshPreflightEligibilityRequiresPositiveEvidence(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	for _, tc := range []struct {
		name             string
		attempt          *dspav1.MLMDUpgradeAttempt
		currentCandidate bool
		previouslyServed bool
		want             bool
	}{
		{name: "old status without an attempt stays ineligible"},
		{
			name:    "positive evidence from an older attempt is preserved",
			attempt: &dspav1.MLMDUpgradeAttempt{DSPAUID: "dspa-uid", Step: mlmdClassifyStep, FreshCandidate: true},
			want:    true,
		},
		{
			name:             "prior serving overrides both freshness markers",
			attempt:          &dspav1.MLMDUpgradeAttempt{DSPAUID: "dspa-uid", Step: mlmdClassifyStep, FreshCandidate: true},
			currentCandidate: true,
			previouslyServed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewFakeController()
			dspa, _ := legacyMLMDTestDSPA()
			dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
			dspa.Status.MLMDUpgrade = &dspav1.MLMDUpgradeStatus{
				Phase:          dspav1.MLMDUpgradePreflightBlocked,
				Attempt:        tc.attempt,
				FreshCandidate: tc.currentCandidate,
			}
			if tc.previouslyServed {
				dspa.Status.Components.APIServer.Url = "https://legacy.example.test"
			}
			ctx := t.Context()
			require.NoError(t, r.Create(ctx, dspa))
			_, held, err := r.reconcileMLMDUpgrade(ctx, dspa)
			require.NoError(t, err)
			require.True(t, held)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
			assert.Nil(t, dspa.Status.MLMDUpgrade.Attempt)
			assert.Equal(t, tc.want, dspa.Status.MLMDUpgrade.FreshCandidate)
		})
	}
}

func TestMLMDPreflightRejectsMismatchedRuntimeIdentity(t *testing.T) {
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	dspa.Spec.Database = &dspav1.Database{ExternalDB: &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}}
	prepareMLMDLegacyOperands(t, r, dspa, api)
	sourceImage := api.Spec.Template.Spec.Containers[0].Image
	sourceAddress := "ds-pipeline-metadata-grpc-legacy.test.svc.cluster.local:8080"
	verified, err := r.verifyMLMDSource(t.Context(), dspa, api, sourceImage, "sha256:"+strings.Repeat("c", 64), sourceAddress)
	require.NoError(t, err)
	assert.Empty(t, verified, "a mutable source tag cannot substitute for the running image digest")
	verified, err = r.verifyMLMDSource(t.Context(), dspa, api, sourceImage, "sha256:"+strings.Repeat("b", 64), "another-mlmd.test.svc.cluster.local:8080")
	require.NoError(t, err)
	assert.Empty(t, verified, "an MLMD endpoint from another installation cannot authorize preflight")
}
