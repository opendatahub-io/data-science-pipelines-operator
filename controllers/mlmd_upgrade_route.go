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
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	routev1 "github.com/openshift/api/route/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const mlmdMaintenanceBody = `{"code":14,"message":"Service down while migration underway"}`

type mlmdRouteBackend struct {
	Target routev1.RouteTargetReference `json:"target"`
	Port   *routev1.RoutePort           `json:"port,omitempty"`
	CA     string                       `json:"ca,omitempty"`
}

func mlmdResponderName(dspa *dspav1.DataSciencePipelinesApplication) string {
	return "mlmd-drain-" + dspa.Name
}

func (r *DSPAReconciler) liveMLMDRoute(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (*routev1.Route, error) {
	route := &routev1.Route{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: apiServerDefaultResourceNamePrefix + dspa.Name}, route); err != nil {
		return nil, err
	}
	if !ownedByThisDSPA(route, dspa) || route.Spec.Host == "" || route.Spec.TLS == nil ||
		route.Spec.TLS.Termination != routev1.TLSTerminationReencrypt || len(route.Spec.AlternateBackends) != 0 {
		return nil, fmt.Errorf("DSPA Route ownership or topology cannot be verified")
	}
	return route, nil
}

func mlmdRouteCurrentBackend(route *routev1.Route) mlmdRouteBackend {
	return mlmdRouteBackend{Target: route.Spec.To, Port: route.Spec.Port.DeepCopy(), CA: route.Spec.TLS.DestinationCACertificate}
}

func mlmdMaintenanceBackend(dspa *dspav1.DataSciencePipelinesApplication) mlmdRouteBackend {
	return mlmdRouteBackend{
		Target: routev1.RouteTargetReference{Kind: "Service", Name: mlmdResponderName(dspa), Weight: ptr.To(int32(100))},
		Port:   &routev1.RoutePort{TargetPort: intstr.FromString("https")},
		// A re-encrypt OpenShift router uses its default service CA trust
		// when no explicit destination CA overrides it.
	}
}

func (r *DSPAReconciler) patchMLMDRouteBackend(ctx context.Context, route *routev1.Route, uid, host string, from, to mlmdRouteBackend) error {
	if string(route.UID) != uid || route.Spec.Host != host {
		return fmt.Errorf("DSPA Route identity changed during drain")
	}
	actual := mlmdRouteCurrentBackend(route)
	if equality.Semantic.DeepEqual(actual, to) {
		return nil
	}
	if !equality.Semantic.DeepEqual(actual, from) {
		return fmt.Errorf("DSPA Route backend changed during drain")
	}
	base := route.DeepCopy()
	route.Spec.To, route.Spec.Port, route.Spec.TLS.DestinationCACertificate = to.Target, to.Port, to.CA
	return r.Patch(ctx, route, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *DSPAReconciler) ensureMLMDResponder(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, image string) (bool, error) {
	name := mlmdResponderName(dspa)
	source, err := config.PathTemplateSource(r.TemplatesPath+"mlmd-upgrade/maintenance.yaml.tmpl", struct {
		Name, Namespace, DSPAName, Image string
	}{name, dspa.Namespace, dspa.Name, image})
	if err != nil {
		return false, err
	}
	objects, err := source.Parse()
	if err != nil {
		return false, err
	}
	for _, object := range objects {
		object.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))})
		object.SetLabels(map[string]string{config.DSPVersionk8sLabel: dspa.Spec.DSPVersion})
		live := object.DeepCopy()
		err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(&object), live)
		if apierrs.IsNotFound(err) {
			if err := r.Create(ctx, &object); err != nil && !apierrs.IsAlreadyExists(err) {
				return false, err
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if !ownedByThisDSPA(live, dspa) {
			return false, fmt.Errorf("maintenance responder %s is owned by another resource", name)
		}
	}
	deployment := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: name}, deployment); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	service := &corev1.Service{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: name}, service); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	pod := deployment.Spec.Template.Spec
	if len(pod.Containers) != 1 || pod.Containers[0].Image != image ||
		!slices.Equal(pod.Containers[0].Args, []string{"mlmd-maintenance"}) ||
		ptr.Deref(pod.AutomountServiceAccountToken, true) ||
		service.Spec.Type == corev1.ServiceTypeExternalName ||
		!equality.Semantic.DeepEqual(service.Spec.Selector, map[string]string{"component": "mlmd-maintenance", "dspa": dspa.Name}) {
		return false, fmt.Errorf("maintenance responder configuration changed")
	}
	return legacyAPIAvailable(deployment), nil
}

func readMLMDRouteResponse(ctx context.Context, host string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, (&url.URL{Scheme: "https", Host: host, Path: "/apis/v2beta1/runs"}).String(), nil)
	if err != nil {
		return 0, "", err
	}
	web := &http.Client{
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := web.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err != nil {
		return 0, "", err
	}
	return response.StatusCode, string(data), nil
}

func probeMLMDRoute(ctx context.Context, host string) (bool, error) {
	code, body, err := readMLMDRouteResponse(ctx, host)
	if err != nil {
		return false, nil // Router endpoint or serving trust can still be converging.
	}
	return code == http.StatusServiceUnavailable && body == mlmdMaintenanceBody, nil
}

func probeMLMDLegacyRoute(ctx context.Context, host string) error {
	code, _, err := readMLMDRouteResponse(ctx, host)
	if err != nil {
		return err
	}
	if code == http.StatusOK || code == http.StatusUnauthorized || code == http.StatusForbidden {
		return nil
	}
	return fmt.Errorf("legacy Route has not resumed serving")
}

func (r *DSPAReconciler) removeMLMDResponder(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) error {
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: mlmdResponderName(dspa)}
	for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
		if err := r.liveReader().Get(ctx, key, obj); err != nil {
			if apierrs.IsNotFound(err) {
				continue
			}
			return err
		}
		if !ownedByThisDSPA(obj, dspa) {
			return fmt.Errorf("cannot remove an unowned maintenance responder")
		}
		uid := obj.GetUID()
		if err := r.Delete(ctx, obj, client.Preconditions{UID: &uid}); err != nil && !apierrs.IsNotFound(err) {
			return err
		}
	}
	return nil
}
