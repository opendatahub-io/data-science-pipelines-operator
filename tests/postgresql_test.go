//go:build test_integration

/*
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

package integration

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/anthhub/forwarder"
	"github.com/jackc/pgx/v5"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	testutil "github.com/opendatahub-io/data-science-pipelines-operator/tests/util"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	// Namespace/name of the TLS Secret holding the PostgreSQL server certificate.
	postgreSQLTLSSecretEnv = "DSPO_TEST_POSTGRES_TLS_SECRET"
	// Namespace/name of the PostgreSQL Deployment, restarted to load a new certificate.
	postgreSQLDeploymentEnv = "DSPO_TEST_POSTGRES_DEPLOYMENT"

	apiServerContainerName = "ds-pipeline-api-server"
	apiServerConfigHashKey = "configHash"
	trustedCAConfigMapName = "dsp-trusted-ca"
)

// TestPostgreSQLPipelineRun verifies that a DSPA backed by a pre-provisioned PostgreSQL
// database and schema runs a pipeline over verified TLS and stores the run in that schema.
func (suite *IntegrationTestSuite) TestPostgreSQLPipelineRun() {
	t := suite.T()
	ctx, cancel := context.WithTimeout(suite.Ctx, 8*time.Minute)
	defer cancel()

	dspa := suite.postgreSQLDSPA(ctx)
	postgres := dspa.Spec.Database.ExternalDB
	require.NotEmpty(t, postgres.Schema, "configure a non-default PostgreSQL schema")
	require.NotEqual(t, "public", postgres.Schema)
	require.False(t, dspa.Spec.Database.DisableHealthCheck)
	if extra := dspa.Spec.Database.CustomExtraParams; extra != nil {
		var options map[string]string
		require.NoError(t, json.Unmarshal([]byte(*extra), &options))
		if mode, set := options["sslmode"]; set {
			require.Equal(t, "verify-full", mode)
		}
	}

	// Record which API server image was validated.
	for _, pod := range suite.apiServerPods(ctx, dspa) {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == apiServerContainerName {
				require.NotEmpty(t, status.ImageID)
				t.Logf("Validated API server image %s (%s) in pod %s", status.Image, status.ImageID, pod.Name)
			}
		}
	}

	db := suite.connectPostgreSQL(ctx, dspa)
	var canCreateDB, superuser, canConnectMaintenanceDB, canUseSchema, canCreateInSchema bool
	require.NoError(t, db.QueryRow(ctx, `SELECT rolcreatedb, rolsuper, has_database_privilege('postgres', 'CONNECT'),
		has_schema_privilege($1, 'USAGE'), has_schema_privilege($1, 'CREATE')
		FROM pg_catalog.pg_roles WHERE rolname = current_user`, postgres.Schema).
		Scan(&canCreateDB, &superuser, &canConnectMaintenanceDB, &canUseSchema, &canCreateInSchema))
	require.False(t, canCreateDB, "the pipeline role should not have CREATEDB")
	require.False(t, superuser, "the pipeline role should not be a superuser")
	require.False(t, canConnectMaintenanceDB, "the pipeline role should not connect to the postgres database")
	require.True(t, canUseSchema, "the pipeline role needs USAGE on the schema")
	require.True(t, canCreateInSchema, "the pipeline role needs CREATE on the schema")

	pipelineYAML, err := os.ReadFile("resources/postgresql-smoke-pipeline.yaml")
	require.NoError(t, err)
	pipelineJSON, err := yaml.YAMLToJSON(pipelineYAML)
	require.NoError(t, err)
	name := fmt.Sprintf("postgresql-smoke-%d", time.Now().UnixNano())
	experimentID := suite.createPostgreSQLExperiment(ctx, name)

	type smokeRun struct {
		ID    string `json:"run_id"`
		State string `json:"state"`
	}
	var run smokeRun
	require.NoError(t, suite.requestPostgreSQLSmokeAPI(ctx, http.MethodPost, "/runs", map[string]any{
		"display_name": name, "experiment_id": experimentID,
		"pipeline_spec": json.RawMessage(pipelineJSON), "runtime_config": struct{}{},
	}, &run))
	require.NotEmpty(t, run.ID)
	runID := run.ID
	t.Cleanup(func() {
		// The experiment cleanup registered earlier runs after this one.
		if err := suite.requestPostgreSQLSmokeAPI(context.Background(), http.MethodDelete, "/runs/"+url.PathEscape(runID), nil, nil); err != nil {
			t.Logf("failed to delete run %s: %v", runID, err)
		}
	})
	require.NoError(t, testutil.WaitFor(ctx, 6*time.Minute, PollInterval, func() (bool, error) {
		var observed smokeRun
		if err := suite.requestPostgreSQLSmokeAPI(ctx, http.MethodGet, "/runs/"+url.PathEscape(runID), nil, &observed); err != nil {
			return false, err
		}
		if observed.ID != runID {
			return false, fmt.Errorf("expected run %s, got %q", runID, observed.ID)
		}
		switch observed.State {
		case "SUCCEEDED":
			return true, nil
		case "FAILED", "SKIPPED", "CANCELING", "CANCELED", "PAUSED":
			return false, fmt.Errorf("pipeline run %s reached state %s", runID, observed.State)
		default:
			return false, nil
		}
	}))

	// Query the exact schema and UUID returned by the API so another run or a
	// table in the default search path cannot satisfy the test.
	runsTable := pgx.Identifier{postgres.Schema, "run_details"}.Sanitize()
	var storedState string
	require.NoError(t, db.QueryRow(ctx, `SELECT "State" FROM `+runsTable+` WHERE "UUID" = $1`, runID).Scan(&storedState))
	require.Equal(t, "SUCCEEDED", storedState)
}

// TestPostgreSQLRotatedCABundleRollsOutAPIServer rotates the PostgreSQL server certificate
// to a new CA, then edits only the ConfigMap named in spec.apiServer.cABundle. The edit alone
// must reconcile the DSPA and roll out API server pods that connect with the new CA.
// The name sorts after TestPostgreSQLPipelineRun, so the pipeline run test sees the original CA.
func (suite *IntegrationTestSuite) TestPostgreSQLRotatedCABundleRollsOutAPIServer() {
	t := suite.T()
	tlsSecretKey, deploymentKey := objectKeyFromEnv(postgreSQLTLSSecretEnv), objectKeyFromEnv(postgreSQLDeploymentEnv)
	if tlsSecretKey == nil || deploymentKey == nil {
		t.Skipf("set %s and %s to rotate the PostgreSQL server certificate", postgreSQLTLSSecretEnv, postgreSQLDeploymentEnv)
	}
	ctx, cancel := context.WithTimeout(suite.Ctx, 10*time.Minute)
	defer cancel()
	k8sClient := suite.Clientmgr.k8sClient

	dspa := suite.postgreSQLDSPA(ctx)
	caBundle := dspa.Spec.APIServer.CABundle
	require.NotNil(t, caBundle, "the DSPA must reference its PostgreSQL CA in spec.apiServer.cABundle")
	generation := dspa.Generation
	apiServerKey := client.ObjectKey{Namespace: dspa.Namespace, Name: "ds-pipeline-" + dspa.Name}
	apiServer := &appsv1.Deployment{}
	require.NoError(t, k8sClient.Get(ctx, apiServerKey, apiServer))
	hashBefore := apiServer.Spec.Template.Annotations[apiServerConfigHashKey]
	require.NotEmpty(t, hashBefore)
	podsBefore := map[types.UID]bool{}
	for _, pod := range suite.apiServerPods(ctx, dspa) {
		podsBefore[pod.UID] = true
	}

	// Serve a certificate from a new CA. The running API server pods don't trust it.
	caPEM, certPEM, keyPEM := newPostgreSQLServerCertificate(t, dspa.Spec.Database.ExternalDB.Host)
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret := &corev1.Secret{}
		if err := k8sClient.Get(ctx, *tlsSecretKey, secret); err != nil {
			return err
		}
		secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey] = certPEM, keyPEM
		return k8sClient.Update(ctx, secret)
	}))
	suite.restartDeployment(ctx, *deploymentKey)

	// Edit only the referenced ConfigMap, which the DSPA doesn't own.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		configMap := &corev1.ConfigMap{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: caBundle.ConfigMapName}, configMap); err != nil {
			return err
		}
		configMap.Data[caBundle.ConfigMapKey] = string(caPEM)
		return k8sClient.Update(ctx, configMap)
	}))

	require.NoError(t, testutil.WaitFor(ctx, 2*time.Minute, PollInterval, func() (bool, error) {
		if err := k8sClient.Get(ctx, apiServerKey, apiServer); err != nil {
			return false, err
		}
		return apiServer.Spec.Template.Annotations[apiServerConfigHashKey] != hashBefore, nil
	}), "editing the CA ConfigMap should update the API server pod template")
	suite.waitForDeploymentRollout(ctx, apiServerKey)
	require.NoError(t, testutil.WaitFor(ctx, DeployTimeout, PollInterval, func() (bool, error) {
		pods := suite.apiServerPods(ctx, dspa)
		if len(pods) == 0 {
			return false, nil
		}
		for _, pod := range pods {
			if podsBefore[pod.UID] || !isPodReady(&pod) {
				return false, nil
			}
		}
		return true, nil
	}), "replacement API server pods should become Ready")

	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
	require.Equal(t, generation, dspa.Generation, "the DSPA spec should not change")
	mounted := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: trustedCAConfigMapName + "-" + dspa.Name}, mounted))
	require.True(t, slices.ContainsFunc(mapValues(mounted.Data), func(bundle string) bool {
		return strings.Contains(bundle, strings.TrimSpace(string(caPEM)))
	}), "the mounted CA bundle should contain the new CA")

	// The suite's port-forward targeted a replaced pod. Writing through the API server
	// proves the new pods reach PostgreSQL with sslmode=verify-full and the new CA.
	suite.restartAPIServerPortForward(ctx)
	name := fmt.Sprintf("postgresql-ca-rotation-%d", time.Now().UnixNano())
	experimentID := suite.createPostgreSQLExperiment(ctx, name)
	db := suite.connectPostgreSQL(ctx, dspa)
	experimentsTable := pgx.Identifier{dspa.Spec.Database.ExternalDB.Schema, "experiments"}.Sanitize()
	var storedName string
	require.NoError(t, db.QueryRow(ctx, `SELECT "Name" FROM `+experimentsTable+` WHERE "UUID" = $1`, experimentID).Scan(&storedName))
	require.Equal(t, name, storedName)
}

// postgreSQLDSPA returns the DSPA under test and skips the test unless it uses PostgreSQL.
func (suite *IntegrationTestSuite) postgreSQLDSPA(ctx context.Context) *dspav1.DataSciencePipelinesApplication {
	t := suite.T()
	dspa := &dspav1.DataSciencePipelinesApplication{}
	require.NoError(t, suite.Clientmgr.k8sClient.Get(ctx, types.NamespacedName{
		Name: suite.DSPA.Name, Namespace: suite.DSPANamespace,
	}, dspa))
	if dspa.Spec.Database == nil || dspa.Spec.Database.ExternalDB == nil ||
		dspa.Spec.Database.ExternalDB.Engine != dspav1.DatabaseEnginePostgreSQL {
		t.Skip("the DSPA under test does not use PostgreSQL")
	}
	return dspa
}

// connectPostgreSQL connects as the DSPA's database role with sslmode=verify-full, trusting
// the CA bundle the DSPA references. It port-forwards to an in-cluster Service host.
func (suite *IntegrationTestSuite) connectPostgreSQL(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) *pgx.Conn {
	t := suite.T()
	k8sClient := suite.Clientmgr.k8sClient
	postgres := dspa.Spec.Database.ExternalDB
	require.NotNil(t, postgres.PasswordSecret)
	secret := &corev1.Secret{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: postgres.PasswordSecret.Name}, secret))
	port := postgres.Port
	if port == "" {
		port = "5432"
	}
	dsn := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(postgres.Username, string(secret.Data[postgres.PasswordSecret.Key])),
		Host:     net.JoinHostPort(postgres.Host, port),
		Path:     "/" + postgres.DBName,
		RawQuery: "sslmode=verify-full",
	}
	dbConfig, err := pgx.ParseConfig(dsn.String())
	require.NoError(t, err)
	require.NotNil(t, dbConfig.TLSConfig)
	require.Equal(t, postgres.Host, dbConfig.TLSConfig.ServerName)
	require.Empty(t, dbConfig.Fallbacks, "use one PostgreSQL endpoint with verified TLS")

	if caBundle := dspa.Spec.APIServer.CABundle; caBundle != nil {
		configMap := &corev1.ConfigMap{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: caBundle.ConfigMapName}, configMap))
		roots := x509.NewCertPool()
		require.True(t, roots.AppendCertsFromPEM([]byte(configMap.Data[caBundle.ConfigMapKey])),
			"ConfigMap %s has no PEM certificates under %s", caBundle.ConfigMapName, caBundle.ConfigMapKey)
		dbConfig.TLSConfig.RootCAs = roots
	}

	// Reach a Service host through a port-forward. TLS still verifies the Service hostname.
	if service, namespace, inCluster := serviceFromHost(postgres.Host); inCluster {
		remotePort, err := net.LookupPort("tcp", port)
		require.NoError(t, err)
		forward, err := forwarder.WithForwarders(ctx, []*forwarder.Option{{
			LocalPort: 0, RemotePort: remotePort, ServiceName: service, Namespace: namespace,
		}}, kubeconfig)
		require.NoError(t, err)
		t.Cleanup(forward.Close)
		ports, err := forward.Ready()
		require.NoError(t, err)
		require.NotEmpty(t, ports)
		require.NotEmpty(t, ports[0])
		dbConfig.Host, dbConfig.Port = "127.0.0.1", ports[0][0].Local
	}

	db, err := pgx.ConnectConfig(ctx, dbConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	return db
}

// serviceFromHost returns the Service name and namespace for a <service>.<namespace>.svc[.cluster.local] host.
func serviceFromHost(host string) (string, string, bool) {
	for _, suffix := range []string{".svc.cluster.local", ".svc"} {
		if trimmed, found := strings.CutSuffix(host, suffix); found {
			service, namespace, valid := strings.Cut(trimmed, ".")
			return service, namespace, valid && service != "" && namespace != "" && !strings.Contains(namespace, ".")
		}
	}
	return "", "", false
}

func (suite *IntegrationTestSuite) createPostgreSQLExperiment(ctx context.Context, name string) string {
	t := suite.T()
	var experiment struct {
		ID string `json:"experiment_id"`
	}
	require.NoError(t, suite.requestPostgreSQLSmokeAPI(ctx, http.MethodPost, "/experiments", map[string]string{
		"display_name": name, "namespace": suite.DSPANamespace,
	}, &experiment))
	require.NotEmpty(t, experiment.ID)
	experimentID := experiment.ID
	t.Cleanup(func() {
		if err := suite.requestPostgreSQLSmokeAPI(context.Background(), http.MethodDelete, "/experiments/"+url.PathEscape(experimentID), nil, nil); err != nil {
			t.Logf("failed to delete experiment %s: %v", experimentID, err)
		}
	})
	return experimentID
}

func (suite *IntegrationTestSuite) apiServerPods(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) []corev1.Pod {
	t := suite.T()
	deployment := &appsv1.Deployment{}
	require.NoError(t, suite.Clientmgr.k8sClient.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: "ds-pipeline-" + dspa.Name}, deployment))
	pods := &corev1.PodList{}
	require.NoError(t, suite.Clientmgr.k8sClient.List(ctx, pods, client.InNamespace(dspa.Namespace),
		client.MatchingLabels(deployment.Spec.Selector.MatchLabels)))
	active := make([]corev1.Pod, 0, len(pods.Items))
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil {
			active = append(active, pod)
		}
	}
	return active
}

func isPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// restartDeployment changes the pod template, like kubectl rollout restart, and waits for the rollout.
func (suite *IntegrationTestSuite) restartDeployment(ctx context.Context, key client.ObjectKey) {
	t := suite.T()
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deployment := &appsv1.Deployment{}
		if err := suite.Clientmgr.k8sClient.Get(ctx, key, deployment); err != nil {
			return err
		}
		if deployment.Spec.Template.Annotations == nil {
			deployment.Spec.Template.Annotations = map[string]string{}
		}
		deployment.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = time.Now().Format(time.RFC3339Nano)
		return suite.Clientmgr.k8sClient.Update(ctx, deployment)
	}))
	suite.waitForDeploymentRollout(ctx, key)
}

// waitForDeploymentRollout waits until every replica runs the current pod template and is available.
func (suite *IntegrationTestSuite) waitForDeploymentRollout(ctx context.Context, key client.ObjectKey) {
	t := suite.T()
	require.NoError(t, testutil.WaitFor(ctx, DeployTimeout, PollInterval, func() (bool, error) {
		deployment := &appsv1.Deployment{}
		if err := suite.Clientmgr.k8sClient.Get(ctx, key, deployment); err != nil {
			return false, err
		}
		replicas := int32(1)
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
		status := deployment.Status
		return status.ObservedGeneration >= deployment.Generation && status.UpdatedReplicas == replicas &&
			status.Replicas == replicas && status.AvailableReplicas == replicas, nil
	}), "deployment %s should finish rolling out", key)
}

// restartAPIServerPortForward reconnects the suite's API server port-forward after the pod it targeted was replaced.
// The new forward is tied to the suite context, so it outlives the calling test like the original one.
func (suite *IntegrationTestSuite) restartAPIServerPortForward(ctx context.Context) {
	if endpointType != "service" {
		return
	}
	t := suite.T()
	if forwarderResult != nil {
		forwarderResult.Close()
	}
	options := []*forwarder.Option{{
		LocalPort:   PortforwardLocalPort,
		RemotePort:  APIServerPort,
		ServiceName: fmt.Sprintf("ds-pipeline-%s", suite.DSPA.Name),
		Namespace:   suite.DSPANamespace,
	}}
	// The closed forward can hold the local port briefly.
	require.NoError(t, testutil.WaitFor(ctx, time.Minute, PollInterval, func() (bool, error) {
		result, err := forwarder.WithForwarders(suite.Ctx, options, kubeconfig)
		if err != nil {
			return false, nil
		}
		if _, err := result.Ready(); err != nil {
			result.Close()
			return false, nil
		}
		forwarderResult = result
		return true, nil
	}))
}

// newPostgreSQLServerCertificate returns a new CA and a server certificate it signed for host.
func newPostgreSQLServerCertificate(t require.TestingT, host string) (caPEM, certPEM, keyPEM []byte) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "DSPO PostgreSQL rotated test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	dnsNames := []string{host}
	if service, namespace, inCluster := serviceFromHost(host); inCluster {
		dnsNames = append(dnsNames, service+"."+namespace+".svc", service+"."+namespace, service)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     dnsNames,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCert, &serverKey.PublicKey, caKey)
	require.NoError(t, err)
	serverKeyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: serverKeyDER})
}

// objectKeyFromEnv parses a namespace/name environment variable, returning nil when unset.
func objectKeyFromEnv(name string) *client.ObjectKey {
	namespace, objectName, valid := strings.Cut(os.Getenv(name), "/")
	if !valid || namespace == "" || objectName == "" {
		return nil
	}
	return &client.ObjectKey{Namespace: namespace, Name: objectName}
}

func mapValues(data map[string]string) []string {
	values := make([]string, 0, len(data))
	for _, value := range data {
		values = append(values, value)
	}
	return values
}

func (suite *IntegrationTestSuite) requestPostgreSQLSmokeAPI(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, APIServerURL+"/apis/v2beta1"+path, body)
	if err != nil {
		return err
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := suite.Clientmgr.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("%s %s returned HTTP %d: %s", method, path, response.StatusCode, message)
	}
	responseData, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPResponseBytes+1))
	if err != nil {
		return err
	}
	if len(responseData) > maxHTTPResponseBytes {
		return fmt.Errorf("%s %s response exceeds %d bytes", method, path, maxHTTPResponseBytes)
	}
	if output == nil {
		return nil
	}
	return json.Unmarshal(responseData, output)
}
