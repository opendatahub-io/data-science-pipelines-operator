/*
Copyright 2023.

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
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/dspastatus"
	mlflowv1 "github.com/opendatahub-io/mlflow-operator/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/go-logr/logr"
	mf "github.com/manifestival/manifestival"
	aipipelinesv1alpha1 "github.com/opendatahub-io/data-science-pipelines-operator/api/aipipelines/v1alpha1"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/util"
	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const (
	finalizerName                 = "datasciencepipelinesapplications.opendatahub.io/finalizer"
	errorUpdatingDspaStatusMsg    = "Encountered error when updating the DSPA status"
	k8sWebhookName                = "ds-pipelines-webhook"
	mlflowCRName                  = "mlflow"
	DefaultMLflowEndpointCacheTTL = 45 * time.Second
)

// DSPAReconciler reconciles a DSPAParams object
type DSPAReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	Log                     logr.Logger
	TemplatesPath           string
	MaxConcurrentReconciles int
	WebhookAnnotations      map[string]string
	ManifestFetcher         PipelineNamesFetcher
	// AllowedRegistries restricts managed-pipeline image refs for
	// resolveImageDigest/isRegistryAllowed. Empty (default) keeps permissive
	// behavior to match existing operator image handling.
	AllowedRegistries []string
	// APIReader bypasses controller-runtime cache and talks directly to API server.
	// Used for MLflow endpoint lookups so cache startup state does not affect behavior.
	APIReader client.Reader
	// HasOpenShiftConfigAPI enables TLS profile watch registration.
	HasOpenShiftConfigAPI bool
	// MLflowEndpointCacheTTL is the duration to cache the MLflow endpoint.
	MLflowEndpointCacheTTL time.Duration
	mlflowEndpointCache    map[string]mlflowEndpointCacheEntry
	mlflowEndpointCacheMu  sync.RWMutex
	mlmdPreflightMu        sync.Mutex
	mlmdRESTConfig         *rest.Config
}

type mlflowEndpointCacheEntry struct {
	endpoint string
	expires  time.Time
}

// removeExpiredMLflowCacheLocked removes expired entries from r.mlflowEndpointCache.
func (r *DSPAReconciler) removeExpiredMLflowCacheLocked(now time.Time) {
	for ns, entry := range r.mlflowEndpointCache {
		if !now.Before(entry.expires) {
			delete(r.mlflowEndpointCache, ns)
		}
	}
}

// fetchLiveTLSProfile fetches the cluster TLS profile and adherence policy from
// the live APIServer object via the shared cluster TLS fetch. Returns zero
// values on non-OpenShift clusters. A missing config API or APIServer object
// falls back to the Intermediate profile; every other API error (transient
// errors included) is returned so the reconcile requeues with backoff.
func (r *DSPAReconciler) fetchLiveTLSProfile(ctx context.Context) (configv1.TLSProfileSpec, configv1.TLSProfileType, configv1.TLSAdherencePolicy, error) {
	if !r.HasOpenShiftConfigAPI {
		return configv1.TLSProfileSpec{}, "", "", nil
	}

	fetch, err := util.FetchClusterTLSConfig(ctx, r.Client)
	if err != nil {
		return configv1.TLSProfileSpec{}, "", "", err
	}

	switch fetch.State {
	case util.TLSFetchReady:
		return fetch.ProfileSpec, fetch.ProfileType, fetch.Adherence, nil
	case util.TLSFetchConfigUnavailable, util.TLSFetchMissing:
		// Missing APIServer CRD or cluster object — fall back to Intermediate profile, no adherence
		return *configv1.TLSProfiles[configv1.TLSProfileIntermediateType], configv1.TLSProfileIntermediateType, "", nil
	case util.TLSFetchTransient:
		// Posture unknown — requeue with backoff instead of guessing a profile.
		return configv1.TLSProfileSpec{}, "", "", fmt.Errorf("transient API error fetching APIServer: %w", fetch.Err)
	}
	return configv1.TLSProfileSpec{}, "", "", fmt.Errorf("unexpected TLS fetch state: %d", fetch.State)
}

func lookupMLflowEndpoint(ctx context.Context, reader client.Reader, namespace string, log logr.Logger) (string, error) {
	if namespace == "" {
		return "", fmt.Errorf("namespace must be set for MLflow endpoint lookup")
	}
	mlflowObj := &mlflowv1.MLflow{}
	namespacedName := types.NamespacedName{Name: mlflowCRName, Namespace: namespace}
	if err := reader.Get(ctx, namespacedName, mlflowObj); err != nil {
		if apimeta.IsNoMatchError(err) {
			log.V(1).Info("MLflow CRD is not installed; MLflow integration is unavailable")
			return "", nil
		}
		log.V(1).Info("Unable to retrieve MLflow resource", "name", mlflowCRName, "namespace", namespace)
		return "", err
	}
	if mlflowObj.Status.Address == nil || mlflowObj.Status.Address.URL == "" {
		return "", fmt.Errorf("MLflow resource missing Status.Address.URL field. Unable to resolve endpoint")
	}
	endpoint := mlflowObj.Status.Address.URL
	if err := validateMLflowEndpointURL(endpoint); err != nil {
		return "", fmt.Errorf("MLflow resource has invalid Status.Address.URL: %w", err)
	}
	return endpoint, nil
}

func (r *DSPAReconciler) retrieveMLflowEndpointCached(ctx context.Context, namespace string, log logr.Logger) (string, error) {
	ttl := r.MLflowEndpointCacheTTL
	if ttl <= 0 {
		ttl = DefaultMLflowEndpointCacheTTL
	}
	now := time.Now()
	r.mlflowEndpointCacheMu.RLock()
	entry, found := r.mlflowEndpointCache[namespace]
	r.mlflowEndpointCacheMu.RUnlock()
	if found && now.Before(entry.expires) {
		return entry.endpoint, nil
	}
	if found {
		r.mlflowEndpointCacheMu.Lock()
		if entry, ok := r.mlflowEndpointCache[namespace]; ok && !now.Before(entry.expires) {
			delete(r.mlflowEndpointCache, namespace)
		}
		r.mlflowEndpointCacheMu.Unlock()
	}

	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	endpoint, err := lookupMLflowEndpoint(ctx, reader, namespace, log)
	if err != nil {
		return "", err
	}
	if endpoint == "" {
		return "", nil
	}

	r.mlflowEndpointCacheMu.Lock()
	if r.mlflowEndpointCache == nil {
		r.mlflowEndpointCache = map[string]mlflowEndpointCacheEntry{}
	}
	r.removeExpiredMLflowCacheLocked(now)
	r.mlflowEndpointCache[namespace] = mlflowEndpointCacheEntry{
		endpoint: endpoint,
		expires:  now.Add(ttl),
	}
	r.mlflowEndpointCacheMu.Unlock()
	log.V(1).Info("Resolved MLflow endpoint via direct API read", "namespace", namespace, "cacheTtl", ttl.String())
	return endpoint, nil
}

func (r *DSPAReconciler) ApplyDir(owner mf.Owner, params *DSPAParams, directory string, fns ...mf.Transformer) error {
	templates, err := util.GetTemplatesInDir(r.TemplatesPath, directory)
	if err != nil {
		return err
	}
	return r.ApplyAll(owner, params, templates)
}

func (r *DSPAReconciler) ApplyAll(owner mf.Owner, params *DSPAParams, templates []string, fns ...mf.Transformer) error {
	for _, template := range templates {
		err := r.Apply(owner, params, template)
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *DSPAReconciler) Apply(owner mf.Owner, params *DSPAParams, template string, fns ...mf.Transformer) error {
	tmplManifest, err := r.renderOwnedManifest(owner, params, template, fns...)
	if err != nil {
		return err
	}
	return tmplManifest.Apply()
}

func (r *DSPAReconciler) renderOwnedManifest(owner mf.Owner, params *DSPAParams, template string, fns ...mf.Transformer) (mf.Manifest, error) {
	tmplManifest, err := config.Manifest(r.Client, r.TemplatesPath+template, params)
	if err != nil {
		return mf.Manifest{}, fmt.Errorf("error loading template (%s) yaml: %w", template, err)
	}

	// Apply the owner injection transformation
	tmplManifest, err = tmplManifest.Transform(
		mf.InjectOwner(owner),
		// Apply dsp-version=<ver> label on all resources managed by this dspo
		util.AddLabelTransformer(config.DSPVersionk8sLabel, params.DSPVersion),
		util.AddDeploymentPodLabelTransformer(config.DSPVersionk8sLabel, params.DSPVersion),
	)
	if err != nil {
		return mf.Manifest{}, err
	}

	return tmplManifest.Transform(fns...)
}

func (r *DSPAReconciler) ApplyWithoutOwner(params *DSPAParams, template string, fns ...mf.Transformer) error {
	tmplManifest, err := config.Manifest(r.Client, r.TemplatesPath+template, params)
	if err != nil {
		return fmt.Errorf("error loading template (%s) yaml: %w", template, err)
	}

	tmplManifest, err = tmplManifest.Transform(fns...)
	if err != nil {
		return err
	}

	return tmplManifest.Apply()
}

func (r *DSPAReconciler) DeleteResource(params *DSPAParams, template string, fns ...mf.Transformer) error {
	tmplManifest, err := config.Manifest(r.Client, r.TemplatesPath+template, params)
	if err != nil {
		return fmt.Errorf("error loading template (%s) yaml: %w", template, err)
	}

	tmplManifest, err = tmplManifest.Transform(fns...)
	if err != nil {
		return err
	}

	return tmplManifest.Delete()
}

func (r *DSPAReconciler) DeleteResourceDir(params *DSPAParams, directory string) error {
	templates, err := util.GetTemplatesInDir(r.TemplatesPath, directory)
	if err != nil {
		return err
	}
	return r.DeleteResourceAll(params, templates)
}

func (r *DSPAReconciler) DeleteResourceAll(params *DSPAParams, templates []string) error {
	for _, template := range templates {
		err := r.DeleteResource(params, template)
		if err != nil {
			if !apierrs.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

func (r *DSPAReconciler) DeleteResourceIfItExists(ctx context.Context, obj client.Object, nn types.NamespacedName) error {
	err := r.Get(ctx, nn, obj)
	if err == nil {
		err = r.Delete(ctx, obj)
	} else if apierrs.IsNotFound(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	return err
}

//+kubebuilder:rbac:groups=datasciencepipelinesapplications.opendatahub.io,resources=datasciencepipelinesapplications,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=datasciencepipelinesapplications.opendatahub.io,resources=datasciencepipelinesapplications/api,verbs=get;list;watch;create;update;patch;delete
// Prometheus scrapes /metrics through kube-rbac-proxy, which checks this DSPA
// subresource. The operator must hold get so it can grant that permission on
// the namespaced ds-pipeline-metrics Role.
//+kubebuilder:rbac:groups=datasciencepipelinesapplications.opendatahub.io,resources=datasciencepipelinesapplications/metrics,verbs=get
//+kubebuilder:rbac:groups=datasciencepipelinesapplications.opendatahub.io,resources=datasciencepipelinesapplications/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=datasciencepipelinesapplications.opendatahub.io,resources=datasciencepipelinesapplications/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list
//+kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=list
//+kubebuilder:rbac:groups=core,resources=secrets;configmaps;services;serviceaccounts;persistentvolumes;persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=create;delete;get
//+kubebuilder:rbac:groups=argoproj.io,resources=workflows,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=argoproj.io,resources=workflowtaskresults,verbs=create;patch
//+kubebuilder:rbac:groups=argoproj.io,resources=workflowartifactgctasks;workflowartifactgctasks/finalizers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=pods;pods/exec;pods/log,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core;apps;extensions,resources=deployments;deployments/finalizers;replicasets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=kubeflow.org,resources=scheduledworkflows;scheduledworkflows/finalizers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=ray.io,resources=rayclusters;rayjobs;rayservices,verbs=create;get;list;patch;delete
//+kubebuilder:rbac:groups=serving.kserve.io,resources=inferenceservices,verbs=create;get;list;patch;delete
//+kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
//+kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=list
//+kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
//+kubebuilder:rbac:groups=image.openshift.io,resources=imagestreamtags,verbs=get
//+kubebuilder:rbac:groups=config.openshift.io,resources=apiservers,verbs=get;list;watch
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch;list
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
// Pipeline tasks can create AppWrappers to submit distributed training jobs
// (e.g. RayCluster via Kueue). The operator needs these permissions for RBAC
// escalation prevention when creating the pipeline-runner namespace-scoped Role.
//+kubebuilder:rbac:groups=workload.codeflare.dev,resources=appwrappers;appwrappers/finalizers;appwrappers/status,verbs=create;delete;deletecollection;get;list;patch;update;watch
//+kubebuilder:rbac:groups=pipelines.kubeflow.org,resources=pipelines;pipelines/finalizers,verbs=create;get;list;watch;update;patch;delete
//+kubebuilder:rbac:groups=pipelines.kubeflow.org,resources=pipelineversions;pipelineversions/status;pipelineversions/finalizers,verbs=create;get;list;watch;update;patch;delete
//+kubebuilder:rbac:groups=mlflow.opendatahub.io,resources=mlflows,verbs=get;list;watch
//+kubebuilder:rbac:groups=mlflow.kubeflow.org,resources=experiments,verbs=create;get;list;update
//+kubebuilder:rbac:groups=mlflow.kubeflow.org,resources=runs,verbs=create;get;update;list

func (r *DSPAReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("namespace", req.Namespace).WithValues("dspa_name", req.Name)

	log.V(1).Info("DataSciencePipelinesApplication Reconciler called.")

	dspa := &dspav1.DataSciencePipelinesApplication{}
	err := r.Get(ctx, req.NamespacedName, dspa)
	if err != nil && apierrs.IsNotFound(err) {
		log.V(1).Info("DSPA resource was not found, assuming it was recently deleted, nothing to do here")
		return ctrl.Result{}, nil
	} else if err != nil {
		log.Error(err, "Encountered error when fetching DSPA")
		return ctrl.Result{}, err
	}

	if dspa.DeletionTimestamp != nil {
		return r.reconcileDSPADeletion(ctx, dspa, log)
	}

	supported := util.DSPAWithSupportedDSPVersion(dspa)
	if supported && !controllerutil.ContainsFinalizer(dspa, finalizerName) {
		controllerutil.AddFinalizer(dspa, finalizerName)
		if err := r.Update(ctx, dspa); err != nil {
			return ctrl.Result{}, err
		}
	}
	upgrade := dspa.Status.MLMDUpgrade
	activeCutover := upgrade != nil && upgrade.Phase != dspav1.MLMDUpgradeComplete && mlmdCutoverStarted(upgrade.Attempt)
	var resyncRBAC bool
	if supported && !activeCutover {
		stage, err := r.mlmdRBACStage(ctx, dspa)
		if err != nil {
			log.Error(err, "Cannot determine the release MLMD RBAC rollout stage")
		} else if stage != "" {
			resyncRBAC = true
			grantErr := r.reconcileMLMDWriteBinding(ctx, dspa, false)
			if stage == "seed" {
				if err := r.publishMLMDWriteGrantSeed(ctx, dspa, grantErr == nil); err != nil {
					return ctrl.Result{}, err
				}
			}
			if grantErr != nil {
				log.Error(grantErr, "Cannot reconcile the DSPA write grant")
				// Preserve existing peer access while the release is still
				// staging replacement grants. Never enter drain on an error.
				if stage == "enforce" {
					return ctrl.Result{}, grantErr
				}
			}
		}
	}
	// A committed cutover retains ownership of recovery when the DSPA version changes.
	if supported || activeCutover {
		if result, held, err := r.reconcileMLMDUpgrade(ctx, dspa); held || err != nil {
			return result, err
		}
	}

	params := &DSPAParams{
		WebhookAnnotations: r.WebhookAnnotations,
	}
	var runtimeRotation ctrl.Result
	var retryMLMDRetention bool
	if supported {
		if err := r.reconcileCompletedMLMDMigrationRetention(ctx, dspa); err != nil {
			log.Error(err, "Could not apply retention to the completed MLMD migration Job")
			retryMLMDRetention = true
		}
		rotation, rotationErr := r.reconcileMLMDRuntimeRotation(ctx, dspa)
		if rotationErr != nil {
			log.Error(rotationErr, "Runtime credential rotation has not been activated")
		} else if rotation.Requeue {
			return rotation, nil
		}
		runtimeRotation = rotation
		params.MLMDRuntimeDB, err = r.mlmdRuntimeDatabase(ctx, dspa)
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	params.ResolveMLflowEndpoint = r.retrieveMLflowEndpointCached
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	params.ResolvePlatformVersion = func(ctx context.Context) (string, error) {
		return resolvePlatformVersion(ctx, reader)
	}

	dspaStatus := dspastatus.NewDSPAStatus(dspa)

	defer r.updateStatus(ctx, dspa, dspaStatus, log)
	defer func() {
		if dspa.GetDeletionTimestamp() != nil {
			return
		}
		conditions := dspaStatus.GetConditions()
		metricsMap := map[metav1.Condition]*prometheus.GaugeVec{
			util.GetConditionByType(config.DatabaseAvailable, conditions):       DBAvailableMetric,
			util.GetConditionByType(config.ObjectStoreAvailable, conditions):    ObjectStoreAvailableMetric,
			util.GetConditionByType(config.APIServerReady, conditions):          APIServerReadyMetric,
			util.GetConditionByType(config.PersistenceAgentReady, conditions):   PersistenceAgentReadyMetric,
			util.GetConditionByType(config.ScheduledWorkflowReady, conditions):  ScheduledWorkflowReadyMetric,
			util.GetConditionByType(config.WorkflowControllerReady, conditions): WorkflowControllerReadyMetric,
			util.GetConditionByType(config.ManagedPipelineValid, conditions):    ManagedPipelineValidMetric,
			util.GetConditionByType(config.CrReady, conditions):                 CrReadyMetric,
		}
		r.PublishMetrics(dspa, metricsMap)
	}()

	if !supported {
		err1 := fmt.Errorf("unsupported DSP version %s detected. Please manually remove "+
			"this DSP resource and re-apply with a supported version field set", dspa.Spec.DSPVersion)
		dspaStatus.SetDatabaseNotReady(err1, config.UnsupportedVersion)
		dspaStatus.SetObjStoreNotReady(err1, config.UnsupportedVersion)
		r.setStatusAsUnsupported(config.APIServerReady, err1, dspaStatus.SetApiServerStatus)
		r.setStatusAsUnsupported(config.PersistenceAgentReady, err1, dspaStatus.SetPersistenceAgentStatus)
		r.setStatusAsUnsupported(config.ScheduledWorkflowReady, err1, dspaStatus.SetScheduledWorkflowStatus)
		dspaStatus.SetDSPANotReady(err1, config.UnsupportedVersion)
		log.Info(err1.Error())
		return ctrl.Result{}, nil
	}

	// FixMe: Hack for stubbing gvk during tests as these are not populated by test suite
	// https://github.com/opendatahub-io/data-science-pipelines-operator/pull/7#discussion_r1102887037
	// In production we expect these to be populated
	if dspa.Kind == "" {
		dspa = dspa.DeepCopy()
		gvk := dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication")
		dspa.APIVersion, dspa.Kind = gvk.Version, gvk.Kind
	}

	// Fetch TLS profile only for active (non-deleted) DSPAs
	tlsProfile, tlsProfileType, tlsAdherence, err := r.fetchLiveTLSProfile(ctx)
	if err != nil {
		log.Error(err, "failed to fetch TLS profile")
		condition := dspastatus.BuildFalseCondition(config.APIServerReady, "TLSProfileUnavailable", fmt.Sprintf("Failed to fetch TLS profile: %v", err))
		dspaStatus.SetApiServerStatus(condition)
		return ctrl.Result{}, err
	}
	switch tlsAdherence {
	case configv1.TLSAdherencePolicyNoOpinion,
		configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly,
		configv1.TLSAdherencePolicyStrictAllComponents:
	default:
		log.Info("unknown TLS adherence policy for DSPA operands, treating as StrictAllComponents",
			"adherence", tlsAdherence)
	}
	params.TLSProfileSpec = tlsProfile
	params.TLSProfileType = tlsProfileType
	params.TLSAdherence = tlsAdherence

	requeueTime := config.GetDurationConfigWithDefault(config.RequeueTimeConfigName, config.DefaultRequeueTime)

	// ExtractParams resolves CR fields, operator config, and cluster references before any component
	// reconciles. Failures here block the whole reconcile; we surface them on APIServerReady
	// and the API server is the first workload that consumes these parameters—without inventing a
	// new condition type or touching downstream component conditions that never ran.
	err = params.ExtractParams(ctx, dspa, r.Client, r.Log)
	if err != nil {
		log.Error(err, "Failed to extract or resolve DSPA parameters")
		r.setStatusAsNotReady(config.APIServerReady, err, dspaStatus.SetApiServerStatus)
		dspaStatus.SetDSPANotReady(err, config.FailingToDeploy)
		return ctrl.Result{Requeue: true, RequeueAfter: requeueTime}, nil
	}

	err = r.ReconcileDatabase(ctx, dspa, params)
	if err != nil {
		dspaStatus.SetDatabaseNotReady(err, config.FailingToDeploy)
		return ctrl.Result{}, err
	} else {
		dspaStatus.SetDatabaseReady()
	}

	err = r.ReconcileStorage(ctx, dspa, params)
	if err != nil {
		dspaStatus.SetObjStoreNotReady(err, config.FailingToDeploy)
		return ctrl.Result{}, err
	} else {
		dspaStatus.SetObjStoreReady()
	}

	// Get Prereq Status (DB and ObjStore Ready)
	dbAvailable, err := r.isDatabaseAccessible(dspa, params)

	if err != nil {
		dspaStatus.SetDatabaseNotReady(err, config.FailingToDeploy)
	} else {
		dspaStatus.SetDatabaseReady()
	}

	objStoreAvailable, err := r.isObjectStorageAccessible(ctx, dspa, params)
	if errors.Is(err, ErrObjectStoreSkipped) {
		dspaStatus.SetObjStoreReadinessSkipped("Object Store connectivity verification skipped due to CredentialsMode")
	} else if err != nil {
		dspaStatus.SetObjStoreNotReady(err, config.FailingToDeploy)
	} else {
		dspaStatus.SetObjStoreReady()
	}

	dspaPrereqsReady := dbAvailable && objStoreAvailable
	managedPipelinesRequeue := false

	if dspaPrereqsReady {
		// Manage Common Manifests
		err = r.ReconcileCommon(dspa, params)
		if err != nil {
			return ctrl.Result{}, err
		}

		if dspa.Spec.APIServer != nil && dspa.Spec.APIServer.PipelineStore == "kubernetes" {
			err = r.ReconcileWebhook(ctx, params)
			if err != nil {
				dspaStatus.SetWebhookNotReady(err, config.FailingToDeploy)
				return ctrl.Result{}, err
			}
			ready, reason := r.checkWebhookStatus(ctx, params)
			if ready {
				dspaStatus.SetWebhookReady()
			} else {
				dspaStatus.SetWebhookNotReady(nil, reason)
				return ctrl.Result{RequeueAfter: requeueTime}, nil
			}
		} else {
			dspaStatus.SetWebhookNotApplicable()
		}

		proceed, shouldRequeue, validationErr := r.validateManagedPipelines(ctx, dspa, dspaStatus, log)
		if validationErr != nil {
			return ctrl.Result{}, validationErr
		}
		if shouldRequeue {
			managedPipelinesRequeue = true
		}
		if !proceed {
			r.preservePostValidationConditions(dspa, dspaStatus)
			return ctrl.Result{}, nil
		}

		err = r.ReconcileAPIServer(ctx, dspa, params)
		if err != nil {
			r.setStatusAsNotReady(config.APIServerReady, err, dspaStatus.SetApiServerStatus)
			return ctrl.Result{}, err
		} else {
			r.setStatus(ctx, params.APIServerDefaultResourceName, config.APIServerReady, dspa,
				dspaStatus.SetApiServerStatus, log)
		}

		err = r.ReconcilePersistenceAgent(dspa, params)
		if err != nil {
			r.setStatusAsNotReady(config.PersistenceAgentReady, err, dspaStatus.SetPersistenceAgentStatus)
			return ctrl.Result{}, err
		} else {
			r.setStatus(ctx, params.PersistentAgentDefaultResourceName, config.PersistenceAgentReady, dspa,
				dspaStatus.SetPersistenceAgentStatus, log)
		}

		err = r.ReconcileScheduledWorkflow(dspa, params)
		if err != nil {
			r.setStatusAsNotReady(config.ScheduledWorkflowReady, err, dspaStatus.SetScheduledWorkflowStatus)
			return ctrl.Result{}, err
		} else {
			r.setStatus(ctx, params.ScheduledWorkflowDefaultResourceName, config.ScheduledWorkflowReady, dspa,
				dspaStatus.SetScheduledWorkflowStatus, log)
		}

		workflowControllerEnabled, err := r.ReconcileWorkflowController(ctx, dspa, params)
		if err != nil {
			dspaStatus.SetWorkflowControllerNotReady(err, config.FailingToDeploy)
			return ctrl.Result{}, err
		} else {
			if workflowControllerEnabled {
				r.setStatus(ctx, params.WorkflowControllerDefaultResourceName, config.WorkflowControllerReady, dspa,
					dspaStatus.SetWorkflowControllerStatus, log)
			} else {
				dspaStatus.SetWorkflowControllerNotApplicable()
			}
		}

	}

	if !dspaPrereqsReady {
		log.Info(fmt.Sprintf("Health check for Database or Object Store failed, retrying in %d seconds.", int(requeueTime.Seconds())))

		return ctrl.Result{Requeue: true, RequeueAfter: requeueTime}, nil
	}

	if managedPipelinesRequeue {
		return ctrl.Result{RequeueAfter: requeueTime}, nil
	}
	if runtimeRotation.RequeueAfter > 0 {
		return runtimeRotation, nil
	}
	if retryMLMDRetention {
		return ctrl.Result{RequeueAfter: mlmdHeldRequeue}, nil
	}
	if resyncRBAC {
		return ctrl.Result{RequeueAfter: mlmdRBACResync}, nil
	}
	return ctrl.Result{}, nil
}

// preservePostValidationConditions restores conditions for components that
// are reconciled after managed-pipeline validation. When validation blocks
// deployment (!proceed), these components are not re-evaluated, so their
// conditions must be carried forward from the previous status to avoid
// overwriting accurate state with Unknown.
func (r *DSPAReconciler) preservePostValidationConditions(
	dspa *dspav1.DataSciencePipelinesApplication,
	dspaStatus dspastatus.DSPAStatus,
) {
	conditionSetters := []struct {
		condType  string
		setStatus func(metav1.Condition)
	}{
		{config.APIServerReady, dspaStatus.SetApiServerStatus},
		{config.PersistenceAgentReady, dspaStatus.SetPersistenceAgentStatus},
		{config.ScheduledWorkflowReady, dspaStatus.SetScheduledWorkflowStatus},
		{config.WorkflowControllerReady, dspaStatus.SetWorkflowControllerStatus},
	}
	for _, cs := range conditionSetters {
		prev := util.GetConditionByType(cs.condType, dspa.Status.Conditions)
		if prev.Type == cs.condType {
			cs.setStatus(prev)
		}
	}
}

// validateManagedPipelines checks CR pipeline names against the manifest.
// Returns (proceed, shouldRequeue, err), where proceed indicates whether the
// reconciler should continue to deploy the API server.
// Permanent validation failures return (false, false, nil) to block deployment
// without controller-runtime retries, while transient fetch failures return
// (true, true, nil) so status can self-heal on a timed requeue.
func (r *DSPAReconciler) validateManagedPipelines(
	ctx context.Context,
	dspa *dspav1.DataSciencePipelinesApplication,
	dspaStatus dspastatus.DSPAStatus,
	log logr.Logger,
) (bool, bool, error) {
	if !dspa.ManagedPipelinesEnabled() {
		dspaStatus.SetManagedPipelineNotApplicable()
		return true, false, nil
	}
	mp := dspa.Spec.APIServer.ManagedPipelines
	if mp == nil || len(mp.Pipelines) == 0 {
		dspaStatus.SetManagedPipelineNotApplicable()
		return true, false, nil
	}

	manifestNames, err := r.ManifestFetcher.FetchPipelineNames(ctx, mp.Image)
	if err != nil {
		var pe *permanentError
		if errors.As(err, &pe) {
			log.Info("Managed pipeline configuration error (permanent)", "error", err, "image", mp.Image)
			dspaStatus.SetManagedPipelineInvalid(err, config.ManagedPipelineInvalid)
			return false, false, nil
		}
		log.Error(err, "Failed to fetch managed-pipelines.json from image (transient)", "image", mp.Image)
		dspaStatus.SetManagedPipelineInvalid(err, config.ManagedPipelinesFetchError)
		return true, true, nil
	}

	if err := ValidateManagedPipelineNames(mp.Pipelines, manifestNames); err != nil {
		log.Info("Managed pipeline validation failed", "error", err)
		dspaStatus.SetManagedPipelineInvalid(err, config.ManagedPipelineInvalid)
		return false, false, nil
	}

	dspaStatus.SetManagedPipelineValid()
	return true, false, nil
}

func (r *DSPAReconciler) setStatusAsNotReady(conditionType string, err error, setStatus func(metav1.Condition)) {
	condition := dspastatus.BuildFalseCondition(conditionType, config.FailingToDeploy, err.Error())
	setStatus(condition)
}

func (r *DSPAReconciler) setStatusAsUnsupported(conditionType string, err error, setStatus func(metav1.Condition)) {
	condition := dspastatus.BuildFalseCondition(conditionType, config.UnsupportedVersion, err.Error())
	setStatus(condition)
}

func (r *DSPAReconciler) setStatus(ctx context.Context, resourceName string, conditionType string,
	dspa *dspav1.DataSciencePipelinesApplication, setStatus func(metav1.Condition),
	log logr.Logger) {
	condition, err := r.evaluateCondition(ctx, dspa, resourceName, conditionType)
	setStatus(condition)
	if err != nil {
		log.Error(err, fmt.Sprintf("Encountered error when creating the %s readiness condition", conditionType))
	}
}

func (r *DSPAReconciler) checkWebhookStatus(ctx context.Context, params *DSPAParams) (bool, string) {
	deployment := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Name: params.WebhookName, Namespace: params.DSPONamespace}, deployment)
	if err != nil {
		if apierrs.IsNotFound(err) {
			return false, config.ComponentDeploymentNotFound
		}
		return false, config.FailingToDeploy
	}

	availableCond := util.GetDeploymentCondition(deployment.Status, appsv1.DeploymentAvailable)
	if availableCond == nil || availableCond.Status != corev1.ConditionTrue {
		return false, config.MinimumReplicasAvailable
	}

	return true, ""
}

func (r *DSPAReconciler) checkAvailableKubernetesDSPAs(ctx context.Context, excludeName, excludeNamespace string) (bool, error) {
	list := &dspav1.DataSciencePipelinesApplicationList{}
	err := r.List(ctx, list)
	if err != nil {
		return false, err
	}

	for _, dspa := range list.Items {
		if dspa.Name == excludeName && dspa.Namespace == excludeNamespace {
			continue
		}
		if dspa.Spec.APIServer != nil && dspa.Spec.APIServer.PipelineStore == "kubernetes" {
			return true, nil
		}
	}
	return false, nil
}

func (r *DSPAReconciler) reconcileDSPADeletion(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, log logr.Logger) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(dspa, finalizerName) {
		return ctrl.Result{}, nil
	}
	if upgrade := dspa.Status.MLMDUpgrade; upgrade != nil && upgrade.Attempt != nil {
		if upgrade.Attempt.Postwrite != nil && upgrade.Phase != dspav1.MLMDUpgradeComplete {
			result, _, err := r.reconcileMLMDPostwrite(ctx, dspa)
			return result, err
		}
		if upgrade.Attempt.Prewrite != nil && upgrade.Phase != dspav1.MLMDUpgradeComplete {
			result, _, err := r.reconcileMLMDPrewrite(ctx, dspa)
			return result, err
		}
		if upgrade.Phase != dspav1.MLMDUpgradeComplete && mlmdCutoverStarted(upgrade.Attempt) &&
			!mlmdIsReversibleDrain(upgrade.Attempt.Step) {
			return ctrl.Result{}, fmt.Errorf("DSPA deletion requires recovery of the active MLMD cutover")
		}
		pending, err := r.stopMLMDReadChecks(ctx, dspa)
		if err != nil || pending {
			return ctrl.Result{RequeueAfter: mlmdPollInterval}, err
		}
		if mlmdIsReversibleDrain(upgrade.Attempt.Step) {
			if err := r.removeMLMDAdmission(ctx, dspa, upgrade.Attempt); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if err := r.deleteManagedMLMDPreparation(ctx, dspa); err != nil {
		return ctrl.Result{}, err
	}
	params := &DSPAParams{Name: dspa.Name, Namespace: dspa.Namespace, DSPONamespace: os.Getenv("DSPO_NAMESPACE")}
	if err := r.deleteAPIServerMetricsResources(ctx, dspa); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.cleanUpResources(params); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.CleanUpWebhookIfUnused(ctx, dspa, params); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(dspa, finalizerName)
	if err := r.Update(ctx, dspa); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("DSPA resources cleaned up.")
	return ctrl.Result{}, nil
}

func (r *DSPAReconciler) updateStatus(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication,
	dspaStatus dspastatus.DSPAStatus, log logr.Logger) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &dspav1.DataSciencePipelinesApplication{}
		if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(dspa), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != dspa.UID || current.Generation != dspa.Generation || current.DeletionTimestamp != nil {
			return nil
		}
		base := current.DeepCopy()
		current.Status.Components = r.GetComponents(ctx, current)
		current.Status.Conditions = dspaStatus.GetConditions()
		if seeded := apimeta.FindStatusCondition(base.Status.Conditions, mlmdWriteGrantSeeded); seeded != nil {
			apimeta.SetStatusCondition(&current.Status.Conditions, *seeded)
		}
		return r.Status().Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		log.Error(err, errorUpdatingDspaStatusMsg)
	}
}

// evaluateCondition evaluates if condition with "name" is in condition of type "conditionType".
// this procedure is valid only for conditions with bool status type, for conditions of non bool type
// results are undefined.
func (r *DSPAReconciler) evaluateCondition(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, component string, conditionType string) (metav1.Condition, error) {
	condition := dspastatus.BuildUnknownCondition(conditionType)
	deployment := &appsv1.Deployment{}

	err := r.Get(ctx, types.NamespacedName{Name: component, Namespace: dspa.Namespace}, deployment)
	if err != nil {
		if apierrs.IsNotFound(err) {
			condition.Reason = config.ComponentDeploymentNotFound
			condition.Status = metav1.ConditionFalse
			condition.Message = fmt.Sprintf("Deployment for component \"%s\" is missing - pre-requisite component may not yet be available.", component)
			return condition, nil
		} else {
			return metav1.Condition{}, err
		}
	}

	// First check if deployment is scaled down, if it is, component is deemed not ready
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0 {
		condition.Reason = config.MinimumReplicasAvailable
		condition.Status = metav1.ConditionFalse
		condition.Message = fmt.Sprintf("Deployment for component \"%s\" is scaled down.", component)
		return condition, nil
	}

	// At this point component is not minimally available, possible scenarios:
	// 1. Component deployment has encountered errors
	// 2. Component is still deploying
	// We check for (1), and if no errors are found we presume (2)

	progressingCond := util.GetDeploymentCondition(deployment.Status, appsv1.DeploymentProgressing)
	availableCond := util.GetDeploymentCondition(deployment.Status, appsv1.DeploymentAvailable)
	replicaFailureCond := util.GetDeploymentCondition(deployment.Status, appsv1.DeploymentReplicaFailure)

	if availableCond != nil && availableCond.Status == corev1.ConditionTrue {
		// If this DSPA component is minimally available, we are done.
		condition.Reason = config.MinimumReplicasAvailable
		condition.Status = metav1.ConditionTrue
		condition.Message = fmt.Sprintf("Component [%s] is minimally available.", component)
		return condition, nil
	}

	// There are two possible reasons for progress failing, deadline and replica create error:
	// https://github.com/kubernetes/kubernetes/blob/release-1.27/pkg/controller/deployment/util/deployment_util.go#L69
	// We check for both to investigate potential issues during deployment
	if progressingCond != nil && progressingCond.Status == corev1.ConditionFalse &&
		(progressingCond.Reason == "ProgressDeadlineExceeded" || progressingCond.Reason == "ReplicaSetCreateError") {
		condition.Reason = config.FailingToDeploy
		condition.Status = metav1.ConditionFalse
		condition.Message = fmt.Sprintf("Component [%s] has failed to progress. Reason: [%s]. "+
			"Message: [%s]", component, progressingCond.Reason, progressingCond.Message)
		return condition, nil
	}

	if replicaFailureCond != nil && replicaFailureCond.Status == corev1.ConditionTrue {
		condition.Reason = config.FailingToDeploy
		condition.Status = metav1.ConditionFalse
		condition.Message = fmt.Sprintf("Component's replica [%s] has failed to create. Reason: [%s]. "+
			"Message: [%s]", component, replicaFailureCond.Reason, replicaFailureCond.Message)
		return condition, nil
	}

	// Search through the pods associated with this deployment
	// if a failed pod is encountered, report Ready=false with failure
	// message
	podList := &corev1.PodList{}
	opts := []client.ListOption{
		client.MatchingLabels(deployment.Spec.Selector.MatchLabels),
	}
	err = r.Client.List(ctx, podList, opts...)
	if err != nil {
		return metav1.Condition{}, err
	}

	hasPodFailures := false
	podFailureMessage := ""
	// We loop through all pods within this deployment and inspect their statuses for failures
	// Any failure detected in any pod results in FailingToDeploy status
	for _, p := range podList.Items {
		if p.Status.Phase == corev1.PodFailed {
			hasPodFailures = true
			podFailureMessage += fmt.Sprintf("Pod named [%s] that is associated with this component [%s] "+
				"is in failed phase.", p.Name, component)
		}
		// We loop through the containers in each pod, as in some cases the Pod can be in pending state
		// but an individual container may be failing due to runtime errors.
		for _, c := range p.Status.ContainerStatuses {
			if c.State.Waiting != nil && c.State.Waiting.Reason == "CrashLoopBackOff" {
				condition.Reason = config.FailingToDeploy
				condition.Status = metav1.ConditionFalse
				// We concatenate messages from all failing containers.
				condition.Message = fmt.Sprintf("Component [%s] is in CrashLoopBackOff. "+
					"Message from pod: [%s]", component, c.State.Waiting.Message)
				return condition, nil
			}
		}
	}

	if hasPodFailures {
		condition.Status = metav1.ConditionFalse
		condition.Reason = config.FailingToDeploy
		condition.Message = podFailureMessage
		return condition, nil
	}

	// No errors encountered, assume deployment is progressing successfully
	// If this DSPA component is minimally available, we are done.
	condition.Reason = config.Deploying
	condition.Status = metav1.ConditionFalse
	condition.Message = fmt.Sprintf("Component [%s] is deploying.", component)
	return condition, nil

}

func (r *DSPAReconciler) PublishMetrics(dspa *dspav1.DataSciencePipelinesApplication, metricsMap map[metav1.Condition]*prometheus.GaugeVec) {
	log := r.Log.WithValues("namespace", dspa.Namespace).WithValues("dspa_name", dspa.Name)
	log.Info("Publishing Ready Metrics")

	for conditionType, metric := range metricsMap {
		condition := conditionType
		if condition.Type == config.ManagedPipelineValid {
			setManagedPipelineValidMetricByReason(dspa.Name, dspa.Namespace, condition.Reason)
			continue
		}
		status := condition.Status
		value := 0
		if status == metav1.ConditionTrue {
			value = 1
		}
		log.Info(condition.Type, " Status:", status)
		metric.WithLabelValues(dspa.Name, dspa.Namespace).Set(float64(value))
	}
}

func (r *DSPAReconciler) GetComponents(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) dspav1.ComponentStatus {
	log := r.Log.WithValues("namespace", dspa.Namespace).WithValues("dspa_name", dspa.Name)
	apiServerResourceName := fmt.Sprintf("ds-pipeline-%s", dspa.Name)

	apiServerUrl, err := util.GetServiceHostname(ctx, apiServerResourceName, dspa.Namespace, r.Client)
	if err != nil {
		log.Error(err, "Error retrieving API Server Service endpoint")
	}

	apiServerExternalUrl, err := util.GetRouteHostname(ctx, apiServerResourceName, dspa.Namespace, r.Client)
	if err != nil {
		log.Error(err, "Error retrieving API Server Route endpoint")
	}

	apiServerComponent := &dspav1.ComponentDetailStatus{}
	if apiServerUrl != "" {
		apiServerComponent.Url = apiServerUrl
	}
	if apiServerExternalUrl != "" {
		apiServerComponent.ExternalUrl = apiServerExternalUrl
	}

	status := dspav1.ComponentStatus{
		// Always publish mlmdProxy (empty object). Dashboard clients dereference
		// status.components.mlmdProxy.url and crash when the key is missing.
		MLMDProxy: dspav1.ComponentDetailStatus{},
	}
	if apiServerComponent.Url != "" && apiServerComponent.ExternalUrl != "" {
		status.APIServer = *apiServerComponent
	}
	return status
}

// SetupWithManager sets up the controller with the Manager.
func (r *DSPAReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.mlmdRESTConfig = mgr.GetConfig()
	if r.ManifestFetcher == nil {
		r.ManifestFetcher = NewOCIManifestFetcher(r.Log, r.AllowedRegistries)
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&dspav1.DataSciencePipelinesApplication{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&routev1.Route{}).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			if object.GetNamespace() != os.Getenv("DSPO_NAMESPACE") || object.GetLabels()[config.MLMDCheckLabel] == "" {
				return nil
			}
			annotations := object.GetAnnotations()
			if annotations[mlmdDSPAName] == "" || annotations[mlmdDSPANamespace] == "" {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{
				Name: annotations[mlmdDSPAName], Namespace: annotations[mlmdDSPANamespace],
			}}}
		})).
		// Watch for global ca bundle, if one is added to this namespace
		// we need to reconcile on all the dspa's in this namespace
		// so they may mount this cert in the appropriate containers
		WatchesRawSource(source.Kind[client.Object](mgr.GetCache(), &corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
				cm := o.(*corev1.ConfigMap)
				thisNamespace := cm.Namespace
				log := r.Log.WithValues("namespace", thisNamespace)

				if cm.Name != "odh-trusted-ca-bundle" {
					return nil
				}

				var dspaList dspav1.DataSciencePipelinesApplicationList
				if err := r.List(ctx, &dspaList, client.InNamespace(thisNamespace)); err != nil {
					log.Error(err, "unable to list DSPA's when attempting to handle Global CA Bundle event.")
					return nil
				}

				var reconcileRequests []reconcile.Request
				for _, dspa := range dspaList.Items {
					// Only update supported DSP versions
					if util.DSPAWithSupportedDSPVersion(&dspa) {
						namespacedName := types.NamespacedName{
							Name:      dspa.Name,
							Namespace: thisNamespace,
						}
						reconcileRequests = append(reconcileRequests, reconcile.Request{NamespacedName: namespacedName})
					}
				}

				if len(reconcileRequests) > 0 {
					log.V(1).Info(fmt.Sprintf("Reconcile event triggered by change in event on Global CA Bundle: %s", cm.Name))
				}

				return reconcileRequests
			}),
		)).
		WatchesRawSource(source.Kind[client.Object](mgr.GetCache(), &corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
				if !isPlatformConfigMap(object) {
					return nil
				}

				var dspaList dspav1.DataSciencePipelinesApplicationList
				if err := r.List(ctx, &dspaList); err != nil {
					r.Log.Error(err, "unable to list DSPAs after platform configuration change")
					return nil
				}

				requests := make([]reconcile.Request, 0, len(dspaList.Items))
				for i := range dspaList.Items {
					if util.DSPAWithSupportedDSPVersion(&dspaList.Items[i]) {
						requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&dspaList.Items[i])})
					}
				}
				return requests
			}),
		)).
		WatchesRawSource(source.Kind[client.Object](mgr.GetCache(), &corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
				pod := o.(*corev1.Pod)
				log := r.Log.WithValues("namespace", pod.Namespace)

				component, hasComponentLabel := pod.Labels[config.DSPComponentk8sLabel]
				if !hasComponentLabel || component != config.DSPComponentk8sLabelValue {
					return nil
				}

				// Silently skip reconcile on this pod if the resource was owned
				// by an unsupported dspa
				if !util.HasSupportedDSPVersionLabel(pod.Labels) {
					return nil
				}

				dspaName, hasDSPALabel := pod.Labels["dspa"]
				if !hasDSPALabel {
					msg := fmt.Sprintf("Pod with data-science-pipelines label encountered, but is missing dspa "+
						"label, could not reconcile on [Pod: %s] ", pod.Name)
					log.V(1).Info(msg)
					return nil
				}

				log.V(1).Info(fmt.Sprintf("Reconcile event triggered by [Pod: %s] ", pod.Name))
				namespacedName := types.NamespacedName{
					Name:      dspaName,
					Namespace: pod.Namespace,
				}
				return []reconcile.Request{{NamespacedName: namespacedName}}
			}),
		)).
		WatchesRawSource(source.Kind[client.Object](mgr.GetCache(), &corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
				secret := o.(*corev1.Secret)
				log := r.Log.WithValues("namespace", secret.Namespace)

				if secret.Namespace == os.Getenv("DSPO_NAMESPACE") && strings.HasPrefix(secret.Name, mlmdRuntimeRequestPrefix) {
					name, namespace := secret.Annotations[mlmdDSPAName], secret.Annotations[mlmdDSPANamespace]
					if name != "" && namespace != "" {
						return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}}
					}
					return nil
				}
				if secret.Annotations["openshift.io/owning-component"] != "service-ca" {
					return nil
				}
				serviceName := secret.Annotations["service.beta.openshift.io/originating-service-name"]

				namespacedServiceName := types.NamespacedName{
					Name:      serviceName,
					Namespace: secret.Namespace,
				}

				service := &corev1.Service{}

				err := r.Get(ctx, namespacedServiceName, service)
				if err != nil {
					return nil
				}
				dspaName, hasDSPALabel := service.Labels["dspa"]
				if !hasDSPALabel {
					return nil
				}

				// Silently skip reconcile on this ervice if the resource was owned
				// by an unsupported DSPA
				if !util.HasSupportedDSPVersionLabel(service.Labels) {
					return nil
				}

				namespacedDspaName := types.NamespacedName{
					Name:      dspaName,
					Namespace: secret.Namespace,
				}
				log.V(1).Info(fmt.Sprintf("Reconcile event triggered by change on Secret: %s owned by service-ca: %s", secret.Name, serviceName))
				return []reconcile.Request{{NamespacedName: namespacedDspaName}}
			}),
		))
	if config.AIPipelinesModuleControllerEnabled() {
		b = b.Watches(
			&aipipelinesv1alpha1.AIPipelines{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAllSupportedDSPAs),
		)
	}
	// Watch APIServer for TLS profile/adherence changes → reconcile all DSPAs.
	if r.HasOpenShiftConfigAPI {
		b = b.Watches(
			&configv1.APIServer{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAllSupportedDSPAs),
		)
	}
	return b.WithOptions(controller.Options{
		MaxConcurrentReconciles: r.MaxConcurrentReconciles,
	}).
		Complete(r)
}

func (r *DSPAReconciler) enqueueAllSupportedDSPAs(ctx context.Context, _ client.Object) []reconcile.Request {
	var dspaList dspav1.DataSciencePipelinesApplicationList
	if err := r.List(ctx, &dspaList); err != nil {
		r.Log.Error(err, "Unable to list DSPAs after an AIPipelines configuration change")
		return nil
	}

	requests := make([]reconcile.Request, 0, len(dspaList.Items))
	for i := range dspaList.Items {
		dspa := &dspaList.Items[i]
		if !util.DSPAWithSupportedDSPVersion(dspa) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
			Name:      dspa.Name,
			Namespace: dspa.Namespace,
		}})
	}
	return requests
}

// cleanUpResources cleans up any resources not handled by garbage collection, like Cluster ResourceRequirements.
func (r *DSPAReconciler) cleanUpResources(params *DSPAParams) error {
	DeleteMetrics(params.Name, params.Namespace)

	return r.CleanUpCommon(params)
}
