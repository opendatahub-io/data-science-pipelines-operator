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
	"testing"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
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

func TestCleanupMLMDResourcesDeletesLeftovers(t *testing.T) {
	reconciler := NewFakeController()
	ctx := t.Context()
	dspa := &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: "testdspa", Namespace: "testnamespace", UID: "dspa-uid"},
	}
	owner := dspaOwnerRef(dspa)
	envoy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "ds-pipeline-metadata-envoy-testdspa",
			Namespace:       "testnamespace",
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "envoy"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "envoy"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "envoy", Image: "envoy"}}},
			},
		},
	}
	route := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "ds-pipeline-md-testdspa",
			Namespace:       "testnamespace",
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: routev1.RouteSpec{
			To: routev1.RouteTargetReference{Kind: "Service", Name: "ds-pipeline-md-testdspa"},
			Port: &routev1.RoutePort{
				TargetPort: intstr.FromInt(8443),
			},
		},
	}
	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "ds-pipelines-envoy-testdspa",
			Namespace:       "testnamespace",
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "envoy"}},
		},
	}
	require.NoError(t, reconciler.Create(ctx, envoy))
	require.NoError(t, reconciler.Create(ctx, route))
	require.NoError(t, reconciler.Create(ctx, policy))

	require.NoError(t, reconciler.cleanupMLMDResources(ctx, dspa))

	created, err := reconciler.IsResourceCreated(ctx, &appsv1.Deployment{}, envoy.Name, envoy.Namespace)
	require.NoError(t, err)
	assert.False(t, created)
	created, err = reconciler.IsResourceCreated(ctx, &routev1.Route{}, route.Name, route.Namespace)
	require.NoError(t, err)
	assert.False(t, created)
	created, err = reconciler.IsResourceCreated(ctx, &networkingv1.NetworkPolicy{}, policy.Name, policy.Namespace)
	require.NoError(t, err)
	assert.False(t, created)

	require.NoError(t, reconciler.cleanupMLMDResources(ctx, dspa))
}

func TestCleanupMLMDResourcesSkipsUnownedObjects(t *testing.T) {
	reconciler := NewFakeController()
	ctx := t.Context()
	dspa := &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: "testdspa", Namespace: "testnamespace", UID: "dspa-uid"},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "metadata-grpc-configmap", Namespace: "testnamespace"},
		Data:       map[string]string{"keep": "true"},
	}
	foreignBinding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-metadata-envoy-testdspa"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Namespace: "other-namespace",
			Name:      "ds-pipeline-metadata-envoy-testdspa",
		}},
	}
	ownedBinding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-metadata-envoy-owned"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Namespace: dspa.Namespace,
			Name:      "ds-pipeline-metadata-envoy-" + dspa.Name,
		}},
	}
	require.NoError(t, reconciler.Create(ctx, configMap))
	require.NoError(t, reconciler.Create(ctx, foreignBinding))

	require.NoError(t, reconciler.cleanupMLMDResources(ctx, dspa))

	created, err := reconciler.IsResourceCreated(ctx, &corev1.ConfigMap{}, configMap.Name, configMap.Namespace)
	require.NoError(t, err)
	assert.True(t, created)
	created, err = reconciler.IsResourceCreated(ctx, &rbacv1.ClusterRoleBinding{}, foreignBinding.Name, "")
	require.NoError(t, err)
	assert.True(t, created)

	ownedBinding.Name = "ds-pipeline-metadata-envoy-" + dspa.Name
	require.NoError(t, reconciler.Delete(ctx, foreignBinding))
	require.NoError(t, reconciler.Create(ctx, ownedBinding))
	require.NoError(t, reconciler.cleanupMLMDResources(ctx, dspa))
	created, err = reconciler.IsResourceCreated(ctx, &rbacv1.ClusterRoleBinding{}, ownedBinding.Name, "")
	require.NoError(t, err)
	assert.False(t, created)
}
