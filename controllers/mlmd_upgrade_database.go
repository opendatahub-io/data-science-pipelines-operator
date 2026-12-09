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
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	registryv1 "github.com/google/go-containerregistry/pkg/v1"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const mlmdManagedDatabaseUnverified = "ManagedDatabaseUnverified"

func managedMariaDBEndpoint(dspa *dspav1.DataSciencePipelinesApplication) DBConnection {
	return DBConnection{
		Host:   fmt.Sprintf("%s-%s.%s.svc.cluster.local", config.MariaDBHostPrefix, dspa.Name, dspa.Namespace),
		Port:   config.MariaDBHostPort,
		DBName: config.MariaDBName,
	}
}

func mlmdManagedDatabase(dspa *dspav1.DataSciencePipelinesApplication) bool {
	return dspa.Spec.Database == nil || (dspa.Spec.Database.ExternalDB == nil &&
		(dspa.Spec.Database.MariaDB == nil || dspa.Spec.Database.MariaDB.Deploy))
}

func mlmdDatabaseEndpoint(dspa *dspav1.DataSciencePipelinesApplication) DBConnection {
	if dspa.Spec.Database != nil && dspa.Spec.Database.ExternalDB != nil {
		db := dspa.Spec.Database.ExternalDB
		return DBConnection{Host: db.Host, Port: db.Port, DBName: db.DBName}
	}
	if !mlmdManagedDatabase(dspa) {
		return DBConnection{}
	}
	db := managedMariaDBEndpoint(dspa)
	if dspa.Spec.Database != nil && dspa.Spec.Database.MariaDB != nil && dspa.Spec.Database.MariaDB.DBName != "" {
		db.DBName = dspa.Spec.Database.MariaDB.DBName
	}
	return db
}

func (r *DSPAReconciler) mlmdManagedDatabaseBindingMatches(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (bool, error) {
	if attempt.ManagedDatabaseBinding == "" {
		return attempt.ManagedDatabaseImage == "" && len(attempt.ManagedDatabaseRuntimeDigests) == 0, nil
	}
	if !mlmdManagedDatabase(dspa) {
		return false, nil
	}
	db, err := r.inspectMLMDManagedDatabase(ctx, dspa, attempt.ManagedDatabaseImage, attempt.ManagedDatabaseRuntimeDigests)
	if err != nil || db == nil || db.binding != attempt.ManagedDatabaseBinding || !db.hasTCPReadiness() || !db.probeRolloutComplete() {
		return false, err
	}
	pods, err := r.readyMLMDManagedDatabasePods(ctx, db)
	if err != nil || len(pods) == 0 {
		return false, err
	}
	return r.mlmdManagedDatabaseEndpointsReady(ctx, db.service, pods)
}

type mlmdManagedDatabaseState struct {
	service        *corev1.Service
	deployment     *appsv1.Deployment
	containerIndex int
	runtimeDigests []string
	binding        string
}

func (db *mlmdManagedDatabaseState) hasTCPReadiness() bool {
	probe := db.deployment.Spec.Template.Spec.Containers[db.containerIndex].ReadinessProbe
	return probe != nil && probe.TCPSocket != nil && probe.TCPSocket.Port.String() == config.MariaDBHostPort
}

func (db *mlmdManagedDatabaseState) probeRolloutComplete() bool {
	status := db.deployment.Status
	desired := ptr.Deref(db.deployment.Spec.Replicas, 1)
	return status.UpdatedReplicas == desired && status.Replicas == desired && status.ReadyReplicas == desired
}

func (r *DSPAReconciler) mlmdManagedDatabaseBinding(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, qualifiedImage string, runtimeDigests ...string) (string, string, error) {
	db, err := r.inspectMLMDManagedDatabase(ctx, dspa, qualifiedImage, runtimeDigests)
	if err != nil || db == nil {
		return "", mlmdManagedDatabaseUnverified, err
	}
	pods, err := r.readyMLMDManagedDatabasePods(ctx, db)
	if err != nil || len(pods) == 0 {
		return "", mlmdManagedDatabaseUnverified, err
	}
	return db.binding, "", nil
}

// Bind the verified storage and selected image to the attempt independently of
// pod readiness, which can be transient during the qualified probe rollout.
func (r *DSPAReconciler) inspectMLMDManagedDatabase(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, qualifiedImage string, runtimeDigests []string) (*mlmdManagedDatabaseState, error) {
	qualified, err := name.NewDigest(qualifiedImage, name.StrictValidation)
	if err != nil {
		return nil, nil
	}
	// Profiles for single-platform images can omit the manifest list.
	digests := slices.Clone(runtimeDigests)
	slices.Sort(digests)
	digests = slices.Compact(digests)
	for _, digest := range digests {
		if _, err := registryv1.NewHash(digest); err != nil {
			return nil, nil
		}
	}

	key := client.ObjectKey{Namespace: dspa.Namespace, Name: config.MariaDBHostPrefix + "-" + dspa.Name}
	service := &corev1.Service{}
	deployment := &appsv1.Deployment{}
	claim := &corev1.PersistentVolumeClaim{}
	for _, object := range []client.Object{service, deployment, claim} {
		if err := r.liveReader().Get(ctx, key, object); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		if !ownedByThisDSPA(object, dspa) || object.GetUID() == "" || object.GetDeletionTimestamp() != nil {
			return nil, nil
		}
	}
	if claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "" ||
		(service.Spec.Type != "" && service.Spec.Type != corev1.ServiceTypeClusterIP) ||
		!slices.ContainsFunc(service.Spec.Ports, func(port corev1.ServicePort) bool {
			return strconv.Itoa(int(port.Port)) == config.MariaDBHostPort
		}) || len(service.Spec.Selector) == 0 || !labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(deployment.Spec.Template.Labels)) {
		return nil, nil
	}
	containerIndex := slices.IndexFunc(deployment.Spec.Template.Spec.Containers, func(container corev1.Container) bool {
		return container.Name == "mariadb"
	})
	if containerIndex < 0 || deployment.Spec.Template.Spec.Containers[containerIndex].Image != qualified.Name() {
		return nil, nil
	}
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName != claim.Name || volume.PersistentVolumeClaim.ReadOnly {
			continue
		}
		identity := fmt.Sprintf("%s/%s/%s/%s/%s", service.UID, deployment.UID, claim.UID, claim.Spec.VolumeName, qualified.Name())
		if len(digests) == 0 {
			digests = []string{qualified.DigestStr()}
		} else {
			identity += "/" + strings.Join(digests, ",")
		}
		return &mlmdManagedDatabaseState{
			service: service, deployment: deployment, containerIndex: containerIndex,
			runtimeDigests: digests, binding: fmt.Sprintf("%x", sha256.Sum256([]byte(identity))),
		}, nil
	}
	return nil, nil
}

func (r *DSPAReconciler) readyMLMDManagedDatabasePods(ctx context.Context, db *mlmdManagedDatabaseState) ([]types.UID, error) {
	if !legacyAPIAvailable(db.deployment) {
		return nil, nil
	}
	return r.mlmdDeploymentImagePods(ctx, db.deployment, "mariadb", db.runtimeDigests)
}

// prepareMLMDManagedDatabaseReadiness changes only the probe on the verified
// Deployment and waits for the corresponding Service endpoints before drain.
func (r *DSPAReconciler) prepareMLMDManagedDatabaseReadiness(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) (ready, bound bool, err error) {
	if !mlmdManagedDatabase(dspa) {
		return false, false, nil
	}
	db, err := r.inspectMLMDManagedDatabase(ctx, dspa, attempt.ManagedDatabaseImage, attempt.ManagedDatabaseRuntimeDigests)
	if err != nil || db == nil || db.binding != attempt.ManagedDatabaseBinding {
		return false, false, err
	}
	pods, err := r.readyMLMDManagedDatabasePods(ctx, db)
	if err != nil || len(pods) == 0 {
		return false, true, err
	}
	if db.hasTCPReadiness() {
		if !db.probeRolloutComplete() {
			return false, true, nil
		}
		ready, err := r.mlmdManagedDatabaseEndpointsReady(ctx, db.service, pods)
		return ready, true, err
	}

	probe := db.deployment.Spec.Template.Spec.Containers[db.containerIndex].ReadinessProbe
	if probe == nil || probe.Exec == nil {
		return false, false, nil
	}
	port, err := strconv.Atoi(config.MariaDBHostPort)
	if err != nil {
		return false, true, err
	}
	updated := db.deployment.DeepCopy()
	updated.Spec.Template.Spec.Containers[db.containerIndex].ReadinessProbe.ProbeHandler = corev1.ProbeHandler{
		TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt(port)},
	}
	err = r.Patch(ctx, updated, client.MergeFromWithOptions(db.deployment, client.MergeFromWithOptimisticLock{}))
	return false, true, err
}

func (r *DSPAReconciler) mlmdManagedDatabaseEndpointsReady(ctx context.Context, service *corev1.Service, pods []types.UID) (bool, error) {
	endpoints := &discoveryv1.EndpointSliceList{}
	if err := r.liveReader().List(ctx, endpoints, client.InNamespace(service.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: service.Name}); err != nil {
		return false, err
	}
	ready := false
	for _, slice := range endpoints.Items {
		for _, endpoint := range slice.Endpoints {
			if !ptr.Deref(endpoint.Conditions.Ready, false) || ptr.Deref(endpoint.Conditions.Terminating, false) {
				continue
			}
			if !slices.ContainsFunc(slice.OwnerReferences, func(owner metav1.OwnerReference) bool {
				return owner.Kind == "Service" && owner.UID == service.UID
			}) || !slices.ContainsFunc(slice.Ports, func(port discoveryv1.EndpointPort) bool {
				return strconv.Itoa(int(ptr.Deref(port.Port, 0))) == config.MariaDBHostPort &&
					ptr.Deref(port.Protocol, corev1.ProtocolTCP) == corev1.ProtocolTCP
			}) || endpoint.TargetRef == nil || endpoint.TargetRef.Kind != "Pod" ||
				!slices.Contains(pods, endpoint.TargetRef.UID) {
				return false, nil
			}
			ready = true
		}
	}
	return ready, nil
}
