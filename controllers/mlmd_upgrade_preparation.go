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
	"encoding/json"
	"errors"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	registryv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const managedMLMDPreparation = "datasciencepipelinesapplications.opendatahub.io/managed-mlmd-preparation"

func managedMLMDPreparationFor(profile *corev1.ConfigMap, dspa *dspav1.DataSciencePipelinesApplication) bool {
	return profile.Annotations[managedMLMDPreparation] == "true" &&
		profile.Labels[mlmdDSPAUIDLabel] == string(dspa.UID) &&
		profile.Annotations[mlmdDSPAName] == dspa.Name &&
		profile.Annotations[mlmdDSPANamespace] == dspa.Namespace
}

func (r *DSPAReconciler) reconcileManagedMLMDPreparation(ctx context.Context, namespace string, dspa *dspav1.DataSciencePipelinesApplication, api *appsv1.Deployment) (reason, message string, err error) {
	if namespace == "" || namespace == dspa.Namespace || dspa.UID == "" || !legacyAPIAvailable(api) {
		return "", "", nil
	}
	profile, err := r.getMLMDPreparation(ctx, namespace, dspa)
	if err != nil || (profile != nil && !managedMLMDPreparationFor(profile, dspa)) {
		return "", "", err
	}
	secretName := "mlmd-preflight-" + string(dspa.UID)
	if profile == nil {
		profile = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: "mlmd-upgrade-" + string(dspa.UID), Namespace: namespace,
			Labels: map[string]string{mlmdDSPAUIDLabel: string(dspa.UID)},
			Annotations: map[string]string{
				managedMLMDPreparation: "true", mlmdDSPAName: dspa.Name, mlmdDSPANamespace: dspa.Namespace,
			},
		}, Data: map[string]string{"preflightSecret": secretName}}
		if err := r.Create(ctx, profile); err != nil {
			return "", "", client.IgnoreAlreadyExists(err)
		}
	}
	secret := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: secretName}, secret); err != nil {
		if !apierrs.IsNotFound(err) {
			return "", "", err
		}
		secret = nil
	}
	if secret != nil && (secret.Immutable == nil || !*secret.Immutable || secret.DeletionTimestamp != nil) {
		return "PreflightCredentialsUnavailable", "The read-only preflight Secret must be immutable and available.", nil
	}

	targetReference := config.ResolveImage(config.APIServerImagePath)
	if secret != nil && !mlmdCredentialPending(secret) && profile.Data["targetImageReference"] == targetReference && profile.Data["availableBytes"] != "" {
		ready, reason, err := r.readMLMDProfile(ctx, namespace, dspa, api, false)
		if ready != nil || err != nil || reason == mlmdPreflightTLSRequired {
			return "", "", err
		}
	}

	// Registry and storage observations are bounded. No collection runs once
	// an attempt enters drain, when the preparation resource version is pinned.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, err := r.discoverMLMDPreparationImages(ctx, dspa, api, targetReference)
	if err != nil {
		r.Log.V(1).Info("Waiting for MLMD image discovery", "namespace", dspa.Namespace, "name", dspa.Name, "reason", err)
		return "PreflightImagesUnavailable", "Could not verify the running legacy images and resolve the configured target digest.", nil
	}
	source, err := r.verifyMLMDSource(ctx, dspa, api, data["sourceImage"], data["sourceImageDigest"], data["mlmdAddress"])
	if err != nil {
		return "", "", err
	}
	if source == "" {
		return "SourceIdentityUnknown", "Could not verify the live legacy API and MLMD Service for preflight.", nil
	}
	if secret == nil || mlmdCredentialPending(secret) {
		secret, err = r.provisionMLMDPreflightCredential(ctx, dspa, profile, secret, data)
		if err != nil {
			r.Log.V(1).Info("Waiting for MLMD credential provisioning", "namespace", dspa.Namespace, "name", dspa.Name, "reason", err)
			return "PreflightCredentialsUnavailable", "Could not provision the read-only TLS account on the verified managed MariaDB instance.", nil
		}
	}
	available, sourceBytes, reason, err := r.measureMLMDManagedCapacity(ctx, dspa, api, data, secret)
	if err != nil {
		// SQL and registry errors can include endpoint or credential-derived
		// details that must not be copied to the tenant-visible DSPA status.
		r.Log.V(1).Info("Waiting for MLMD capacity collection", "namespace", dspa.Namespace, "name", dspa.Name, "reason", reason)
		switch reason {
		case "PreflightCredentialsUnavailable":
			return reason, "Provide a dedicated read-only TLS credential for the managed database and, if separate, the source MLMD database.", nil
		case "MLMDSourceCapacityUnavailable":
			return reason, "Could not measure the allocated bytes of the source MLMD schema.", nil
		default:
			return "ManagedDatabaseCapacityUnavailable", "Could not measure free bytes on the verified MariaDB data volume.", nil
		}
	}
	data["preflightSecret"] = secretName
	data["targetImageReference"] = targetReference
	data["availableBytes"] = strconv.FormatUint(available, 10)
	data["mlmdDatabaseBytes"] = strconv.FormatUint(sourceBytes, 10)
	if maps.Equal(profile.Data, data) {
		return "", "", nil
	}
	updated := profile.DeepCopy()
	updated.Data = data
	return "", "", r.Patch(ctx, updated, client.MergeFromWithOptions(profile, client.MergeFromWithOptimisticLock{}))
}

func (r *DSPAReconciler) deleteManagedMLMDPreparation(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) error {
	profile, err := r.getMLMDPreparation(ctx, os.Getenv("DSPO_NAMESPACE"), dspa)
	if err != nil || profile == nil || !managedMLMDPreparationFor(profile, dspa) {
		return err
	}
	if err := r.removeMLMDPreflightCredential(ctx, dspa, profile); err != nil {
		return err
	}
	return client.IgnoreNotFound(r.Delete(ctx, profile, client.Preconditions{UID: &profile.UID, ResourceVersion: &profile.ResourceVersion}))
}

func (r *DSPAReconciler) discoverMLMDPreparationImages(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, api *appsv1.Deployment, configuredTarget string) (map[string]string, error) {
	sourceRef, sourceDigests, err := r.observeMLMDImage(ctx, api, mlmdAPIContainer)
	if err != nil || len(sourceDigests) != 1 {
		return nil, errors.New("legacy API has no single running image digest")
	}
	if pinned, err := name.NewDigest(sourceRef, name.StrictValidation); err == nil {
		if err := r.verifyMLMDPlatformDigests(ctx, pinned, sourceDigests); err != nil {
			return nil, err
		}
	}
	env := mlmdLiteralEnv(api.Spec.Template.Spec.Containers, mlmdAPIContainer)
	port := env["METADATA_GRPC_SERVICE_SERVICE_PORT"]
	if port == "" {
		port = env["METADATA_GRPC_SERVICE_PORT"]
	}
	address := net.JoinHostPort("ds-pipeline-metadata-grpc-"+dspa.Name+"."+dspa.Namespace+".svc.cluster.local", port)

	database := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: config.MariaDBHostPrefix + "-" + dspa.Name}, database); err != nil {
		return nil, err
	}
	if !ownedByThisDSPA(database, dspa) || !legacyAPIAvailable(database) {
		return nil, errors.New("managed MariaDB Deployment is not available")
	}
	databaseRef, databaseDigests, err := r.observeMLMDImage(ctx, database, "mariadb")
	if err != nil {
		return nil, err
	}
	pinnedDB, err := name.NewDigest(databaseRef, name.StrictValidation)
	if err != nil {
		return nil, errors.New("managed MariaDB Deployment must use a pinned image")
	}
	if err := r.verifyMLMDPlatformDigests(ctx, pinnedDB, databaseDigests); err != nil {
		return nil, err
	}
	data := map[string]string{
		"sourceImage": sourceRef, "sourceImageDigest": sourceDigests[0], "mlmdAddress": address,
		"managedDatabaseImage": databaseRef,
	}
	if !slices.Equal(databaseDigests, []string{pinnedDB.DigestStr()}) {
		data["managedDatabaseRuntimeDigests"] = strings.Join(databaseDigests, " ")
	}
	target, err := name.ParseReference(configuredTarget, name.StrictValidation)
	if err != nil {
		return nil, errors.New("configured DSP API image is invalid")
	}
	if pinned, ok := target.(name.Digest); ok {
		data["targetImage"] = pinned.Name()
	} else {
		manifest, err := r.getMLMDRegistryManifest(ctx, target)
		if err != nil {
			return nil, errors.New("could not resolve the configured DSP API tag")
		}
		data["targetImage"] = target.Context().Digest(manifest.Digest.String()).Name()
	}
	return data, nil
}

func (r *DSPAReconciler) observeMLMDImage(ctx context.Context, deployment *appsv1.Deployment, containerName string) (string, []string, error) {
	image := mlmdContainerImage(deployment.Spec.Template.Spec.Containers, containerName)
	pods, err := r.liveMLMDDeploymentPods(ctx, deployment)
	if err != nil {
		return "", nil, err
	}
	if image == "" || len(pods) == 0 {
		return "", nil, errors.New("no live pods for the recorded image")
	}
	var digests []string
	for i := range pods {
		digest := readyMLMDContainerDigest(&pods[i], containerName)
		if mlmdContainerImage(pods[i].Spec.Containers, containerName) != image {
			return "", nil, errors.New("Deployment has mixed image revisions")
		}
		if _, err := registryv1.NewHash(digest); err != nil {
			return "", nil, errors.New("pod has no ready image digest")
		}
		digests = append(digests, digest)
	}
	slices.Sort(digests)
	return image, slices.Compact(digests), nil
}

func (r *DSPAReconciler) verifyMLMDPlatformDigests(ctx context.Context, ref name.Digest, observed []string) error {
	if slices.Equal(observed, []string{ref.DigestStr()}) {
		return nil
	}
	descriptor, err := r.getMLMDRegistryManifest(ctx, ref)
	if err != nil || descriptor.Digest.String() != ref.DigestStr() || !descriptor.MediaType.IsIndex() {
		return errors.New("could not verify the pinned image index")
	}
	index, err := registryv1.ParseIndexManifest(strings.NewReader(string(descriptor.Manifest)))
	if err != nil {
		return err
	}
	for _, digest := range observed {
		if !slices.ContainsFunc(index.Manifests, func(manifest registryv1.Descriptor) bool {
			return manifest.Digest.String() == digest && manifest.MediaType.IsImage()
		}) {
			return errors.New("running digest does not belong to the deployment image index")
		}
	}
	return nil
}

func (r *DSPAReconciler) getMLMDRegistryManifest(ctx context.Context, ref name.Reference) (*remote.Descriptor, error) {
	descriptor, err := remote.Get(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err == nil || ref.Context().RegistryStr() != "registry.redhat.io" {
		return descriptor, err
	}
	// The OpenShift installer pull secret supplies entitlement for the
	// bundled Red Hat images. Use only its exact registry entry.
	secret := &corev1.Secret{}
	if r.liveReader().Get(ctx, client.ObjectKey{Namespace: "openshift-config", Name: "pull-secret"}, secret) != nil {
		return nil, err
	}
	var dockerConfig struct {
		Auths map[string]authn.AuthConfig `json:"auths"`
	}
	if json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &dockerConfig) != nil {
		return nil, err
	}
	auth, found := dockerConfig.Auths[ref.Context().RegistryStr()]
	if !found {
		return nil, err
	}
	return remote.Get(ref, remote.WithContext(ctx), remote.WithAuth(authn.FromConfig(auth)))
}
