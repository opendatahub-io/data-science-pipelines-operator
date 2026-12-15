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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMLMDManagedPreparationCreatesProfileAndPreservesManualProfile(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	ctx := t.Context()
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	reason, _, err := r.reconcileManagedMLMDPreparation(ctx, "operator", dspa, api)
	require.NoError(t, err)
	require.Equal(t, "PreflightImagesUnavailable", reason)
	profile, err := r.getMLMDPreparation(ctx, "operator", dspa)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.True(t, managedMLMDPreparationFor(profile, dspa))
	require.Equal(t, "mlmd-preflight-"+string(dspa.UID), profile.Data["preflightSecret"])
	version := profile.ResourceVersion

	reason, _, err = r.reconcileManagedMLMDPreparation(ctx, "operator", dspa, api)
	require.NoError(t, err)
	require.Equal(t, "PreflightImagesUnavailable", reason)
	profile, err = r.getMLMDPreparation(ctx, "operator", dspa)
	require.NoError(t, err)
	require.Equal(t, version, profile.ResourceVersion)

	delete(profile.Annotations, managedMLMDPreparation)
	profile.Data["sourceImage"] = "operator-supplied"
	require.NoError(t, r.Update(ctx, profile))
	reason, _, err = r.reconcileManagedMLMDPreparation(ctx, "operator", dspa, api)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.NoError(t, r.deleteManagedMLMDPreparation(ctx, dspa))
	profile, err = r.getMLMDPreparation(ctx, "operator", dspa)
	require.NoError(t, err)
	require.Equal(t, "operator-supplied", profile.Data["sourceImage"])
}

func TestMLMDManagedPreparationUsesRunningDigest(t *testing.T) {
	ctx := t.Context()
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	digest := "sha256:" + strings.Repeat("a", 64)
	databaseRef := "registry.example.test/mariadb@" + digest
	target := "registry.example.test/target@sha256:" + strings.Repeat("b", 64)
	database := api.DeepCopy()
	database.Name, database.UID = "mariadb-"+dspa.Name, "db-uid"
	database.Spec.Template.Spec.Containers = []corev1.Container{{Name: "mariadb", Image: databaseRef}}
	database.Spec.Selector.MatchLabels = map[string]string{"app": "database"}
	require.NoError(t, r.Create(ctx, database))
	for _, deployment := range []*appsv1.Deployment{api, database} {
		meta := metav1.ObjectMeta{Name: deployment.Name + "-replica", Namespace: dspa.Namespace, Labels: deployment.Spec.Selector.MatchLabels}
		replica := &appsv1.ReplicaSet{ObjectMeta: meta}
		replica.UID = deployment.UID + "-replica"
		replica.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))}
		require.NoError(t, r.Create(ctx, replica))
		pod := &corev1.Pod{ObjectMeta: meta, Spec: corev1.PodSpec{Containers: deployment.Spec.Template.Spec.Containers}}
		pod.UID = replica.UID + "-pod"
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(replica, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: pod.Spec.Containers[0].Name, ImageID: "docker-pullable://registry.example.test/image@" + digest, Ready: true}}
		status := pod.Status
		require.NoError(t, r.Create(ctx, pod))
		pod.Status = status
		require.NoError(t, r.Status().Update(ctx, pod))
	}
	data, err := r.discoverMLMDPreparationImages(ctx, dspa, api, target)
	require.NoError(t, err)
	require.Equal(t, databaseRef, data["managedDatabaseImage"])
	require.Empty(t, data["managedDatabaseRuntimeDigests"])
	require.Equal(t, digest, data["sourceImageDigest"])
	require.Equal(t, target, data["targetImage"])
	require.Equal(t, "ds-pipeline-metadata-grpc-legacy.test.svc.cluster.local:8080", data["mlmdAddress"])
}

func TestMLMDManagedCapacityUsesActualMountAndDedicatedCredentials(t *testing.T) {
	expected := DBConnection{Host: "mariadb-test.test.svc.cluster.local", Port: "3306", DBName: "pipelines"}
	dsn := []byte("reader:fake@tcp(mariadb-test.test.svc.cluster.local:3306)/pipelines?tls=true")
	_, err := mlmdCapacityDSN(dsn, expected, "test", "writer")
	require.NoError(t, err)
	_, err = mlmdCapacityDSN(dsn, expected, "test", "reader")
	require.Error(t, err)
	_, err = mlmdCapacityDSN(append(append([]byte{}, dsn...), []byte("&sql_mode=example")...), expected, "test")
	require.Error(t, err)

	available, err := parseMLMDAvailableBytes("Filesystem 1-blocks Used Available Capacity Mounted on\n/dev/volume 1000 300 700 30% /var/lib/mysql\n")
	require.NoError(t, err)
	require.Equal(t, uint64(700), available)
	_, err = parseMLMDAvailableBytes("Filesystem 1-blocks Used Available Capacity Mounted on\noverlay 1000 300 700 30% /\n")
	require.Error(t, err)
}

func TestMLMDManagedPreflightAccountUsesOnlyScopedGrants(t *testing.T) {
	user := "dspo_mlmd_" + strings.Repeat("a", 20)
	password := strings.Repeat("A", 32)
	sql, err := mlmdReadOnlyAccountSQL(user, password, "kfp_test", "mlmd%test")
	require.NoError(t, err)
	require.Contains(t, sql, "CREATE USER IF NOT EXISTS '"+user+"'@'%'")
	require.Contains(t, sql, "REQUIRE SSL")
	require.Contains(t, sql, "GRANT PROCESS ON *.*")
	require.Contains(t, sql, "GRANT SELECT ON `kfp\\_test`.*")
	require.Contains(t, sql, "GRANT SELECT ON `mlmd\\%test`.*")
	require.NotContains(t, sql, "GRANT ALL")
	require.NotContains(t, sql, "WITH GRANT OPTION")
	_, err = mlmdReadOnlyAccountSQL(user, password, "kfp`.*; --", "mlmd")
	require.Error(t, err)
	_, err = mlmdReadOnlyAccountSQL("root", password, "kfp", "mlmd")
	require.Error(t, err)
}
