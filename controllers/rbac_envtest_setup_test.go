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
	"time"

	aipipelinesv1alpha1 "github.com/opendatahub-io/data-science-pipelines-operator/api/aipipelines/v1alpha1"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	argoassets "github.com/opendatahub-io/data-science-pipelines-operator/config/argo"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const (
	rbacOperatorNamespace = "opendatahub"
	rbacProjectNamespace  = "rbac-test-project"
)

type operatorRBACFixture struct {
	admin, manager, project client.Client
	scheme                  *runtime.Scheme
}

func newOperatorRBACFixture(t *testing.T) operatorRBACFixture {
	t.Helper()
	const projectUser = "rbac-test-user"
	ctx := t.Context()
	t.Setenv("DSPO_NAMESPACE", rbacOperatorNamespace)

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{"../config/crd/bases", "../config/crd/external"},
		ErrorIfCRDPathMissing: true,
	}
	argoAssets, err := argoassets.Objects(rbacOperatorNamespace)
	require.NoError(t, err)
	for _, asset := range argoAssets {
		if asset.GetKind() == "CustomResourceDefinition" {
			var crd apiextensionsv1.CustomResourceDefinition
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(asset.Object, &crd))
			// The platform installs the Argo CRDs before starting the operator.
			metav1.SetMetaDataAnnotation(&crd.ObjectMeta, argoManagedAnnotation, "true")
			testEnv.CRDs = append(testEnv.CRDs, &crd)
		}
	}
	adminConfig, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testEnv.Stop()) })

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, dspav1.AddToScheme(scheme))
	require.NoError(t, aipipelinesv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))

	admin, err := client.New(adminConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)
	for _, namespace := range []string{rbacOperatorNamespace, rbacProjectNamespace} {
		require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))
	}
	installRenderedOperatorRBAC(t, ctx, admin)
	require.NoError(t, admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "project-dspa-editor", Namespace: rbacProjectNamespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "data-science-pipelines-operator-aggregate-dspa-admin-edit",
		},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: projectUser}},
	}))

	managerConfig := rest.CopyConfig(adminConfig)
	managerConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + rbacOperatorNamespace + ":" + operatorName,
		Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + rbacOperatorNamespace},
	}
	manager, err := client.New(managerConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)

	projectConfig := rest.CopyConfig(adminConfig)
	projectConfig.Impersonate = rest.ImpersonationConfig{UserName: projectUser, Groups: []string{"system:authenticated"}}
	project, err := client.New(projectConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)

	// Wait for the API server's RBAC caches to observe the bindings.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.NoError(collect, manager.List(ctx, &rbacv1.ClusterRoleList{}))
		assert.NoError(collect, project.List(ctx, &dspav1.DataSciencePipelinesApplicationList{}, client.InNamespace(rbacProjectNamespace)))
	}, 5*time.Second, 100*time.Millisecond)

	return operatorRBACFixture{admin: admin, manager: manager, project: project, scheme: scheme}
}

// Production uses its cache for typed Deployment reads. Preserve the type
// metadata supplied by that cache while sending every test request to the API server.
type rbacDeploymentReader struct {
	client.Client
}

func (r rbacDeploymentReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if err := r.Client.Get(ctx, key, object, opts...); err != nil {
		return err
	}
	if _, ok := object.(*appsv1.Deployment); ok {
		object.GetObjectKind().SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
	}
	return nil
}

func installRenderedOperatorRBAC(t *testing.T, ctx context.Context, admin client.Client) {
	t.Helper()
	rendered, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), "../config/overlays/odh/dspo")
	require.NoError(t, err)
	for _, resource := range rendered.Resources() {
		switch resource.GetKind() {
		case "ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding":
			content, err := resource.Map()
			require.NoError(t, err)
			require.NoError(t, admin.Create(ctx, &unstructured.Unstructured{Object: content}), "install %s %s", resource.GetKind(), resource.GetName())
		}
	}
}
