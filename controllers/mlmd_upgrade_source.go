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
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const mlmdAPIContainer = "ds-pipeline-api-server"

func (r *DSPAReconciler) verifyMLMDSource(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, api *appsv1.Deployment, image, digest, address string) (string, error) {
	if digest == "" {
		if pinned, err := name.NewDigest(image, name.StrictValidation); err == nil {
			digest = pinned.DigestStr()
		}
	}
	qualified, err := name.NewDigest("registry.invalid/source@"+digest, name.StrictValidation)
	if err != nil || api == nil || api.Spec.Selector == nil {
		return "", nil
	}
	db := mlmdDatabaseEndpoint(dspa)
	var env map[string]string
	for _, c := range api.Spec.Template.Spec.Containers {
		if c.Name == mlmdAPIContainer && c.Image == image {
			env = make(map[string]string, len(c.Env))
			for _, e := range c.Env {
				if e.Name == "MULTIUSER" && (e.ValueFrom != nil || e.Value != "false") {
					return "", nil
				}
				env[e.Name] = e.Value
			}
			if len(c.EnvFrom) != 0 && env["MULTIUSER"] != "false" {
				return "", nil
			}
			break
		}
	}
	if env == nil || env["DBCONFIG_MYSQLCONFIG_HOST"] != db.Host || env["DBCONFIG_MYSQLCONFIG_PORT"] != db.Port ||
		env["DBCONFIG_MYSQLCONFIG_DBNAME"] != db.DBName {
		return "", nil
	}

	serviceName := "ds-pipeline-metadata-grpc-" + dspa.Name
	host, port, err := net.SplitHostPort(address)
	if err != nil || (host != serviceName+"."+dspa.Namespace+".svc" && host != serviceName+"."+dspa.Namespace+".svc.cluster.local") {
		return "", nil
	}
	sourceHost := env["METADATA_GRPC_SERVICE_SERVICE_HOST"]
	if sourceHost == "" {
		sourceHost = env["METADATA_GRPC_SERVICE_HOST"]
	}
	sourcePort := env["METADATA_GRPC_SERVICE_SERVICE_PORT"]
	if sourcePort == "" {
		sourcePort = env["METADATA_GRPC_SERVICE_PORT"]
	}
	if sourcePort != port || (sourceHost != serviceName && sourceHost != host && sourceHost != host+".cluster.local") {
		return "", nil
	}

	reader := r.liveReader()
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: serviceName}
	service := &corev1.Service{}
	if err := reader.Get(ctx, key, service); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	metadata := &appsv1.Deployment{}
	if err := reader.Get(ctx, key, metadata); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if !ownedByThisDSPA(service, dspa) || !ownedByThisDSPA(metadata, dspa) ||
		(service.Spec.Type != "" && service.Spec.Type != corev1.ServiceTypeClusterIP) ||
		len(service.Spec.Selector) == 0 || !labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(metadata.Spec.Template.Labels)) {
		return "", nil
	}
	portVerified := false
	for _, candidate := range service.Spec.Ports {
		if candidate.Name == "grpc-api" && strconv.Itoa(int(candidate.Port)) == port {
			portVerified = true
			break
		}
	}
	if !portVerified {
		return "", nil
	}

	if ready, err := r.mlmdDeploymentUsesImage(ctx, api, mlmdAPIContainer, qualified.DigestStr()); err != nil || !ready {
		return "", err
	}
	return fmt.Sprintf("%s/%s/%s/%d/%s", service.UID, service.ResourceVersion, metadata.UID, metadata.Generation, qualified.DigestStr()), nil
}

func (r *DSPAReconciler) mlmdDeploymentUsesImage(ctx context.Context, api *appsv1.Deployment, containerName, digest string) (bool, error) {
	pods, err := r.mlmdDeploymentImagePods(ctx, api, containerName, []string{digest})
	return len(pods) != 0, err
}

func (r *DSPAReconciler) mlmdDeploymentImagePods(ctx context.Context, api *appsv1.Deployment, containerName string, digests []string) ([]types.UID, error) {
	pods, err := r.liveMLMDDeploymentPods(ctx, api)
	if err != nil || len(pods) == 0 {
		return nil, err
	}
	ready := make([]types.UID, 0, len(pods))
	for i := range pods {
		if !podContainerUsesDigest(&pods[i], containerName, digests...) {
			return nil, nil
		}
		ready = append(ready, pods[i].UID)
	}
	return ready, nil
}

func (r *DSPAReconciler) liveMLMDDeploymentPods(ctx context.Context, api *appsv1.Deployment) ([]corev1.Pod, error) {
	reader := r.liveReader()
	selector, err := metav1.LabelSelectorAsSelector(api.Spec.Selector)
	if err != nil || selector.Empty() {
		return nil, err
	}
	replicas := &appsv1.ReplicaSetList{}
	if err := reader.List(ctx, replicas, client.InNamespace(api.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(api.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	var live []corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		owned := false
		for j := range replicas.Items {
			replica := &replicas.Items[j]
			if metav1.IsControlledBy(replica, api) && metav1.IsControlledBy(pod, replica) {
				owned = true
				break
			}
		}
		if owned {
			live = append(live, *pod)
		}
	}
	if len(live) < int(ptr.Deref(api.Spec.Replicas, 1)) {
		return nil, nil
	}
	return live, nil
}

func podContainerUsesDigest(pod *corev1.Pod, containerName string, digests ...string) bool {
	digest := readyMLMDContainerDigest(pod, containerName)
	return digest != "" && slices.Contains(digests, digest)
}

func readyMLMDContainerDigest(pod *corev1.Pod, containerName string) string {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != containerName || !status.Ready {
			continue
		}
		_, actual, found := strings.Cut(status.ImageID, "@")
		if !found {
			actual = status.ImageID
			if _, withoutScheme, hasScheme := strings.Cut(actual, "://"); hasScheme {
				actual = withoutScheme
			}
		}
		return actual
	}
	return ""
}
