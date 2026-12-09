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
	"fmt"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	routev1 "github.com/openshift/api/route/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// cleanupMLMDResources deletes ML-Metadata objects left by older operator
// versions. Namespaced objects are deleted only when this DSPA owns them.
// The metadata envoy ClusterRoleBinding is deleted only when its subject
// ServiceAccount is in this DSPA's namespace.
func (r *DSPAReconciler) cleanupMLMDResources(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) error {
	name := dspa.Name
	ns := dspa.Namespace
	r.Log.Info("Removing leftover ML-Metadata resources if present", "namespace", ns, "dspa_name", name)

	namespaced := []struct {
		obj  client.Object
		name string
	}{
		{&appsv1.Deployment{}, "ds-pipeline-metadata-envoy-" + name},
		{&appsv1.Deployment{}, "ds-pipeline-metadata-grpc-" + name},
		{&corev1.Service{}, "ds-pipeline-metadata-grpc-" + name},
		{&corev1.Service{}, "ds-pipeline-md-" + name},
		{&corev1.Service{}, "metadata-grpc-service"},
		{&corev1.ServiceAccount{}, "ds-pipeline-metadata-envoy-" + name},
		{&corev1.ServiceAccount{}, "ds-pipeline-metadata-grpc-" + name},
		{&corev1.ConfigMap{}, "kube-rbac-proxy-metadata-config-" + name},
		{&corev1.ConfigMap{}, "ds-pipeline-metadata-envoy-config-" + name},
		{&corev1.ConfigMap{}, "metadata-grpc-configmap"},
		{&corev1.Secret{}, "ds-pipeline-metadata-grpc-tls-config-secret-" + name},
		{&corev1.Secret{}, "ds-pipeline-metadata-grpc-tls-certs-" + name},
		{&networkingv1.NetworkPolicy{}, "ds-pipeline-metadata-grpc-" + name},
		{&networkingv1.NetworkPolicy{}, "ds-pipelines-envoy-" + name},
		{&routev1.Route{}, "ds-pipeline-md-" + name},
	}
	for _, item := range namespaced {
		nn := types.NamespacedName{Name: item.name, Namespace: ns}
		if err := r.deleteMLMDResourceIfOwned(ctx, item.obj, nn, dspa); err != nil {
			return fmt.Errorf("delete %s/%s: %w", item.obj.GetObjectKind().GroupVersionKind().Kind, item.name, err)
		}
	}

	crb := &rbacv1.ClusterRoleBinding{}
	crbName := "ds-pipeline-metadata-envoy-" + name
	if err := r.deleteMetadataEnvoyClusterRoleBinding(ctx, crb, crbName, dspa); err != nil {
		return fmt.Errorf("delete ClusterRoleBinding/%s: %w", crbName, err)
	}
	return nil
}

func ownedByThisDSPA(obj client.Object, dspa *dspav1.DataSciencePipelinesApplication) bool {
	if dspa.UID == "" {
		return false
	}
	for _, owner := range obj.GetOwnerReferences() {
		gv, err := schema.ParseGroupVersion(owner.APIVersion)
		if err != nil || gv.Group != dspav1.GroupVersion.Group {
			continue
		}
		if owner.Kind == "DataSciencePipelinesApplication" && owner.Name == dspa.Name && owner.UID == dspa.UID {
			return true
		}
	}
	return false
}

func (r *DSPAReconciler) deleteMLMDResourceIfOwned(ctx context.Context, obj client.Object, nn types.NamespacedName, dspa *dspav1.DataSciencePipelinesApplication) error {
	err := r.Get(ctx, nn, obj)
	if apierrs.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ownedByThisDSPA(obj, dspa) {
		r.Log.Info("skipping ML-Metadata object that is not owned by this DSPA", "namespace", nn.Namespace, "name", nn.Name)
		return nil
	}
	return r.Delete(ctx, obj)
}

func (r *DSPAReconciler) deleteMetadataEnvoyClusterRoleBinding(ctx context.Context, crb *rbacv1.ClusterRoleBinding, name string, dspa *dspav1.DataSciencePipelinesApplication) error {
	err := r.Get(ctx, types.NamespacedName{Name: name}, crb)
	if apierrs.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	saName := "ds-pipeline-metadata-envoy-" + dspa.Name
	for _, subject := range crb.Subjects {
		if subject.Kind == rbacv1.ServiceAccountKind && subject.Namespace == dspa.Namespace && subject.Name == saName {
			return r.Delete(ctx, crb)
		}
	}
	r.Log.Info("skipping ML-Metadata ClusterRoleBinding for another namespace", "name", name)
	return nil
}
