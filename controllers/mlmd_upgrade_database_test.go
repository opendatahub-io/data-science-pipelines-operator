//go:build test_all || test_unit

package controllers

import (
	"strings"
	"testing"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestMLMDManagedDatabaseUsesOwnedClaimAndRunningImage(t *testing.T) {
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	dspa.Spec.Database = &dspav1.Database{MariaDB: &dspav1.MariaDB{Deploy: true, DBName: "existing"}}
	ctx := t.Context()
	name := "mariadb-" + dspa.Name
	image := "registry.example.test/mariadb-1011@sha256:" + strings.Repeat("b", 64)
	selector := map[string]string{"app": name}
	meta := metav1.ObjectMeta{Name: name, Namespace: dspa.Namespace, OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)}}
	service := &corev1.Service{
		ObjectMeta: meta,
		Spec:       corev1.ServiceSpec{Selector: selector, Ports: []corev1.ServicePort{{Port: 3306}}},
	}
	service.UID = "db-service"
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: meta,
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "existing-volume"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	claim.UID = "db-claim"
	deployment := &appsv1.Deployment{
		ObjectMeta: meta,
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: selector}, Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "mariadb", Image: "registry.example.test/mariadb-105:released",
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(3306)},
					}},
				}},
				Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name},
				}}},
			}},
		},
		Status: appsv1.DeploymentStatus{
			AvailableReplicas: 1,
			Conditions:        []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		},
	}
	deployment.UID = "db-deployment"
	claimStatus, deploymentStatus := claim.Status, deployment.Status
	for _, object := range []client.Object{service, claim, deployment} {
		require.NoError(t, r.Create(ctx, object))
	}
	claim.Status, deployment.Status = claimStatus, deploymentStatus
	require.NoError(t, r.Status().Update(ctx, claim))
	require.NoError(t, r.Status().Update(ctx, deployment))
	_, reason, err := r.mlmdManagedDatabaseBinding(ctx, dspa, image)
	require.NoError(t, err)
	require.Equal(t, mlmdManagedDatabaseUpgradeRequired, reason)

	require.NoError(t, r.Create(ctx, dspa))
	require.NoError(t, r.Create(ctx, api))
	key := client.ObjectKeyFromObject(dspa)
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, key, dspa))
	require.NotNil(t, dspa.Status.MLMDUpgrade)
	require.Equal(t, mlmdManagedDatabaseUpgradeRequired, dspa.Status.MLMDUpgrade.Reason)
	require.Nil(t, dspa.Status.MLMDUpgrade.Attempt)

	deployment.Spec.Template.Spec.Containers[0].Image = image
	require.NoError(t, r.Update(ctx, deployment))
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "database-revision", Namespace: dspa.Namespace, UID: "db-revision", Labels: selector,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	require.NoError(t, r.Create(ctx, replicaSet))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "database-pod", Namespace: dspa.Namespace, Labels: selector,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
	}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "mariadb", Ready: true, ImageID: "sha256:" + strings.Repeat("a", 64)}}}}
	podStatus := pod.Status
	require.NoError(t, r.Create(ctx, pod))
	pod.Status = podStatus
	require.NoError(t, r.Status().Update(ctx, pod))
	_, reason, err = r.mlmdManagedDatabaseBinding(ctx, dspa, image)
	require.NoError(t, err)
	require.Equal(t, mlmdManagedDatabaseUnverified, reason, "a ready pod still running the old digest must not qualify")

	pod.Status.ContainerStatuses[0].ImageID = image
	require.NoError(t, r.Status().Update(ctx, pod))
	binding, reason, err := r.mlmdManagedDatabaseBinding(ctx, dspa, image)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.NotEmpty(t, binding)
	endpoint := mlmdDatabaseEndpoint(dspa)
	require.Equal(t, name+"."+dspa.Namespace+".svc.cluster.local", endpoint.Host)
	require.Equal(t, "existing", endpoint.DBName)

	attempt := &dspav1.MLMDUpgradeAttempt{ManagedDatabaseBinding: binding, ManagedDatabaseImage: image}
	matches, err := r.mlmdManagedDatabaseBindingMatches(ctx, dspa, attempt)
	require.NoError(t, err)
	require.True(t, matches)
	claim.Spec.VolumeName = "another-volume"
	require.NoError(t, r.Update(ctx, claim))
	matches, err = r.mlmdManagedDatabaseBindingMatches(ctx, dspa, attempt)
	require.NoError(t, err)
	require.False(t, matches)
}

func TestMLMDMariaDBPreflightCarriesMeasuredLegacyTableBytes(t *testing.T) {
	dspa, _ := legacyMLMDTestDSPA()
	attempt := &dspav1.MLMDUpgradeAttempt{Job: &dspav1.MLMDUpgradeJob{Name: "read-check"}}
	job := mlmdPreflightJob("operator", dspa, attempt, &mlmdPreflightProfile{legacyTasksBytes: 12345})
	require.Contains(t, job.Spec.Template.Spec.Containers[0].Args, "--legacy-tasks-bytes=12345")
}

func TestMLMDManagedRuntimeCredentialKeepsBootstrapCredential(t *testing.T) {
	r := NewFakeController()
	dspa, _ := legacyMLMDTestDSPA()
	bootstrap := &dspav1.SecretKeyValue{Name: "bootstrap", Key: "password"}
	runtime := &dspav1.SecretKeyValue{Name: "native", Key: "password"}
	dspa.Spec.Database = &dspav1.Database{MariaDB: &dspav1.MariaDB{
		Deploy: true, Username: "legacy", DBName: "existing", PasswordSecret: bootstrap,
	}}
	for _, credential := range []*dspav1.SecretKeyValue{bootstrap, runtime} {
		require.NoError(t, r.Create(t.Context(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: credential.Name, Namespace: dspa.Namespace},
			Data:       map[string][]byte{credential.Key: []byte(credential.Name + "-password")},
		}))
	}
	endpoint := mlmdDatabaseEndpoint(dspa)
	params := &DSPAParams{
		Name: dspa.Name, Namespace: dspa.Namespace, MariaDB: dspa.Spec.Database.MariaDB.DeepCopy(),
		MLMDRuntimeDB: &dspav1.ExternalDB{
			Host: endpoint.Host, Port: endpoint.Port, DBName: endpoint.DBName,
			Username: "native", PasswordSecret: runtime,
		},
	}
	require.NoError(t, params.SetupDBParams(t.Context(), dspa, r.Client, r.Log))
	require.Equal(t, "native", params.DBConnection.Username)
	require.Equal(t, "native-password", params.DBConnection.DecodedPassword)
	require.NotNil(t, params.managedDatabaseBootstrap)
	require.Equal(t, "legacy", params.managedDatabaseBootstrap.Username)
	require.Equal(t, "bootstrap-password", params.managedDatabaseBootstrap.DecodedPassword)
	require.False(t, params.UsingExternalDB(dspa))
}
