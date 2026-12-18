//go:build test_all || test_functional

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
	"testing"

	"github.com/go-logr/logr"
	aipipelinesv1alpha1 "github.com/opendatahub-io/data-science-pipelines-operator/api/aipipelines/v1alpha1"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	argoassets "github.com/opendatahub-io/data-science-pipelines-operator/config/argo"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/testutil"
	"github.com/opendatahub-io/odh-platform-utilities/api/common"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestOperatorRBACReconciliation(t *testing.T) {
	fixture := newOperatorRBACFixture(t)

	t.Run("project user manages a DSPA with a shared webhook", fixture.reconcileProjectDSPA)
	t.Run("operator manages Argo ClusterRoles", fixture.reconcileArgoClusterRoles)
	t.Run("operator cannot create a DSPA", fixture.denyDSPACreation)
	t.Run("operator cannot patch a DSPA", fixture.denyDSPAPatch)
	t.Run("operator cannot read or patch DSPA status", fixture.denyDSPAStatusAccess)
	t.Run("operator cannot patch a Secret", fixture.denySecretPatch)
	t.Run("operator cannot update an unrelated ClusterRole", fixture.denyUnrelatedClusterRoleUpdate)
}

func (f operatorRBACFixture) reconcileProjectDSPA(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, f.admin.Create(ctx, testutil.CreateTestDSPODeployment(rbacOperatorNamespace)))
	dspa := newRBACProjectDSPA()
	require.NoError(t, f.project.Create(ctx, dspa))

	key := client.ObjectKeyFromObject(dspa)
	request := ctrl.Request{NamespacedName: key}
	reconciler := &DSPAReconciler{
		Client: rbacDeploymentReader{Client: f.manager}, APIReader: f.manager,
		Scheme: f.scheme, Log: logr.Discard(), TemplatesPath: "../config/internal/",
	}
	_, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)

	require.NoError(t, f.project.Get(ctx, key, dspa))
	require.Contains(t, dspa.Finalizers, finalizerName)
	require.NotEmpty(t, dspa.Status.Conditions, "DSPO should persist DSPA status")

	webhookRoleKey := client.ObjectKey{Name: k8sWebhookName}
	require.NoError(t, f.manager.Get(ctx, webhookRoleKey, &rbacv1.ClusterRole{}), "DSPA conditions: %v", dspa.Status.Conditions)

	// The webhook Deployment has no pods in envtest, so the first reconcile
	// stopped at the webhook readiness gate. Mark it Available to drive the
	// component reconcilers under the narrowed RBAC.
	webhookDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: k8sWebhookName, Namespace: rbacOperatorNamespace}}
	require.NoError(t, f.admin.Get(ctx, client.ObjectKeyFromObject(webhookDeployment), webhookDeployment))
	webhookDeployment.Status.Conditions = []appsv1.DeploymentCondition{{
		Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "envtest",
	}}
	require.NoError(t, f.admin.Status().Update(ctx, webhookDeployment))

	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)

	for _, deploymentName := range []string{
		"ds-pipeline-" + dspa.Name,
		"ds-pipeline-persistenceagent-" + dspa.Name,
		"ds-pipeline-scheduledworkflow-" + dspa.Name,
		"ds-pipeline-workflow-controller-" + dspa.Name,
		"mariadb-" + dspa.Name,
		"minio-" + dspa.Name,
	} {
		require.NoError(t,
			f.manager.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: deploymentName}, &appsv1.Deployment{}),
			"DSPO should deploy %s under the narrowed RBAC", deploymentName)
	}

	for _, pvcName := range []string{"mariadb-" + dspa.Name, "minio-" + dspa.Name} {
		require.NoError(t,
			f.manager.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: pvcName}, &corev1.PersistentVolumeClaim{}),
			"DSPO should create PVC %s under the narrowed RBAC", pvcName)
	}

	require.NoError(t, f.project.Delete(ctx, dspa))
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(f.project.Get(ctx, key, dspa)), "DSPO should remove the finalizer")
	require.True(t, apierrors.IsNotFound(f.manager.Get(ctx, webhookRoleKey, &rbacv1.ClusterRole{})), "DSPO should remove the webhook ClusterRole")
}

func newRBACProjectDSPA() *dspav1.DataSciencePipelinesApplication {
	dspa := testutil.CreateTestDSPA()
	dspa.Namespace = rbacProjectNamespace
	dspa.Spec.APIServer.Image = "apiserver:test"
	dspa.Spec.APIServer.ManagedPipelines = &dspav1.ManagedPipelinesSpec{Enabled: testutil.BoolPtr(false)}
	dspa.Spec.Database.DisableHealthCheck = true
	dspa.Spec.Database.MariaDB.Image = "mariadb:test"
	dspa.Spec.Database.MariaDB.PVCSize = resource.MustParse("1Gi")
	dspa.Spec.ObjectStorage.DisableHealthCheck = true
	dspa.Spec.ObjectStorage.Minio.Deploy = true
	dspa.Spec.ObjectStorage.Minio.PVCSize = resource.MustParse("1Gi")
	return dspa
}

func (f operatorRBACFixture) denyDSPACreation(t *testing.T) {
	dspa := newRBACProjectDSPA()
	dspa.Name = "operator-create-probe"
	err := f.manager.Create(t.Context(), dspa, client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err), "DSPO must be denied DSPA creation, got %v", err)
}

func (f operatorRBACFixture) denyDSPAPatch(t *testing.T) {
	ctx := t.Context()
	dspa := newRBACProjectDSPA()
	dspa.Name = "operator-patch-probe"
	require.NoError(t, f.admin.Create(ctx, dspa))
	t.Cleanup(func() { require.NoError(t, f.admin.Delete(context.Background(), dspa)) })

	before := dspa.DeepCopy()
	dspa.Spec.APIServer.Deploy = false
	err := f.manager.Patch(ctx, dspa, client.MergeFrom(before), client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err), "DSPO must be denied DSPA patching, got %v", err)
}

func (f operatorRBACFixture) denyDSPAStatusAccess(t *testing.T) {
	ctx := t.Context()
	dspa := newRBACProjectDSPA()
	dspa.Name = "operator-status-probe"
	require.NoError(t, f.admin.Create(ctx, dspa))
	t.Cleanup(func() { require.NoError(t, f.admin.Delete(context.Background(), dspa)) })

	err := f.manager.SubResource("status").Get(ctx, dspa, dspa)
	require.True(t, apierrors.IsForbidden(err), "DSPO must be denied DSPA status read, got %v", err)

	before := dspa.DeepCopy()
	dspa.Status.Conditions = []metav1.Condition{{Type: "rbac-probe", Status: metav1.ConditionTrue, Reason: "rbac-probe", LastTransitionTime: metav1.Now()}}
	err = f.manager.SubResource("status").Patch(ctx, dspa, client.MergeFrom(before), client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err), "DSPO must be denied DSPA status patching, got %v", err)
}

func (f operatorRBACFixture) denySecretPatch(t *testing.T) {
	ctx := t.Context()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "operator-secret-patch-probe", Namespace: rbacProjectNamespace}}
	require.NoError(t, f.admin.Create(ctx, secret))
	t.Cleanup(func() { require.NoError(t, f.admin.Delete(context.Background(), secret)) })

	before := secret.DeepCopy()
	secret.Labels = map[string]string{"rbac-test": "patched"}
	err := f.manager.Patch(ctx, secret, client.MergeFrom(before), client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err), "DSPO must be denied Secret patching, got %v", err)
}

func (f operatorRBACFixture) denyUnrelatedClusterRoleUpdate(t *testing.T) {
	ctx := t.Context()
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-test-role"}}
	require.NoError(t, f.admin.Create(ctx, role))
	t.Cleanup(func() { require.NoError(t, f.admin.Delete(context.Background(), role)) })

	role.Labels = map[string]string{"rbac-test": "updated"}
	err := f.manager.Update(ctx, role, client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err), "DSPO must be denied an unrelated ClusterRole update, got %v", err)
}

func (f operatorRBACFixture) reconcileArgoClusterRoles(t *testing.T) {
	ctx := t.Context()
	module := &aipipelinesv1alpha1.AIPipelines{ObjectMeta: metav1.ObjectMeta{Name: aipipelinesv1alpha1.AIPipelinesInstanceName}}
	require.NoError(t, f.admin.Create(ctx, module))
	key := client.ObjectKeyFromObject(module)
	request := ctrl.Request{NamespacedName: key}
	reconciler := &AIPipelinesArgoReconciler{Client: f.manager, APIReader: f.manager, Scheme: f.scheme, Log: logr.Discard(), Namespace: rbacOperatorNamespace}

	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.True(t, result.Requeue, "Argo reconciliation adds a finalizer before creating assets")
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)

	assets, err := argoassets.Objects(rbacOperatorNamespace)
	require.NoError(t, err)
	var roleKeys []client.ObjectKey
	for _, asset := range assets {
		if asset.GetKind() != "ClusterRole" {
			continue
		}
		roleKey := client.ObjectKeyFromObject(asset)
		roleKeys = append(roleKeys, roleKey)
		var role rbacv1.ClusterRole
		require.NoError(t, f.manager.Get(ctx, roleKey, &role))
		require.Equal(t, "true", role.Annotations[argoManagedAnnotation])
		delete(role.Annotations, argoManagedAnnotation)
		require.NoError(t, f.admin.Update(ctx, &role))
	}
	require.NotEmpty(t, roleKeys)

	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	for _, roleKey := range roleKeys {
		var role rbacv1.ClusterRole
		require.NoError(t, f.manager.Get(ctx, roleKey, &role))
		require.Equal(t, "true", role.Annotations[argoManagedAnnotation], "DSPO should repair drift on %s", roleKey.Name)
	}

	require.NoError(t, f.admin.Get(ctx, key, module))
	module.Spec.ArgoWorkflowsControllers = &aipipelinesv1alpha1.ArgoWorkflowsControllersSpec{ManagementState: common.Removed}
	require.NoError(t, f.admin.Update(ctx, module))
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	for _, roleKey := range roleKeys {
		require.True(t, apierrors.IsNotFound(f.manager.Get(ctx, roleKey, &rbacv1.ClusterRole{})), "DSPO should remove %s", roleKey.Name)
	}
}
