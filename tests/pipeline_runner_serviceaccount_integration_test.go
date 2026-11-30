//go:build test_integration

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

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	TestUtil "github.com/opendatahub-io/data-science-pipelines-operator/tests/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// pipelineRunWithCustomSAName is the run name used when creating runs with a
// custom service account.
const pipelineRunWithCustomSAName = "test-pipeline-run-with-custom-sa"

// TestPipelineRunnerServiceAccounts verifies the end-to-end flow:
// the DSPA service account fields reach the API server deployment and pods as
// DEFAULTPIPELINERUNNERSERVICEACCOUNT / ALLOWEDSERVICEACCOUNTS, the
// DSPO-managed runner RBAC follows the configured default, and the API server
// accepts a run whose service account is in the allowlist. Suites whose DSPA
// is deployed without the fields (see tests/resources/dspa-*.yaml) exercise
// the fallback leg: both env vars resolve to "pipeline-runner-<dspa-name>"
// and the managed runner RBAC exists. Suites deployed with
// tests/resources/dspa-custom-service-accounts.yaml exercise the custom leg, including
// the run. Mutating a running DSPA is not an option because the resulting
// API server rollout breaks the suite's pod-level port-forward.
func (suite *IntegrationTestSuite) TestPipelineRunnerServiceAccounts() {
	// Read the live DSPA rather than the fixture: with -skipDeploy the
	// fixture need not match the deployed object, and the expected env
	// values below must follow what is actually deployed.
	live := &dspav1.DataSciencePipelinesApplication{}
	require.NoError(suite.T(), suite.Clientmgr.k8sClient.Get(suite.Ctx,
		types.NamespacedName{Name: suite.DSPA.Name, Namespace: suite.DSPANamespace}, live))

	managedRunnerName := fmt.Sprintf("pipeline-runner-%s", live.Name)
	expectedDefaultSA := strings.TrimSpace(live.Spec.APIServer.DefaultPipelineRunnerServiceAccount)
	if expectedDefaultSA == "" {
		expectedDefaultSA = managedRunnerName
	}
	// The controller keeps the managed runner RBAC when the resolved default
	// equals the managed name, including an explicit spec value that matches it.
	customDefault := expectedDefaultSA != managedRunnerName
	expectedAllowedSAs := expectedDefaultSA
	if len(live.Spec.APIServer.AllowedServiceAccounts) > 0 {
		trimmed := make([]string, 0, len(live.Spec.APIServer.AllowedServiceAccounts))
		for _, sa := range live.Spec.APIServer.AllowedServiceAccounts {
			trimmed = append(trimmed, strings.TrimSpace(sa))
		}
		expectedAllowedSAs = strings.Join(trimmed, ",")
	}

	suite.T().Run("should propagate service account env vars to the API server", func(t *testing.T) {
		suite.verifyServiceAccountEnvPropagated(t, expectedDefaultSA, expectedAllowedSAs)
	})

	suite.T().Run("managed runner RBAC should follow the configured default", func(t *testing.T) {
		wantCreated := !customDefault
		for _, obj := range []client.Object{
			&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{},
		} {
			err := suite.Clientmgr.k8sClient.Get(suite.Ctx,
				types.NamespacedName{Name: managedRunnerName, Namespace: suite.DSPANamespace}, obj)
			if wantCreated {
				require.NoError(t, err, "%T %s should exist", obj, managedRunnerName)
				continue
			}
			// Either absent, or a foreign object the controller correctly
			// preserved. A leftover DSPA-controlled object is a failure.
			if apierrors.IsNotFound(err) {
				continue
			}
			require.NoError(t, err)
			assert.False(t, metav1.IsControlledBy(obj, live),
				"%T %s is still controlled by the DSPA but should have been removed", obj, managedRunnerName)
		}
	})

	suite.T().Run("should run a pipeline with an allowlisted service account", func(t *testing.T) {
		if live.Spec.APIServer.PipelineStore == "kubernetes" {
			t.Log("PipelineStore is set to kubernetes, skipping this test.")
			t.SkipNow()
		}
		if len(live.Spec.APIServer.AllowedServiceAccounts) == 0 {
			t.Log("DSPA has no allowedServiceAccounts, skipping the allowlisted run.")
			t.SkipNow()
		}
		// Pick an allowlisted SA that is not the default runner: the default
		// is always allowed regardless of the allowlist, so only a non-default
		// entry proves the allowlist is honored.
		runSA := ""
		for _, sa := range live.Spec.APIServer.AllowedServiceAccounts {
			if strings.TrimSpace(sa) != expectedDefaultSA {
				runSA = strings.TrimSpace(sa)
				break
			}
		}
		if runSA == "" {
			t.Log("allowedServiceAccounts contains only the default runner, skipping the allowlisted run.")
			t.SkipNow()
		}

		// The allowlisted ServiceAccount is user-managed: pre-create it in
		// the DSPA namespace, mirroring what a customer must do.
		suite.ensureServiceAccount(t, runSA)

		pipelineID, pipelineName := suite.uploadHelloPipeline(t)
		suite.runPipelineWithServiceAccount(t, pipelineID, pipelineName, runSA)
	})

	suite.T().Run("should reject a pipeline run with a non-allowlisted service account", func(t *testing.T) {
		if live.Spec.APIServer.PipelineStore == "kubernetes" {
			t.Log("PipelineStore is set to kubernetes, skipping this test.")
			t.SkipNow()
		}
		pipelineID, pipelineName := suite.uploadHelloPipeline(t)
		// Any SA outside the allowlist (and not the default) must be rejected
		// at run creation. Pick a name that is provably neither, so the
		// assertion also holds for a live DSPA that allowlists this name.
		rejectedSA := "not-allowlisted-runner"
		for suffix := 0; rejectedSA == expectedDefaultSA ||
			slices.Contains(live.Spec.APIServer.AllowedServiceAccounts, rejectedSA); suffix++ {
			rejectedSA = fmt.Sprintf("not-allowlisted-runner-%d", suffix)
		}
		suite.rejectPipelineRunWithServiceAccount(t, pipelineID, pipelineName, rejectedSA)
	})
}

// rejectPipelineRunWithServiceAccount asserts that creating a run with the
// given service account is rejected by the API server, proving the
// ALLOWEDSERVICEACCOUNTS allowlist is enforced.
func (suite *IntegrationTestSuite) rejectPipelineRunWithServiceAccount(t *testing.T, pipelineID, pipelineName, serviceAccount string) {
	postUrl := fmt.Sprintf("%s/apis/v2beta1/runs", APIServerURL)
	requestBody := map[string]interface{}{
		"display_name": pipelineName + "-rejected",
		"pipeline_version_reference": map[string]string{
			"pipeline_id": pipelineID,
		},
		"service_account": serviceAccount,
		// Required parameters are supplied so the request passes parameter
		// validation and reaches the service account allowlist check, which
		// is what this assertion exercises.
		"runtime_config": map[string]interface{}{
			"parameters": map[string]interface{}{"recipient": "world"},
		},
	}
	body, err := json.Marshal(requestBody)
	require.NoError(t, err)

	response, err := suite.Clientmgr.httpClient.Post(postUrl, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer response.Body.Close()
	responseData, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPResponseBytes))
	require.NoError(t, err)
	require.NotEqual(t, 200, response.StatusCode,
		"run creation with non-allowlisted service account should be rejected")
	assert.Contains(t, string(responseData), "is not allowed",
		"rejection should name the service account allowlist")
}

// verifyServiceAccountEnvPropagated asserts that the resolved DSPA service
// account values reached the API server deployment and every running API
// server pod, so runs are served by a pod that enforces them.
func (suite *IntegrationTestSuite) verifyServiceAccountEnvPropagated(t *testing.T, expectedDefaultSA, expectedAllowedSAs string) {
	deploymentName := fmt.Sprintf("ds-pipeline-%s", suite.DSPA.Name)
	require.Eventually(t, func() bool {
		deployment := &appsv1.Deployment{}
		err := suite.Clientmgr.k8sClient.Get(suite.Ctx,
			types.NamespacedName{Name: deploymentName, Namespace: suite.DSPANamespace}, deployment)
		if err != nil {
			return false
		}
		for i := range deployment.Spec.Template.Spec.Containers {
			c := &deployment.Spec.Template.Spec.Containers[i]
			if c.Name != "ds-pipeline-api-server" {
				continue
			}
			defaultOK, allowedOK := false, false
			for _, env := range c.Env {
				if env.Name == "DEFAULTPIPELINERUNNERSERVICEACCOUNT" && env.Value == expectedDefaultSA {
					defaultOK = true
				}
				if env.Name == "ALLOWEDSERVICEACCOUNTS" && env.Value == expectedAllowedSAs {
					allowedOK = true
				}
			}
			return defaultOK && allowedOK
		}
		return false
	}, DeployTimeout, PollInterval, "service account env vars should reach the API server deployment")

	require.Eventually(t, func() bool {
		podList := &corev1.PodList{}
		err := suite.Clientmgr.k8sClient.List(suite.Ctx, podList,
			client.InNamespace(suite.DSPANamespace),
			client.MatchingLabels{"app": deploymentName})
		if err != nil {
			return false
		}
		if len(podList.Items) == 0 {
			return false
		}
		for i := range podList.Items {
			if podList.Items[i].Status.Phase != corev1.PodRunning {
				return false
			}
			if !podHasEnv(&podList.Items[i], "DEFAULTPIPELINERUNNERSERVICEACCOUNT", expectedDefaultSA) {
				return false
			}
			if !podHasEnv(&podList.Items[i], "ALLOWEDSERVICEACCOUNTS", expectedAllowedSAs) {
				return false
			}
		}
		return true
	}, DeployTimeout, PollInterval, "running API server pods should carry the service account env vars")
}

// ensureServiceAccount creates the named ServiceAccount in the DSPA
// namespace if it does not already exist, mirroring the customer contract
// for allowlisted service accounts.
func (suite *IntegrationTestSuite) ensureServiceAccount(t *testing.T, name string) {
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: suite.DSPANamespace},
	}
	err := suite.Clientmgr.k8sClient.Create(suite.Ctx, sa)
	if apierrors.IsAlreadyExists(err) {
		return
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := suite.Clientmgr.k8sClient.Delete(suite.Ctx, sa); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("failed to delete ServiceAccount %s: %v", name, err)
		}
	})
}

// uploadHelloPipeline uploads the hello pipeline with a unique name and
// returns its ID. A run-unique name avoids a 409 on the upload when the
// suite reuses an existing DSPA (skipCleanup).
func (suite *IntegrationTestSuite) uploadHelloPipeline(t *testing.T) (pipelineID, pipelineName string) {
	unique := time.Now().UnixNano()
	pipelineName = fmt.Sprintf("%s-%d", pipelineRunWithCustomSAName, unique)

	manifest, err := os.ReadFile("resources/test-pipeline-run.yaml")
	require.NoError(t, err)
	manifestPath := filepath.Join(t.TempDir(), "test-pipeline-run.yaml")
	require.NoError(t, os.WriteFile(manifestPath, manifest, 0o644))

	postUrl := fmt.Sprintf("%s/apis/v2beta1/pipelines/upload?name=%s", APIServerURL, url.QueryEscape(pipelineName))
	vals := map[string]string{
		"uploadfile": "@" + manifestPath,
	}
	body, contentType := TestUtil.FormFromFile(t, vals)

	response, err := suite.Clientmgr.httpClient.Post(postUrl, contentType, body)
	require.NoError(t, err)
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(response.Body, maxHTTPResponseBytes))
	require.NoError(t, err)
	loggr.Info(fmt.Sprintf("pipeline %s upload response status: %d", pipelineName, response.StatusCode))
	require.Equal(t, 200, response.StatusCode)

	pipelineID, err = TestUtil.RetrievePipelineId(t, suite.Clientmgr.httpClient, APIServerURL, pipelineName)
	require.NoError(t, err)
	return pipelineID, pipelineName
}

// runPipelineWithServiceAccount creates a run of the given pipeline with the
// given service account and waits for that specific run's completion. The
// API server rejects the run if the service account is not allowed, so a
// SUCCEEDED terminal state proves the allowlist was honored.
func (suite *IntegrationTestSuite) runPipelineWithServiceAccount(t *testing.T, pipelineID, pipelineName, serviceAccount string) {
	postUrl := fmt.Sprintf("%s/apis/v2beta1/runs", APIServerURL)
	requestBody := map[string]interface{}{
		"display_name": pipelineName,
		"pipeline_version_reference": map[string]string{
			"pipeline_id": pipelineID,
		},
		"service_account": serviceAccount,
		// The hello pipeline's "recipient" input is required; parameter
		// validation runs before service account authorization.
		"runtime_config": map[string]interface{}{
			"parameters": map[string]interface{}{"recipient": "world"},
		},
	}
	body, err := json.Marshal(requestBody)
	require.NoError(t, err)

	response, err := suite.Clientmgr.httpClient.Post(postUrl, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer response.Body.Close()
	responseData, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPResponseBytes))
	require.NoError(t, err)
	require.Equal(t, 200, response.StatusCode, "run creation with allowlisted service account should succeed: %s", string(responseData))
	runID := TestUtil.RetrieveRunID(t, responseData)
	loggr.Info(fmt.Sprintf("created pipeline run %s with service account %s", runID, serviceAccount))

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		runResponse, err := suite.Clientmgr.httpClient.Get(fmt.Sprintf("%s/apis/v2beta1/runs/%s", APIServerURL, runID))
		if !assert.NoError(ct, err) {
			return
		}
		defer runResponse.Body.Close()
		runData, err := io.ReadAll(io.LimitReader(runResponse.Body, maxHTTPResponseBytes))
		if !assert.NoError(ct, err) {
			return
		}
		if !assert.Equal(ct, 200, runResponse.StatusCode) {
			return
		}
		var run struct {
			State string `json:"state"`
		}
		if !assert.NoError(ct, json.Unmarshal(runData, &run)) {
			return
		}
		switch run.State {
		case "SUCCEEDED":
			return
		case "SKIPPED", "FAILED", "CANCELING", "CANCELED", "PAUSED":
			ct.Errorf("pipeline run %s status: %s", runID, run.State)
			return
		}
		ct.Errorf("run %s has no terminal state yet: %q", runID, run.State)
	}, 6*time.Minute, 6*time.Second, "run %s should complete", runID)
}
