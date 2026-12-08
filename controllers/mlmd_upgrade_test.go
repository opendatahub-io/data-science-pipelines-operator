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
	apierrs "k8s.io/apimachinery/pkg/api/errors"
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
