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
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/go-logr/logr"
	mf "github.com/manifestival/manifestival"
	dspa "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/util"
	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const MlmdIsRequired = "MLMD explicitly disabled in DSPA, but is a required component for DSP"

// Refresh the mounted bundle from the sources recorded for the retained MySQL pods.
func refreshGatedCABundle(ctx context.Context, kubeClient client.Client, dsp *dspa.DataSciencePipelinesApplication) error {
	name := config.CustomDSPTrustedCAConfigMapNamePrefix + "-" + dsp.Name
	current, err := util.GetConfigMap(ctx, name, dsp.Namespace, kubeClient)
	if apierrs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(current, dsp) || len(current.Data) != 1 {
		return nil
	}
	if dsp.Status.APIServerCABundleSource == "" {
		return errors.New("no CA source was recorded for the existing API server bundle before the switch to PostgreSQL")
	}
	podTLS, source, recorded := strings.Cut(dsp.Status.APIServerCABundleSource, ":")
	if !recorded || (podTLS != "true" && podTLS != "false") {
		return nil
	}

	var customCA *dspa.CABundle
	if source != "" {
		name, key, valid := strings.Cut(source, "/")
		if !valid {
			return nil
		}
		customCA = &dspa.CABundle{ConfigMapName: name, ConfigMapKey: key}
	}
	certs, err := collectAPICABundle(ctx, kubeClient, dsp.Namespace, customCA, podTLS == "true", false)
	if err != nil || len(certs) == 0 {
		return err
	}

	// Keep the filename already mounted by the running deployment.
	bundle := string(bytes.Join(certs, []byte("\n")))
	for key, data := range current.Data {
		if data == bundle {
			return nil
		}
		current.Data[key] = bundle
	}
	return kubeClient.Update(ctx, current)
}

func collectAPICABundle(ctx context.Context, kubeClient client.Client, namespace string, customCA *dspa.CABundle, podTLS, postgreSQL bool) ([][]byte, error) {
	var certs [][]byte
	appendCert := func(cert string) {
		if strings.TrimSpace(cert) != "" {
			certs = append(certs, []byte(cert))
		}
	}

	// The platform ConfigMap may contain both system and custom CA bundles.
	platformCA, err := util.GetConfigMap(ctx, config.GlobalODHCaBundleConfigMapName, namespace, kubeClient)
	if err != nil && !apierrs.IsNotFound(err) {
		return nil, err
	}
	for _, cert := range util.GetConfigMapValues(platformCA) {
		appendCert(cert)
	}
	systemBundle, hasSystemBundle := platformCA.Data[config.GlobalODHCaBundleConfigMapSystemBundleKey]
	if postgreSQL {
		hasSystemBundle = strings.TrimSpace(systemBundle) != ""
	}

	if customCA != nil {
		custom, err := util.GetConfigMap(ctx, customCA.ConfigMapName, namespace, kubeClient)
		if err != nil {
			return nil, err
		}
		appendCert(custom.Data[customCA.ConfigMapKey])
	}

	if podTLS {
		serviceCA, err := util.GetConfigMap(ctx, config.OpenshiftServiceCAConfigMapName, namespace, kubeClient)
		if err != nil {
			return nil, err
		}
		serviceBundle := serviceCA.Data[config.OpenshiftServiceCAConfigMapKey]
		if strings.TrimSpace(serviceBundle) == "" {
			return nil, fmt.Errorf("expected key %s from configmap %s not found", config.OpenshiftServiceCAConfigMapKey, config.OpenshiftServiceCAConfigMapName)
		}
		appendCert(serviceBundle)
	}

	if len(certs) > 0 && !hasSystemBundle {
		systemCerts, err := util.GetSystemCerts()
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(systemCerts)) != 0 {
			certs = append(certs, systemCerts)
		}
	}
	slices.SortFunc(certs, bytes.Compare)
	return certs, nil
}

// ErrManagedPipelinesImageUnset is returned by ExtractParams when managed pipelines is enabled
// but neither spec.apiServer.managedPipelines.image nor operator Images.PipelinesComponents resolves to a real image.
var ErrManagedPipelinesImageUnset = errors.New("managedPipelines init image not configured")

type DSPAParams struct {
	IncludeOwnerReference                 bool
	UID                                   types.UID
	Name                                  string
	APIVersion                            string
	Kind                                  string
	Namespace                             string
	Owner                                 mf.Owner
	DSPVersion                            string
	APIServer                             *dspa.APIServer
	APIServerDefaultResourceName          string
	APIServerServiceName                  string
	APIServerConfigHash                   string
	APIServerPostgreSQLConfigJSON         string
	APIServerPostgreSQLEnv                map[string]string
	apiServerPostgreSQLCAHashInput        string
	postgreSQLWorkloadsGated              bool
	KubeRBACProxy                         string
	SampleConfigJSON                      string
	ScheduledWorkflow                     *dspa.ScheduledWorkflow
	ScheduledWorkflowDefaultResourceName  string
	PersistenceAgent                      *dspa.PersistenceAgent
	PersistentAgentDefaultResourceName    string
	WorkflowControllerDefaultResourceName string
	MariaDB                               *dspa.MariaDB
	Minio                                 *dspa.Minio
	MinioExternalRoute                    bool
	MLMD                                  *dspa.MLMD
	MlmdProxyDefaultResourceName          string
	MlmdGrpcCertificateContents           string
	MlmdGrpcPrivateKeyContents            string
	WebhookName                           string
	WorkflowController                    *dspa.WorkflowController
	CustomKfpLauncherConfigMapData        string
	APIServerWorkspaceJSON                string
	WebhookAnnotations                    map[string]string
	DBConnection
	ObjectStorageConnection
	CredentialsMode           *dspa.CredentialsMode
	ServiceAccountAnnotations map[string]string
	// DefaultPipelineRunnerServiceAccount is the resolved value of the
	// DEFAULTPIPELINERUNNERSERVICEACCOUNT apiserver env var.
	DefaultPipelineRunnerServiceAccount string
	// AllowedServiceAccounts is the resolved comma-separated value of the
	// ALLOWEDSERVICEACCOUNTS apiserver env var.
	AllowedServiceAccounts string

	// TLS
	// The CA bundle path used by API server
	CustomCABundleRootMountPath string
	// This path is used by API server to also look
	// for CustomCABundleRootMountPath when
	// verifying certs
	CustomSSLCertDir *string
	// SSL_CERT_DIR for workflow pods when CustomCABundle is set (CA at /kfp/certs).
	WorkflowPodSSLCertDir string
	// The CA bundle path found in the pipeline pods
	PiplinesCABundleMountPath string
	// Collects all certs from user & global certs
	APICustomPemCerts [][]byte
	// Source of truth for the DSP cert configmap details
	// If this is defined, then we assume we have additional certs
	// we need to leverage for tls connections within dsp apiserver
	// pipeline pods
	CustomCABundle        *dspa.CABundle
	appliedCABundleSource string
	DSPONamespace         string
	// ApplicationsNamespace is the platform namespace where MLflow and other platform apps are deployed.
	// Set from APPLICATIONS_NAMESPACE, falling back to DSPO_NAMESPACE for standalone deployments that
	// do not inject it. Used to look up the MLflow CR and to scope MLflow NetworkPolicy peers.
	ApplicationsNamespace string
	// Use to enable tls communication between component pods.
	PodToPodTLS bool

	// KubeRBACProxyTLS holds the resolved TLS CLI flag values for all kube-rbac-proxy sidecars.
	// Nil on non-OpenShift clusters where no TLS profile is available.
	// Populated during ExtractParams from TLSProfileSpec and TLSAdherence.
	KubeRBACProxyTLS *KubeRBACProxyTLSArgs
	// APIServerTLS holds the resolved TLS flag values for the API server and
	// webhook operands. Nil on non-OpenShift clusters and under adherence
	// policies (NoOpinion, LegacyAdheringComponentsOnly) that preserve the
	// operand's serving defaults.
	APIServerTLS *APIServerTLSArgs
	// TLSProfileSpec is the cluster TLS profile from the live APIServer object.
	// Pre-set by the reconciler before ExtractParams is called.
	TLSProfileSpec configv1.TLSProfileSpec
	TLSProfileType configv1.TLSProfileType
	// TLSAdherence is the cluster TLS adherence policy from the live APIServer object.
	// Pre-set by the reconciler before ExtractParams is called.
	TLSAdherence configv1.TLSAdherencePolicy

	APIServerServiceDNSName string
	MLflow                  *dspa.MLflowConfig
	APIServerPluginsJson    string
	// GrantMlflowWorkloadRBAC is true when mlflow.kubeflow.org Role rules should be applied this reconcile.
	GrantMlflowWorkloadRBAC bool

	// Proxy configuration for all DSPA components
	ProxyConfig *dspa.ProxyConfig

	// BuiltInDatabase is true when the DSPA does not use an external database.
	// MariaDB may still be copied from the spec when the database is external, so templates must use this flag.
	BuiltInDatabase bool
	// ProxyEgressPorts are the distinct TCP ports from spec.proxy. Empty when no proxy is configured.
	ProxyEgressPorts []string
	// MLflowEgressPort is the TCP port of the resolved MLflow endpoint.
	// Empty when integration is disabled or the endpoint is not resolved yet.
	MLflowEgressPort string
	// ObjectStorageEgressPort is the TCP port of the effective object storage endpoint.
	// A port written inside the host is used when the separate port field is empty.
	ObjectStorageEgressPort string
	// resolvedMLflowEndpoint is the tracking URL resolved during this ExtractParams call.
	resolvedMLflowEndpoint string
	// MLflowHostname is the hostname (without port) from the resolved MLflow endpoint, used in NO_PROXY.
	// Empty when MLflow is disabled or unresolved.
	MLflowHostname string
	// EffectiveNoProxy is the API server NO_PROXY value when spec.proxy is set.
	// It preserves user noProxy entries and appends the resolved MLflow hostname.
	EffectiveNoProxy string
	// APIServerAdditionalEgress is indented YAML for spec.networkPolicy.egress.apiServer.additionalRules.
	APIServerAdditionalEgress string
	// WorkflowControllerAdditionalEgress is indented YAML for spec.networkPolicy.egress.workflowController.additionalRules.
	WorkflowControllerAdditionalEgress string

	// CompiledPipelineSpecPatch is a JSON patch applied to all compiled pipeline specs
	// Used for global workflow configuration like TTL strategy
	CompiledPipelineSpecPatch string

	// PlatformVersion is DSPO.PlatformVersion from operator config (default + quote-trimmed). Used for sample_config and managed pipeline upload tags.
	PlatformVersion string
	// ResolvePlatformVersion reads the live platform release handshake when
	// modular mode is enabled. Nil preserves the standalone Viper fallback.
	ResolvePlatformVersion func(context.Context) (string, error)
	// ManagedPipelinesUploadTags is set when managedPipelines is enabled; injected as MANAGED_PIPELINES_UPLOAD_TAGS for the
	// pipelines-components init (comma-separated key=value). Init applies to Pipeline and PipelineVersion per API contract.
	ManagedPipelinesUploadTags string
	// ManagedPipelineImageEnvVars are RELATED_IMAGE_* variables parsed from the
	// operator process environment and forwarded to the managed-pipelines init
	// container when enabled.
	ManagedPipelineImageEnvVars []ManagedPipelineImageEnvVar
	// ResolveMLflowEndpoint resolves the MLflow tracking endpoint for AUTODETECT integration.
	ResolveMLflowEndpoint func(context.Context, string, logr.Logger) (string, error)
}

type DBConnection struct {
	Engine            dspa.DatabaseEngine
	Schema            string
	Host              string
	Port              string
	Username          string
	DBName            string
	CredentialsSecret *dspa.SecretKeyValue
	Password          string
	DecodedPassword   string
	ExtraParams       string // MySQL connection options as JSON.
	PostgreSQLOptions map[string]string
}
type ObjectStorageConnection struct {
	Bucket            string
	CredentialsSecret *dspa.S3CredentialSecret
	Host              string
	Port              string
	Scheme            string
	Region            string
	BasePath          string
	Secure            *bool
	Endpoint          string // scheme://host:port
	AccessKeyID       string
	SecretAccessKey   string
	ExternalRouteURL  string
}

type PluginConfig struct {
	Endpoint string               `json:"endpoint,omitempty" mapstructure:"endpoint"`
	Timeout  string               `json:"timeout,omitempty" mapstructure:"timeout"`
	TLS      TLSConfig            `json:"tls,omitempty" mapstructure:"tls"`
	Settings MLflowPluginSettings `json:"settings,omitempty" mapstructure:"settings"`
}

type TLSConfig struct {
	InsecureSkipVerify bool   `json:"insecureSkipVerify" mapstructure:"insecureSkipVerify"`
	CABundlePath       string `json:"caBundlePath,omitempty" mapstructure:"caBundlePath"`
}

// MLflowPluginSettings contains MLflow-specific settings to be marshalled into PluginConfig.Settings
type MLflowPluginSettings struct {
	WorkspacesEnabled     bool   `json:"workspacesEnabled,omitempty"`
	ExperimentDescription string `json:"experimentDescription,omitempty"`
	DefaultExperimentName string `json:"defaultExperimentName"`
	KFPBaseURL            string `json:"kfpBaseURL,omitempty"`
	KFPRunURLPathTemplate string `json:"kfpRunURLPathTemplate,omitempty"`
	MLflowBaseURL         string `json:"mlflowBaseURL,omitempty"`
	MLflowUIPathPrefix    string `json:"mlflowUIPathPrefix,omitempty"`
	InjectUserEnvVars     bool   `json:"injectUserEnvVars"`
}

// UsingExternalDB will return true if an external Database is specified in the CR, otherwise false.
func (p *DSPAParams) UsingExternalDB(dsp *dspa.DataSciencePipelinesApplication) bool {
	if dsp.Spec.Database != nil && dsp.Spec.Database.ExternalDB != nil {
		return true
	}
	return false
}

func (p *DSPAParams) usingPostgreSQL(dsp *dspa.DataSciencePipelinesApplication) bool {
	return p.UsingExternalDB(dsp) && dsp.Spec.Database.ExternalDB.Engine == dspa.DatabaseEnginePostgreSQL
}

// DatabaseHealthCheckDisabled will return the value if the Database has disableHealthCheck specified in the CR, otherwise false.
func (p *DSPAParams) DatabaseHealthCheckDisabled(dsp *dspa.DataSciencePipelinesApplication) bool {
	if dsp.Spec.Database != nil {
		return dsp.Spec.Database.DisableHealthCheck
	}
	return false
}

// UsingExternalStorage will return true if an external Object Storage is specified in the CR, otherwise false.
func (p *DSPAParams) UsingExternalStorage(dsp *dspa.DataSciencePipelinesApplication) bool {
	if dsp.Spec.ObjectStorage != nil && dsp.Spec.ObjectStorage.ExternalStorage != nil {
		return true
	}
	return false
}

// ObjectStorageHealthCheckDisabled will return the value if the Object Storage has disableHealthCheck specified in the CR,
// OR if credentialsMode is set to FromEnv, otherwise false.
func (p *DSPAParams) ObjectStorageHealthCheckDisabled(dsp *dspa.DataSciencePipelinesApplication) bool {
	if dsp.Spec.ObjectStorage != nil {
		var credentialsMode *dspa.CredentialsMode
		if dsp.Spec.ObjectStorage.ExternalStorage != nil {
			credentialsMode = dsp.Spec.ObjectStorage.ExternalStorage.CredentialsMode
		}
		return dsp.Spec.ObjectStorage.DisableHealthCheck || credentialsMode.IsFromEnv()
	}
	return false
}

// ExternalRouteEnabled will return true if an external route is enabled in the CR, otherwise false.
func (p *DSPAParams) ExternalRouteEnabled(dsp *dspa.DataSciencePipelinesApplication) bool {
	if dsp.Spec.ObjectStorage != nil {
		return dsp.Spec.ObjectStorage.EnableExternalRoute
	}
	return false
}

func (p *DSPAParams) RetrieveAndSetExternalRoute(ctx context.Context, client client.Client, log logr.Logger) (*routev1.Route, error) {
	// Retrieve the external route
	route := &routev1.Route{}
	namespacedName := types.NamespacedName{
		Name:      "minio-" + p.Name,
		Namespace: p.Namespace,
	}
	err := client.Get(ctx, namespacedName, route)

	return route, err
}

func passwordGen(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"
	b := make([]byte, n)
	for i := range b {
		idx, err := crand.Int(crand.Reader, big.NewInt(int64(len(chars))))
		if err != nil {
			panic(fmt.Sprintf("crypto/rand failure: %v", err))
		}
		b[i] = chars[idx.Int64()]
	}
	return string(b)
}

func (p *DSPAParams) RetrieveSecret(ctx context.Context, client client.Client, secretName, secretKey string, log logr.Logger) (string, error) {
	secret := &v1.Secret{}
	namespacedName := types.NamespacedName{
		Name:      secretName,
		Namespace: p.Namespace,
	}
	err := client.Get(ctx, namespacedName, secret)
	if err != nil {
		log.V(1).Info(fmt.Sprintf("Unable to retrieve secret [%s].", secretName))
		return "", err
	}
	return base64.StdEncoding.EncodeToString(secret.Data[secretKey]), nil
}

func (p *DSPAParams) IsAPIServerDeploymentReady(ctx context.Context, client client.Client) (bool, error) {
	deployment := &appsv1.Deployment{}
	namespacedName := types.NamespacedName{
		Name:      p.APIServerDefaultResourceName,
		Namespace: p.Namespace,
	}
	if err := client.Get(ctx, namespacedName, deployment); err != nil {
		if apierrs.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	availableCondition := util.GetDeploymentCondition(deployment.Status, appsv1.DeploymentAvailable)
	return availableCondition != nil && availableCondition.Status == v1.ConditionTrue, nil
}

func (p *DSPAParams) RetrieveOrCreateSecret(ctx context.Context, client client.Client, secretName, secretKey string, generatedPasswordLength int, log logr.Logger) (string, error) {
	val, err := p.RetrieveSecret(ctx, client, secretName, secretKey, log)
	if err != nil && apierrs.IsNotFound(err) {
		generatedPass := passwordGen(generatedPasswordLength)
		return base64.StdEncoding.EncodeToString([]byte(generatedPass)), nil
	} else if err != nil {
		log.Error(err, "Unable to create DB secret...")
		return "", err
	}
	log.Info(fmt.Sprintf("Secret [%s] already exists, using stored value.", secretName))
	return val, nil
}

func (p *DSPAParams) RetrieveOrCreateDBSecret(ctx context.Context, client client.Client, secret *dspa.SecretKeyValue, log logr.Logger) (string, error) {
	dbPassword, err := p.RetrieveOrCreateSecret(ctx, client, secret.Name, secret.Key, config.GeneratedDBPasswordLength, log)
	if err != nil {
		return "", err
	}
	return dbPassword, nil

}

func (p *DSPAParams) RetrieveOrCreateObjectStoreSecret(ctx context.Context, client client.Client, secret *dspa.S3CredentialSecret, log logr.Logger) (string, string, error) {
	accessKey, err := p.RetrieveOrCreateSecret(ctx, client, secret.SecretName, secret.AccessKey, config.GeneratedObjectStorageAccessKeyLength, log)
	if err != nil {
		return "", "", err
	}
	secretKey, err := p.RetrieveOrCreateSecret(ctx, client, secret.SecretName, secret.SecretKey, config.GeneratedObjectStorageSecretKeyLength, log)
	if err != nil {
		return "", "", err
	}
	return accessKey, secretKey, nil
}

// SetupDBParams Populates the DB connection Parameters.
// If an external secret is specified, SetupDBParams will retrieve DB credentials from it.
// If DSPO is managing a dynamically created secret, then SetupDBParams generates the creds.
func (p *DSPAParams) SetupDBParams(ctx context.Context, dsp *dspa.DataSciencePipelinesApplication, client client.Client, log logr.Logger) error {

	usingExternalDB := p.UsingExternalDB(dsp)
	p.DBConnection.Engine = dspa.DatabaseEngineMySQL
	if usingExternalDB {
		database := dsp.Spec.Database
		external := database.ExternalDB
		p.DBConnection.Host = external.Host
		p.DBConnection.Port = external.Port
		p.DBConnection.Username = external.Username
		p.DBConnection.DBName = external.DBName
		p.DBConnection.CredentialsSecret = external.PasswordSecret
		if external.PasswordSecret == nil || external.PasswordSecret.Name == "" || external.PasswordSecret.Key == "" {
			return errors.New("spec.database.externalDB.passwordSecret requires a name and key")
		}

		switch external.Engine {
		case "", dspa.DatabaseEngineMySQL:
			setStringDefault(config.MariaDBHostPort, &p.DBConnection.Port)
			if external.Schema != "" {
				return errors.New("spec.database.externalDB.schema requires the postgresql engine")
			}
			dbExtraParams, err := config.GetDefaultDBExtraParams(config.DBExtraParams{"tls": "true"}, log)
			if err != nil {
				return err
			}
			p.DBConnection.ExtraParams = dbExtraParams
		case dspa.DatabaseEnginePostgreSQL:
			if err := p.DBConnection.setupPostgreSQL(database); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported spec.database.externalDB.engine %q", external.Engine)
		}

		// Retreive DB Password from specified secret.  Ignore error if the secret simply doesn't exist (will be created later)
		password, err := p.RetrieveSecret(ctx, client, p.DBConnection.CredentialsSecret.Name, p.DBConnection.CredentialsSecret.Key, log)
		if err != nil && !apierrs.IsNotFound(err) {
			log.Error(err, "Unexpected error encountered while fetching Database Secret")
			return err
		}
		p.DBConnection.Password = password
		decodedPasswordBytes, _ := base64.StdEncoding.DecodeString(password)
		p.DBConnection.DecodedPassword = string(decodedPasswordBytes)
	} else {
		// If no externalDB or mariaDB is specified, DSPO assumes
		// MariaDB deployment with defaults.
		if p.MariaDB == nil {
			p.MariaDB = &dspa.MariaDB{
				Deploy:    true,
				Image:     config.ResolveImage(config.MariaDBImagePath),
				Resources: config.MariaDBResourceRequirements.DeepCopy(),
				Username:  config.MariaDBUser,
				DBName:    config.MariaDBName,
				PVCSize:   resource.MustParse(config.MariaDBNamePVCSize),
			}
		}

		// If MariaDB was specified, ensure missing fields are
		// populated with defaults.
		if p.MariaDB.Image == "" {
			p.MariaDB.Image = config.ResolveImage(config.MariaDBImagePath)
		}
		setStringDefault(config.MariaDBUser, &p.MariaDB.Username)
		setStringDefault(config.MariaDBName, &p.MariaDB.DBName)
		setResourcesDefault(config.MariaDBResourceRequirements, &p.MariaDB.Resources)

		p.DBConnection.Host = fmt.Sprintf(
			"%s.%s.svc.cluster.local",
			config.MariaDBHostPrefix+"-"+p.Name,
			p.Namespace,
		)
		p.DBConnection.Port = config.MariaDBHostPort
		p.DBConnection.Username = p.MariaDB.Username
		p.DBConnection.DBName = p.MariaDB.DBName
		// By Default OOB mariadb is not tls enabled
		tlsParams := config.DBExtraParams{
			"tls": "false",
		}
		if p.PodToPodTLS {
			tlsParams["tls"] = "true"
		}
		dbExtraParams, err := config.GetDefaultDBExtraParams(tlsParams, log)
		if err != nil {
			log.Error(err, "Unexpected error encountered while retrieving DBExtraparams")
			return err
		}
		p.DBConnection.ExtraParams = dbExtraParams

		// If custom DB Secret provided, use its values.  Otherwise generate a default
		if p.MariaDB.PasswordSecret != nil {
			p.DBConnection.CredentialsSecret = p.MariaDB.PasswordSecret
		} else {
			p.DBConnection.CredentialsSecret = &dspa.SecretKeyValue{
				Name: config.DefaultDBSecretNamePrefix + p.Name,
				Key:  config.DefaultDBSecretKey,
			}
		}
		dbPassword, err := p.RetrieveOrCreateDBSecret(ctx, client, p.DBConnection.CredentialsSecret, log)
		if err != nil {
			return err
		}
		p.DBConnection.Password = dbPassword
		decodedPasswordBytes, _ := base64.StdEncoding.DecodeString(dbPassword)
		p.DBConnection.DecodedPassword = string(decodedPasswordBytes)
	}

	// User specified custom Extra parameters will always take precedence.
	// Parameters are validated against an allow-list to prevent injection
	// of dangerous driver-level flags (e.g. allowAllFiles).
	if dsp.Spec.Database != nil && dsp.Spec.Database.CustomExtraParams != nil && p.DBConnection.Engine == dspa.DatabaseEngineMySQL {
		_, err := config.ValidateDBExtraParams(*dsp.Spec.Database.CustomExtraParams)
		if err != nil {
			log.Info(fmt.Sprintf("Rejected CustomExtraParams in DSPA: %v", err))
			return err
		}
		p.DBConnection.ExtraParams = *dsp.Spec.Database.CustomExtraParams
	}

	if p.DBConnection.Password == "" {
		return fmt.Errorf("db password from secret [%s] for key [%s] was not successfully retrieved, ensure that the secret with this key exist",
			p.DBConnection.CredentialsSecret.Name, p.DBConnection.CredentialsSecret.Key)
	}
	return nil
}

// SetupObjectParams Populates the Object Storage connection Parameters.
// If an external secret is specified, SetupObjectParams will retrieve storage credentials from it.
// If DSPO is managing a dynamically created secret, then SetupObjectParams generates the creds.
func (p *DSPAParams) SetupObjectParams(ctx context.Context, dsp *dspa.DataSciencePipelinesApplication, client client.Client, log logr.Logger) error {

	usingExternalObjectStorage := p.UsingExternalStorage(dsp)
	if usingExternalObjectStorage {
		// Assume validation for CR ensures these values exist
		p.ObjectStorageConnection.Bucket = dsp.Spec.ObjectStorage.ExternalStorage.Bucket
		p.ObjectStorageConnection.Host = dsp.Spec.ObjectStorage.ExternalStorage.Host
		p.ObjectStorageConnection.Scheme = dsp.Spec.ObjectStorage.ExternalStorage.Scheme
		p.ObjectStorageConnection.BasePath = dsp.Spec.ObjectStorage.ExternalStorage.BasePath
		p.ObjectStorageConnection.Region = dsp.Spec.ObjectStorage.ExternalStorage.Region
		if p.ObjectStorageConnection.Region == "" {
			p.ObjectStorageConnection.Region = "auto"
		}

		if dsp.Spec.ObjectStorage.ExternalStorage.Secure == nil {
			if p.ObjectStorageConnection.Scheme == "https" {
				p.ObjectStorageConnection.Secure = util.BoolPointer(true)
			} else {
				p.ObjectStorageConnection.Secure = util.BoolPointer(false)
			}
		} else {
			p.ObjectStorageConnection.Secure = dsp.Spec.ObjectStorage.ExternalStorage.Secure
		}

		// Port can be empty, which is fine.
		p.ObjectStorageConnection.Port = dsp.Spec.ObjectStorage.ExternalStorage.Port

		// Retrieve ObjStore Creds from specified secret, unless auth values set by env vars (p.EnvAuth = true)
		// Ignore error if the secret simply doesn't exist (will be created later)
		if !p.CredentialsMode.IsFromEnv() {
			if dsp.Spec.ObjectStorage.ExternalStorage.S3CredentialSecret == nil {
				return fmt.Errorf("s3CredentialsSecret is required unless credentialsMode.fromEnv is true")
			}
			p.ObjectStorageConnection.CredentialsSecret = dsp.Spec.ObjectStorage.ExternalStorage.S3CredentialSecret

			accesskey, err := p.RetrieveSecret(ctx, client, p.ObjectStorageConnection.CredentialsSecret.SecretName, p.ObjectStorageConnection.CredentialsSecret.AccessKey, log)
			if err != nil && !apierrs.IsNotFound(err) {
				log.Error(err, "Unexpected error encountered while fetching Object Storage Secret")
				return err
			}
			secretkey, err := p.RetrieveSecret(ctx, client, p.ObjectStorageConnection.CredentialsSecret.SecretName, p.ObjectStorageConnection.CredentialsSecret.SecretKey, log)
			if err != nil && !apierrs.IsNotFound(err) {
				log.Error(err, "Unexpected error encountered while fetching Object Storage Secret")
				return err
			}
			p.ObjectStorageConnection.AccessKeyID = accesskey
			p.ObjectStorageConnection.SecretAccessKey = secretkey
		}
	} else {
		if p.Minio == nil {
			return fmt.Errorf("either [spec.objectStorage.minio] or [spec.objectStorage.externalStorage] " +
				"need to be specified in DSPA spec")
		}

		// If Minio was specified, ensure missing fields are
		// populated with defaults.

		if p.Minio.Image == "" {
			return fmt.Errorf("minio specified, but no image provided in the DSPA CR Spec")
		}

		p.Minio.Image = dsp.Spec.ObjectStorage.Minio.Image

		setStringDefault(config.MinioDefaultBucket, &p.Minio.Bucket)
		setResourcesDefault(config.MinioResourceRequirements, &p.Minio.Resources)

		p.ObjectStorageConnection.Bucket = config.MinioDefaultBucket
		p.ObjectStorageConnection.Host = fmt.Sprintf(
			"%s.%s.svc.cluster.local",
			config.MinioHostPrefix+"-"+p.Name,
			p.Namespace,
		)
		p.ObjectStorageConnection.Port = config.MinioPort
		p.ObjectStorageConnection.Scheme = config.MinioScheme
		p.ObjectStorageConnection.Secure = util.BoolPointer(false)
		p.ObjectStorageConnection.Region = "minio"

		if p.Minio.S3CredentialSecret != nil {
			p.ObjectStorageConnection.CredentialsSecret = p.Minio.S3CredentialSecret
		} else {
			p.ObjectStorageConnection.CredentialsSecret = &dspa.S3CredentialSecret{
				SecretName: config.DefaultObjectStorageSecretNamePrefix + p.Name,
				AccessKey:  config.DefaultObjectStorageAccessKey,
				SecretKey:  config.DefaultObjectStorageSecretKey,
			}
		}

		accessKey, secretKey, err := p.RetrieveOrCreateObjectStoreSecret(ctx, client, p.ObjectStorageConnection.CredentialsSecret, log)
		if err != nil {
			return err
		}
		p.ObjectStorageConnection.AccessKeyID = accessKey
		p.ObjectStorageConnection.SecretAccessKey = secretKey

	}

	if p.ExternalRouteEnabled(dsp) {
		route, err := p.RetrieveAndSetExternalRoute(ctx, client, log)
		if err != nil {
			log.Info("Unable to retrieve route", "error", err)
		}
		p.ObjectStorageConnection.ExternalRouteURL = route.Spec.Host
		p.ObjectStorageConnection.Endpoint = route.Spec.Host
		p.ObjectStorageConnection.Secure = util.BoolPointer(true)
		p.ObjectStorageConnection.Host = route.Spec.Host
		p.ObjectStorageConnection.Scheme = "https"
		//port should be empty when external route is specified
		p.ObjectStorageConnection.Port = ""
	}
	endpoint := fmt.Sprintf(
		"%s://%s",
		p.ObjectStorageConnection.Scheme,
		p.ObjectStorageConnection.Host,
	)

	if p.ObjectStorageConnection.Port != "" {
		endpoint = fmt.Sprintf(
			"%s:%s",
			endpoint,
			p.ObjectStorageConnection.Port,
		)
	}

	p.ObjectStorageConnection.Endpoint = endpoint

	// Only validate credentials are present if not using environment-based auth (IRSA, Workload Identity, etc.)
	if !p.CredentialsMode.IsFromEnv() {
		if p.ObjectStorageConnection.AccessKeyID == "" || p.ObjectStorageConnection.SecretAccessKey == "" {
			return fmt.Errorf("object storage password from secret [%s] for keys [%s, %s] was not "+
				"successfully retrieved, ensure that the secret with this key exist",
				p.ObjectStorageConnection.CredentialsSecret.SecretName,
				p.ObjectStorageConnection.CredentialsSecret.AccessKey, p.ObjectStorageConnection.CredentialsSecret.SecretKey)
		}
	}
	return nil

}

func (p *DSPAParams) SetupMLMD(dsp *dspa.DataSciencePipelinesApplication, log logr.Logger) error {
	if p.MLMD == nil {
		log.Info("MLMD not specified, but is a required component for Pipelines. Including MLMD with default specs.")
		p.MLMD = &dspa.MLMD{
			Deploy: true,
			Envoy: &dspa.Envoy{
				DeployRoute: true,
			},
		}
	} else if !p.MLMD.Deploy {
		return errors.New(MlmdIsRequired)
	}

	if p.MLMD != nil {
		if p.MLMD.Envoy == nil {
			p.MLMD.Envoy = &dspa.Envoy{
				Image:       config.ResolveImage(config.MlmdEnvoyImagePath),
				DeployRoute: true,
			}
		}
		if p.MLMD.GRPC == nil {
			p.MLMD.GRPC = &dspa.GRPC{
				Image: config.ResolveImage(config.MlmdGRPCImagePath),
			}
		}

		mlmdEnvoyImageFromConfig := config.ResolveImage(config.MlmdEnvoyImagePath)
		mlmdGRPCImageFromConfig := config.ResolveImage(config.MlmdGRPCImagePath)

		setStringDefault(mlmdEnvoyImageFromConfig, &p.MLMD.Envoy.Image)
		setStringDefault(mlmdGRPCImageFromConfig, &p.MLMD.GRPC.Image)

		setResourcesDefault(config.MlmdEnvoyResourceRequirements, &p.MLMD.Envoy.Resources)
		setResourcesDefault(config.MlmdGRPCResourceRequirements, &p.MLMD.GRPC.Resources)

		setStringDefault(config.MlmdGrpcPort, &p.MLMD.GRPC.Port)
	}
	return nil
}

func (p *DSPAParams) SetupOwner(dsp *dspa.DataSciencePipelinesApplication) {
	p.IncludeOwnerReference = config.GetBoolConfigWithDefault(config.ApiServerIncludeOwnerReferenceConfigName, config.DefaultApiServerIncludeOwnerReferenceConfigName)

	if p.IncludeOwnerReference {
		p.UID = dsp.UID
		p.Name = dsp.Name
		p.APIVersion = dsp.APIVersion
		p.Kind = dsp.Kind
	}
}

func setStringDefault(defaultValue string, value *string) {
	if *value == "" {
		*value = defaultValue
	}
}

// SetupCompiledPipelineSpecPatch constructs and sets a JSON patch for compiled pipeline specs
// based on DSPA configuration fields. Sets empty string if no patch fields are configured.
func (p *DSPAParams) SetupCompiledPipelineSpecPatch(log logr.Logger) {
	patch := make(map[string]interface{})

	// Add TTL strategy if ResourceTTL is configured
	if p.APIServer != nil && p.APIServer.ResourceTTL != nil {
		// Convert duration to seconds (Argo Workflows expects seconds)
		seconds := int32(p.APIServer.ResourceTTL.Duration.Seconds())
		patch["ttlStrategy"] = map[string]interface{}{
			"secondsAfterCompletion": seconds,
		}
	}

	// Future extensibility: add more patch fields here as needed
	// Example:
	// if p.APIServer != nil && p.APIServer.PodGCStrategy != nil {
	//     patch["podGC"] = map[string]interface{}{"strategy": *p.APIServer.PodGCStrategy}
	// }

	if len(patch) == 0 {
		p.CompiledPipelineSpecPatch = ""
		return
	}

	patchJSON, err := json.Marshal(patch)
	if err != nil {
		log.Error(err, "Error marshalling compiled pipeline spec patch")
		p.CompiledPipelineSpecPatch = ""
		return
	}
	p.CompiledPipelineSpecPatch = string(patchJSON)
}

func setResourcesDefault(defaultValue dspa.ResourceRequirements, value **dspa.ResourceRequirements) {
	if *value == nil {
		*value = defaultValue.DeepCopy()
	}
}

// ensureManagedPipelinesInitResourceDefaults applies baseline requests/limits for the managed-pipelines init
// container so it is never unbounded when the CR omits resources or only sets a subset of CPU/memory.
func ensureManagedPipelinesInitResourceDefaults(mp *dspa.ManagedPipelinesSpec) {
	if mp == nil {
		return
	}
	def := config.ManagedPipelinesInitResourceRequirements
	if mp.Resources == nil {
		mp.Resources = def.DeepCopy()
		return
	}
	r := mp.Resources
	if r.Requests == nil && r.Limits == nil {
		mp.Resources = def.DeepCopy()
		return
	}
	if r.Requests == nil {
		r.Requests = def.Requests.DeepCopy()
	} else {
		if r.Requests.CPU.IsZero() {
			r.Requests.CPU = def.Requests.CPU
		}
		if r.Requests.Memory.IsZero() {
			r.Requests.Memory = def.Requests.Memory
		}
	}
	if r.Limits == nil {
		r.Limits = def.Limits.DeepCopy()
	} else {
		if r.Limits.CPU.IsZero() {
			r.Limits.CPU = def.Limits.CPU
		}
		if r.Limits.Memory.IsZero() {
			r.Limits.Memory = def.Limits.Memory
		}
	}
}

// ensureManagedPipelinesVolumeSizeLimit sets a default emptyDir sizeLimit and validates the quantity when set.
func ensureManagedPipelinesVolumeSizeLimit(mp *dspa.ManagedPipelinesSpec) error {
	if mp == nil {
		return nil
	}
	if mp.VolumeSizeLimit == "" {
		mp.VolumeSizeLimit = config.DefaultManagedPipelinesVolumeSizeLimit
		return nil
	}
	q, err := resource.ParseQuantity(mp.VolumeSizeLimit)
	if err != nil {
		return fmt.Errorf("managedPipelines.volumeSizeLimit must be a valid Kubernetes quantity: %w", err)
	}
	if q.Sign() <= 0 {
		return fmt.Errorf("managedPipelines.volumeSizeLimit must be a positive quantity, got %q", mp.VolumeSizeLimit)
	}
	return nil
}

func (p *DSPAParams) LoadMlmdCertificates(ctx context.Context, client client.Client) (bool, error) {
	secret, err := util.GetSecret(ctx, "ds-pipeline-metadata-grpc-tls-certs-"+p.Name, p.Namespace, client)
	if err != nil {
		if apierrs.IsNotFound(err) {
			return false, nil
		} else {
			return false, err
		}
	}
	p.MlmdGrpcCertificateContents = strings.ReplaceAll(string(secret.Data["tls.crt"]), "\n", "\\n")
	p.MlmdGrpcPrivateKeyContents = strings.ReplaceAll(string(secret.Data["tls.key"]), "\n", "\\n")
	return true, nil
}

func (p *DSPAParams) ExtractParams(ctx context.Context, dsp *dspa.DataSciencePipelinesApplication, client client.Client, loggr logr.Logger) error {
	p.Name = dsp.Name
	p.Namespace = dsp.Namespace
	if p.postgreSQLWorkloadsGated {
		if err := refreshGatedCABundle(ctx, client, dsp); err != nil {
			loggr.Error(err, "Failed to refresh the CA bundle for retained MySQL workloads", "dspa", dsp.Name, "namespace", dsp.Namespace)
		}
	}
	p.DSPONamespace = os.Getenv("DSPO_NAMESPACE")
	p.ApplicationsNamespace = strings.TrimSpace(os.Getenv("APPLICATIONS_NAMESPACE"))
	if p.ApplicationsNamespace == "" {
		// Standalone deployments set only DSPO_NAMESPACE; APPLICATIONS_NAMESPACE is
		// injected by the platform operator. Fall back to the operator namespace so
		// MLflow discovery and MLflow egress peers keep working without the injection.
		p.ApplicationsNamespace = strings.TrimSpace(p.DSPONamespace)
	}
	p.DSPVersion = dsp.Spec.DSPVersion
	p.Owner = dsp
	p.APIServer = dsp.Spec.APIServer.DeepCopy()
	if p.APIServer != nil {
		if !dsp.ManagedPipelinesEnabled() {
			p.APIServer.ManagedPipelines = nil
		} else if p.APIServer.ManagedPipelines == nil {
			// Default only the copy used to render workloads, never the stored DSPA.
			p.APIServer.ManagedPipelines = &dspa.ManagedPipelinesSpec{}
		}
	}
	p.PlatformVersion = config.ResolvedPlatformVersion()
	if p.ResolvePlatformVersion != nil {
		platformVersion, err := p.ResolvePlatformVersion(ctx)
		if err != nil {
			return fmt.Errorf("resolve platform version: %w", err)
		}
		p.PlatformVersion = platformVersion
	}
	p.APIServerDefaultResourceName = apiServerDefaultResourceNamePrefix + dsp.Name
	p.APIServerServiceName = fmt.Sprintf("%s-%s", config.DSPServicePrefix, p.Name)
	p.APIServerServiceDNSName = fmt.Sprintf("%s.%s.svc.cluster.local", p.APIServerServiceName, p.Namespace)
	p.ScheduledWorkflow = dsp.Spec.ScheduledWorkflow.DeepCopy()
	p.ScheduledWorkflowDefaultResourceName = scheduledWorkflowDefaultResourceNamePrefix + dsp.Name
	p.WorkflowController = dsp.Spec.WorkflowController.DeepCopy()
	p.WorkflowControllerDefaultResourceName = workflowControllerDefaultResourceNamePrefix + dsp.Name
	p.PersistenceAgent = dsp.Spec.PersistenceAgent.DeepCopy()
	p.PersistentAgentDefaultResourceName = persistenceAgentDefaultResourceNamePrefix + dsp.Name
	p.MariaDB = dsp.Spec.Database.MariaDB.DeepCopy()
	p.Minio = dsp.Spec.ObjectStorage.Minio.DeepCopy()
	p.MinioExternalRoute = p.ExternalRouteEnabled(dsp)
	p.KubeRBACProxy = config.ResolveImage(config.KubeRBACProxyImagePath)
	p.MLMD = dsp.Spec.MLMD.DeepCopy()
	p.MlmdProxyDefaultResourceName = mlmdProxyDefaultResourceNamePrefix + dsp.Name
	p.CustomCABundleRootMountPath = config.CustomCABundleRootMountPath
	p.PiplinesCABundleMountPath = config.GetCABundleFileMountPath()
	p.PodToPodTLS = false
	p.WebhookName = "ds-pipelines-webhook"
	dspTrustedCAConfigMapKey := config.CustomDSPTrustedCAConfigMapKey

	// by default it's enabled when omitted
	if dsp.Spec.PodToPodTLS == nil {
		p.PodToPodTLS = true
	} else {
		p.PodToPodTLS = *dsp.Spec.PodToPodTLS
	}

	integrationMode := dspa.AutoDetect
	injectUserEnvVars := false
	if dsp.Spec.MLflow != nil {
		if dsp.Spec.MLflow.IntegrationMode != nil {
			integrationMode = *dsp.Spec.MLflow.IntegrationMode
		}
		if dsp.Spec.MLflow.InjectUserEnvVars != nil {
			injectUserEnvVars = *dsp.Spec.MLflow.InjectUserEnvVars
		}
	}
	p.MLflow = &dspa.MLflowConfig{
		IntegrationMode:   &integrationMode,
		InjectUserEnvVars: &injectUserEnvVars,
	}

	p.ProxyConfig = dsp.Spec.Proxy
	p.resolvedMLflowEndpoint = ""
	p.ServiceAccountAnnotations = dsp.Spec.ServiceAccountAnnotations

	// Resolve the pipeline runner ServiceAccount env vars. An unset or empty
	// custom value falls back to the DSPO-managed "pipeline-runner-<dspa-name>"
	// ServiceAccount. The managed runner is always in the allowed list: KFP
	// persists the resolved runner on recurring runs and resubmits it on every
	// trigger, so removing it from the allowlist would break existing
	// schedules after a default switch.
	managedRunner := "pipeline-runner-" + dsp.Name
	p.DefaultPipelineRunnerServiceAccount = managedRunner
	p.AllowedServiceAccounts = managedRunner
	if p.APIServer != nil {
		if custom := strings.TrimSpace(p.APIServer.DefaultPipelineRunnerServiceAccount); custom != "" {
			p.DefaultPipelineRunnerServiceAccount = custom
		}
		if len(p.APIServer.AllowedServiceAccounts) > 0 {
			allowed := make([]string, 0, len(p.APIServer.AllowedServiceAccounts)+1)
			for _, sa := range p.APIServer.AllowedServiceAccounts {
				sa = strings.TrimSpace(sa)
				if sa == "" || sa == managedRunner || slices.Contains(allowed, sa) {
					continue
				}
				allowed = append(allowed, sa)
			}
			allowed = append(allowed, managedRunner)
			p.AllowedServiceAccounts = strings.Join(allowed, ",")
		}
	}

	// Extract CredentialsMode from ExternalStorage
	externalObjectStorageEnabled := dsp.Spec.ObjectStorage != nil && dsp.Spec.ObjectStorage.ExternalStorage != nil
	if externalObjectStorageEnabled && dsp.Spec.ObjectStorage.ExternalStorage.CredentialsMode != nil {
		p.CredentialsMode = dsp.Spec.ObjectStorage.ExternalStorage.CredentialsMode
	}

	log := loggr.WithValues("namespace", p.Namespace).WithValues("dspa_name", p.Name)

	// Build compiled pipeline spec patch from DSPA fields
	p.SetupCompiledPipelineSpecPatch(log)

	if p.APIServer != nil {
		serverImageFromConfig := config.ResolveImage(config.APIServerImagePath)
		argoLauncherImageFromConfig := config.ResolveImage(config.LauncherImagePath)
		argoDriverImageFromConfig := config.ResolveImage(config.DriverImagePath)

		setStringDefault(serverImageFromConfig, &p.APIServer.Image)
		setStringDefault(argoLauncherImageFromConfig, &p.APIServer.ArgoLauncherImage)
		setStringDefault(argoDriverImageFromConfig, &p.APIServer.ArgoDriverImage)

		if p.APIServer.ManagedPipelines != nil {
			// Whitespace-only overrides are treated as omitted so operator defaulting applies (CRD allows arbitrary strings).
			p.APIServer.ManagedPipelines.Image = strings.TrimSpace(p.APIServer.ManagedPipelines.Image)
			pipelinesComponentsImageFromConfig := config.ResolveImage(config.PipelinesComponentsImagePath)
			setStringDefault(pipelinesComponentsImageFromConfig, &p.APIServer.ManagedPipelines.Image)
			// setStringDefault only overwrites when the image is "". Missing operator config: GetStringConfigWithDefault
			// returns DefaultImageValue ("MustSetInConfig"), which is assigned. With AllowEmptyEnv, an empty
			// IMAGES_PIPELINES_COMPONENTS yields "" from viper and setStringDefault leaves Image "". Reject both.
			if p.APIServer.ManagedPipelines.Image == config.DefaultImageValue || p.APIServer.ManagedPipelines.Image == "" {
				return fmt.Errorf("%w: specify spec.apiServer.managedPipelines.image or configure operator Images.PipelinesComponents (IMAGES_PIPELINES_COMPONENTS in DSPO params/config)", ErrManagedPipelinesImageUnset)
			}
			ensureManagedPipelinesInitResourceDefaults(p.APIServer.ManagedPipelines)
			if err := ensureManagedPipelinesVolumeSizeLimit(p.APIServer.ManagedPipelines); err != nil {
				return err
			}
			p.ManagedPipelinesUploadTags = config.BuildManagedPipelinesUploadTags(p.PlatformVersion)
			managedImageEnvVars, err := ManagedPipelineImageEnvFromEnviron(os.Environ())
			if err != nil {
				return err
			}
			p.ManagedPipelineImageEnvVars = managedImageEnvVars
		}

		setResourcesDefault(config.APIServerResourceRequirements, &p.APIServer.Resources)
		setResourcesDefault(config.ArgoDriverResourceRequirements, &p.APIServer.ArgoDriverResources)
		setResourcesDefault(config.ArgoLauncherResourceRequirements, &p.APIServer.ArgoLauncherResources)

		mlflowMode := *p.MLflow.IntegrationMode

		if mlflowMode == dspa.AutoDetect {
			// Retrieve internal MLflow service endpoint for use in API Server MLflow plugin config.
			// Endpoint resolution also feeds the MLflow egress policies and NO_PROXY, so it is
			// deliberately decoupled from API server readiness: a reconcile while the API server
			// Deployment is unavailable must not strip driver access to a healthy MLflow service.
			var (
				mlflowEndpoint string
				err            error
			)
			if p.ResolveMLflowEndpoint == nil {
				log.Info("ResolveMLflowEndpoint is not configured. Deferring MLflow API server plugin config generation.")
			} else if p.ApplicationsNamespace == "" {
				log.V(1).Info("Neither APPLICATIONS_NAMESPACE nor DSPO_NAMESPACE is set. Deferring MLflow API server plugin config generation.")
			} else {
				mlflowEndpoint, err = p.ResolveMLflowEndpoint(ctx, p.ApplicationsNamespace, log)
				if err != nil {
					log.Error(err, "failed to retrieve MLflow internal endpoint. MLflow API server plugin will not be enabled.")
				} else if mlflowEndpoint == "" {
					log.V(1).Info("MLflow integration is unavailable. Skipping MLflow API server plugin config generation.")
				} else {
					p.resolvedMLflowEndpoint = mlflowEndpoint

					// The plugin config is consumed by the API server pods, so its generation
					// waits for the API server Deployment to become available.
					apiServerReady, readinessErr := p.IsAPIServerDeploymentReady(ctx, client)
					if readinessErr != nil {
						log.Error(readinessErr, "failed to determine APIServer readiness. MLflow API server plugin config generation deferred.")
					} else if !apiServerReady {
						log.V(1).Info("APIServer deployment is not ready yet. Deferring MLflow API server plugin config generation.")
					} else {
						apiServerExternalURL, routeErr := util.GetRouteHostname(ctx, p.APIServerServiceName, p.Namespace, client)
						if routeErr != nil {
							log.Info("Unable to retrieve API server route for KFP base URL", "error", routeErr)
						}
						if apiServerExternalURL == "" {
							var svcErr error
							apiServerExternalURL, svcErr = util.GetServiceHostname(ctx, p.APIServerServiceName, p.Namespace, client)
							if svcErr != nil {
								log.Info("Unable to retrieve API server service for KFP base URL", "error", svcErr)
							}
							if apiServerExternalURL == "" {
								log.V(1).Info("APIServer external URL is not available yet. Deferring MLflow API server plugin config generation.")
							}
						}
						if apiServerExternalURL != "" {
							// Resolve effective CA bundle file path before building plugin config so
							// APIServer override values are reflected even though global path fields
							// are updated later in ExtractParams.
							effectiveCABundleRootMountPath := p.CustomCABundleRootMountPath
							if p.APIServer.CABundleFileMountPath != "" {
								effectiveCABundleRootMountPath = p.APIServer.CABundleFileMountPath
							}
							effectiveCABundleFileName := dspTrustedCAConfigMapKey
							if p.APIServer.CABundleFileName != "" {
								effectiveCABundleFileName = p.APIServer.CABundleFileName
							}
							effectiveCABundleFilePath := fmt.Sprintf("%s/%s", effectiveCABundleRootMountPath, effectiveCABundleFileName)
							pluginCfg, err := BuildMLflowPluginConfigJson(
								mlflowEndpoint,
								effectiveCABundleFilePath,
								*p.MLflow.InjectUserEnvVars,
								apiServerExternalURL,
							)
							if err != nil {
								log.Info("Failed to build MLflow plugin config. MLflow API server plugin will not be enabled.", "error", err)
							} else {
								p.APIServerPluginsJson = pluginCfg
							}
						}
					}
				}
			}
		}
		p.GrantMlflowWorkloadRBAC = p.APIServerPluginsJson != ""

		if p.APIServer.CustomServerConfig == nil {
			p.APIServer.CustomServerConfig = &dspa.ScriptConfigMap{
				Name: config.CustomServerConfigMapNamePrefix + dsp.Name,
				Key:  config.CustomServerConfigMapNameKey,
			}
		}

		if p.APIServer.CustomKfpLauncherConfigMap != "" {
			cm, err := util.GetConfigMap(ctx, p.APIServer.CustomKfpLauncherConfigMap, p.Namespace, client)
			if err != nil {
				if apierrs.IsNotFound(err) {
					log.Info(fmt.Sprintf("ConfigMap referenced by CustomKfpLauncherConfig not found: [%s], Error: %v", p.APIServer.CustomKfpLauncherConfigMap, err))
					return err
				} else {
					log.Info(fmt.Sprintf("Error fetching ConfigMap referenced by CustomKfpLauncherConfig: [%s], Error: %v", p.APIServer.CustomKfpLauncherConfigMap, err))
					return err
				}

			} else {
				// when setting a map into the `data` field of a ConfigMap, text/template works well with a json object
				jsonData, err := json.Marshal(cm.Data)
				if err != nil {
					log.Info(fmt.Sprintf("Error reading data of ConfigMap referenced by CustomKfpLauncherConfig: [%s], Error: %v", p.APIServer.CustomKfpLauncherConfigMap, err))
					return err
				} else {
					p.CustomKfpLauncherConfigMapData = string(jsonData)
				}
			}
		}

		certs, err := collectAPICABundle(ctx, client, p.Namespace, p.APIServer.CABundle, p.PodToPodTLS, p.usingPostgreSQL(dsp))
		if err != nil {
			return err
		}
		p.APICustomPemCerts = certs

		if p.APIServer.CABundleFileMountPath != "" {
			p.CustomCABundleRootMountPath = p.APIServer.CABundleFileMountPath
		}
		if p.APIServer.CABundleFileName != "" {
			dspTrustedCAConfigMapKey = p.APIServer.CABundleFileName
		}
		p.PiplinesCABundleMountPath = fmt.Sprintf("%s/%s", p.CustomCABundleRootMountPath, dspTrustedCAConfigMapKey)

		// There are situations where global & user provided certs, or a provided ca trust configmap(s) have various trust bundles
		// (for example in the case of "odh-trusted-ca-bundle") there is "odh-ca-bundle.crt" and "ca-bundle.crt".
		// We create a separate configmap and concatenate all the certs into a single bundle, because passing a
		// full path into the pipeline doesn't seem to work with aws cli used for artifact passing
		// Ref: https://github.com/aws/aws-cli/issues/3425#issuecomment-402289636

		// If user or global CABundle has been provided
		// 1) create the dsp-trusted-ca configmap
		// 2) populate CustomCABundle SOT var for pipeline pods and artifact script to utilize during templating
		// 3) set ssl_cert_dir for api server
		if len(p.APICustomPemCerts) > 0 {
			p.CustomCABundle = &dspa.CABundle{
				ConfigMapKey:  dspTrustedCAConfigMapKey,
				ConfigMapName: fmt.Sprintf("%s-%s", config.CustomDSPTrustedCAConfigMapNamePrefix, p.Name),
			}

			if !p.postgreSQLWorkloadsGated {
				// Combine certs into a single configmap field
				customCABundleCert := &v1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      p.CustomCABundle.ConfigMapName,
						Namespace: p.Namespace,
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         dsp.APIVersion,
								Kind:               dsp.Kind,
								Name:               dsp.Name,
								UID:                dsp.UID,
								Controller:         util.BoolPointer(true),
								BlockOwnerDeletion: util.BoolPointer(true),
							},
						},
					},

					Data: map[string]string{
						p.CustomCABundle.ConfigMapKey: string(bytes.Join(p.APICustomPemCerts, []byte("\n"))),
					},
				}
				if err := client.Create(ctx, customCABundleCert); apierrs.IsAlreadyExists(err) {
					if err := client.Update(ctx, customCABundleCert); err != nil {
						return err
					}
				} else if err != nil {
					return err
				}
				p.appliedCABundleSource = fmt.Sprintf("%t:", p.PodToPodTLS)
				if ref := p.APIServer.CABundle; ref != nil {
					p.appliedCABundleSource += ref.ConfigMapName + "/" + ref.ConfigMapKey
				}
			}

			// We need to update the default SSL_CERT_DIR to include
			// dsp custom cert path, used by DSP Api Server
			var certDirectories = []string{
				p.CustomCABundleRootMountPath,
				"/etc/ssl/certs",     // SLES10/SLES11, https://golang.org/issue/12139
				"/etc/pki/tls/certs", // Fedora/RHEL
			}
			// SSL_CERT_DIR accepts a colon separated list of directories
			sslCertDir := strings.Join(certDirectories, ":")
			p.CustomSSLCertDir = &sslCertDir
			p.WorkflowPodSSLCertDir = config.WorkflowPodSSLCertDir
		}

		if p.APIServer.ArtifactSignedURLExpirySeconds == nil {
			expiry := config.DefaultSignedUrlExpiryTimeSeconds
			p.APIServer.ArtifactSignedURLExpirySeconds = &expiry
		}

		if dsp.Spec.APIServer.CacheEnabled != nil {
			p.APIServer.CacheEnabled = dsp.Spec.APIServer.CacheEnabled
		}

		if p.APIServer.Workspace != nil {
			workspaceConfig := map[string]interface{}{
				"VolumeClaimTemplateSpec": p.APIServer.Workspace.VolumeClaimTemplateSpec,
			}
			workspaceJSON, err := json.Marshal(workspaceConfig)
			if err != nil {
				return fmt.Errorf("unable to marshal workspace configuration: %w", err)
			}
			p.APIServerWorkspaceJSON = string(workspaceJSON)
		}
	}

	if p.PersistenceAgent != nil {
		persistenceAgentImageFromConfig := config.ResolveImage(config.PersistenceAgentImagePath)
		setStringDefault(persistenceAgentImageFromConfig, &p.PersistenceAgent.Image)
		setResourcesDefault(config.PersistenceAgentResourceRequirements, &p.PersistenceAgent.Resources)
	}
	if p.ScheduledWorkflow != nil {
		scheduledWorkflowImageFromConfig := config.ResolveImage(config.ScheduledWorkflowImagePath)
		setStringDefault(scheduledWorkflowImageFromConfig, &p.ScheduledWorkflow.Image)
		setResourcesDefault(config.ScheduledWorkflowResourceRequirements, &p.ScheduledWorkflow.Resources)
	}
	// If user did not specify WorkflowController
	if dsp.Spec.WorkflowController == nil {
		dsp.Spec.WorkflowController = &dspa.WorkflowController{
			Deploy: true,
		}
	}
	p.WorkflowController = dsp.Spec.WorkflowController.DeepCopy()

	if p.WorkflowController != nil {
		argoWorkflowImageFromConfig := config.ResolveImage(config.ArgoWorkflowControllerImagePath)
		argoExecImageFromConfig := config.ResolveImage(config.ArgoExecImagePath)
		setStringDefault(argoWorkflowImageFromConfig, &p.WorkflowController.Image)
		setStringDefault(argoExecImageFromConfig, &p.WorkflowController.ArgoExecImage)
		setResourcesDefault(config.WorkflowControllerResourceRequirements, &p.WorkflowController.Resources)
	}

	err := p.SetupMLMD(dsp, log)
	if err != nil {
		return err
	}

	err = p.SetupDBParams(ctx, dsp, client, log)
	if err != nil {
		return err
	}
	if p.DBConnection.Engine == dspa.DatabaseEnginePostgreSQL {
		if err := p.setAPIServerPostgreSQLConfig(); err != nil {
			return err
		}
		// PostgreSQL loads its root certificates at startup.
		p.apiServerPostgreSQLCAHashInput = string(bytes.Join(p.APICustomPemCerts, []byte("\n")))
	}

	err = p.SetupObjectParams(ctx, dsp, client, log)
	if err != nil {
		return err
	}

	if err := p.setEgressTemplateFields(dsp); err != nil {
		return err
	}

	p.SetupOwner(dsp)

	// Resolve the effective TLS configuration for kube-rbac-proxy sidecars.
	// TLSProfileSpec and TLSAdherence are pre-set by the reconciler from the cluster state.
	// An error here (e.g. all ciphers unsupported in a strict profile) aborts the reconcile
	// and leaves the existing Deployments untouched.
	switch {
	case p.TLSProfileSpec.MinTLSVersion == "" && len(p.TLSProfileSpec.Ciphers) == 0 && len(p.TLSProfileSpec.Groups) == 0:
		// Non-OpenShift clusters carry no cluster profile; operands keep
		// their serving defaults.
	case p.TLSProfileSpec.MinTLSVersion == "" &&
		p.TLSAdherence != configv1.TLSAdherencePolicyNoOpinion &&
		p.TLSAdherence != configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly:
		// A partially populated profile must not silently bypass TLS
		// resolution and leave operand defaults in place. Under non-enforcing
		// adherence the resolvers fall back to Intermediate anyway, so a
		// partial profile is inert there and must not block reconciliation.
		return fmt.Errorf("cluster TLS profile is missing a minimum version: %+v", p.TLSProfileSpec)
	default:
		tlsArgs, err := resolveKubeRBACProxyTLS(p.TLSProfileSpec, p.TLSProfileType, p.TLSAdherence)
		if err != nil {
			return fmt.Errorf("failed to resolve kube-rbac-proxy TLS configuration: %w", err)
		}
		p.KubeRBACProxyTLS = tlsArgs

		// Resolve the operand TLS configuration. A nil result (NoOpinion or
		// Legacy adherence) preserves the operand's serving defaults.
		operandTLS, err := resolveAPIServerTLS(p.TLSProfileSpec, p.TLSProfileType, p.TLSAdherence)
		if err != nil {
			return fmt.Errorf("failed to resolve API server TLS configuration: %w", err)
		}
		p.APIServerTLS = operandTLS
	}

	return nil
}

func validateMLflowEndpointURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid MLflow endpoint %q: must be http/https with non-empty host", raw)
	}
	return nil
}

func BuildMLflowPluginConfigJson(
	mlflowEndpoint string,
	caBundlePath string,
	injectUserEnvVars bool,
	kfpBaseURL string,
) (string, error) {
	settings := MLflowPluginSettings{
		WorkspacesEnabled:     true,
		ExperimentDescription: "Created by AI Pipelines.",
		DefaultExperimentName: "AIP-default",
		KFPBaseURL:            kfpBaseURL,
		KFPRunURLPathTemplate: "/develop-train/pipelines/runs/{namespace}/runs/{run_id}",
		MLflowBaseURL:         kfpBaseURL,
		MLflowUIPathPrefix:    "/mlflow",
		InjectUserEnvVars:     injectUserEnvVars,
	}

	pluginCfgJson, err := json.Marshal(
		PluginConfig{
			Endpoint: mlflowEndpoint,
			Timeout:  "30s",
			TLS: TLSConfig{
				InsecureSkipVerify: false,
				CABundlePath:       caBundlePath,
			},
			Settings: settings,
		})
	if err != nil {
		return "", fmt.Errorf("failed to marshal MLflow plugin config: %w", err)
	}
	return string(pluginCfgJson), nil
}
