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
	"path"
	"slices"
	"strconv"

	"github.com/google/go-containerregistry/pkg/name"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdManagedDatabaseUnverified      = "ManagedDatabaseUnverified"
	mlmdManagedDatabaseUpgradeRequired = "ManagedDatabaseUpgradeRequired"
)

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
		return attempt.ManagedDatabaseImage == "", nil
	}
	if !mlmdManagedDatabase(dspa) {
		return false, nil
	}
	binding, _, err := r.mlmdManagedDatabaseBinding(ctx, dspa, attempt.ManagedDatabaseImage)
	return err == nil && binding == attempt.ManagedDatabaseBinding, err
}

// Verify live ownership, bound storage and the running image even when a
// replacement database has reused the original DNS name.
func (r *DSPAReconciler) mlmdManagedDatabaseBinding(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, qualifiedImage string) (binding, reason string, err error) {
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: config.MariaDBHostPrefix + "-" + dspa.Name}
	service := &corev1.Service{}
	deployment := &appsv1.Deployment{}
	claim := &corev1.PersistentVolumeClaim{}
	for _, object := range []client.Object{service, deployment, claim} {
		if err := r.liveReader().Get(ctx, key, object); err != nil {
			return "", mlmdManagedDatabaseUnverified, client.IgnoreNotFound(err)
		}
		if !ownedByThisDSPA(object, dspa) || object.GetUID() == "" || object.GetDeletionTimestamp() != nil {
			return "", mlmdManagedDatabaseUnverified, nil
		}
	}
	if claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "" ||
		(service.Spec.Type != "" && service.Spec.Type != corev1.ServiceTypeClusterIP) ||
		!slices.ContainsFunc(service.Spec.Ports, func(port corev1.ServicePort) bool {
			return strconv.Itoa(int(port.Port)) == config.MariaDBHostPort
		}) || len(service.Spec.Selector) == 0 || !labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(deployment.Spec.Template.Labels)) {
		return "", mlmdManagedDatabaseUnverified, nil
	}
	var databaseContainer *corev1.Container
	for i := range deployment.Spec.Template.Spec.Containers {
		container := &deployment.Spec.Template.Spec.Containers[i]
		if container.Name == "mariadb" {
			databaseContainer = container
			break
		}
	}
	if databaseContainer == nil {
		return "", mlmdManagedDatabaseUnverified, nil
	}
	image := databaseContainer.Image
	reference, err := name.ParseReference(image, name.StrictValidation)
	if err != nil {
		return "", mlmdManagedDatabaseUnverified, nil
	}
	if path.Base(reference.Context().RepositoryStr()) == "mariadb-105" {
		return "", mlmdManagedDatabaseUpgradeRequired, nil
	}
	// A readiness check authenticated as the fenced writer would remove the
	// database from its Service during cutover.
	probe := databaseContainer.ReadinessProbe
	if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port.String() != config.MariaDBHostPort {
		return "", mlmdManagedDatabaseUnverified, nil
	}
	qualified, err := name.NewDigest(qualifiedImage, name.StrictValidation)
	if err != nil || image != qualified.Name() || !legacyAPIAvailable(deployment) {
		return "", mlmdManagedDatabaseUnverified, nil
	}
	ready, err := r.mlmdDeploymentUsesImage(ctx, deployment, "mariadb", qualified.DigestStr())
	if err != nil || !ready {
		return "", mlmdManagedDatabaseUnverified, err
	}
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName == claim.Name && !volume.PersistentVolumeClaim.ReadOnly {
			return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s/%s", service.UID, deployment.UID, claim.UID, claim.Spec.VolumeName, image)))), "", nil
		}
	}
	return "", mlmdManagedDatabaseUnverified, nil
}
