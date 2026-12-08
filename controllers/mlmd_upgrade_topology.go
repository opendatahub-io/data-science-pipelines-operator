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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	routev1 "github.com/openshift/api/route/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type mlmdTrafficResource struct {
	Kind        string
	UID         string
	Name        string
	Labels      map[string]string
	Annotations map[string]string
	Spec        any
}

// mlmdTrafficFingerprint binds qualification to the namespaced resources that
// can change which callers reach the legacy API. During maintenance it
// fingerprints the original Route backend from the protected snapshot.
func (r *DSPAReconciler) mlmdTrafficFingerprint(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (string, error) {
	reader := r.liveReader()
	namespace := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: dspa.Namespace}, namespace); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if namespace.UID == "" {
		return "", nil
	}
	scope := client.InNamespace(dspa.Namespace)
	services := &corev1.ServiceList{}
	if err := reader.List(ctx, services, scope); err != nil {
		return "", err
	}
	policies := &networkingv1.NetworkPolicyList{}
	if err := reader.List(ctx, policies, scope); err != nil {
		return "", err
	}
	routes := &routev1.RouteList{}
	if err := reader.List(ctx, routes, scope); err != nil {
		if apierrs.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	inventory := []mlmdTrafficResource{{
		Kind: "Namespace", UID: string(namespace.UID), Name: namespace.Name, Labels: namespace.Labels,
	}}
	legacyRouteName := apiServerDefaultResourceNamePrefix + dspa.Name
	hasLegacyService, hasLegacyRoute := false, false
	for i := range services.Items {
		service := &services.Items[i]
		if service.Name == mlmdResponderName(dspa) && ownedByThisDSPA(service, dspa) {
			continue
		}
		if attempt != nil && attempt.Postwrite != nil && attempt.Step != mlmdMigrating && attempt.Step != mlmdVerifyNative && ownedByThisDSPA(service, dspa) {
			candidate := mlmdCandidateName(attempt)
			if service.Name == candidate {
				continue
			}
			aliasesCandidate := attempt.Step == mlmdRunSmoke || attempt.Step == mlmdCheckSmokeSchedules || attempt.Step == mlmdPromoteTarget
			if aliasesCandidate && (service.Name == legacyRouteName || service.Name == "ml-pipeline") && service.Spec.Selector["app"] == candidate {
				service = service.DeepCopy()
				service.Spec.Selector["app"] = legacyRouteName
			}
		}
		if service.Name == legacyRouteName && ownedByThisDSPA(service, dspa) {
			hasLegacyService = true
		}
		inventory = append(inventory, mlmdTrafficResource{
			Kind: "Service", UID: string(service.UID), Name: service.Name,
			Labels: service.Labels, Annotations: service.Annotations, Spec: service.Spec,
		})
	}
	for _, policy := range policies.Items {
		inventory = append(inventory, mlmdTrafficResource{
			Kind: "NetworkPolicy", UID: string(policy.UID), Name: policy.Name,
			Labels: policy.Labels, Annotations: policy.Annotations, Spec: policy.Spec,
		})
	}
	for i := range routes.Items {
		route := &routes.Items[i]
		spec := route.Spec.DeepCopy()
		if route.Name == legacyRouteName && ownedByThisDSPA(route, dspa) {
			if spec.Host == "" || spec.TLS == nil || spec.TLS.Termination != routev1.TLSTerminationReencrypt ||
				len(spec.AlternateBackends) != 0 {
				return "", nil
			}
			if equality.Semantic.DeepEqual(mlmdRouteCurrentBackend(route), mlmdMaintenanceBackend(dspa)) {
				if attempt == nil || attempt.Drain == nil || attempt.Drain.SnapshotUID == "" {
					return "", nil
				}
				snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
				if err != nil {
					return "", err
				}
				if string(route.UID) != snapshot.RouteUID || spec.Host != snapshot.Host {
					return "", nil
				}
				spec.To = snapshot.Original.Target
				spec.Port = snapshot.Original.Port
				spec.TLS.DestinationCACertificate = snapshot.Original.CA
			}
			if spec.To.Kind != "Service" || spec.To.Name != legacyRouteName {
				return "", nil
			}
			hasLegacyRoute = true
		}
		inventory = append(inventory, mlmdTrafficResource{
			Kind: "Route", UID: string(route.UID), Name: route.Name,
			Labels: route.Labels, Annotations: route.Annotations, Spec: *spec,
		})
	}
	if !hasLegacyRoute || !hasLegacyService {
		return "", nil
	}
	slices.SortFunc(inventory, func(a, b mlmdTrafficResource) int {
		if order := strings.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		return strings.Compare(a.Name, b.Name)
	})
	encoded, err := json.Marshal(inventory)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

// A receipt with only a run name and source-image fingerprint is insufficient:
// project NetworkPolicies and alternate API Services can change independently.
func compatibleMLMDTrafficReceipt(receipt *corev1.ConfigMap, fingerprint string) bool {
	return ptr.Deref(receipt.Immutable, false) && fingerprint != "" && receipt.Data["trafficFingerprint"] == fingerprint
}
