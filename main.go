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

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/golang/glog"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/spf13/viper"

	"github.com/fsnotify/fsnotify"
	aipipelinesv1alpha1 "github.com/opendatahub-io/data-science-pipelines-operator/api/aipipelines/v1alpha1"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers"
	buildv1 "github.com/openshift/api/build/v1"
	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"
	routev1 "github.com/openshift/api/route/v1"
	tlspkg "github.com/openshift/controller-runtime-common/pkg/tls"
	"go.uber.org/zap/zapcore"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	// to ensure that exec-entrypoint and run can make use of them.
	admv1 "k8s.io/api/admissionregistration/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	//+kubebuilder:scaffold:imports
	mlflowv1 "github.com/opendatahub-io/mlflow-operator/api/v1"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// stripManagedFields removes managed fields from cached objects to reduce memory.
func stripManagedFields(i interface{}) (interface{}, error) {
	if obj, ok := i.(client.Object); ok {
		obj.SetManagedFields(nil)
	}
	return i, nil
}

// stripConfigMapData removes data payloads and managed fields from cached ConfigMaps.
// ConfigMap data is read via direct API calls (DisableFor) when needed.
// Note: SetManagedFields is called here because DefaultTransform does not apply
// to types that have a per-type Transform override in ByObject.
func stripConfigMapData(i interface{}) (interface{}, error) {
	if cm, ok := i.(*corev1.ConfigMap); ok {
		cm.Data = nil
		cm.BinaryData = nil
		if cm.Annotations != nil {
			delete(cm.Annotations, "kubectl.kubernetes.io/last-applied-configuration")
		}
		cm.SetManagedFields(nil)
	}
	return i, nil
}

// stripSecretData removes data payloads and managed fields from cached Secrets.
// Secret data is read via direct API calls (DisableFor) when needed.
// Note: SetManagedFields is called here because DefaultTransform does not apply
// to types that have a per-type Transform override in ByObject.
func stripSecretData(i interface{}) (interface{}, error) {
	if s, ok := i.(*corev1.Secret); ok {
		s.Data = nil
		s.StringData = nil
		if s.Annotations != nil {
			delete(s.Annotations, "kubectl.kubernetes.io/last-applied-configuration")
		}
		s.SetManagedFields(nil)
	}
	return i, nil
}

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(buildv1.AddToScheme(scheme))
	utilruntime.Must(imagev1.AddToScheme(scheme))
	utilruntime.Must(routev1.AddToScheme(scheme))
	utilruntime.Must(configv1.Install(scheme))

	utilruntime.Must(dspav1.AddToScheme(scheme))
	utilruntime.Must(aipipelinesv1alpha1.AddToScheme(scheme))
	utilruntime.Must(mlflowv1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme

	controllers.InitMetrics()
}

func initConfig(configPath string) error {
	// Import environment variable, support nested vars e.g. OBJECTSTORECONFIG_ACCESSKEY
	replacer := strings.NewReplacer(".", "_")
	viper.SetEnvKeyReplacer(replacer)
	// Check for an environment variable any time a viper.Get request is made.
	viper.AutomaticEnv()
	// BindEnv: AutomaticEnv+replacer maps Images.PipelinesComponents to IMAGES_PIPELINESCOMPONENTS
	// (no underscores between words), not IMAGES_PIPELINES_COMPONENTS; bind explicitly to match params.env.
	if err := viper.BindEnv("Images.PipelinesComponents", "IMAGES_PIPELINES_COMPONENTS"); err != nil {
		return err
	}
	// Treat empty environment variables as set
	viper.AllowEmptyEnv(true)

	// Set configuration file name. The format is auto-detected in this case.
	viper.SetConfigName("config")
	viper.AddConfigPath(configPath)
	err := viper.ReadInConfig()
	if err != nil {
		return err
	}

	for _, c := range config.GetConfigRequiredFields() {
		if !viper.IsSet(c) {
			return fmt.Errorf("missing required field in config: %s", c)
		}
	}

	// Watch cfg file for live changes
	viper.WatchConfig()
	viper.OnConfigChange(func(e fsnotify.Event) {
		// Read in cfg again
		err := viper.ReadInConfig()
		if err != nil {
			return
		}
	})

	return nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "mlmd-maintenance" {
		if err := serveMLMDMaintenance(ctrl.SetupSignalHandler()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	var metricsAddr string
	var metricsCertPath string
	var metricsSecure bool
	var enableLeaderElection bool
	var probeAddr string
	var configPath string
	var maxConcurrentReconciles int
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "", "The directory that contains the metrics endpoint certificate.")
	flag.BoolVar(&metricsSecure, "metrics-secure", false,
		"If set, the metrics endpoint is served securely via HTTPS.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&configPath, "config", "", "Path to JSON file containing config")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.IntVar(
		&maxConcurrentReconciles, "MaxConcurrentReconciles",
		config.DefaultMaxConcurrentReconciles,
		"Maximum concurrent reconciles")
	opts := zap.Options{
		Development: true,
		TimeEncoder: zapcore.TimeEncoderOfLayout(time.RFC3339),
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	dspoNamespace := os.Getenv("DSPO_NAMESPACE")
	if dspoNamespace == "" {
		setupLog.Error(fmt.Errorf("missing environment variable"), "DSPO_NAMESPACE must be set")
		os.Exit(1)
	}

	err := initConfig(configPath)
	if err != nil {
		glog.Fatal(err)
	}

	// Lease is valid for 60 seconds, but renew it after 15 seconds and then give up after 50 seconds.
	// This will lessen the load on the Kubernetes API server and help reduce the number of restarts on the pod.
	leaseDuration := 60 * time.Second
	retryPeriod := 15 * time.Second
	renewDeadline := 50 * time.Second

	webhookConfigName := "pipelineversions.pipelines.kubeflow.org"

	// Build label selector for operator-managed resources using the dsp-version
	// label that is applied to all resources created through manifestival templates.
	// INVARIANT: every operator-managed child resource (Service, ServiceAccount,
	// PVC, Role, RoleBinding, Route) is created via manifestival with
	// AddLabelTransformer, so they always carry dsp-version. Do not introduce
	// bare r.Get/r.List on filtered types for resources outside this path.
	dspLabelReq, err := labels.NewRequirement(config.DSPVersionk8sLabel, selection.Exists, nil)
	if err != nil {
		panic("failed to create label requirement: " + err.Error())
	}
	dspSelector := labels.NewSelector().Add(*dspLabelReq)
	dspFilter := cache.ByObject{Label: dspSelector}
	mlmdJobLabel, err := labels.NewRequirement(config.MLMDCheckLabel, selection.Exists, nil)
	if err != nil {
		panic("failed to create MLMD Job label requirement: " + err.Error())
	}

	restCfg := ctrl.GetConfigOrDie()

	// Fetch the cluster TLS security profile for webhook and metrics servers (OpenShift only)
	bootstrapClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to create bootstrap client for TLS profile")
		os.Exit(1)
	}
	bootstrapCtx, bootstrapCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer bootstrapCancel()
	tlsResult, err := fetchTLSProfile(bootstrapCtx, bootstrapClient)
	if err != nil {
		setupLog.Error(err, "unable to resolve TLS profile, failing startup")
		os.Exit(1)
	}
	tlsOpts := tlsResult.TLSOpts
	profile := tlsResult.ProfileSpec
	hasOpenShiftConfigAPI := tlsResult.HasOpenShiftConfig
	// The adherence policy is read from the same APIServer object as the
	// profile. When it could not be determined (APIServer object missing or
	// transient API error) it defaults to NoOpinion and the
	// SecurityProfileWatcher triggers a reload once the real value is seen.
	tlsAdherence := tlsResult.Adherence
	tlsAdherenceFetched := tlsResult.AdherenceFetched

	// Gate the profile callbacks on the adherence policy. NoOpinion and
	// LegacyAdheringComponentsOnly keep the manager listener defaults (ALPN
	// only); StrictAllComponents and unknown values apply the profile.
	if hasOpenShiftConfigAPI {
		var adherenceKnown bool
		tlsOpts, adherenceKnown = tlsOptsForAdherence(tlsResult, tlsAdherence)
		if !adherenceKnown {
			setupLog.Info("unknown TLS adherence policy, treating as StrictAllComponents", "adherence", tlsAdherence)
		}
	}

	mgrOpts := ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			SecureServing: metricsSecure,
			CertDir:       metricsCertPath,
			TLSOpts:       tlsOpts,
		},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    9443,
			TLSOpts: tlsOpts,
		}),
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "f9eb95d5.opendatahub.io",
		LeaseDuration:          &leaseDuration,
		RenewDeadline:          &renewDeadline,
		RetryPeriod:            &retryPeriod,
		Cache: cache.Options{
			DefaultTransform: stripManagedFields,
			ByObject: map[client.Object]cache.ByObject{
				&batchv1.Job{}: {
					Label: labels.NewSelector().Add(*mlmdJobLabel),
				},
				// Limit the watches to only the pipelineversions.pipelines.kubeflow.org webhooks.
				&admv1.ValidatingWebhookConfiguration{}: {
					Field: fields.SelectorFromSet(fields.Set{"metadata.name": webhookConfigName}),
				},
				&admv1.MutatingWebhookConfiguration{}: {
					Field: fields.SelectorFromSet(fields.Set{"metadata.name": webhookConfigName}),
				},
				// Restrict cache to operator-managed resources only.
				// Note: Deployment is intentionally NOT filtered because the
				// operator looks up its own Deployment (which lacks the
				// dsp-version label) during webhook reconciliation.
				&corev1.Service{}:               dspFilter,
				&corev1.ServiceAccount{}:        dspFilter,
				&corev1.PersistentVolumeClaim{}: dspFilter,
				&rbacv1.Role{}:                  dspFilter,
				&rbacv1.RoleBinding{}:           dspFilter,
				&routev1.Route{}:                dspFilter,
				// Pod is watched via WatchesRawSource with a handler that filters
				// by component=data-science-pipelines label, so we can scope the
				// informer to only cache pods with that label.
				&corev1.Pod{}: {Label: labels.SelectorFromSet(labels.Set{
					config.DSPComponentk8sLabel: config.DSPComponentk8sLabelValue,
				})},
				// ConfigMap and Secret are also watched for external resources
				// (odh-trusted-ca-bundle, service-ca secrets) that lack the dsp-version
				// label. Strip data payloads instead of filtering by label so the
				// informer still detects changes to those external resources.
				&corev1.ConfigMap{}: {Transform: stripConfigMapData},
				&corev1.Secret{}:    {Transform: stripSecretData},
			},
		},
		// ConfigMap and Secret client reads bypass the cache entirely for
		// direct API reads, since the cache strips data payloads.
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{
					&corev1.ConfigMap{},
					&corev1.Secret{},
				},
			},
		},
	}
	if metricsSecure {
		mgrOpts.Metrics.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// MLflow CRs are read during reconcile; always bypass the client cache so
	// behavior does not depend on whether the CRD existed at operator startup.
	mgrOpts.Client.Cache.DisableFor = append(mgrOpts.Client.Cache.DisableFor, &mlflowv1.MLflow{})
	setupLog.Info("MLflow reads use direct API access (bypass controller-runtime client cache)")

	mgr, err := ctrl.NewManager(restCfg, mgrOpts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	webhookAnnotations := map[string]string{}
	var allowedRegistries []string

	if os.Getenv("WEBHOOK_ANNOTATIONS") != "" {
		err := json.Unmarshal([]byte(os.Getenv("WEBHOOK_ANNOTATIONS")), &webhookAnnotations)
		if err != nil {
			setupLog.Error(err, "the WEBHOOK_ANNOTATIONS environment variable is not a valid JSON object")
			os.Exit(1)
		}
	}

	// Optional allowlist for managed-pipelines OCI images. When unset/empty,
	// all registries are allowed to preserve existing operator behavior.
	if rawAllowed := os.Getenv("MANAGED_PIPELINES_ALLOWED_REGISTRIES"); rawAllowed != "" {
		for _, registry := range strings.Split(rawAllowed, ",") {
			if trimmed := strings.TrimSpace(registry); trimmed != "" {
				allowedRegistries = append(allowedRegistries, trimmed)
			}
		}
	}

	if err = (&controllers.DSPAReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		MLflowEndpointCacheTTL:  controllers.DefaultMLflowEndpointCacheTTL,
		Scheme:                  mgr.GetScheme(),
		Log:                     ctrl.Log,
		TemplatesPath:           "config/internal/",
		MaxConcurrentReconciles: maxConcurrentReconciles,
		WebhookAnnotations:      webhookAnnotations,
		AllowedRegistries:       allowedRegistries,
		HasOpenShiftConfigAPI:   hasOpenShiftConfigAPI,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DSPAParams")
		os.Exit(1)
	}

	// The DSPA controller remains active in both modes. Register the modular
	// ownership path only during the coordinated platform handoff.
	if config.AIPipelinesModuleControllerEnabled() {
		crdWatchCaches, err := controllers.SetupAIPipelinesCRDWatchCaches(mgr, dspoNamespace)
		if err != nil {
			setupLog.Error(err, "unable to configure exact-name CRD watch caches")
			os.Exit(1)
		}
		if err = (&controllers.AIPipelinesReconciler{
			Client:                mgr.GetClient(),
			APIReader:             mgr.GetAPIReader(),
			Scheme:                mgr.GetScheme(),
			Log:                   ctrl.Log.WithName("controllers").WithName("AIPipelines"),
			Namespace:             dspoNamespace,
			ApplicationsNamespace: strings.TrimSpace(os.Getenv("APPLICATIONS_NAMESPACE")),
			MonitoringNamespace:   strings.TrimSpace(os.Getenv("MONITORING_NAMESPACE")),
			CRDWatchCaches:        crdWatchCaches,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "AIPipelines")
			os.Exit(1)
		}
		if err = (&controllers.AIPipelinesArgoReconciler{
			Client:         mgr.GetClient(),
			APIReader:      mgr.GetAPIReader(),
			Scheme:         mgr.GetScheme(),
			Log:            ctrl.Log.WithName("controllers").WithName("AIPipelinesArgo"),
			Namespace:      dspoNamespace,
			CRDWatchCaches: crdWatchCaches,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "AIPipelinesArgo")
			os.Exit(1)
		}
	} else {
		setupLog.Info("AIPipelines module controller disabled; keeping legacy ownership path active")
	}

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// Register SecurityProfileWatcher on OpenShift: cancel context on TLS profile change so pod restarts
	ctx, cancel := context.WithCancel(ctrl.SetupSignalHandler())
	defer cancel()
	if hasOpenShiftConfigAPI {
		watcher := &tlspkg.SecurityProfileWatcher{
			Client:                mgr.GetClient(),
			InitialTLSProfileSpec: profile,
			OnProfileChange: func(_ context.Context, _, _ configv1.TLSProfileSpec) {
				setupLog.Info("TLS profile changed, initiating graceful shutdown to reload")
				cancel()
			},
		}
		if tlsAdherenceFetched {
			watcher.InitialTLSAdherencePolicy = tlsAdherence
			watcher.OnAdherencePolicyChange = func(_ context.Context, _, _ configv1.TLSAdherencePolicy) {
				setupLog.Info("TLS adherence policy changed, initiating graceful shutdown to reload")
				cancel()
			}
		}
		if err := watcher.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to register TLS security profile watcher")
			os.Exit(1)
		}
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
