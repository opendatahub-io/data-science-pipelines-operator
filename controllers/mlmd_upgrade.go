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
	"net"
	"os"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdDeferLabel    = "datasciencepipelinesapplications.opendatahub.io/defer-mlmd-upgrade"
	mlmdPreflightStep = "Preflight"
	mlmdClassifyStep  = "ClassifySchema"
	mlmdHeldRequeue   = time.Minute
)

func (r *DSPAReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func mlmdCutoverStarted(attempt *dspav1.MLMDUpgradeAttempt) bool {
	return attempt != nil && attempt.Step != mlmdPreflightStep && attempt.Step != mlmdClassifyStep
}

func ownedByThisDSPA(obj client.Object, dspa *dspav1.DataSciencePipelinesApplication) bool {
	for _, owner := range obj.GetOwnerReferences() {
		gv, err := schema.ParseGroupVersion(owner.APIVersion)
		if err == nil && gv.Group == dspav1.GroupVersion.Group &&
			owner.Kind == "DataSciencePipelinesApplication" && owner.Name == dspa.Name &&
			dspa.UID != "" && owner.UID == dspa.UID && obj.GetNamespace() == dspa.Namespace {
			return true
		}
	}
	return false
}

// legacyMLMDInstall checks live source evidence before the usual reconciler can
// replace any of the operands. The DSP API version label cannot identify MLMD.
func (r *DSPAReconciler) legacyMLMDInstall(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (*appsv1.Deployment, bool, error) {
	reader := r.liveReader()
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: apiServerDefaultResourceNamePrefix + dspa.Name}
	api := &appsv1.Deployment{}
	switch err := reader.Get(ctx, key, api); {
	case apierrs.IsNotFound(err):
		api = nil
	case err != nil:
		return nil, false, fmt.Errorf("inspect live DSPA API Deployment: %w", err)
	}
	if api != nil && apiDeploymentUsesMLMD(api) {
		return api, true, nil
	}

	for _, name := range []string{"ds-pipeline-metadata-grpc-" + dspa.Name, "ds-pipeline-metadata-envoy-" + dspa.Name} {
		key.Name = name
		metadata := &appsv1.Deployment{}
		if err := reader.Get(ctx, key, metadata); err != nil {
			if apierrs.IsNotFound(err) {
				continue
			}
			return nil, false, fmt.Errorf("inspect legacy MLMD Deployment: %w", err)
		}
		if ownedByThisDSPA(metadata, dspa) {
			return api, true, nil
		}
	}

	key.Name = "ds-pipeline-metadata-grpc-" + dspa.Name
	metadata := &corev1.Service{}
	if err := reader.Get(ctx, key, metadata); err != nil {
		if apierrs.IsNotFound(err) {
			return api, false, nil
		}
		return nil, false, fmt.Errorf("inspect legacy MLMD Service: %w", err)
	}
	return api, ownedByThisDSPA(metadata, dspa), nil
}

func apiDeploymentUsesMLMD(deployment *appsv1.Deployment) bool {
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name != "ds-pipeline-api-server" {
			continue
		}
		for _, env := range container.Env {
			switch env.Name {
			case "METADATA_GRPC_SERVICE_SERVICE_HOST", "METADATA_GRPC_SERVICE_HOST":
				if env.Value != "" || env.ValueFrom != nil {
					return true
				}
			}
		}
	}
	return false
}

func legacyAPIAvailable(deployment *appsv1.Deployment) bool {
	if deployment == nil || deployment.Status.ObservedGeneration < deployment.Generation ||
		(deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0) {
		return false
	}
	for _, condition := range deployment.Status.Conditions {
		if condition.Type == appsv1.DeploymentAvailable {
			return condition.Status == corev1.ConditionTrue && deployment.Status.AvailableReplicas > 0
		}
	}
	return false
}

func mlmdDatabaseIdentity(dspa *dspav1.DataSciencePipelinesApplication) string {
	if dspa.Spec.Database == nil || dspa.Spec.Database.ExternalDB == nil {
		return ""
	}
	db := dspa.Spec.Database.ExternalDB
	if db.Host == "" || db.Port == "" || db.DBName == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(net.JoinHostPort(db.Host, db.Port)+"/"+db.DBName)))
}

func dspaPreviouslyServed(dspa *dspav1.DataSciencePipelinesApplication) bool {
	api := dspa.Status.Components.APIServer
	return api.Url != "" || api.ExternalUrl != "" || meta.IsStatusConditionTrue(dspa.Status.Conditions, config.APIServerReady)
}

func (r *DSPAReconciler) reconcileMLMDUpgrade(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (ctrl.Result, bool, error) {
	current := dspa.Status.MLMDUpgrade
	completed := current != nil && current.Phase == dspav1.MLMDUpgradeComplete
	requeue := ctrl.Result{RequeueAfter: mlmdHeldRequeue}
	if current != nil && !completed && mlmdCutoverStarted(current.Attempt) {
		if current.Attempt.Postwrite != nil {
			return r.reconcileMLMDPostwrite(ctx, dspa)
		}
		if current.Attempt.Prewrite != nil {
			return r.reconcileMLMDPrewrite(ctx, dspa)
		}
		return r.reconcileMLMDDrain(ctx, dspa)
	}

	api, legacy, err := r.legacyMLMDInstall(ctx, dspa)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	liveLegacy := api != nil && apiDeploymentUsesMLMD(api)
	identity := mlmdDatabaseIdentity(dspa)
	if completed && !liveLegacy && (api == nil || ownedByThisDSPA(api, dspa)) &&
		current.Attempt != nil && identity != "" && current.Attempt.DatabaseIdentity == identity {
		return ctrl.Result{}, false, nil
	}
	if completed && current.Attempt != nil && current.Attempt.Postwrite != nil {
		return requeue, true, fmt.Errorf("the completed MLMD cutover database or API ownership changed")
	}
	if current == nil && !legacy {
		if identity == "" {
			return ctrl.Result{}, false, nil
		}
		if api != nil || !dspaPreviouslyServed(dspa) {
			preparation, err := r.getMLMDPreparation(ctx, os.Getenv("DSPO_NAMESPACE"), dspa)
			if err != nil {
				return ctrl.Result{}, true, err
			}
			if preparation == nil {
				return ctrl.Result{}, false, nil
			}
		}
	}
	next := &dspav1.MLMDUpgradeStatus{
		Phase:            dspav1.MLMDUpgradeQueued,
		Reason:           "MLMDPreflightPending",
		Message:          "Checking the existing installation before applying target operands.",
		LegacyAPIServing: liveLegacy && ownedByThisDSPA(api, dspa) && legacyAPIAvailable(api),
	}
	if current != nil {
		next.Attempt = current.Attempt.DeepCopy()
		next.FailedPrewriteProfileUID = current.FailedPrewriteProfileUID
	}
	switch {
	case dspa.Labels[mlmdDeferLabel] == "true":
		next.Phase = dspav1.MLMDUpgradeDeferred
		next.Reason = "DeferredByLabel"
		next.Message = "Remove the MLMD upgrade defer label to resume preflight."
		if next.Attempt != nil {
			next.Attempt.Job = nil
		}
	case api != nil && !ownedByThisDSPA(api, dspa):
		next.Phase = dspav1.MLMDUpgradePreflightBlocked
		next.Reason = "SourceIdentityUnknown"
		next.Message = "The legacy API Deployment could not be verified."
	default:
		freshCandidate := api == nil && !legacy && !dspaPreviouslyServed(dspa) &&
			(current == nil || (current.Attempt != nil && current.Attempt.FreshCandidate))
		requeue, err = r.reconcileMLMDPreflight(ctx, dspa, api, !liveLegacy, freshCandidate, next)
		if err != nil {
			return ctrl.Result{}, true, err
		}
	}
	if err := r.commitMLMDStatus(ctx, dspa, next); err != nil {
		return ctrl.Result{}, true, err
	}
	return requeue, true, nil
}

func (r *DSPAReconciler) commitMLMDStatus(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, next *dspav1.MLMDUpgradeStatus) error {
	if equality.Semantic.DeepEqual(dspa.Status.MLMDUpgrade, next) {
		return nil
	}
	updated := dspa.DeepCopy()
	updated.Status.MLMDUpgrade = next
	if err := r.Status().Patch(ctx, updated, client.MergeFromWithOptions(dspa, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("commit MLMD upgrade status: %w", err)
	}
	return nil
}
