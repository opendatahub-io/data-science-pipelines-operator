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

package v1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DisableManagedPipelinesAnnotation is a persistent opt-out that can be set
// before upgrading to an operator that enables managed pipelines by default.
const DisableManagedPipelinesAnnotation = "datasciencepipelinesapplications.opendatahub.io/disable-managed-pipelines"

type DSPASpec struct {
	// DS Pipelines API Server configuration.
	// +kubebuilder:default:={deploy: true}
	*APIServer `json:"apiServer,omitempty"`
	// DS Pipelines PersistenceAgent configuration.
	// +kubebuilder:default:={deploy: true}
	*PersistenceAgent `json:"persistenceAgent,omitempty"`
	// DS Pipelines Scheduled Workflow configuration.
	// +kubebuilder:default:={deploy: true}
	*ScheduledWorkflow `json:"scheduledWorkflow,omitempty"`
	// Database specifies database configurations, used for DS Pipelines metadata tracking. Specify either the default MariaDB deployment, or configure your own External SQL DB.
	// +kubebuilder:default:={mariaDB: {deploy: true}}
	*Database `json:"database,omitempty"`
	// ObjectStorage specifies Object Store configurations, used for DS Pipelines artifact passing and storage. Specify either the your own External Storage (e.g. AWS S3), or use the default Minio deployment (unsupported, primarily for development, and testing) .
	// +kubebuilder:validation:Required
	*ObjectStorage `json:"objectStorage"`
	// +kubebuilder:validation:Optional
	// +kubebuilder:default:="v2"
	DSPVersion string `json:"dspVersion,omitempty"`

	// PodToPodTLS Set to "true" or "false" to enable or disable TLS communication between DSPA components (pods). Defaults to "true" to enable TLS between all pods. Only supported in DSP V2 on OpenShift.
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	PodToPodTLS *bool `json:"podToPodTLS"`

	// WorkflowController is an argo-specific component that manages a DSPA's Workflow objects and handles the orchestration of them with the central Argo server
	// +kubebuilder:validation:Optional
	*WorkflowController `json:"workflowController,omitempty"`

	// Proxy configuration for all DSPA components to enable usage in environments requiring proxy access
	// +kubebuilder:validation:Optional
	Proxy *ProxyConfig `json:"proxy,omitempty"`

	// MLflow configuration for the API server MLflow plugin.
	// Omitting this field defaults to integrationMode AUTODETECT and injectUserEnvVars false.
	// Set integrationMode to DISABLED to opt out of MLflow integration.
	// +kubebuilder:validation:Optional
	MLflow *MLflowConfig `json:"mlflow,omitempty"`

	// NetworkPolicy configures administrator overrides for operand NetworkPolicies.
	// Omitted or empty egress lists use the operator's default outbound rules.
	// +kubebuilder:validation:Optional
	NetworkPolicy *NetworkPolicySpec `json:"networkPolicy,omitempty"`

	// ServiceAccountAnnotations allows users to specify arbitrary annotations
	// to be applied to DSPA-managed ServiceAccounts (ml-pipeline, pipeline-runner).
	// Typically used for IRSA/Workload Identity configurations (e.g., eks.amazonaws.com/role-arn).
	// +kubebuilder:validation:Optional
	ServiceAccountAnnotations map[string]string `json:"serviceAccountAnnotations,omitempty"`
}

// +kubebuilder:validation:Pattern=`^(Managed|Removed)$`
type ManagedPipelineState string

type ManagedPipelineOptions struct {
	// Set to one of the following values:
	//
	// - "Managed" : This pipeline is automatically imported.
	// - "Removed" : This pipeline is not automatically imported. If previously set to "Managed", setting to "Removed" does not remove existing managed pipelines but does prevent future updates from being imported.
	//
	// +kubebuilder:validation:Enum=Managed;Removed
	// +kubebuilder:default=Removed
	// +kubebuilder:validation:Optional
	State ManagedPipelineState `json:"state,omitempty"`
}

type ManagedPipeline struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	Name string `json:"name"`
}

// ManagedPipelinesSpec configures the init-managed-pipelines container (pipelines-components bundle).
// Init contract: shared volume at /config/managed-pipelines; env PIPELINE_NAMES (comma-separated keys matching Name pattern) or ALL_PIPELINES=true;
// MANAGED_PIPELINES_UPLOAD_TAGS (managed=true and rhoai-version from DSPO platform version). The same tag env is set on the ds-pipeline-api-server container.
// Init writes <name>.yaml per pipeline and managed-pipelines.json on the volume.
type ManagedPipelinesSpec struct {
	// Enabled controls managed pipeline compilation and uploads. Defaults to true when omitted.
	// Set to false to disable managed pipelines. The disable-managed-pipelines annotation
	// set to "true" overrides this field; remove that annotation before re-enabling.
	// +kubebuilder:validation:Optional
	Enabled *bool `json:"enabled,omitempty"`
	// Container image for the init-managed-pipelines step (pipelines-components). Optional: when omitted, empty (""), or whitespace-only, DSPO uses operator config Images.PipelinesComponents
	// (populated from IMAGES_PIPELINES_COMPONENTS in params.env / dspo-config). Set explicitly only to override the operator default for this DSPA.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=1024
	Image string `json:"image,omitempty"`
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinItems=1
	Pipelines []ManagedPipeline `json:"pipelines,omitempty"`
	// +kubebuilder:validation:Optional
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// VolumeSizeLimit caps the managed-pipelines emptyDir volume (Kubernetes quantity, e.g. "1024Mi"). Default: 1024Mi.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=64
	VolumeSizeLimit string `json:"volumeSizeLimit,omitempty"`
}

// PodResourceClaim references exactly one ResourceClaim, either directly or
// through a ResourceClaimTemplate.
// +kubebuilder:validation:XValidation:rule="has(self.resourceClaimName) != has(self.resourceClaimTemplateName)",message="exactly one of resourceClaimName and resourceClaimTemplateName must be set"
type PodResourceClaim struct {
	// Name uniquely identifies this resource claim inside the pod.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// ResourceClaimName names an existing ResourceClaim in the pod namespace.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	ResourceClaimName *string `json:"resourceClaimName,omitempty"`

	// ResourceClaimTemplateName names a ResourceClaimTemplate in the pod namespace.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	ResourceClaimTemplateName *string `json:"resourceClaimTemplateName,omitempty"`
}

type APIServer struct {
	// Enable DS Pipelines Operator management of DSP API Server. Setting Deploy to false disables operator reconciliation. Default: true
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	Deploy bool `json:"deploy"`
	// Specify a custom image for DSP API Server.
	Image string `json:"image,omitempty"`
	// Create an Openshift Route for this DSP API Server. Note, this doesn't provide OAuth functionality but is
	// protected by authorization. Default: true
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	EnableRoute bool `json:"enableOauth"`
	// Include the Iris sample pipeline with the deployment of this DSP API Server. Default: true
	// +kubebuilder:default:=false
	// +kubebuilder:validation:Optional
	EnableSamplePipeline bool `json:"enableSamplePipeline"`
	// Launcher/Executor image used during pipeline execution.
	ArgoLauncherImage string `json:"argoLauncherImage,omitempty"`
	// Driver image used during pipeline execution.
	ArgoDriverImage string `json:"argoDriverImage,omitempty"`
	// Configures managed pipelines compiled and uploaded via an init container.
	// The operator enables all bundled pipelines when omitted or null, including for existing DSPAs on upgrade.
	// To disable after upgrading, set managedPipelines.enabled to false.
	// To opt out before upgrading, set the annotation
	// datasciencepipelinesapplications.opendatahub.io/disable-managed-pipelines: "true"
	// The annotation overrides this configuration, including enabled: true.
	// +kubebuilder:validation:Optional
	// +nullable
	ManagedPipelines *ManagedPipelinesSpec `json:"managedPipelines,omitempty"`
	// Specify custom Pod resource requirements for this component.
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`

	// If the Object store/DB is behind a TLS secured connection that is
	// unrecognized by the host OpenShift/K8s cluster, then you can
	// provide a PEM formatted CA bundle to be injected into the DSP
	// server pod to trust this connection. CA Bundle should be provided
	// as values within configmaps, mapped to keys.
	CABundle *CABundle `json:"cABundle,omitempty"`

	// CustomServerConfig is a custom config file that you can provide
	// for the api server to use instead.
	CustomServerConfig *ScriptConfigMap `json:"customServerConfigMap,omitempty"`

	// When specified, the `data` contents of the `kfp-launcher` ConfigMap that DSPO writes
	// will be fully replaced with the `data` contents of the ConfigMap specified here.
	// This allows the user to fully replace the `data` contents of the kfp-launcher ConfigMap.
	// The `kfp-launcher` component requires a ConfigMap to exist in the namespace
	// where it runs (i.e. the namespace where pipelines run). This ConfigMap contains
	// object storage configuration, as well as pipeline root (object store root path
	// where artifacts will be uploaded) configuration. Currently this ConfigMap *must*
	// be named "kfp-launcher". We currently deploy a default copy of the kfp-launcher
	// ConfigMap via DSPO, but a user may want to provide their own ConfigMap configuration,
	// so that they can specify multiple object storage sources and paths.
	// +kubebuilder:validation:Optional
	CustomKfpLauncherConfigMap string `json:"customKfpLauncherConfigMap,omitempty"`

	// This is the path where the ca bundle will be mounted in the
	// pipeline server and user executor pods
	// +kubebuilder:validation:Optional
	CABundleFileMountPath string `json:"caBundleFileMountPath"`
	// This is the filename of the ca bundle that will be created in the
	// pipeline server and user executor pods
	// +kubebuilder:validation:Optional
	CABundleFileName string `json:"caBundleFileName"`

	// The expiry time (seconds) for artifact download links when
	// querying the dsp server via /apis/v2beta1/artifacts/{id}?share_url=true
	// Default: 60
	// +kubebuilder:default:=60
	// +kubebuilder:validation:Optional
	ArtifactSignedURLExpirySeconds *int `json:"artifactSignedURLExpirySeconds"`

	// The storage for pipeline definitions (pipelines and pipeline versions). It can be
	// either 'database' or 'kubernetes' (Pipeline and PipelineVersion kinds). Defaults to 'database'.
	// +kubebuilder:default:=database
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Enum=database;kubernetes
	PipelineStore string `json:"pipelineStore,omitempty"`

	// Allows/disallows caching in the DSP API server.
	// When true, cache options are permitted for Pipelines and Task configurations made via the KFP SDK at compile time.
	// When false, caching is always disabled and overrides the Pipelines and Task configurations.
	// Default: true
	// +kubebuilder:default:=true
	CacheEnabled *bool `json:"cacheEnabled,omitempty"`

	// Workspace config defines the default pipeline run workspace (PVC) specification applied to runs.
	// The workspace provides ephemeral shared storage that lives for the duration of a pipeline run so
	// components can exchange large intermediate data without repeatedly uploading to object storage.
	// The user specifies the workspace size with:
	// @dsl.pipeline(pipeline_config=dsl.PipelineConfig(workspace=dsl.WorkspaceConfig(size="25Mi"))).
	// +kubebuilder:validation:Optional
	Workspace *APIServerWorkspace `json:"workspace,omitempty"`

	// ResourceTTL specifies the duration after a pipeline run completes before its
	// Workflow resources (pods, etc.) are automatically deleted. This helps with cluster resource
	// cleanup. When set, the ttlStrategy.secondsAfterCompletion field is applied to all pipeline runs.
	// Accepts duration strings like "1h", "30m", "24h", "1h30m".
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^(?:(\d+(?:\.\d+)?h))?(?:(\d+(?:\.\d+)?m))?(?:(\d+(?:\.\d+)?s))?$`
	// +kubebuilder:validation:MinLength=2
	ResourceTTL *metav1.Duration `json:"resourceTTL,omitempty"`

	// PipelineTaskPVCDefaultStorageClass is the default StorageClass used for PVCs
	// created by pipeline CreatePVC tasks that omit their storage class. It does not
	// affect MariaDB, Minio, or workspace PVCs. When a pipeline task supplies an
	// explicit storage class (including an empty string, which opts out of defaulting),
	// that value takes precedence. When unset or empty, PVCs without a task-supplied
	// storage class fall back to the Kubernetes cluster default StorageClass.
	// A non-empty value must be a valid StorageClass name (a DNS-1123 subdomain).
	// The setting requires API server and driver images that support the
	// DEFAULT_PVC_STORAGE_CLASS env var (opendatahub-io/data-science-pipelines#464);
	// older images ignore it.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	PipelineTaskPVCDefaultStorageClass string `json:"pipelineTaskPVCDefaultStorageClass,omitempty"`

	// DefaultPipelineRunnerServiceAccount is the ServiceAccount used by pipeline runs
	// that do not specify one. The ServiceAccount is not created by DSPO: it must
	// already exist in the namespace of this DSPA, with whatever RBAC the pipeline
	// workloads require. Changing this field only affects new runs: the
	// DSPO-managed "pipeline-runner-<dspa-name>" ServiceAccount, Role, and
	// RoleBinding keep existing and stay allowed, so recurring runs created
	// before the switch (which persist and resubmit their resolved
	// ServiceAccount) keep working. Recurring runs created while a custom
	// default was set persist and resubmit that account too: clearing or
	// replacing the custom default makes those runs fail on subsequent
	// triggers unless the previous account remains listed in
	// allowedServiceAccounts. When unset, empty, or whitespace-only,
	// defaults to "pipeline-runner-<dspa-name>", which DSPO creates and binds.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^$|^\s+$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	DefaultPipelineRunnerServiceAccount string `json:"defaultPipelineRunnerServiceAccount,omitempty"`

	// AllowedServiceAccounts lists the ServiceAccounts, in addition to the
	// configured default pipeline runner ServiceAccount, that pipeline runs may
	// specify via serviceAccountName. The ServiceAccounts are not created by
	// DSPO: they must already exist in the namespace of this DSPA, with
	// whatever RBAC the pipeline workloads require. The DSPO-managed
	// "pipeline-runner-<dspa-name>" ServiceAccount is always allowed, whether
	// or not it is listed, alongside the configured default. When unset, only
	// the configured default and the managed runner are allowed.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	AllowedServiceAccounts []string `json:"allowedServiceAccounts,omitempty"`
}

type APIServerWorkspace struct {
	// VolumeClaimTemplateSpec defaults workspace PVC for pipeline runs. accessModes and storageClassName must be provided.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="has(self.accessModes) && size(self.accessModes) > 0",message="spec.apiServer.workspace.volumeClaimTemplateSpec.accessModes must be provided"
	// +kubebuilder:validation:XValidation:rule="has(self.storageClassName) && self.storageClassName != \"\"",message="spec.apiServer.workspace.volumeClaimTemplateSpec.storageClassName must be provided"
	VolumeClaimTemplateSpec corev1.PersistentVolumeClaimSpec `json:"volumeClaimTemplateSpec"`
}

type CABundle struct {
	// +kubebuilder:validation:Required
	ConfigMapName string `json:"configMapName"`
	// Key should map to a CA bundle. The key is also used to name
	// the CA bundle file (e.g. ca-bundle.crt)
	// +kubebuilder:validation:Required
	ConfigMapKey string `json:"configMapKey"`
}

type ScriptConfigMap struct {
	Name string `json:"name,omitempty"`
	Key  string `json:"key,omitempty"`
}

type PersistenceAgent struct {
	// Enable DS Pipelines Operator management of Persisence Agent. Setting Deploy to false disables operator reconciliation. Default: true
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	Deploy bool `json:"deploy"`
	// Specify a custom image for DSP PersistenceAgent.
	Image string `json:"image,omitempty"`
	// Number of worker for Persistence Agent sync job. Default: 2
	// +kubebuilder:default:=2
	NumWorkers int `json:"numWorkers,omitempty"`
	// Specify custom Pod resource requirements for this component.
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`
}

type ScheduledWorkflow struct {
	// Enable DS Pipelines Operator management of ScheduledWorkflow. Setting Deploy to false disables operator reconciliation. Default: true
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	Deploy bool `json:"deploy"`
	// Specify a custom image for DSP ScheduledWorkflow controller.
	Image string `json:"image,omitempty"`
	// Specify the Cron timezone used for ScheduledWorkflow PipelineRuns. Default: UTC
	// +kubebuilder:default:=UTC
	CronScheduleTimezone string `json:"cronScheduleTimezone,omitempty"`
	// Specify custom Pod resource requirements for this component.
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`
}

type Database struct {
	*MariaDB    `json:"mariaDB,omitempty"`
	*ExternalDB `json:"externalDB,omitempty"`

	// +kubebuilder:validation:Optional
	// CustomExtraParams allow users to further customize the sql dsn parameters used by the Pipeline Server
	// when opening a connection with the Database.
	// ref: https://github.com/go-sql-driver/mysql?tab=readme-ov-file#dsn-data-source-name
	//
	// Value must be a JSON string. For example, to enable TLS for the Pipeline Server DB connection,
	// the user can provide a string: {"tls":"true"}. The "skip-verify" and "preferred" modes are
	// supported for compatibility but do not provide reliable security. Use "true" and provide a
	// trusted CA through spec.apiServer.cABundle when the database certificate is not signed by a
	// system-trusted CA.
	//
	// Only the following parameter keys are accepted: tls, charset, loc, timeout,
	// readTimeout, writeTimeout, parseTime, collation, sql_mode, checkConnLiveness,
	// clientFoundRows, columnsWithAlias, maxAllowedPacket, rejectReadOnly,
	// timeTruncate, connectionAttributes, sslmode, connect_timeout, application_name.
	// Any other key (including driver-level flags such as allowAllFiles or
	// allowCleartextPasswords) will be rejected.
	//
	// If updating post DSPA deployment, then a manual restart of the pipeline server pod will be required
	// so the new configmap may be consumed.
	CustomExtraParams *string `json:"customExtraParams,omitempty"`

	// Default: false
	// +kubebuilder:default:=false
	// +kubebuilder:validation:Optional
	DisableHealthCheck bool `json:"disableHealthCheck"`
}

type MariaDB struct {
	// Enable DS Pipelines Operator management of MariaDB. Setting Deploy to false disables operator reconciliation. Default: true
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	Deploy bool `json:"deploy"`
	// Specify a custom image for DSP MariaDB pod.
	Image string `json:"image,omitempty"`
	// The MariadB username that will be created. Should match `^[a-zA-Z0-9_]+`. Default: mlpipeline
	// +kubebuilder:default:=mlpipeline
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_]+$`
	Username       string          `json:"username,omitempty"`
	PasswordSecret *SecretKeyValue `json:"passwordSecret,omitempty"`
	// +kubebuilder:default:=mlpipeline
	// The database name that will be created. Should match `^[a-zA-Z0-9_]+`. // Default: mlpipeline
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_]+$`
	DBName string `json:"pipelineDBName,omitempty"`
	// Customize the size of the PVC created for the default MariaDB instance. Default: 10Gi
	// +kubebuilder:default:="10Gi"
	PVCSize resource.Quantity `json:"pvcSize,omitempty"`
	// Volume Mode Filesystem storageClass to use for PVC creation
	// +kubebuilder:validation:Optional
	StorageClassName string `json:"storageClassName,omitempty"`
	// Specify custom Pod resource requirements for this component.
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`
}

type ExternalDB struct {
	// +kubebuilder:validation:Required
	Host           string          `json:"host"`
	Port           string          `json:"port"`
	Username       string          `json:"username"`
	DBName         string          `json:"pipelineDBName"`
	PasswordSecret *SecretKeyValue `json:"passwordSecret"`
}

type ObjectStorage struct {
	// Enable DS Pipelines Operator management of Minio. Setting Deploy to false disables operator reconciliation.
	*Minio           `json:"minio,omitempty"`
	*ExternalStorage `json:"externalStorage,omitempty"`
	// True when credential mode is set to fromEnv
	// Default: false
	// +kubebuilder:default:=false
	// +kubebuilder:validation:Optional
	DisableHealthCheck bool `json:"disableHealthCheck"`
	// Enable an external route so the object storage is reachable from outside the cluster. Default: false
	// +kubebuilder:default:=false
	// +kubebuilder:validation:Optional
	EnableExternalRoute bool `json:"enableExternalRoute"`
}

type Minio struct {
	// Enable DS Pipelines Operator management of Minio. Setting Deploy to false disables operator reconciliation. Default: true
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	Deploy bool `json:"deploy"`
	// Provide the Bucket name that will be used to store artifacts in S3. If provided bucket does not exist, DSP Apiserver will attempt to create it. As such the credentials provided should have sufficient permissions to do create buckets. Default: mlpipeline
	// +kubebuilder:default:=mlpipeline
	Bucket string `json:"bucket,omitempty"`
	// Credentials for the S3 user (e.g. IAM user cred stored in a k8s secret.). Note that the S3 user should have the permissions to create a bucket if the provided bucket does not exist.
	*S3CredentialSecret `json:"s3CredentialsSecret,omitempty"`
	// Customize the size of the PVC created for the Minio instance. Default: 10Gi
	// +kubebuilder:default:="10Gi"
	PVCSize resource.Quantity `json:"pvcSize,omitempty"`
	// Volume Mode Filesystem storageClass to use for PVC creation
	// +kubebuilder:validation:Optional
	StorageClassName string `json:"storageClassName,omitempty"`
	// Specify custom Pod resource requirements for this component.
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`
	// Specify a custom image for Minio pod.
	// +kubebuilder:validation:Required
	Image string `json:"image"`
}

type Envoy struct {
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`
	Image          string             `json:"image,omitempty"`
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	DeployRoute bool `json:"deployRoute"`
}

type GRPC struct {
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`
	Image          string             `json:"image,omitempty"`
	// +kubebuilder:validation:Optional
	Port string `json:"port"`
}

type Writer struct {
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// +kubebuilder:validation:Required
	Image string `json:"image"`
}

type WorkflowController struct {
	// Enable deployment of the Argo Workflow Controller for this DSPA, if the DSPO's global management state for
	// WorkflowControllers is also set to Managed (default). It is overriden by the global management state if it is set to Removed. Default: true
	// +kubebuilder:default:=true
	// +kubebuilder:validation:Optional
	Deploy        bool   `json:"deploy"`
	Image         string `json:"image,omitempty"`
	ArgoExecImage string `json:"argoExecImage,omitempty"`
	CustomConfig  string `json:"customConfig,omitempty"`
	// Specify custom Pod resource requirements for this component.
	Resources *ResourceRequirements `json:"resources,omitempty"`
	// ResourceClaims defines which ResourceClaims must be allocated
	// and reserved before the Pod is allowed to start.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	ResourceClaims []PodResourceClaim `json:"resourceClaims,omitempty"`
}

// ResourceRequirements structures compute resource requirements.
// Replaces ResourceRequirements from corev1 which also includes optional storage field.
// We handle storage field separately, and should not include it as a subfield for Resources.
type ResourceRequirements struct {
	Limits   *Resources `json:"limits,omitempty"`
	Requests *Resources `json:"requests,omitempty"`
}

type Resources struct {
	CPU    resource.Quantity `json:"cpu,omitempty"`
	Memory resource.Quantity `json:"memory,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="has(self.s3CredentialsSecret) || (has(self.credentialsMode) && self.credentialsMode.fromEnv)",message="s3CredentialsSecret is required unless credentialsMode.fromEnv is true"
type ExternalStorage struct {
	// +kubebuilder:validation:Required
	Host   string `json:"host"`
	Bucket string `json:"bucket"`
	Scheme string `json:"scheme"`
	// +kubebuilder:validation:Optional
	Region string `json:"region"`
	// Subpath where objects should be stored for this DSPA
	// +kubebuilder:validation:Optional
	BasePath string `json:"basePath"`
	// +kubebuilder:validation:Optional
	*S3CredentialSecret `json:"s3CredentialsSecret,omitempty"`
	// +kubebuilder:validation:Optional
	Secure *bool `json:"secure"`
	// +kubebuilder:validation:Optional
	Port             string `json:"port"`
	*CredentialsMode `json:"credentialsMode,omitempty"`
}

type S3CredentialSecret struct {
	// +kubebuilder:validation:Required
	// The name of the Secret where the AccessKey and SecretKey are defined.
	SecretName string `json:"secretName"`
	// The "Keys" in the k8sSecret key/value pairs. Not to be confused with the values.
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
}

type SecretKeyValue struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`
	Key  string `json:"key"`
}

// NetworkPolicySpec configures administrator overrides for operand NetworkPolicies.
type NetworkPolicySpec struct {
	// Egress configures outbound overrides. The API server and workflow controller
	// accept additional rules only. The driver policy is operator-generated and has
	// no CRD overrides.
	// +kubebuilder:validation:Optional
	Egress *NetworkPolicyEgressSpec `json:"egress,omitempty"`
}

// NetworkPolicyEgressSpec holds per-workload outbound overrides.
type NetworkPolicyEgressSpec struct {
	// APIServer appends outbound rules for the Pipelines API server.
	// The operator-generated API server policy is the supported baseline and cannot be replaced.
	// +kubebuilder:validation:Optional
	APIServer *WorkloadEgressSpec `json:"apiServer,omitempty"`
	// WorkflowController appends outbound rules for the Argo workflow controller.
	// The operator-generated workflow controller policy is the supported baseline and
	// cannot be replaced.
	// +kubebuilder:validation:Optional
	WorkflowController *WorkloadEgressSpec `json:"workflowController,omitempty"`
}

// WorkloadEgressSpec appends outbound NetworkPolicy rules for a DSPA workload.
// The operator-generated policy for the workload is the supported baseline and cannot be replaced.
// Use additionalRules for destinations DSPO cannot know at reconcile time, such as a
// user-supplied pipeline spec URL on a nonstandard port.
// A rule with neither ports nor a destination is rejected, because that shape allows every connection.
// +kubebuilder:validation:XValidation:rule="!has(self.additionalRules) || self.additionalRules.all(r, (has(r.ports) && size(r.ports) > 0) || (has(r.to) && size(r.to) > 0))",message="each additionalRules entry must specify at least one port or one destination"
type WorkloadEgressSpec struct {
	// AdditionalRules is appended after the operator-generated egress list of the workload.
	// It does not remove the defaults.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=32
	AdditionalRules []networkingv1.NetworkPolicyEgressRule `json:"additionalRules,omitempty"`
}

type ProxyConfig struct {
	// HTTP proxy URL for outbound HTTP connections
	// +kubebuilder:validation:Optional
	HTTPProxy string `json:"httpProxy,omitempty"`
	// HTTPS proxy URL for outbound HTTPS connections
	// If omitted, HTTPProxy will be used for both HTTP and HTTPS connections as a safe default
	// +kubebuilder:validation:Optional
	HTTPSProxy string `json:"httpsProxy,omitempty"`
	// Comma-separated list of hostnames, IP addresses, or CIDR ranges
	// that should bypass the proxy. Recommended baseline for in-cluster traffic:
	// ".svc.cluster.local,kubernetes.default.svc". Also include service FQDNs for
	// in-cluster dependencies (e.g. "minio-<name>.<ns>.svc", "mariadb-<name>.<ns>.svc")
	// and any cluster/service CIDRs if required by your environment. Use "*" to match any hostname.
	// If unset, a safe default for in-cluster traffic is set.
	// +kubebuilder:validation:Optional
	NoProxy string `json:"noProxy,omitempty"`
}

type CredentialsMode struct {
	// FromEnv indicates whether object storage credentials should be obtained from
	// environment variables (e.g., via IRSA, Workload Identity) rather than from a Kubernetes secret.
	// When true, credentials are expected to be provided via the environment (projected service account tokens).
	// When false or omitted, credentials are retrieved from the configured Kubernetes secret.
	// Default: false
	// +kubebuilder:default:=false
	// +kubebuilder:validation:Optional
	FromEnv bool `json:"fromEnv"`
}

// IsFromEnv returns true if credentials should be obtained from environment variables.
// Returns false if CredentialsMode is nil or FromEnv is false.
func (c *CredentialsMode) IsFromEnv() bool {
	return c != nil && c.FromEnv
}

type DSPAStatus struct {
	// +kubebuilder:validation:Optional
	Components  ComponentStatus    `json:"components,omitempty"`
	Conditions  []metav1.Condition `json:"conditions,omitempty"`
	MLMDUpgrade *MLMDUpgradeStatus `json:"mlmdUpgrade,omitempty"`
}

// MLMDUpgradePhase describes the user-visible state of a legacy MLMD upgrade.
// +kubebuilder:validation:Enum=Queued;PreflightBlocked;Draining;Deferred;Migrating;Validating;Reopening;Failed;Complete
type MLMDUpgradePhase string

const (
	MLMDUpgradeQueued           MLMDUpgradePhase = "Queued"
	MLMDUpgradePreflightBlocked MLMDUpgradePhase = "PreflightBlocked"
	MLMDUpgradeDraining         MLMDUpgradePhase = "Draining"
	MLMDUpgradeDeferred         MLMDUpgradePhase = "Deferred"
	MLMDUpgradeMigrating        MLMDUpgradePhase = "Migrating"
	MLMDUpgradeValidating       MLMDUpgradePhase = "Validating"
	MLMDUpgradeReopening        MLMDUpgradePhase = "Reopening"
	MLMDUpgradeFailed           MLMDUpgradePhase = "Failed"
	MLMDUpgradeComplete         MLMDUpgradePhase = "Complete"
)

// MLMDUpgradeStatus reports cutover progress independently of KFP availability.
// Credentials and private backup or runtime evidence are kept outside DSPA status.
type MLMDUpgradeStatus struct {
	Phase             MLMDUpgradePhase `json:"phase"`
	Reason            string           `json:"reason"`
	Message           string           `json:"message,omitempty"`
	LegacyAPIServing  bool             `json:"legacyAPIServing"`
	MaintenanceActive bool             `json:"maintenanceActive"`
	// FreshCandidate preserves eligibility to accept a fresh schema across preflight attempts.
	FreshCandidate bool `json:"freshCandidate,omitempty"`
	// TrafficFingerprint binds the OpenShift qualification receipt to the observed ingress configuration.
	TrafficFingerprint string `json:"trafficFingerprint,omitempty"`
	// FailedPrewriteProfileUID blocks automatic retries after pre-write rollback.
	FailedPrewriteProfileUID string `json:"failedPrewriteProfileUID,omitempty"`
	// +kubebuilder:validation:Minimum=0
	ActiveRunCount           *int32              `json:"activeRunCount,omitempty"`
	ActiveRunCountObservedAt *metav1.Time        `json:"activeRunCountObservedAt,omitempty"`
	Attempt                  *MLMDUpgradeAttempt `json:"attempt,omitempty"`
}

// MLMDUpgradeAttempt is the durable identity of work owned by the migration controller.
type MLMDUpgradeAttempt struct {
	ID               string                   `json:"id"`
	DSPAUID          string                   `json:"dspaUID"`
	Step             string                   `json:"step"`
	TargetImage      string                   `json:"targetImage"`
	InputFingerprint string                   `json:"inputFingerprint"`
	DatabaseIdentity string                   `json:"databaseIdentity,omitempty"`
	SourceAPI        *MLMDUpgradeDeployment   `json:"sourceAPI,omitempty"`
	Scheduler        *MLMDUpgradeDeployment   `json:"scheduler,omitempty"`
	Job              *MLMDUpgradeJob          `json:"job,omitempty"`
	Drain            *MLMDDrainCheckpoint     `json:"drain,omitempty"`
	Prewrite         *MLMDPrewriteCheckpoint  `json:"prewrite,omitempty"`
	Postwrite        *MLMDPostwriteCheckpoint `json:"postwrite,omitempty"`

	// ManagedDatabaseBinding records the verified Service, Deployment, PVC and image.
	ManagedDatabaseBinding string `json:"managedDatabaseBinding,omitempty"`
	ManagedDatabaseImage   string `json:"managedDatabaseImage,omitempty"`
	// ManagedDatabaseRuntimeDigests records the qualified platform manifests for an image index.
	ManagedDatabaseRuntimeDigests []string `json:"managedDatabaseRuntimeDigests,omitempty"`

	// FreshCandidate mirrors the status field for compatibility with older controllers.
	FreshCandidate bool `json:"freshCandidate,omitempty"`
}

// MLMDPostwriteCheckpoint is the durable authorization to write to the fenced database.
type MLMDPostwriteCheckpoint struct {
	AuthorizedAt       metav1.Time         `json:"authorizedAt"`
	Generation         int64               `json:"generation"`
	Migration          MLMDUpgradeJob      `json:"migration"`
	MigrationSecretUID string              `json:"migrationSecretUID"`
	RuntimeSecretUID   string              `json:"runtimeSecretUID"`
	CandidateUID       string              `json:"candidateUID,omitempty"`
	CandidatePodUID    string              `json:"candidatePodUID,omitempty"`
	SmokeJobUID        string              `json:"smokeJobUID,omitempty"`
	Check              *MLMDUpgradeJob     `json:"check,omitempty"`
	ApprovedInputs     *MLMDApprovedInputs `json:"approvedInputs,omitempty"`
	// The final disk budget is refreshed after fencing for generated preparations.
	AvailableBytes    uint64 `json:"availableBytes,omitempty"`
	MLMDDatabaseBytes uint64 `json:"mlmdDatabaseBytes,omitempty"`
	// ReopenDeadline bounds public Route verification, including Job creation and result observation.
	ReopenDeadline *metav1.Time `json:"reopenDeadline,omitempty"`
	// RuntimeCredential is the current replacement credential after cutover.
	// RuntimeSecretUID continues to identify the originally authorized Secret.
	RuntimeCredential *MLMDRuntimeCredential `json:"runtimeCredential,omitempty"`
}

type MLMDRuntimeCredential struct {
	SecretName string `json:"secretName"`
	SecretUID  string `json:"secretUID"`
}

// MLMDApprovedInputs identifies the DSPA spec and preparation data approved for migration writes.
type MLMDApprovedInputs struct {
	Version               int    `json:"version"`
	DSPASpecDigest        string `json:"dspaSpecDigest"`
	PreparationUID        string `json:"preparationUID"`
	PreparationDataDigest string `json:"preparationDataDigest"`
}

// MLMDPrewriteCheckpoint binds the legacy shutdown and reversible database work
// to the prepared release inputs. It never authorizes migration writes.
type MLMDPrewriteCheckpoint struct {
	Generation    int64                    `json:"generation,omitempty"`
	ProfileUID    string                   `json:"profileUID"`
	SecretUID     string                   `json:"secretUID"`
	ReadSecretUID string                   `json:"readSecretUID"`
	APISpecDigest string                   `json:"apiSpecDigest"`
	Deadline      metav1.Time              `json:"deadline"`
	Job           *MLMDUpgradeJob          `json:"job,omitempty"`
	FenceSnapshot *MLMDMaintenanceArtifact `json:"fenceSnapshot,omitempty"`
	Backup        *MLMDMaintenanceArtifact `json:"backup,omitempty"`
	FenceStarted  bool                     `json:"fenceStarted,omitempty"`
	HoldOnRestore bool                     `json:"holdOnRestore,omitempty"`

	// RestoreRetry records the one administrator-approved retry alongside the failed Job.
	RestoreRetry *MLMDUpgradeJob `json:"restoreRetry,omitempty"`
}

type MLMDMaintenanceArtifact struct {
	VersionID string `json:"versionID"`
	Digest    string `json:"digest"`
}

// MLMDDrainCheckpoint holds the references needed to undo reversible drain.
// The original Route fields are stored in the protected operator namespace.
type MLMDDrainCheckpoint struct {
	QualificationUID string          `json:"qualificationUID"`
	SnapshotUID      string          `json:"snapshotUID,omitempty"`
	ScheduleDigest   string          `json:"scheduleDigest,omitempty"`
	HistoricalDigest string          `json:"historicalDigest,omitempty"`
	MaintenanceImage string          `json:"maintenanceImage"`
	CheckAccount     string          `json:"checkAccount"`
	Check            *MLMDUpgradeJob `json:"check,omitempty"`
	SchedulerPaused  bool            `json:"schedulerPaused,omitempty"`
	NextCheckAt      *metav1.Time    `json:"nextCheckAt,omitempty"`
}

type MLMDUpgradeDeployment struct {
	Name     string `json:"name"`
	UID      string `json:"uid"`
	Replicas int32  `json:"replicas"`
}

type MLMDUpgradeJob struct {
	Name string `json:"name"`
	UID  string `json:"uid,omitempty"`
}

type ComponentStatus struct {
	// +kubebuilder:validation:Optional
	APIServer ComponentDetailStatus `json:"apiServer,omitempty"`
	// MLMDProxy is always serialized. ML-Metadata is not deployed; an empty
	// object keeps clients that read status.components.mlmdProxy.url from crashing.
	// +kubebuilder:validation:Optional
	MLMDProxy ComponentDetailStatus `json:"mlmdProxy"`
}

type ComponentDetailStatus struct {
	Url string `json:"url,omitempty"`
	// +kubebuilder:validation:Optional
	ExternalUrl string `json:"externalUrl,omitempty"`
}

// +kubebuilder:validation:Enum=AUTODETECT;DISABLED
type IntegrationMode string

const (
	AutoDetect IntegrationMode = "AUTODETECT"
	Disabled   IntegrationMode = "DISABLED"
)

type MLflowConfig struct {
	// Indicates whether to enable MLflow plugin on API server if plugin installed on cluster,
	// or disable entirely.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=AUTODETECT
	IntegrationMode *IntegrationMode `json:"integrationMode,omitempty"`
	// Indicates if user container env variables should be updated by KFP.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=false
	InjectUserEnvVars *bool `json:"injectUserEnvVars,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName=dspa
// +kubebuilder:storageversion

type DataSciencePipelinesApplication struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DSPASpec   `json:"spec,omitempty"`
	Status            DSPAStatus `json:"status,omitempty"`
}

// ManagedPipelinesEnabled resolves the spec, operator default, and annotation opt-out without
// modifying the stored managed-pipeline configuration.
func (d *DataSciencePipelinesApplication) ManagedPipelinesEnabled() bool {
	if d.Spec.APIServer == nil || d.Annotations[DisableManagedPipelinesAnnotation] == "true" {
		return false
	}
	managed := d.Spec.APIServer.ManagedPipelines
	return managed == nil || managed.Enabled == nil || *managed.Enabled
}

//+kubebuilder:object:root=true

type DataSciencePipelinesApplicationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DataSciencePipelinesApplication `json:"items"`
}

func init() {
	SchemeBuilder = append(SchemeBuilder, func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(
			GroupVersion,
			&DataSciencePipelinesApplication{},
			&DataSciencePipelinesApplicationList{},
		)
		metav1.AddToGroupVersion(scheme, GroupVersion)
		return nil
	})
}
