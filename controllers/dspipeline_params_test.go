//go:build test_all || test_unit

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
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/testutil"
	mlflowv1 "github.com/opendatahub-io/mlflow-operator/api/v1"
	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type Client struct {
	Clientset kubernetes.Interface
}

type noKindMatchReader struct{}

func (noKindMatchReader) Get(
	context.Context,
	client.ObjectKey,
	client.Object,
	...client.GetOption,
) error {
	return &apimeta.NoKindMatchError{
		GroupKind:        schema.GroupKind{Group: "mlflow.opendatahub.io", Kind: "MLflow"},
		SearchedVersions: []string{"v1"},
	}
}

func (noKindMatchReader) List(
	context.Context,
	client.ObjectList,
	...client.ListOption,
) error {
	return nil
}

func TestExtractParams_WithEmptyDSPA(t *testing.T) {
	dspa := testutil.CreateEmptyDSPA()
	ctx, params, reconciler := CreateNewTestObjects()
	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	assert.Nil(t, err)
}

func TestRefreshGatedCABundleWithoutRecordedSource(t *testing.T) {
	ctx, _, reconciler := CreateNewTestObjects()
	dspa := testutil.CreateEmptyDSPA()
	dspa.UID = "test-dspa"
	bundle := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.CustomDSPTrustedCAConfigMapNamePrefix + "-" + dspa.Name,
			Namespace: dspa.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(dspa, dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication")),
			},
		},
		Data: map[string]string{config.CustomDSPTrustedCAConfigMapKey: "existing bundle"},
	}
	require.NoError(t, reconciler.Create(ctx, bundle))
	require.ErrorContains(t, refreshGatedCABundle(ctx, reconciler.Client, dspa), "no CA source was recorded")
	stored := &corev1.ConfigMap{}
	require.NoError(t, reconciler.Get(ctx, client.ObjectKeyFromObject(bundle), stored))
	assert.Equal(t, bundle.Data, stored.Data)
}

func TestExtractParams_CABundle(t *testing.T) {

	ctx, _, client := CreateNewTestObjects()

	tt := []struct {
		msg                         string
		dsp                         *dspav1.DataSciencePipelinesApplication
		CustomCABundleRootMountPath string
		CustomSSLCertDir            *string
		PiplinesCABundleMountPath   string
		SSLCertFileEnv              string
		APICustomPemCerts           [][]byte
		CustomCABundle              *dspav1.CABundle
		ConfigMapPreReq             []*v1.ConfigMap
		errorMsg                    string
	}{
		{
			msg:                         "no bundle provided",
			dsp:                         testutil.CreateEmptyDSPA(),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            nil,
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           nil,
			CustomCABundle:              nil,
		},
		{
			msg:                         "user bundle provided, but no configmap",
			dsp:                         testutil.CreateDSPAWithAPIServerCABundle("testcakey", "testcaname"),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            nil,
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           nil,
			CustomCABundle:              nil,
			ConfigMapPreReq:             []*v1.ConfigMap{},
			errorMsg:                    "configmaps \"testcaname\" not found",
		},
		{
			msg:                         "user bundle provided",
			dsp:                         testutil.CreateDSPAWithAPIServerCABundle("testcakey", "testcaname"),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            strPtr("/dsp-custom-certs:/etc/ssl/certs:/etc/pki/tls/certs"),
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           [][]byte{[]byte("bundle-contents")},
			CustomCABundle:              &dspav1.CABundle{ConfigMapKey: "dsp-ca.crt", ConfigMapName: "dsp-trusted-ca-testdspa"},
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "testcaname", Namespace: "testnamespace"},
					Data:       map[string]string{"testcakey": "bundle-contents"},
				},
			},
		},
		{
			msg:                         "odh-trusted-ca bundle provided",
			dsp:                         testutil.CreateEmptyDSPA(),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            strPtr("/dsp-custom-certs:/etc/ssl/certs:/etc/pki/tls/certs"),
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           [][]byte{[]byte("odh-bundle-contents")},
			CustomCABundle:              &dspav1.CABundle{ConfigMapKey: "dsp-ca.crt", ConfigMapName: "dsp-trusted-ca-testdspa"},
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "odh-trusted-ca-bundle", Namespace: "testnamespace"},
					Data:       map[string]string{"testcakey": "odh-bundle-contents"},
				},
			},
		},
		{
			msg:                         "some empty values in odh-trusted-ca bundle provided",
			dsp:                         testutil.CreateEmptyDSPA(),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            strPtr("/dsp-custom-certs:/etc/ssl/certs:/etc/pki/tls/certs"),
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           [][]byte{[]byte("odh-bundle-contents-2")},
			CustomCABundle:              &dspav1.CABundle{ConfigMapKey: "dsp-ca.crt", ConfigMapName: "dsp-trusted-ca-testdspa"},
			SSLCertFileEnv:              filepath.Join(t.TempDir(), "missing-system-ca.crt"),
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "odh-trusted-ca-bundle", Namespace: "testnamespace"},
					Data:       map[string]string{"ca-bundle.crt": "", "odh-ca-bundle.crt": "odh-bundle-contents-2"},
				},
			},
		},
		{
			msg:                         "some empty values in odh-trusted-ca bundle provided",
			dsp:                         testutil.CreateEmptyDSPA(),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            nil,
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           nil,
			CustomCABundle:              nil,
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "odh-trusted-ca-bundle", Namespace: "testnamespace"},
					Data:       map[string]string{"ca-bundle.crt": "", "odh-ca-bundle.crt": ""},
				},
			},
		},
		{
			msg:                         "both user and odh-trusted-ca bundle provided",
			dsp:                         testutil.CreateDSPAWithAPIServerCABundle("testcakey", "testcaname"),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            strPtr("/dsp-custom-certs:/etc/ssl/certs:/etc/pki/tls/certs"),
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           [][]byte{[]byte("bundle-contents"), []byte("odh-bundle-contents")},
			CustomCABundle:              &dspav1.CABundle{ConfigMapKey: "dsp-ca.crt", ConfigMapName: "dsp-trusted-ca-testdspa"},
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "odh-trusted-ca-bundle", Namespace: "testnamespace"},
					Data:       map[string]string{"testcakey": "odh-bundle-contents"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "testcaname", Namespace: "testnamespace"},
					Data:       map[string]string{"testcakey": "bundle-contents"},
				},
			},
		},
		{
			msg:                         "both user and odh-trusted-ca bundle provided with non empty SSL_CERT_FILE",
			dsp:                         testutil.CreateDSPAWithAPIServerCABundle("testcakey", "testcaname"),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            strPtr("/dsp-custom-certs:/etc/ssl/certs:/etc/pki/tls/certs"),
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           [][]byte{[]byte("bundle-contents"), []byte("dummycontent"), []byte("odh-bundle-contents")},
			CustomCABundle:              &dspav1.CABundle{ConfigMapKey: "dsp-ca.crt", ConfigMapName: "dsp-trusted-ca-testdspa"},
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "odh-trusted-ca-bundle", Namespace: "testnamespace"},
					Data:       map[string]string{"testcakey": "odh-bundle-contents"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "testcaname", Namespace: "testnamespace"},
					Data:       map[string]string{"testcakey": "bundle-contents"},
				},
			},
			SSLCertFileEnv: "testdata/tls/dummy-ca-bundle.crt",
		},

		{
			msg:                         "pod to pod tls enabled",
			dsp:                         testutil.CreateDSPAWithAPIServerPodtoPodTlsEnabled(),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            strPtr("/dsp-custom-certs:/etc/ssl/certs:/etc/pki/tls/certs"),
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           [][]byte{[]byte("service-ca-contents")},
			CustomCABundle:              &dspav1.CABundle{ConfigMapKey: "dsp-ca.crt", ConfigMapName: "dsp-trusted-ca-testdspa"},
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "openshift-service-ca.crt", Namespace: "testnamespace"},
					Data:       map[string]string{"service-ca.crt": "service-ca-contents"},
				},
			},
		},
		{
			msg:                         "pod to pod tls enabled with sys certs",
			dsp:                         testutil.CreateDSPAWithAPIServerPodtoPodTlsEnabled(),
			CustomCABundleRootMountPath: "/dsp-custom-certs",
			CustomSSLCertDir:            strPtr("/dsp-custom-certs:/etc/ssl/certs:/etc/pki/tls/certs"),
			PiplinesCABundleMountPath:   "/dsp-custom-certs/dsp-ca.crt",
			APICustomPemCerts:           [][]byte{[]byte("dummycontent"), []byte("service-ca-contents")},
			CustomCABundle:              &dspav1.CABundle{ConfigMapKey: "dsp-ca.crt", ConfigMapName: "dsp-trusted-ca-testdspa"},
			ConfigMapPreReq: []*v1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "openshift-service-ca.crt", Namespace: "testnamespace"},
					Data:       map[string]string{"service-ca.crt": "service-ca-contents"},
				},
			},
			SSLCertFileEnv: "testdata/tls/dummy-ca-bundle.crt",
		},
	}

	for _, test := range tt {
		t.Run(test.msg, func(t *testing.T) {
			if test.SSLCertFileEnv == "" {
				t.Setenv("SSL_CERT_FILE", "testdata/tls/empty-ca-bundle.crt")
			} else {
				t.Setenv("SSL_CERT_FILE", test.SSLCertFileEnv)
			}

			if test.ConfigMapPreReq != nil && len(test.ConfigMapPreReq) > 0 {
				for _, cfg := range test.ConfigMapPreReq {
					err := client.Create(ctx, cfg)
					assert.Nil(t, err)
				}
			}

			actualParams := &DSPAParams{}
			extractError := actualParams.ExtractParams(ctx, test.dsp, client.Client, client.Log)
			if test.errorMsg != "" {
				assert.Contains(t, extractError.Error(), test.errorMsg)
			} else {
				assert.Nil(t, extractError)
			}

			actualCustomCABundleRootMountPath := actualParams.CustomCABundleRootMountPath
			assert.Equal(t, test.CustomCABundleRootMountPath, actualCustomCABundleRootMountPath)

			actualCustomSSLCertDir := actualParams.CustomSSLCertDir
			assert.Equal(t, test.CustomSSLCertDir, actualCustomSSLCertDir)

			actualPipelinesCABundleMountPath := actualParams.PiplinesCABundleMountPath
			assert.Equal(t, test.PiplinesCABundleMountPath, actualPipelinesCABundleMountPath)

			actualAPICustomPemCerts := actualParams.APICustomPemCerts
			assert.Equal(t, test.APICustomPemCerts, actualAPICustomPemCerts)

			actualCustomCABundle := actualParams.CustomCABundle
			assert.Equal(t, test.CustomCABundle, actualCustomCABundle)

			if test.ConfigMapPreReq != nil && len(test.ConfigMapPreReq) > 0 {
				for _, cfg := range test.ConfigMapPreReq {
					err := client.Delete(ctx, cfg)
					assert.Nil(t, err)
				}
			}
		})
	}
}

func strPtr(v string) *string {
	return &v
}

func TestExtractParams_WithCustomKfpLauncherConfigMap(t *testing.T) {
	ctx, params, client := CreateNewTestObjects()
	cmDataExpected := map[string]string{
		"this-is-the-only-thing": "that-should-be-in-kfp-launcher-now",
	}
	cm := v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-custom-kfp-launcher",
			Namespace: "testnamespace",
		},
		Data: cmDataExpected,
	}
	err := client.Create(ctx, &cm)
	require.Nil(t, err)

	dspa := testutil.CreateDSPAWithCustomKfpLauncherConfigMap("my-custom-kfp-launcher")
	err = params.ExtractParams(ctx, dspa, client.Client, client.Log)
	require.Nil(t, err)

	cmDataExpectedJson, err := json.Marshal(cmDataExpected)
	require.Equal(t, string(cmDataExpectedJson), params.CustomKfpLauncherConfigMapData)
}

func TestExtractParams_WithWorkspace(t *testing.T) {
	ctx, params, client := CreateNewTestObjects()

	storageClass := "standard-csi"
	block := corev1.PersistentVolumeBlock

	workspace := &dspav1.APIServerWorkspace{
		VolumeClaimTemplateSpec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeMode:       &block,
			StorageClassName: &storageClass,
		},
	}

	dspa := testutil.CreateEmptyDSPA()
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true, Workspace: workspace}

	err := params.ExtractParams(ctx, dspa, client.Client, client.Log)
	require.NoError(t, err)
	require.NotEmpty(t, params.APIServerWorkspaceJSON)

	unmarshalled := map[string]corev1.PersistentVolumeClaimSpec{"VolumeClaimTemplateSpec": {}}
	err = json.Unmarshal([]byte(params.APIServerWorkspaceJSON), &unmarshalled)

	require.NoError(t, err)
	require.Equal(t, workspace.VolumeClaimTemplateSpec.AccessModes, unmarshalled["VolumeClaimTemplateSpec"].AccessModes)
	require.NotNil(t, unmarshalled["VolumeClaimTemplateSpec"].VolumeMode)
	require.Equal(t, *workspace.VolumeClaimTemplateSpec.VolumeMode, *unmarshalled["VolumeClaimTemplateSpec"].VolumeMode)
	require.Equal(t, *workspace.VolumeClaimTemplateSpec.StorageClassName, *unmarshalled["VolumeClaimTemplateSpec"].StorageClassName)
}

func TestSetupCompiledPipelineSpecPatch(t *testing.T) {
	tt := []struct {
		name           string
		params         DSPAParams
		expectedPatch  string
		expectedFields map[string]interface{}
	}{
		{
			name: "no ResourceTTL set - empty patch",
			params: DSPAParams{
				APIServer: &dspav1.APIServer{Deploy: true},
			},
			expectedPatch: "",
		},
		{
			name: "nil APIServer - empty patch",
			params: DSPAParams{
				APIServer: nil,
			},
			expectedPatch: "",
		},
		{
			name: "ResourceTTL set to 1h (3600s)",
			params: DSPAParams{
				APIServer: &dspav1.APIServer{
					Deploy:      true,
					ResourceTTL: &metav1.Duration{Duration: 1 * time.Hour},
				},
			},
			expectedFields: map[string]interface{}{
				"ttlStrategy": map[string]interface{}{
					"secondsAfterCompletion": float64(3600),
				},
			},
		},
		{
			name: "ResourceTTL set to 0s",
			params: DSPAParams{
				APIServer: &dspav1.APIServer{
					Deploy:      true,
					ResourceTTL: &metav1.Duration{Duration: 0},
				},
			},
			expectedFields: map[string]interface{}{
				"ttlStrategy": map[string]interface{}{
					"secondsAfterCompletion": float64(0),
				},
			},
		},
		{
			name: "ResourceTTL set to 24h (86400s)",
			params: DSPAParams{
				APIServer: &dspav1.APIServer{
					Deploy:      true,
					ResourceTTL: &metav1.Duration{Duration: 24 * time.Hour},
				},
			},
			expectedFields: map[string]interface{}{
				"ttlStrategy": map[string]interface{}{
					"secondsAfterCompletion": float64(86400),
				},
			},
		},
		{
			name: "ResourceTTL set to 30m (1800s)",
			params: DSPAParams{
				APIServer: &dspav1.APIServer{
					Deploy:      true,
					ResourceTTL: &metav1.Duration{Duration: 30 * time.Minute},
				},
			},
			expectedFields: map[string]interface{}{
				"ttlStrategy": map[string]interface{}{
					"secondsAfterCompletion": float64(1800),
				},
			},
		},
		{
			name: "ResourceTTL set to empty duration (zero value)",
			params: DSPAParams{
				APIServer: &dspav1.APIServer{
					Deploy:      true,
					ResourceTTL: &metav1.Duration{}, // empty/zero duration
				},
			},
			expectedFields: map[string]interface{}{
				"ttlStrategy": map[string]interface{}{
					"secondsAfterCompletion": float64(0),
				},
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			tc.params.SetupCompiledPipelineSpecPatch(logr.Discard())

			if tc.expectedPatch != "" {
				assert.Equal(t, tc.expectedPatch, tc.params.CompiledPipelineSpecPatch)
			} else if tc.expectedFields != nil {
				// Verify the JSON contains expected fields
				var actualFields map[string]interface{}
				err := json.Unmarshal([]byte(tc.params.CompiledPipelineSpecPatch), &actualFields)
				require.NoError(t, err)
				assert.Equal(t, tc.expectedFields, actualFields)
			} else {
				assert.Empty(t, tc.params.CompiledPipelineSpecPatch)
			}
		})
	}
}

func TestExtractParams_WithResourceTTL(t *testing.T) {
	ctx, params, client := CreateNewTestObjects()

	dspa := testutil.CreateDSPAWithResourceTTL(1 * time.Hour)

	err := params.ExtractParams(ctx, dspa, client.Client, client.Log)
	require.NoError(t, err)
	require.NotEmpty(t, params.CompiledPipelineSpecPatch)

	var patchFields map[string]interface{}
	err = json.Unmarshal([]byte(params.CompiledPipelineSpecPatch), &patchFields)
	require.NoError(t, err)

	ttlStrategy, ok := patchFields["ttlStrategy"].(map[string]interface{})
	require.True(t, ok, "ttlStrategy should be a map")

	secondsAfterCompletion, ok := ttlStrategy["secondsAfterCompletion"].(float64)
	require.True(t, ok, "secondsAfterCompletion should be a number")
	assert.Equal(t, float64(3600), secondsAfterCompletion)
}

func TestExtractParams_WithoutResourceTTL(t *testing.T) {
	ctx, params, client := CreateNewTestObjects()

	dspa := testutil.CreateEmptyDSPA()
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true}
	dspa.Spec.PodToPodTLS = testutil.BoolPtr(false)

	err := params.ExtractParams(ctx, dspa, client.Client, client.Log)
	require.NoError(t, err)
	assert.Empty(t, params.CompiledPipelineSpecPatch)
}

func TestExtractParams_MLflowEndpointLookupUsesApplicationsNamespace(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator-namespace")
	t.Setenv("APPLICATIONS_NAMESPACE", "opendatahub")

	ctx, params, reconciler := CreateNewTestObjects()

	var lookupNamespace string
	params.ResolveMLflowEndpoint = func(ctx context.Context, ns string, log logr.Logger) (string, error) {
		lookupNamespace = ns
		return "https://mlflow.opendatahub.svc:8443/mlflow", nil
	}

	dspa := testutil.CreateEmptyDSPA()
	dspa.Namespace = "test-dspa-mlflow"
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true}
	dspa.Spec.PodToPodTLS = testutil.BoolPtr(false)

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "test-dspa-mlflow"},
		Status: appsv1.DeploymentStatus{
			Conditions: []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentAvailable,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	route := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "test-dspa-mlflow"},
		Spec:       routev1.RouteSpec{Host: "dsp-api.example.com"},
	}
	require.NoError(t, reconciler.Client.Create(ctx, deploy))
	require.NoError(t, reconciler.Client.Create(ctx, route))

	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	require.NoError(t, err)
	require.Equal(t, "opendatahub", lookupNamespace)
	require.Equal(t, "opendatahub", params.ApplicationsNamespace)
	require.Equal(t, "8443", params.MLflowEgressPort)
	require.Equal(t, "mlflow.opendatahub.svc", params.MLflowHostname)
	require.Empty(t, params.EffectiveNoProxy)
	require.NotEmpty(t, params.APIServerPluginsJson)
	require.True(t, params.GrantMlflowWorkloadRBAC)
}

func TestExtractParams_MLflowPluginConfigUsesServiceWhenRouteUnavailable(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "opendatahub")
	t.Setenv("APPLICATIONS_NAMESPACE", "opendatahub")

	ctx, params, reconciler := CreateNewTestObjects()

	params.ResolveMLflowEndpoint = func(ctx context.Context, ns string, log logr.Logger) (string, error) {
		return "https://mlflow.opendatahub.svc.cluster.local/mlflow", nil
	}

	dspa := testutil.CreateEmptyDSPA()
	dspa.Namespace = "test-dspa-mlflow"
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true}
	dspa.Spec.PodToPodTLS = testutil.BoolPtr(false)

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "test-dspa-mlflow"},
		Status: appsv1.DeploymentStatus{
			Conditions: []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentAvailable,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "test-dspa-mlflow"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Port: 8888}},
		},
	}
	require.NoError(t, reconciler.Client.Create(ctx, deploy))
	require.NoError(t, reconciler.Client.Create(ctx, svc))

	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	require.NoError(t, err)
	require.NotEmpty(t, params.APIServerPluginsJson)

	var pluginCfg map[string]any
	require.NoError(t, json.Unmarshal([]byte(params.APIServerPluginsJson), &pluginCfg))
	settings, ok := pluginCfg["settings"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "http://ds-pipeline-testdspa.test-dspa-mlflow.svc.cluster.local:8888", settings["kfpBaseURL"])
}

func TestExtractParams_MLflowEndpointLookupSkippedWhenNamespacesUnset(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "")
	t.Setenv("APPLICATIONS_NAMESPACE", "")

	ctx, params, reconciler := CreateNewTestObjects()

	lookupCalled := false
	params.ResolveMLflowEndpoint = func(ctx context.Context, ns string, log logr.Logger) (string, error) {
		lookupCalled = true
		return "https://mlflow.example/mlflow", nil
	}

	dspa := testutil.CreateEmptyDSPA()
	dspa.Namespace = "test-dspa-mlflow"
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true}
	dspa.Spec.PodToPodTLS = testutil.BoolPtr(false)

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "test-dspa-mlflow"},
		Status: appsv1.DeploymentStatus{
			Conditions: []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentAvailable,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	require.NoError(t, reconciler.Client.Create(ctx, deploy))

	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	require.NoError(t, err)
	require.False(t, lookupCalled)
	require.Empty(t, params.ApplicationsNamespace)
	require.Empty(t, params.APIServerPluginsJson)
	require.False(t, params.GrantMlflowWorkloadRBAC)
}

// Standalone deployments set only DSPO_NAMESPACE; the MLflow lookup must fall back
// to the operator namespace when APPLICATIONS_NAMESPACE is not injected.
func TestExtractParams_MLflowEndpointLookupFallsBackToDSPONamespace(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator-namespace")
	t.Setenv("APPLICATIONS_NAMESPACE", "")

	ctx, params, reconciler := CreateNewTestObjects()

	var lookupNamespace string
	params.ResolveMLflowEndpoint = func(ctx context.Context, ns string, log logr.Logger) (string, error) {
		lookupNamespace = ns
		return "https://mlflow.operator-namespace.svc:8443/mlflow", nil
	}

	dspa := testutil.CreateEmptyDSPA()
	dspa.Namespace = "test-dspa-mlflow"
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true}
	dspa.Spec.PodToPodTLS = testutil.BoolPtr(false)

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "test-dspa-mlflow"},
		Status: appsv1.DeploymentStatus{
			Conditions: []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentAvailable,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	route := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "test-dspa-mlflow"},
		Spec:       routev1.RouteSpec{Host: "dsp-api.example.com"},
	}
	require.NoError(t, reconciler.Client.Create(ctx, deploy))
	require.NoError(t, reconciler.Client.Create(ctx, route))

	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	require.NoError(t, err)
	require.Equal(t, "operator-namespace", lookupNamespace)
	require.Equal(t, "operator-namespace", params.ApplicationsNamespace)
	require.Equal(t, "8443", params.MLflowEgressPort)
	require.Equal(t, "mlflow.operator-namespace.svc", params.MLflowHostname)
	require.NotEmpty(t, params.APIServerPluginsJson)
	require.True(t, params.GrantMlflowWorkloadRBAC)
}

// APPLICATIONS_NAMESPACE takes priority over the DSPO_NAMESPACE fallback.
func TestExtractParams_MLflowEndpointLookupPrefersApplicationsNamespace(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator-namespace")
	t.Setenv("APPLICATIONS_NAMESPACE", "opendatahub")

	ctx, params, reconciler := CreateNewTestObjects()

	var lookupNamespace string
	params.ResolveMLflowEndpoint = func(ctx context.Context, ns string, log logr.Logger) (string, error) {
		lookupNamespace = ns
		return "https://mlflow.opendatahub.svc:8443/mlflow", nil
	}

	dspa := testutil.CreateEmptyDSPA()
	dspa.Namespace = "test-dspa-mlflow"
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true}
	dspa.Spec.PodToPodTLS = testutil.BoolPtr(false)

	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	require.NoError(t, err)
	require.Equal(t, "opendatahub", lookupNamespace)
	require.Equal(t, "opendatahub", params.ApplicationsNamespace)
}

// The MLflow endpoint must resolve for egress policies even while the API server
// Deployment is unavailable, so common-policy reconciliation does not strip driver
// access to a healthy MLflow service. Only plugin config generation is deferred.
func TestExtractParams_MLflowEndpointResolvedWhileAPIServerUnavailable(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator-namespace")
	t.Setenv("APPLICATIONS_NAMESPACE", "opendatahub")

	ctx, params, reconciler := CreateNewTestObjects()

	params.ResolveMLflowEndpoint = func(ctx context.Context, ns string, log logr.Logger) (string, error) {
		return "https://mlflow.opendatahub.svc:8443/mlflow", nil
	}

	dspa := testutil.CreateEmptyDSPA()
	dspa.Namespace = "test-dspa-mlflow"
	dspa.Spec.APIServer = &dspav1.APIServer{Deploy: true}
	dspa.Spec.PodToPodTLS = testutil.BoolPtr(false)

	// No API server Deployment exists, so readiness is false.
	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	require.NoError(t, err)
	require.Equal(t, "8443", params.MLflowEgressPort)
	require.Equal(t, "mlflow.opendatahub.svc", params.MLflowHostname)
	require.Empty(t, params.APIServerPluginsJson)
	require.False(t, params.GrantMlflowWorkloadRBAC)

	// The resolved endpoint must still drive the MLflow egress rules in both the
	// API server and driver policies rendered during the downtime reconcile.
	proxied := testutil.CreateEmptyDSPA()
	proxied.Spec.Proxy = &dspav1.ProxyConfig{HTTPProxy: "http://proxy.example.com:3128"}

	params2 := &DSPAParams{ResolveMLflowEndpoint: params.ResolveMLflowEndpoint}
	require.NoError(t, params2.ExtractParams(ctx, proxied, reconciler.Client, reconciler.Log))
	require.Equal(t, "8443", params2.MLflowEgressPort)
	require.Contains(t, params2.EffectiveNoProxy, "mlflow.opendatahub.svc")
	require.NoError(t, reconciler.ReconcileCommon(proxied, params2))

	apiPolicy := requireNetworkPolicy(t, ctx, reconciler, "ds-pipelines-testdspa")
	driverPolicy := requireNetworkPolicy(t, ctx, reconciler, "ds-pipeline-drivers-testdspa")
	assertEgressToNamespacedPod(t, apiPolicy, 8443, "opendatahub", "mlflow")
	assertEgressToNamespacedPod(t, driverPolicy, 8443, "opendatahub", "mlflow")
}

func testSchemeWithMlflowApps(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	utilruntime.Must(mlflowv1.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	return scheme
}

func TestBuildMLflowPluginConfigJson_DefaultCase(t *testing.T) {
	t.Parallel()

	const mlflowEp = "https://mlflow.test.svc.cluster.local/mlflow"

	out, err := BuildMLflowPluginConfigJson(mlflowEp, "/var/trust/ca-bundle.crt", false, "https://test.example/host")
	require.NoError(t, err)

	var cfg map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &cfg))
	require.JSONEq(t, `"`+mlflowEp+`"`, string(cfg["endpoint"]))
	require.JSONEq(t, `"30s"`, string(cfg["timeout"]))

	var tls map[string]interface{}
	require.NoError(t, json.Unmarshal(cfg["tls"], &tls))
	require.Equal(t, false, tls["insecureSkipVerify"], "explicit false TLS verify must remain in JSON for consumers")
	require.Equal(t, "/var/trust/ca-bundle.crt", tls["caBundlePath"])

	var settings map[string]interface{}
	require.NoError(t, json.Unmarshal(cfg["settings"], &settings))
	require.Equal(t, false, settings["injectUserEnvVars"])
	require.Contains(t, settings, "workspacesEnabled")
	require.Equal(t, true, settings["workspacesEnabled"])
	require.Equal(t, "/mlflow", settings["mlflowUIPathPrefix"])
	require.Equal(t, "https://test.example/host", settings["kfpBaseURL"])
}

func TestBuildMLflowPluginConfigJson_InjectUserEnvVarsTrue(t *testing.T) {
	t.Parallel()

	out, err := BuildMLflowPluginConfigJson(
		"https://svc/mlflow",
		"",
		true,
		"https://kfp.example/",
	)
	require.NoError(t, err)

	var root map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &root))

	var settings map[string]interface{}
	require.NoError(t, json.Unmarshal(root["settings"], &settings))
	require.Equal(t, true, settings["injectUserEnvVars"])
}

func TestExtractParams_WorkflowPodSSLCertDir(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "testdata/tls/empty-ca-bundle.crt")

	ctx, params, reconciler := CreateNewTestObjects()

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "testcaname", Namespace: "testnamespace"},
		Data:       map[string]string{"testcakey": "bundle-contents"},
	}
	require.NoError(t, reconciler.Client.Create(ctx, cm))

	dspa := testutil.CreateDSPAWithAPIServerCABundle("testcakey", "testcaname")
	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	require.NoError(t, err)
	require.NotNil(t, params.CustomCABundle)
	require.Equal(t, config.WorkflowPodSSLCertDir, params.WorkflowPodSSLCertDir)
	require.Contains(t, params.WorkflowPodSSLCertDir, "/kfp/certs")

	empty := testutil.CreateEmptyDSPA()
	_, emptyParams, emptyReconciler := CreateNewTestObjects()
	require.NoError(t, emptyParams.ExtractParams(ctx, empty, emptyReconciler.Client, emptyReconciler.Log))
	require.Empty(t, emptyParams.WorkflowPodSSLCertDir)
}

func TestValidateMLflowEndpointURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "valid https", raw: "https://mlflow:5000/mlflow"},
		{name: "valid http", raw: "http://mlflow.svc.cluster.local/mlflow"},
		{name: "empty", raw: "", wantErr: true},
		{name: "missing scheme", raw: "mlflow:5000/mlflow", wantErr: true},
		{name: "scheme relative", raw: "//evil.example/mlflow", wantErr: true},
		{name: "javascript scheme", raw: "javascript:alert(1)", wantErr: true},
		{name: "missing host", raw: "https:///mlflow", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateMLflowEndpointURL(tt.raw)
			if tt.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), "must be http/https with non-empty host")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLookupMLflowEndpoint_NotFound(t *testing.T) {
	t.Parallel()

	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	_, err := lookupMLflowEndpoint(context.Background(), kc, "dsp-test", logr.Discard())
	require.Error(t, err)
	require.True(t, apierrs.IsNotFound(err))
}

func TestLookupMLflowEndpoint_CRDNotInstalled(t *testing.T) {
	t.Parallel()

	endpoint, err := lookupMLflowEndpoint(
		context.Background(),
		noKindMatchReader{},
		"dsp-test",
		logr.Discard(),
	)
	require.NoError(t, err)
	require.Empty(t, endpoint)
}

func TestLookupMLflowEndpoint_MissingURL(t *testing.T) {
	t.Parallel()

	ml := &mlflowv1.MLflow{
		ObjectMeta: metav1.ObjectMeta{Name: "mlflow", Namespace: "dsp-test"},
		Status:     mlflowv1.MLflowStatus{},
	}
	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ml).Build()

	_, err := lookupMLflowEndpoint(context.Background(), kc, "dsp-test", logr.Discard())
	require.Error(t, err)
	require.Contains(t, err.Error(), "MLflow resource missing Status.Address.URL")
}

func TestLookupMLflowEndpoint_Success(t *testing.T) {
	t.Parallel()

	const wantURL = "https://internal-mlflow:5000/mlflow"
	ml := &mlflowv1.MLflow{
		ObjectMeta: metav1.ObjectMeta{Name: "mlflow", Namespace: "dsp-ns"},
		Status: mlflowv1.MLflowStatus{
			Address: &mlflowv1.MLflowAddressStatus{URL: wantURL},
		},
	}
	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ml).Build()

	got, err := lookupMLflowEndpoint(context.Background(), kc, "dsp-ns", logr.Discard())
	require.NoError(t, err)
	require.Equal(t, wantURL, got)
}

func TestLookupMLflowEndpoint_InvalidURL(t *testing.T) {
	t.Parallel()

	ml := &mlflowv1.MLflow{
		ObjectMeta: metav1.ObjectMeta{Name: "mlflow", Namespace: "dsp-ns"},
		Status: mlflowv1.MLflowStatus{
			Address: &mlflowv1.MLflowAddressStatus{URL: "javascript:alert(1)"},
		},
	}
	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ml).Build()

	_, err := lookupMLflowEndpoint(context.Background(), kc, "dsp-ns", logr.Discard())
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid Status.Address.URL")
	require.Contains(t, err.Error(), "must be http/https with non-empty host")
}

func TestIsAPIServerDeploymentReady_NotFound(t *testing.T) {
	t.Parallel()

	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).Build()

	params := DSPAParams{
		Namespace:                    "dsp-ns",
		APIServerDefaultResourceName: "ds-pipeline-testdspa",
	}
	ready, err := params.IsAPIServerDeploymentReady(context.Background(), kc)
	require.NoError(t, err)
	require.False(t, ready)
}

func TestIsAPIServerDeploymentReady_Transitioning(t *testing.T) {
	t.Parallel()

	deploy := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "dsp-ns"},
	}
	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&deploy).Build()

	params := DSPAParams{
		Namespace:                    "dsp-ns",
		APIServerDefaultResourceName: "ds-pipeline-testdspa",
	}
	ready, err := params.IsAPIServerDeploymentReady(context.Background(), kc)
	require.NoError(t, err)
	require.False(t, ready)
}

func TestIsAPIServerDeploymentReady_Available(t *testing.T) {
	t.Parallel()

	deploy := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pipeline-testdspa", Namespace: "dsp-ns"},
		Status: appsv1.DeploymentStatus{
			Conditions: []appsv1.DeploymentCondition{
				{
					Type:   appsv1.DeploymentAvailable,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy.DeepCopy()).Build()

	params := DSPAParams{
		Namespace:                    "dsp-ns",
		APIServerDefaultResourceName: "ds-pipeline-testdspa",
	}
	ready, err := params.IsAPIServerDeploymentReady(context.Background(), kc)
	require.NoError(t, err)
	require.True(t, ready)
}

func TestIsAPIServerDeploymentReady_WrongDeploymentName_ReturnsFalseNotFoundSemantics(t *testing.T) {
	t.Parallel()

	deploy := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "some-other-deployment", Namespace: "dsp-ns"},
	}
	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy.DeepCopy()).Build()

	params := DSPAParams{
		Namespace:                    "dsp-ns",
		APIServerDefaultResourceName: "ds-pipeline-testdspa",
	}
	ready, err := params.IsAPIServerDeploymentReady(context.Background(), kc)
	require.NoError(t, err)
	require.False(t, ready)
}

// Retrieves the MLflow CR named "mlflow" only.
func TestLookupMLflowEndpoint_UsesMlflowNamedObject(t *testing.T) {
	t.Parallel()

	wrong := &mlflowv1.MLflow{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "dsp-ns"},
		Status:     mlflowv1.MLflowStatus{Address: &mlflowv1.MLflowAddressStatus{URL: "https://x"}},
	}
	scheme := testSchemeWithMlflowApps(t)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wrong).Build()

	_, err := lookupMLflowEndpoint(context.Background(), kc, "dsp-ns", logr.Discard())
	require.True(t, apierrs.IsNotFound(err))

	ml := wrong.DeepCopy()
	ml.Name = "mlflow"
	kcWith := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ml).Build()
	got, err := lookupMLflowEndpoint(context.Background(), kcWith, "dsp-ns", logr.Discard())
	require.NoError(t, err)
	require.Equal(t, "https://x", got)
}

func TestPasswordGen_Length(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 12, 24, 64} {
		pw := passwordGen(n)
		assert.Len(t, pw, n, "passwordGen(%d) should return a string of length %d", n, n)
	}
}

func TestPasswordGen_ValidChars(t *testing.T) {
	t.Parallel()
	const validChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"
	pw := passwordGen(1000)
	for i, c := range pw {
		assert.Contains(t, validChars, string(c), "character at index %d (%q) is not in the allowed set", i, string(c))
	}
}

func TestPasswordGen_Uniqueness(t *testing.T) {
	t.Parallel()
	pw1 := passwordGen(32)
	pw2 := passwordGen(32)
	assert.NotEqual(t, pw1, pw2, "two consecutive calls to passwordGen(32) should produce different output")
}

func TestPasswordGen_NoPanic(t *testing.T) {
	t.Parallel()
	assert.NotPanics(t, func() {
		passwordGen(16)
	}, "passwordGen should not panic under normal conditions")
}

func TestExtractParams_CredentialsFromEnv(t *testing.T) {
	tests := []struct {
		name               string
		credentialsFromEnv bool
		expectedFromEnv    *bool
	}{
		{
			name:               "credentialsFromEnv set to true",
			credentialsFromEnv: true,
			expectedFromEnv:    testutil.BoolPtr(true),
		},
		{
			name:               "credentialsFromEnv set to false",
			credentialsFromEnv: false,
			expectedFromEnv:    testutil.BoolPtr(false),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dspa := testutil.CreateEmptyDSPA()
			dspa.Spec.ObjectStorage = &dspav1.ObjectStorage{
				ExternalStorage: &dspav1.ExternalStorage{
					Host:   "s3.amazonaws.com",
					Bucket: "my-bucket",
					Scheme: "https",
					S3CredentialSecret: &dspav1.S3CredentialSecret{
						SecretName: "aws-connection-creds",
						AccessKey:  "AWS_ACCESS_KEY_ID",
						SecretKey:  "AWS_SECRET_ACCESS_KEY",
					},
					CredentialsMode: &dspav1.CredentialsMode{
						FromEnv: tt.credentialsFromEnv,
					},
				},
			}

			ctx, params, client := CreateNewTestObjects()

			// Create the secret when credentialsFromEnv is false
			if !tt.credentialsFromEnv {
				secret := &corev1.Secret{}
				secret.Name = "aws-connection-creds"
				secret.Namespace = dspa.Namespace
				secret.Data = map[string][]byte{
					"AWS_ACCESS_KEY_ID":     []byte("test-access-key"),
					"AWS_SECRET_ACCESS_KEY": []byte("test-secret-key"),
				}
				err := client.Client.Create(ctx, secret)
				require.NoError(t, err)
			}

			err := params.ExtractParams(ctx, dspa, client.Client, client.Log)
			require.NoError(t, err)

			require.NotNil(t, params.CredentialsMode)
			assert.Equal(t, *tt.expectedFromEnv, params.CredentialsMode.FromEnv)
		})
	}
}

func TestExtractParams_ExternalStorageRequiresCredentialsSecret(t *testing.T) {
	dspa := testutil.CreateEmptyDSPA()
	dspa.Spec.ObjectStorage = &dspav1.ObjectStorage{
		ExternalStorage: &dspav1.ExternalStorage{
			Host:   "s3.amazonaws.com",
			Bucket: "my-bucket",
			Scheme: "https",
			CredentialsMode: &dspav1.CredentialsMode{
				FromEnv: false,
			},
		},
	}

	ctx, params, client := CreateNewTestObjects()
	err := params.ExtractParams(ctx, dspa, client.Client, client.Log)
	require.EqualError(t, err, "s3CredentialsSecret is required unless credentialsMode.fromEnv is true")
}

func TestSetupObjectParams_CredentialsFromEnv(t *testing.T) {
	tests := []struct {
		name                 string
		credentialsFromEnv   bool
		shouldRetrieveSecret bool
	}{
		{
			name:                 "credentialsFromEnv true - skip secret retrieval",
			credentialsFromEnv:   true,
			shouldRetrieveSecret: false,
		},
		{
			name:                 "credentialsFromEnv false - retrieve from secret",
			credentialsFromEnv:   false,
			shouldRetrieveSecret: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dspa := testutil.CreateEmptyDSPA()
			dspa.Spec.ObjectStorage = &dspav1.ObjectStorage{
				ExternalStorage: &dspav1.ExternalStorage{
					Host:   "s3.amazonaws.com",
					Bucket: "my-bucket",
					Scheme: "https",
					S3CredentialSecret: &dspav1.S3CredentialSecret{
						SecretName: "aws-connection-my-storage",
						AccessKey:  "AWS_ACCESS_KEY_ID",
						SecretKey:  "AWS_SECRET_ACCESS_KEY",
					},
					CredentialsMode: &dspav1.CredentialsMode{
						FromEnv: tt.credentialsFromEnv,
					},
				},
			}

			ctx, params, client := CreateNewTestObjects()

			// Create the secret only if we expect retrieval
			if tt.shouldRetrieveSecret {
				secret := &corev1.Secret{}
				secret.Name = "aws-connection-my-storage"
				secret.Namespace = dspa.Namespace
				secret.Data = map[string][]byte{
					"AWS_ACCESS_KEY_ID":     []byte("test-access-key"),
					"AWS_SECRET_ACCESS_KEY": []byte("test-secret-key"),
				}
				err := client.Client.Create(ctx, secret)
				require.NoError(t, err)
			}

			err := params.ExtractParams(ctx, dspa, client.Client, client.Log)
			require.NoError(t, err)

			// Verify FromEnv was set correctly
			require.NotNil(t, params.CredentialsMode)
			assert.Equal(t, tt.credentialsFromEnv, params.CredentialsMode.FromEnv)

			// SetupObjectParams should be called during ExtractParams
			// When credentialsFromEnv is true, AccessKeyID and SecretAccessKey should be empty
			// When credentialsFromEnv is false, they should be populated from the secret
			if tt.shouldRetrieveSecret {
				assert.NotEmpty(t, params.ObjectStorageConnection.AccessKeyID, "expected secret to be retrieved")
				assert.NotEmpty(t, params.ObjectStorageConnection.SecretAccessKey, "expected secret to be retrieved")
			} else {
				assert.Empty(t, params.ObjectStorageConnection.AccessKeyID, "expected no secret retrieval")
				assert.Empty(t, params.ObjectStorageConnection.SecretAccessKey, "expected no secret retrieval")
			}
		})
	}
}

func TestExtractParams_ServiceAccountAnnotations(t *testing.T) {
	tests := []struct {
		name                      string
		serviceAccountAnnotations map[string]string
		expected                  map[string]string
	}{
		{
			name:                      "nil annotations",
			serviceAccountAnnotations: nil,
			expected:                  nil,
		},
		{
			name:                      "empty annotations",
			serviceAccountAnnotations: map[string]string{},
			expected:                  map[string]string{},
		},
		{
			name: "single IRSA annotation",
			serviceAccountAnnotations: map[string]string{
				"eks.amazonaws.com/role-arn": "arn:aws:iam::123456789012:role/my-role",
			},
			expected: map[string]string{
				"eks.amazonaws.com/role-arn": "arn:aws:iam::123456789012:role/my-role",
			},
		},
		{
			name: "multiple annotations",
			serviceAccountAnnotations: map[string]string{
				"eks.amazonaws.com/role-arn":               "arn:aws:iam::123456789012:role/my-role",
				"eks.amazonaws.com/sts-regional-endpoints": "regional",
				"custom.annotation/foo":                    "bar",
			},
			expected: map[string]string{
				"eks.amazonaws.com/role-arn":               "arn:aws:iam::123456789012:role/my-role",
				"eks.amazonaws.com/sts-regional-endpoints": "regional",
				"custom.annotation/foo":                    "bar",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dspa := testutil.CreateEmptyDSPA()
			dspa.Spec.ServiceAccountAnnotations = tt.serviceAccountAnnotations

			ctx, params, client := CreateNewTestObjects()
			err := params.ExtractParams(ctx, dspa, client.Client, client.Log)
			require.NoError(t, err)

			assert.Equal(t, tt.expected, params.ServiceAccountAnnotations)
		})
	}
}

func TestExtractParams_PartialTLSProfileAdherenceGating(t *testing.T) {
	partial := configv1.TLSProfileSpec{
		Ciphers: []string{"ECDHE-RSA-AES128-GCM-SHA256"},
	}
	for _, tc := range []struct {
		name      string
		adherence configv1.TLSAdherencePolicy
		wantErr   bool
	}{
		{name: "NoOpinion does not block reconciliation", adherence: configv1.TLSAdherencePolicyNoOpinion},
		{name: "Legacy does not block reconciliation", adherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly},
		{name: "Strict rejects the partial profile", adherence: configv1.TLSAdherencePolicyStrictAllComponents, wantErr: true},
		{name: "unknown adherence fails closed", adherence: configv1.TLSAdherencePolicy("FuturePolicy"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() { viper.Reset() })
			viper.Set("Images.PipelinesComponents", "quay.io/opendatahub/odh-pipelines-components:odh-stable")

			dspa := testutil.CreateDSPAWithManagedPipelines("my-img:tag", nil, nil)
			dspa.Name = "dspa"
			dspa.Namespace = "ns"

			_, params, reconciler := CreateNewTestObjects()
			params.TLSProfileSpec = partial
			params.TLSAdherence = tc.adherence
			ctx := context.Background()

			err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "missing a minimum version")
				return
			}
			require.NoError(t, err)
			// Under non-enforcing adherence the API server operand keeps its
			// serving defaults (nil args); the kube-rbac-proxy resolver
			// applies its hardened Intermediate fallback instead.
			assert.Nil(t, params.APIServerTLS)
			require.NotNil(t, params.KubeRBACProxyTLS)
			assert.Equal(t, configv1.VersionTLS12, configv1.TLSProtocolVersion(params.KubeRBACProxyTLS.MinVersion))
		})
	}
}
