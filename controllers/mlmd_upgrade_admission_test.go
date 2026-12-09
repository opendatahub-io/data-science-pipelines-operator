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
	"os"
	"path/filepath"
	"testing"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

func TestMLMDAdmissionIsolatesDrainingProject(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	ctx := t.Context()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "config", "argo", "crds", "crd.workflows.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join("..", "config", "rbac", "role.yaml"))
	require.NoError(t, err)
	baseRole := &rbacv1.ClusterRole{}
	require.NoError(t, yaml.Unmarshal(data, baseRole))
	require.NoError(t, kube.Create(ctx, baseRole))
	manager := rbacv1.Subject{Kind: "ServiceAccount", Namespace: "operator", Name: "controller-manager"}
	require.NoError(t, kube.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "test-manager-base"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: baseRole.Name},
		Subjects:   []rbacv1.Subject{manager},
	}))
	managerConfig := rest.CopyConfig(cfg)
	managerConfig.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + manager.Namespace + ":" + manager.Name}
	managerClient, err := client.New(managerConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)

	dspa := &dspav1.DataSciencePipelinesApplication{ObjectMeta: metav1.ObjectMeta{
		Name: "legacy", Namespace: "draining", UID: "draining-dspa-uid",
	}}
	for _, name := range []string{"operator", dspa.Namespace, "peer"} {
		require.NoError(t, kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	receipt := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "mlmd-drain-qualified-" + string(dspa.UID), Namespace: "operator"},
		Immutable:  ptr.To(true),
		Data:       map[string]string{"trustedWorkflowWriters": "system:serviceaccount:operator:runtime"},
	}
	require.NoError(t, kube.Create(ctx, receipt))
	attempt := &dspav1.MLMDUpgradeAttempt{
		ID:        "test-attempt",
		SourceAPI: &dspav1.MLMDUpgradeDeployment{Name: "ds-pipeline-legacy"},
		Drain:     &dspav1.MLMDDrainCheckpoint{QualificationUID: string(receipt.UID)},
	}
	r := &DSPAReconciler{Client: managerClient, APIReader: managerClient}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ready, err := r.reconcileMLMDAdmission(ctx, dspa, attempt, true)
		require.NoError(c, err)
		require.True(c, ready)
	}, 15*time.Second, 250*time.Millisecond)
	err = kube.Create(ctx, mlmdAdmissionProbe(dspa.Namespace), client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err), "%v", err)
	require.ErrorContains(t, err, mlmdAdmissionMessage(attempt))
	require.NoError(t, kube.Create(ctx, mlmdAdmissionProbe("peer"), client.DryRunAll))

	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: dspa.Namespace},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"argoproj.io"}, Resources: []string{"workflows"}, Verbs: []string{"create"}}},
	}
	require.NoError(t, kube.Create(ctx, role))
	require.NoError(t, kube.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: role.Namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "operator", Name: "runtime"}},
	}))
	runtimeConfig := rest.CopyConfig(cfg)
	runtimeConfig.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:operator:runtime"}
	runtimeClient, err := client.New(runtimeConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, runtimeClient.Create(ctx, mlmdAdmissionProbe(dspa.Namespace), client.DryRunAll))
	}, 10*time.Second, 250*time.Millisecond)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ready, err := r.reconcileMLMDTargetAdmission(ctx, dspa, attempt, true)
		require.NoError(c, err)
		require.True(c, ready)
	}, 10*time.Second, 250*time.Millisecond)
	policy := &admissionv1.ValidatingAdmissionPolicy{}
	admissionKey := client.ObjectKey{Name: "mlmd-drain-" + attempt.ID}
	require.NoError(t, kube.Get(ctx, admissionKey, policy))
	require.Contains(t, policy.Spec.Validations[0].Expression, "system:serviceaccount:draining:ds-pipeline-legacy")
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	require.NoError(t, managerClient.Get(ctx, admissionKey, binding))
	err = managerClient.Patch(ctx, binding, client.RawPatch(types.MergePatchType, []byte("{}")), client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err), "%v", err)

	require.NoError(t, r.removeMLMDAdmission(ctx, dspa, attempt))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, kube.Create(ctx, mlmdAdmissionProbe(dspa.Namespace), client.DryRunAll))
	}, 10*time.Second, 250*time.Millisecond)
	require.True(t, apierrors.IsNotFound(managerClient.Get(ctx, admissionKey, binding)))
	require.True(t, apierrors.IsNotFound(managerClient.Get(ctx, admissionKey, policy)))
}
