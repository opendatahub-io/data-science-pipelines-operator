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
	"strings"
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
			// Exercise CRD validation and defaults, then render the components
			// directly so the expected manifests do not race the manager.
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

func apiServerContainer(deployment *appsv1.Deployment) *corev1.Container {
	for i := range deployment.Spec.Template.Spec.Containers {
		if deployment.Spec.Template.Spec.Containers[i].Name == "ds-pipeline-api-server" {
			return &deployment.Spec.Template.Spec.Containers[i]
		}
	}
	return nil
}

func hasEnv(container *corev1.Container, name, value string) bool {
	return container != nil && slices.ContainsFunc(container.Env, func(env corev1.EnvVar) bool {
		return env.Name == name && env.Value == value
	})
}

// waitForStableResourceVersions waits until none of the objects change for the given period,
// leaving each object refreshed to its latest state.
func waitForStableResourceVersions(t *testing.T, period time.Duration, objects ...client.Object) {
	t.Helper()
	versions := func() []string {
		current := make([]string, 0, len(objects))
		for _, object := range objects {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
				return nil
			}
			current = append(current, object.GetResourceVersion())
		}
		return current
	}
	last, stableSince := versions(), time.Now()
	require.Eventually(t, func() bool {
		current := versions()
		if current == nil || !slices.Equal(current, last) {
			last, stableSince = current, time.Now()
			return false
		}
		return time.Since(stableSince) >= period
	}, 30*time.Second, 200*time.Millisecond, "objects should stop changing once reconciliation settles")
}

func (s *ControllerSuite) TestMySQLToPostgreSQLRollsOutAPIServer() {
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
	dspa.Spec.APIServer.CABundle = &dspav1.CABundle{ConfigMapName: "postgresql-custom-ca-bundle", ConfigMapKey: "postgres-ca.crt"}
	dspa.Spec.ObjectStorage.Minio.Deploy = true
	dspa.Spec.ObjectStorage.Minio.PVCSize = resource.MustParse("1Gi")
	postgreSQLCA, err := os.ReadFile("testdata/tls/ca-bundle.crt")
	require.NoError(t, err)
	postgreSQLCAConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "switched-postgresql-ca", Namespace: dspa.Namespace},
		Data:       map[string]string{"ca.crt": string(postgreSQLCA)},
	}
	require.NoError(t, k8sClient.Create(ctx, postgreSQLCAConfigMap))
	t.Cleanup(func() { assert.NoError(t, k8sClient.Delete(ctx, postgreSQLCAConfigMap)) })
	require.NoError(t, k8sClient.Create(ctx, dspa))
	t.Cleanup(func() { assert.NoError(t, k8sClient.Delete(ctx, dspa)) })

	key := client.ObjectKeyFromObject(dspa)
	deploymentKey := client.ObjectKey{Namespace: dspa.Namespace, Name: apiServerDefaultResourceNamePrefix + dspa.Name}
	before := &appsv1.Deployment{}
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, deploymentKey, before) == nil &&
			hasEnv(apiServerContainer(before), "DBCONFIG_MYSQLCONFIG_PORT", "3306")
	}, 10*time.Second, 100*time.Millisecond, "API server should start with the default MySQL port")

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, key, dspa); err != nil {
			return err
		}
		dspa.Spec.Database.ExternalDB.Engine = dspav1.DatabaseEnginePostgreSQL
		dspa.Spec.Database.ExternalDB.Port = ""
		dspa.Spec.APIServer.CABundle = &dspav1.CABundle{ConfigMapName: postgreSQLCAConfigMap.Name, ConfigMapKey: "ca.crt"}
		return k8sClient.Update(ctx, dspa)
	}))

	after := &appsv1.Deployment{}
	require.Eventually(t, func() bool {
		if err := k8sClient.Get(ctx, deploymentKey, after); err != nil {
			return false
		}
		container := apiServerContainer(after)
		return hasEnv(container, "DBDRIVERNAME", "pgx") &&
			hasEnv(container, "DBCONFIG_POSTGRESQLCONFIG_PORT", "5432") &&
			!hasEnv(container, "DBCONFIG_MYSQLCONFIG_PORT", "3306")
	}, 10*time.Second, 100*time.Millisecond, "API server should roll out with PostgreSQL settings")
	assert.Equal(t, before.UID, after.UID)
	assert.NotEqual(t, before.Spec.Template.Annotations["configHash"], after.Spec.Template.Annotations["configHash"])

	bundle := &corev1.ConfigMap{}
	bundleKey := client.ObjectKey{Namespace: dspa.Namespace, Name: config.CustomDSPTrustedCAConfigMapNamePrefix + "-" + dspa.Name}
	require.NoError(t, k8sClient.Get(ctx, bundleKey, bundle))
	assert.Contains(t, bundle.Data[config.CustomDSPTrustedCAConfigMapKey], strings.TrimSpace(string(postgreSQLCA)))
}

// An edit to the ConfigMap named in spec.apiServer.cABundle, which the DSPA does not own,
// must reconcile the DSPA on its own and roll the API server to load the new PostgreSQL CA.
func (s *ControllerSuite) TestPostgreSQLCABundleEditRollsOutAPIServer() {
	setup()
	t := s.T()
	const fixture = "testdata/postgresql/postgresql-custom-ca/"
	viper.SetConfigFile(fixture + "config.yaml")
	require.NoError(t, viper.ReadInConfig())
	// Rule out the periodic requeue so only the ConfigMap watch can pick up the edit.
	viper.Set(config.RequeueTimeConfigName, time.Hour)
	t.Cleanup(func() { viper.Set(config.RequeueTimeConfigName, config.DefaultRequeueTime) })
	credentials := fixture + "deploy/00_credentials.yaml"
	util.DeployResource(uc, credentials, t)
	t.Cleanup(func() { util.DeleteResource(uc, credentials, t) })

	initialCA, err := os.ReadFile("testdata/tls/dummy-ca-bundle.crt")
	require.NoError(t, err)
	rotatedCA, err := os.ReadFile("testdata/tls/ca-bundle.crt")
	require.NoError(t, err)
	caConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "edited-postgresql-ca", Namespace: uc.Ns},
		Data:       map[string]string{"ca.crt": string(initialCA)},
	}
	require.NoError(t, k8sClient.Create(ctx, caConfigMap))
	t.Cleanup(func() { assert.NoError(t, k8sClient.Delete(ctx, caConfigMap)) })

	manifest, err := os.ReadFile(fixture + "dspa.yaml")
	require.NoError(t, err)
	dspa := &dspav1.DataSciencePipelinesApplication{}
	require.NoError(t, yaml.UnmarshalStrict(manifest, dspa))
	dspa.Name = "postgresql-ca-edit"
	dspa.Namespace = uc.Ns
	dspa.Spec.APIServer.CABundle = &dspav1.CABundle{ConfigMapName: caConfigMap.Name, ConfigMapKey: "ca.crt"}
	require.NoError(t, k8sClient.Create(ctx, dspa))
	t.Cleanup(func() { assert.NoError(t, k8sClient.Delete(ctx, dspa)) })

	key := client.ObjectKeyFromObject(dspa)
	deploymentKey := client.ObjectKey{Namespace: dspa.Namespace, Name: apiServerDefaultResourceNamePrefix + dspa.Name}
	bundleKey := client.ObjectKey{Namespace: dspa.Namespace, Name: config.CustomDSPTrustedCAConfigMapNamePrefix + "-" + dspa.Name}
	before := &appsv1.Deployment{}
	bundle := &corev1.ConfigMap{}
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, deploymentKey, before) == nil &&
			hasEnv(apiServerContainer(before), "DBDRIVERNAME", "pgx") &&
			k8sClient.Get(ctx, bundleKey, bundle) == nil &&
			strings.Contains(bundle.Data[dspa.Spec.APIServer.CABundleFileName], strings.TrimSpace(string(initialCA)))
	}, 10*time.Second, 100*time.Millisecond, "PostgreSQL API server should deploy with the initial CA")
	// PostgreSQL no longer stops at the API server: the other pipeline components deploy too.
	for _, prefix := range []string{
		persistenceAgentDefaultResourceNamePrefix,
		scheduledWorkflowDefaultResourceNamePrefix,
		workflowControllerDefaultResourceNamePrefix,
	} {
		componentKey := client.ObjectKey{Namespace: dspa.Namespace, Name: prefix + dspa.Name}
		require.Eventually(t, func() bool {
			return k8sClient.Get(ctx, componentKey, &appsv1.Deployment{}) == nil
		}, 10*time.Second, 100*time.Millisecond, "PostgreSQL DSPA should deploy %s", componentKey.Name)
	}
	// Let reconciles queued by the initial create settle, so none of them can pick up the edit.
	waitForStableResourceVersions(t, 3*time.Second, dspa, before)
	generation := dspa.Generation
	hashBefore := before.Spec.Template.Annotations["configHash"]
	require.NotEmpty(t, hashBefore)

	// Changing only the ConfigMap's metadata leaves the CA unchanged, so it must not roll out the API server.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(caConfigMap), caConfigMap); err != nil {
			return err
		}
		caConfigMap.Labels = map[string]string{"test-metadata-only-edit": "true"}
		return k8sClient.Update(ctx, caConfigMap)
	}))
	waitForStableResourceVersions(t, 3*time.Second, dspa, before)
	require.Equal(t, hashBefore, before.Spec.Template.Annotations["configHash"],
		"a metadata-only ConfigMap edit should not roll out the API server")

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(caConfigMap), caConfigMap); err != nil {
			return err
		}
		caConfigMap.Data["ca.crt"] = string(rotatedCA)
		return k8sClient.Update(ctx, caConfigMap)
	}))

	after := &appsv1.Deployment{}
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, deploymentKey, after) == nil &&
			after.Spec.Template.Annotations["configHash"] != hashBefore
	}, 15*time.Second, 100*time.Millisecond, "editing only the CA ConfigMap should roll out the API server")
	require.NoError(t, k8sClient.Get(ctx, bundleKey, bundle))
	mounted := bundle.Data[dspa.Spec.APIServer.CABundleFileName]
	assert.Contains(t, mounted, strings.TrimSpace(string(rotatedCA)))
	assert.NotContains(t, mounted, strings.TrimSpace(string(initialCA)))
	require.NoError(t, k8sClient.Get(ctx, key, dspa))
	assert.Equal(t, generation, dspa.Generation, "the DSPA spec should not change")
}
