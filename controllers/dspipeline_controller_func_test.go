//go:build test_all || test_functional
// +build test_all test_functional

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

package controllers

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	mfc "github.com/manifestival/controller-runtime-client"
	mf "github.com/manifestival/manifestival"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	util "github.com/opendatahub-io/data-science-pipelines-operator/controllers/testutil"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

var uc = util.UtilContext{}

func setup() {
	client := mfc.NewClient(k8sClient)
	opts := mf.UseClient(client)
	uc = util.UtilContext{
		Ctx:    ctx,
		Ns:     WorkingNamespace,
		Opts:   opts,
		Client: k8sClient,
	}
}

func (s *ControllerSuite) TestDSPipelineController() {
	setup()

	testcases := util.GenerateDeclarativeTestCases(s.T(), util.CasesDir)

	for caseCount, tc := range testcases {
		// We assign local copies of all looping variables, as they are mutating
		// we want the correct variables captured in each `It` closure, we do this
		// by creating local variables
		testcase := tc
		description := testcase.Description
		paths := testcase.Deploy
		s.T().Run(fmt.Sprintf("Case %d: %s", caseCount, description), func(t *testing.T) {
			t.Run(fmt.Sprintf("[case %x] Should successfully deploy the Custom Resource (and additional resources)", caseCount), func(t *testing.T) {
				viper.New()
				viper.SetConfigFile(testcase.Config)
				err := viper.ReadInConfig()
				assert.NoError(t, err)
				for _, path := range paths {
					util.DeployResource(uc, path, t)
				}
			})

			t.Run(fmt.Sprintf("[case %x] Should create expected resources", caseCount), func(t *testing.T) {
				for _, resourcesCreated := range testcase.Expected.Created {
					util.CompareResources(uc, resourcesCreated, t)
				}
			})

			t.Run(fmt.Sprintf("[case %x] Should expect NOT to create some resources", caseCount), func(t *testing.T) {
				for _, resourcesNotCreated := range testcase.Expected.NotCreated {
					util.ResourceDoesNotExists(uc, resourcesNotCreated, t)
				}
			})

			t.Run(fmt.Sprintf("[case %x] Should successfully delete the Custom Resource (and additional resources)", caseCount), func(t *testing.T) {
				for _, path := range testcase.Deploy {
					p := path
					util.DeleteResource(uc, p, t)
				}
			})
		})
	}
}

func (s *ControllerSuite) TestExternalMySQLPortAdmission() {
	t := s.T()
	fixture, err := os.ReadFile("testdata/postgresql/postgresql-defaults/dspa.yaml")
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		engine string
		port   *string
	}{
		{name: "legacy MySQL with empty port", port: new("")},
		{name: "explicit MySQL with omitted port", engine: "mysql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dspa := &unstructured.Unstructured{}
			require.NoError(t, yaml.Unmarshal(fixture, &dspa.Object))
			dspa.SetNamespace(WorkingNamespace)
			if tc.engine == "" {
				unstructured.RemoveNestedField(dspa.Object, "spec", "database", "externalDB", "engine")
			} else {
				require.NoError(t, unstructured.SetNestedField(dspa.Object, tc.engine, "spec", "database", "externalDB", "engine"))
			}
			if tc.port != nil {
				require.NoError(t, unstructured.SetNestedField(dspa.Object, *tc.port, "spec", "database", "externalDB", "port"))
			}
			require.NoError(t, k8sClient.Create(ctx, dspa, client.DryRunAll))
		})
	}
}

func (s *ControllerSuite) TestPostgreSQLDeclarative() {
	setup()

	reconciler := &DSPAReconciler{
		Client:        k8sClient,
		Log:           ctrl.Log.WithName("postgresql-declarative"),
		Scheme:        k8sClient.Scheme(),
		TemplatesPath: "../config/internal/",
	}

	for _, tc := range util.GenerateDeclarativeTestCases(s.T(), "./testdata/postgresql") {
		s.T().Run(filepath.Base(filepath.Dir(tc.Config)), func(t *testing.T) {
			t.Setenv("SSL_CERT_FILE", "testdata/tls/ca-bundle.crt")
			viper.SetConfigFile(tc.Config)
			require.NoError(t, viper.ReadInConfig())
			for _, path := range tc.Deploy {
				util.DeployResource(uc, path, t)
				t.Cleanup(func() { util.DeleteResource(uc, path, t) })
			}

			manifest, err := os.ReadFile(filepath.Join(filepath.Dir(tc.Config), "dspa.yaml"))
			require.NoError(t, err)
			dspa := &dspav1.DataSciencePipelinesApplication{}
			require.NoError(t, yaml.UnmarshalStrict(manifest, dspa))
			dspa.Namespace = uc.Ns
			typeMeta := dspa.TypeMeta
			// Exercise CRD validation and defaults without handing the DSPA to
			// the manager, which still gates PostgreSQL workload deployment.
			require.NoError(t, k8sClient.Create(ctx, dspa, client.DryRunAll))
			// The typed client clears type metadata, which owner references need.
			dspa.TypeMeta = typeMeta

			params := &DSPAParams{}
			require.NoError(t, params.ExtractParams(ctx, dspa, k8sClient, reconciler.Log))
			require.NoError(t, reconciler.ReconcileDatabase(ctx, dspa, params))
			require.NoError(t, reconciler.ReconcileAPIServer(ctx, dspa, params))

			for _, path := range tc.Expected.Created {
				util.CompareResources(uc, path, t)
			}
			for _, path := range tc.Expected.NotCreated {
				util.ResourceDoesNotExists(uc, path, t)
			}
		})
	}
}

func (s *ControllerSuite) TestMySQLToPostgreSQLKeepsAPIServerDeployment() {
	setup()
	t := s.T()
	const fixture = "testdata/postgresql/postgresql-defaults/"
	viper.SetConfigFile(fixture + "config.yaml")
	require.NoError(t, viper.ReadInConfig())
	credentials := fixture + "deploy/00_credentials.yaml"
	util.DeployResource(uc, credentials, t)
	t.Cleanup(func() { util.DeleteResource(uc, credentials, t) })
	caFixture := "testdata/postgresql/postgresql-custom-ca/deploy/01_ca.yaml"
	util.DeployResource(uc, caFixture, t)
	t.Cleanup(func() { util.DeleteResource(uc, caFixture, t) })

	manifest, err := os.ReadFile(fixture + "dspa.yaml")
	require.NoError(t, err)
	dspa := &dspav1.DataSciencePipelinesApplication{}
	require.NoError(t, yaml.UnmarshalStrict(manifest, dspa))
	dspa.Name = "mysql-to-postgresql"
	dspa.Namespace = uc.Ns
	dspa.Spec.Database.ExternalDB.Engine = dspav1.DatabaseEngineMySQL
	currentCA := &dspav1.CABundle{ConfigMapName: "postgresql-custom-ca-bundle", ConfigMapKey: "postgres-ca.crt"}
	dspa.Spec.APIServer.CABundle = currentCA
	dspa.Spec.ObjectStorage.Minio.Deploy = true
	dspa.Spec.ObjectStorage.Minio.PVCSize = resource.MustParse("1Gi")
	rotatedCA, err := os.ReadFile("testdata/tls/ca-bundle.crt")
	require.NoError(t, err)
	pendingCA := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-postgresql-ca", Namespace: dspa.Namespace},
		Data:       map[string]string{"ca.crt": string(rotatedCA)},
	}
	require.NoError(t, k8sClient.Create(ctx, pendingCA))
	t.Cleanup(func() { assert.NoError(t, k8sClient.Delete(ctx, pendingCA)) })
	pendingCredentials := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-minio-credentials", Namespace: dspa.Namespace},
		Data:       map[string][]byte{"access": []byte("new-test-access"), "secret": []byte("new-test-secret")},
	}
	require.NoError(t, k8sClient.Create(ctx, pendingCredentials))
	t.Cleanup(func() { assert.NoError(t, k8sClient.Delete(ctx, pendingCredentials)) })
	require.NoError(t, k8sClient.Create(ctx, dspa))
	t.Cleanup(func() { assert.NoError(t, k8sClient.Delete(ctx, dspa)) })

	key := client.ObjectKeyFromObject(dspa)
	deploymentKey := client.ObjectKey{Namespace: dspa.Namespace, Name: apiServerDefaultResourceNamePrefix + dspa.Name}
	before := &appsv1.Deployment{}
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, deploymentKey, before) == nil &&
			k8sClient.Get(ctx, key, dspa) == nil && dspa.Status.APIServerCABundleSource ==
			"false:"+currentCA.ConfigMapName+"/"+currentCA.ConfigMapKey
	}, 10*time.Second, 100*time.Millisecond)
	assert.True(t, slices.ContainsFunc(before.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
		return c.Name == "ds-pipeline-api-server" && slices.Contains(c.Env, corev1.EnvVar{Name: "DBCONFIG_MYSQLCONFIG_PORT", Value: "3306"})
	}), "API server should use the default MySQL port")
	bundleKey := client.ObjectKey{Namespace: dspa.Namespace, Name: config.CustomDSPTrustedCAConfigMapNamePrefix + "-" + dspa.Name}
	bundleBefore := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, bundleKey, bundleBefore))
	minioKey := client.ObjectKey{Namespace: dspa.Namespace, Name: config.MinioHostPrefix + "-" + dspa.Name}
	minioBefore := &appsv1.Deployment{}
	require.NoError(t, k8sClient.Get(ctx, minioKey, minioBefore))

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, key, dspa); err != nil {
			return err
		}
		dspa.Spec.Database.ExternalDB.Engine = dspav1.DatabaseEnginePostgreSQL
		dspa.Spec.Database.ExternalDB.Port = "5432"
		dspa.Spec.APIServer.CABundle = &dspav1.CABundle{ConfigMapName: pendingCA.Name, ConfigMapKey: "ca.crt"}
		dspa.Spec.APIServer.CABundleFileName = "new-postgresql-ca.crt"
		dspa.Spec.ObjectStorage.Minio.S3CredentialSecret = &dspav1.S3CredentialSecret{
			SecretName: pendingCredentials.Name, AccessKey: "access", SecretKey: "secret",
		}
		return k8sClient.Update(ctx, dspa)
	}))
	require.Eventually(t, func() bool {
		if err := k8sClient.Get(ctx, key, dspa); err != nil {
			return false
		}
		ready := meta.FindStatusCondition(dspa.Status.Conditions, config.APIServerReady)
		return ready != nil && ready.Status == metav1.ConditionFalse &&
			ready.Message == postgreSQLWorkloadsGatedMsg
	}, 10*time.Second, 100*time.Millisecond)

	after := &appsv1.Deployment{}
	require.NoError(t, k8sClient.Get(ctx, deploymentKey, after))
	require.Equal(t, before.UID, after.UID)
	require.Equal(t, before.Spec, after.Spec)
	minioAfter := &appsv1.Deployment{}
	require.NoError(t, k8sClient.Get(ctx, minioKey, minioAfter))
	require.Equal(t, minioBefore.UID, minioAfter.UID)
	require.Equal(t, minioBefore.Spec, minioAfter.Spec)
	bundleAfter := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, bundleKey, bundleAfter))
	require.Equal(t, bundleBefore.Data, bundleAfter.Data)
	// An edit to the mounted ConfigMap must not redirect the source used for refresh.
	bundleAfter.Annotations = map[string]string{
		"datasciencepipelinesapplications.opendatahub.io/ca-bundle-source": "false:untracked-ca/ca.crt",
	}
	require.NoError(t, k8sClient.Update(ctx, bundleAfter))

	// Rotate the original CA while PostgreSQL uses a different source and filename.
	source := &corev1.ConfigMap{}
	sourceKey := client.ObjectKey{Namespace: dspa.Namespace, Name: currentCA.ConfigMapName}
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, sourceKey, source); err != nil {
			return err
		}
		source.Data[currentCA.ConfigMapKey] = string(rotatedCA)
		return k8sClient.Update(ctx, source)
	}))
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, key, dspa); err != nil {
			return err
		}
		dspa.Annotations["test-ca-rotated"] = "true"
		return k8sClient.Update(ctx, dspa)
	}))
	require.Eventually(t, func() bool {
		if err := k8sClient.Get(ctx, bundleKey, bundleAfter); err != nil {
			return false
		}
		priorKey := config.CustomDSPTrustedCAConfigMapKey
		return len(bundleAfter.Data) == 1 && bundleAfter.Data[priorKey] != "" &&
			bundleAfter.Data[priorKey] != bundleBefore.Data[priorKey]
	}, 10*time.Second, 100*time.Millisecond)
	require.NoError(t, k8sClient.Get(ctx, deploymentKey, after))
	require.Equal(t, before.Spec, after.Spec)
}

func (s *ControllerSuite) TestNetworkPoliciesAreNotRewritten() {
	t := s.T()
	reconciler := &DSPAReconciler{
		Client:        k8sClient,
		Log:           ctrl.Log.WithName("network-policies"),
		Scheme:        k8sClient.Scheme(),
		TemplatesPath: "../config/internal/",
	}
	// The DSPA is not created, so the manager does not reconcile it as well.
	dspa := &dspav1.DataSciencePipelinesApplication{
		TypeMeta:   metav1.TypeMeta{APIVersion: dspav1.GroupVersion.String(), Kind: "DataSciencePipelinesApplication"},
		ObjectMeta: metav1.ObjectMeta{Name: "policies", Namespace: WorkingNamespace, UID: "policies"},
	}
	params := &DSPAParams{
		Name:                         dspa.Name,
		Namespace:                    dspa.Namespace,
		APIServerDefaultResourceName: "ds-pipeline-" + dspa.Name,
		DSPONamespace:                WorkingNamespace,
	}

	for policyName, template := range map[string]string{
		"mariadb-" + dspa.Name: "mariadb/default/networkpolicy.yaml.tmpl",
		"minio-" + dspa.Name:   "minio/default/networkpolicy.yaml.tmpl",
	} {
		t.Run(policyName, func(t *testing.T) {
			policy := &networkingv1.NetworkPolicy{}
			for range 3 {
				require.NoError(t, reconciler.Apply(dspa, params, template))
			}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: WorkingNamespace, Name: policyName}, policy))
			t.Cleanup(func() { require.NoError(t, k8sClient.Delete(ctx, policy)) })
			require.Equal(t, int64(1), policy.Generation)
			require.Contains(t, policy.Spec.PolicyTypes, networkingv1.PolicyTypeEgress)
			require.Empty(t, policy.Spec.Egress)
		})
	}
}
