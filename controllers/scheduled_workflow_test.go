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
	"testing"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDeployScheduledWorkflow(t *testing.T) {
	testNamespace := "testnamespace"
	testDSPAName := "testdspa"
	expectedScheduledWorkflowName := scheduledWorkflowDefaultResourceNamePrefix + testDSPAName

	// Construct DSPASpec with deployed ScheduledWorkflow
	dspa := &dspav1.DataSciencePipelinesApplication{
		Spec: dspav1.DSPASpec{
			ScheduledWorkflow: &dspav1.ScheduledWorkflow{
				Deploy: true,
			},
			Database: &dspav1.Database{
				DisableHealthCheck: false,
				MariaDB: &dspav1.MariaDB{
					Deploy: true,
				},
			},
			ObjectStorage: &dspav1.ObjectStorage{
				DisableHealthCheck: false,
				Minio: &dspav1.Minio{
					Deploy: false,
					Image:  "someimage",
				},
			},
		},
	}

	// Enrich DSPA with name+namespace
	dspa.Namespace = testNamespace
	dspa.Name = testDSPAName
	dspa.UID = "migrated-dspa"
	dspa.SetGroupVersionKind(dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))

	// Create Context, Fake Controller and Params
	ctx, params, reconciler := CreateNewTestObjects()
	err := params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log)
	assert.Nil(t, err)

	// Ensure ScheduledWorkflow Deployment doesn't yet exist
	deployment := &appsv1.Deployment{}
	created, err := reconciler.IsResourceCreated(ctx, deployment, expectedScheduledWorkflowName, testNamespace)
	assert.False(t, created)
	assert.Nil(t, err)

	// Run test reconciliation
	err = reconciler.ReconcileScheduledWorkflow(dspa, params)
	assert.Nil(t, err)

	// Ensure ScheduledWorkflow Deployment now exists
	deployment = &appsv1.Deployment{}
	created, err = reconciler.IsResourceCreated(ctx, deployment, expectedScheduledWorkflowName, testNamespace)
	assert.True(t, created)
	assert.Nil(t, err)
	scheduledWorkflowPolicy := requireNetworkPolicy(t, ctx, reconciler, expectedScheduledWorkflowName)
	assertPolicySelects(t, scheduledWorkflowPolicy, pipelineComponentLabels(expectedScheduledWorkflowName))
	assertNoIngress(t, scheduledWorkflowPolicy)
	assertDNSEgress(t, scheduledWorkflowPolicy)
	assertKubernetesAPIEgress(t, scheduledWorkflowPolicy)
	assertEgressToPod(t, scheduledWorkflowPolicy, 8887, pipelineComponentLabels("ds-pipeline-"+testDSPAName))
	assertEgressPortAbsent(t, scheduledWorkflowPolicy, corev1.ProtocolTCP, 8888)
	require.Len(t, scheduledWorkflowPolicy.Spec.Egress, 3)

	// Ensure readiness is handled
	scheduledWorkflowReady, err := reconciler.evaluateCondition(ctx, dspa, params.ScheduledWorkflowDefaultResourceName, config.ScheduledWorkflowReady)
	assert.Equal(t, "Deploying", scheduledWorkflowReady.Reason)
	assert.Nil(t, err)

	dspa.Spec.Database.ExternalDB = &dspav1.ExternalDB{Host: "mysql.example.test", Port: "3306", DBName: "pipelines"}
	dspa.Status.MLMDUpgrade = &dspav1.MLMDUpgradeStatus{
		Phase: dspav1.MLMDUpgradeComplete,
		Attempt: &dspav1.MLMDUpgradeAttempt{
			DSPAUID: string(dspa.UID), DatabaseIdentity: mlmdDatabaseIdentity(dspa),
			Scheduler: &dspav1.MLMDUpgradeDeployment{Replicas: 0},
		},
	}
	// Cutover stages its scheduler with a managed zero in the apply history.
	params.ScheduledWorkflowReplicas = ptr.To(int32(0))
	require.NoError(t, reconciler.Apply(dspa, params, scheduledWorkflowDeploymentTemplate))
	key := client.ObjectKeyFromObject(deployment)
	readAppliedSpec := func() map[string]json.RawMessage {
		t.Helper()
		require.NoError(t, reconciler.Get(ctx, key, deployment))
		var previous struct{ Spec map[string]json.RawMessage }
		require.NoError(t, json.Unmarshal([]byte(deployment.Annotations[corev1.LastAppliedConfigAnnotation]), &previous))
		return previous.Spec
	}
	require.Contains(t, readAppliedSpec(), "replicas")
	assertScaleAfterReconcile := func(replicas int32) {
		t.Helper()
		require.NoError(t, reconciler.ReconcileScheduledWorkflow(dspa, params))
		require.NotContains(t, readAppliedSpec(), "replicas")
		require.Equal(t, ptr.To(replicas), deployment.Spec.Replicas)
	}
	assertScaleAfterReconcile(0)
	assertScaleAfterReconcile(0)
	for _, replicas := range []int32{1, 0, 2} {
		base := deployment.DeepCopy()
		deployment.Spec.Replicas = ptr.To(replicas)
		require.NoError(t, reconciler.Patch(ctx, deployment, client.MergeFrom(base)))
		assertScaleAfterReconcile(replicas)
	}
	require.NoError(t, reconciler.Delete(ctx, deployment))
	assertScaleAfterReconcile(0)
	assertScaleAfterReconcile(0)

	// If another actor recreates the Deployment between the read and the
	// create, a retry must keep the replacement's scale.
	replacement := deployment.DeepCopy()
	replacement.ResourceVersion = ""
	replacement.UID = ""
	replacement.Spec.Replicas = ptr.To(int32(2))
	require.NoError(t, reconciler.Delete(ctx, deployment))
	reconciler.Client = interceptor.NewClient(reconciler.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, options ...client.CreateOption) error {
			if client.ObjectKeyFromObject(obj) == key {
				require.NoError(t, cl.Create(ctx, replacement))
			}
			return cl.Create(ctx, obj, options...)
		},
	})
	require.True(t, apierrors.IsAlreadyExists(reconciler.ReconcileScheduledWorkflow(dspa, params)))
	assertScaleAfterReconcile(2)
}

// The scheduled workflow controller reaches the Kubernetes API through the configured
// proxy when the API address is outside NO_PROXY, so the proxy ports must be allowed
// alongside 443/6443. This workload has no public egress override.
func TestScheduledWorkflowEgressIncludesProxyPorts(t *testing.T) {
	testNamespace := "testnamespace"
	testDSPAName := "testdspa"
	expectedScheduledWorkflowName := scheduledWorkflowDefaultResourceNamePrefix + testDSPAName

	dspa := &dspav1.DataSciencePipelinesApplication{
		Spec: dspav1.DSPASpec{
			ScheduledWorkflow: &dspav1.ScheduledWorkflow{
				Deploy: true,
			},
			Proxy: &dspav1.ProxyConfig{
				HTTPProxy:  "http://proxy.example.com:3128",
				HTTPSProxy: "https://proxy.example.com:8443",
			},
			Database: &dspav1.Database{
				DisableHealthCheck: false,
				MariaDB: &dspav1.MariaDB{
					Deploy: true,
				},
			},
			ObjectStorage: &dspav1.ObjectStorage{
				DisableHealthCheck: false,
				Minio: &dspav1.Minio{
					Deploy: false,
					Image:  "someimage",
				},
			},
		},
	}
	dspa.Namespace = testNamespace
	dspa.Name = testDSPAName

	ctx, params, reconciler := CreateNewTestObjects()
	require.NoError(t, params.ExtractParams(ctx, dspa, reconciler.Client, reconciler.Log))
	require.NoError(t, reconciler.ReconcileScheduledWorkflow(dspa, params))

	scheduledWorkflowPolicy := requireNetworkPolicy(t, ctx, reconciler, expectedScheduledWorkflowName)
	assertPolicySelects(t, scheduledWorkflowPolicy, pipelineComponentLabels(expectedScheduledWorkflowName))
	assertNoIngress(t, scheduledWorkflowPolicy)
	assertDNSEgress(t, scheduledWorkflowPolicy)
	assertKubernetesAPIEgress(t, scheduledWorkflowPolicy)
	assertEgressPortOnly(t, scheduledWorkflowPolicy, corev1.ProtocolTCP, 3128)
	assertEgressPortOnly(t, scheduledWorkflowPolicy, corev1.ProtocolTCP, 8443)
	assertEgressToPod(t, scheduledWorkflowPolicy, 8887, pipelineComponentLabels("ds-pipeline-"+testDSPAName))
	assertEgressPortAbsent(t, scheduledWorkflowPolicy, corev1.ProtocolTCP, 8888)
	require.Len(t, scheduledWorkflowPolicy.Spec.Egress, 5)
}

func TestDontDeployScheduledWorkflow(t *testing.T) {
	testNamespace := "testnamespace"
	testDSPAName := "testdspa"
	expectedScheduledWorkflowName := scheduledWorkflowDefaultResourceNamePrefix + testDSPAName

	// Construct DSPASpec with non-deployed ScheduledWorkflow
	dspa := &dspav1.DataSciencePipelinesApplication{
		Spec: dspav1.DSPASpec{
			ScheduledWorkflow: &dspav1.ScheduledWorkflow{
				Deploy: false,
			},
		},
	}

	// Enrich DSPA with name+namespace
	dspa.Name = testDSPAName
	dspa.Namespace = testNamespace

	// Create Context, Fake Controller and Params
	ctx, params, reconciler := CreateNewTestObjects()

	// Ensure ScheduledWorkflow Deployment doesn't yet exist
	deployment := &appsv1.Deployment{}
	created, err := reconciler.IsResourceCreated(ctx, deployment, expectedScheduledWorkflowName, testNamespace)
	assert.False(t, created)
	assert.Nil(t, err)

	// Run test reconciliation
	err = reconciler.ReconcileScheduledWorkflow(dspa, params)
	assert.Nil(t, err)

	// Ensure ScheduledWorkflow Deployment still doesn't exist
	deployment = &appsv1.Deployment{}
	created, err = reconciler.IsResourceCreated(ctx, deployment, expectedScheduledWorkflowName, testNamespace)
	assert.False(t, created)
	assert.Nil(t, err)
	assertNetworkPolicyAbsent(t, ctx, reconciler, expectedScheduledWorkflowName)
}
