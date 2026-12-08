//go:build test_all || test_unit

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

package controllers

import (
	"encoding/json"
	"strings"
	"testing"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestMLMDWriteBindingWithdrawsOnlyDrainingDSPA(t *testing.T) {
	r := NewFakeController()
	ctx := t.Context()
	first, _ := legacyMLMDTestDSPA()
	second := first.DeepCopy()
	second.Name, second.UID = "peer", "peer-uid"
	group := rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "project-editors"}
	source := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "local-editors", Namespace: first.Namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "edit"},
		Subjects:   []rbacv1.Subject{group},
	}
	require.NoError(t, r.Create(ctx, source))
	require.NoError(t, r.reconcileMLMDWriteBinding(ctx, first, false))
	require.NoError(t, r.reconcileMLMDWriteBinding(ctx, second, false))
	require.NoError(t, r.reconcileMLMDWriteBinding(ctx, first, true))
	for _, dspa := range []*dspav1.DataSciencePipelinesApplication{first, second} {
		obj := &rbacv1.RoleBinding{}
		require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: "ds-pipeline-api-write-" + dspa.Name}, obj))
		if dspa == first {
			require.Empty(t, obj.Subjects)
		} else {
			require.Equal(t, []rbacv1.Subject{group}, obj.Subjects)
		}
	}
	source.Subjects = []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "new-editor"}}
	require.NoError(t, r.Update(ctx, source))
	require.NoError(t, r.reconcileMLMDWriteBinding(ctx, first, false))
	binding := &rbacv1.RoleBinding{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: first.Namespace, Name: "ds-pipeline-api-write-" + first.Name}, binding))
	require.Equal(t, source.Subjects, binding.Subjects)
}

func TestMLMDBootstrapPublishesReplacementGrantReadiness(t *testing.T) {
	r := NewFakeController()
	ctx := t.Context()
	dspa, _ := legacyMLMDTestDSPA()
	dspa.Generation = 5
	require.NoError(t, r.Create(ctx, dspa))
	for _, test := range []struct {
		ready bool
		want  metav1.ConditionStatus
	}{{true, metav1.ConditionTrue}, {false, metav1.ConditionFalse}} {
		require.NoError(t, r.publishMLMDWriteGrantSeed(ctx, dspa, test.ready))
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
		condition := apimeta.FindStatusCondition(dspa.Status.Conditions, mlmdWriteGrantSeeded)
		require.NotNil(t, condition)
		require.Equal(t, test.want, condition.Status)
		require.Equal(t, dspa.Generation, condition.ObservedGeneration)
	}
}

func TestMLMDLegacyScheduleRestrictionPreservesOtherPermissions(t *testing.T) {
	rules := []rbacv1.PolicyRule{{
		APIGroups: []string{"kubeflow.org", "other.example"}, Resources: []string{"scheduledworkflows", "other"},
		Verbs: []string{"get", "create", "update", "patch"},
	}}
	result, err := restrictMLMDLegacyScheduleRules(rules)
	require.NoError(t, err)
	require.Len(t, result, 3)
	assert.Equal(t, []string{"other.example"}, result[0].APIGroups)
	assert.Equal(t, rules[0].Verbs, result[0].Verbs)
	assert.Equal(t, []string{"other"}, result[1].Resources)
	assert.Equal(t, []string{"get"}, result[2].Verbs)
	assert.Contains(t, rules[0].Verbs, "patch")
}

func TestMLMDRouteBackendIsReversibleWithUIDCheck(t *testing.T) {
	r := NewFakeController()
	ctx := t.Context()
	dspa, _ := legacyMLMDTestDSPA()
	route := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ds-pipeline-" + dspa.Name, Namespace: dspa.Namespace, UID: "route-uid",
			OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
		},
		Spec: routev1.RouteSpec{
			Host: "pipelines.example.test", To: routev1.RouteTargetReference{Kind: "Service", Name: "ds-pipeline-legacy"},
			Port: &routev1.RoutePort{TargetPort: intstr.FromString("proxy")},
			TLS:  &routev1.TLSConfig{Termination: routev1.TLSTerminationReencrypt, DestinationCACertificate: "previous-ca"},
		},
	}
	require.NoError(t, r.Create(ctx, route))
	before := mlmdRouteCurrentBackend(route)
	offline := mlmdMaintenanceBackend(dspa)
	assert.ErrorContains(t, r.patchMLMDRouteBackend(ctx, route, "replacement", route.Spec.Host, before, offline), "identity changed")
	require.NoError(t, r.patchMLMDRouteBackend(ctx, route, string(route.UID), route.Spec.Host, before, offline))
	require.NoError(t, r.patchMLMDRouteBackend(ctx, route, string(route.UID), route.Spec.Host, before, offline))
	require.Equal(t, "pipelines.example.test", route.Spec.Host)
	require.Equal(t, offline, mlmdRouteCurrentBackend(route))
	require.NoError(t, r.patchMLMDRouteBackend(ctx, route, string(route.UID), route.Spec.Host, offline, before))
	require.Equal(t, before, mlmdRouteCurrentBackend(route))
}

func TestMLMDSchedulerScaleWaitsForOwnedPodsAndRestoresIntent(t *testing.T) {
	r := NewFakeController()
	ctx := t.Context()
	dspa, _ := legacyMLMDTestDSPA()
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "scheduler", Namespace: dspa.Namespace, UID: "scheduler-uid",
			OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
		},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
	}
	source := &dspav1.MLMDUpgradeDeployment{Name: deployment.Name, UID: string(deployment.UID), Replicas: 2}
	require.NoError(t, r.Create(ctx, deployment))
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "scheduler-replicas", Namespace: dspa.Namespace, UID: "scheduler-rs",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	require.NoError(t, r.Create(ctx, rs))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "scheduler-pod", Namespace: dspa.Namespace,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
	}}
	require.NoError(t, r.Create(ctx, pod))
	ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, source, 0)
	require.NoError(t, err)
	require.False(t, ready)
	ready, err = r.reconcileMLMDDeploymentScale(ctx, dspa, source, 0)
	require.NoError(t, err)
	require.False(t, ready, "the owned Pod still exists")
	require.NoError(t, r.Delete(ctx, pod))
	ready, err = r.reconcileMLMDDeploymentScale(ctx, dspa, source, 0)
	require.NoError(t, err)
	require.True(t, ready)
	_, err = r.reconcileMLMDDeploymentScale(ctx, dspa, source, source.Replicas)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(deployment), deployment))
	assert.Equal(t, int32(2), *deployment.Spec.Replicas)

	require.NoError(t, r.Create(ctx, &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "competing-autoscaler", Namespace: dspa.Namespace},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: source.Name},
		},
	}))
	_, err = r.reconcileMLMDDeploymentScale(ctx, dspa, source, 0)
	require.ErrorContains(t, err, "autoscaler")
}

func TestMLMDDeferralCommitsBeforeRestoration(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	ctx := t.Context()
	dspa, legacy := legacyMLMDTestDSPA()
	dspa.Labels = map[string]string{mlmdDeferLabel: "true"}
	dspa.Status.MLMDUpgrade = &dspav1.MLMDUpgradeStatus{
		Phase: dspav1.MLMDUpgradeDraining,
		Attempt: &dspav1.MLMDUpgradeAttempt{
			ID: "attempt", DSPAUID: string(dspa.UID), Step: mlmdPrepareDrain,
			SourceAPI: &dspav1.MLMDUpgradeDeployment{Name: legacy.Name, UID: string(legacy.UID)},
			Scheduler: &dspav1.MLMDUpgradeDeployment{Name: "scheduler", UID: "scheduler-uid"},
			Drain:     &dspav1.MLMDDrainCheckpoint{},
		},
	}
	require.NoError(t, r.Create(ctx, dspa))
	require.NoError(t, r.Create(ctx, legacy))
	_, held, err := r.reconcileMLMDDrain(ctx, dspa)
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
	require.Equal(t, mlmdRestoreDrain, dspa.Status.MLMDUpgrade.Attempt.Step)
	delete(dspa.Labels, mlmdDeferLabel)
	require.NoError(t, r.Update(ctx, dspa))
	_, held, err = r.reconcileMLMDDrain(ctx, dspa)
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
	require.Nil(t, dspa.Status.MLMDUpgrade.Attempt)
	require.False(t, dspa.Status.MLMDUpgrade.MaintenanceActive)
}

func TestMLMDDrainRequiresBoundQualificationReceipt(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	dspa, _ := legacyMLMDTestDSPA()
	ctx := t.Context()
	require.NoError(t, r.Create(ctx, dspa))
	for _, name := range []string{"admin", "edit"} {
		require.NoError(t, r.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	require.NoError(t, r.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: dspa.Namespace, UID: "drain-project",
	}}))
	apiMetadata := metav1.ObjectMeta{
		Name: apiServerDefaultResourceNamePrefix + dspa.Name, Namespace: dspa.Namespace,
		OwnerReferences: []metav1.OwnerReference{dspaOwnerRef(dspa)},
	}
	require.NoError(t, r.Create(ctx, &corev1.Service{ObjectMeta: *apiMetadata.DeepCopy()}))
	route := &routev1.Route{
		ObjectMeta: apiMetadata,
		Spec: routev1.RouteSpec{
			Host: "pipelines.example.test",
			To:   routev1.RouteTargetReference{Kind: "Service", Name: apiMetadata.Name},
			TLS:  &routev1.TLSConfig{Termination: routev1.TLSTerminationReencrypt},
		},
	}
	route.UID = "source-route"
	require.NoError(t, r.Create(ctx, route))
	require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mlmdRBACReleaseConfig, Namespace: "operator"},
		Data:       map[string]string{"stage": "enforce"},
	}))
	status := &dspav1.MLMDUpgradeStatus{
		Phase: dspav1.MLMDUpgradePreflightBlocked,
		Attempt: &dspav1.MLMDUpgradeAttempt{
			ID: "attempt", DSPAUID: string(dspa.UID), Step: mlmdPreflightStep, InputFingerprint: "source-fingerprint",
			SourceAPI: &dspav1.MLMDUpgradeDeployment{UID: "api-uid"},
			Scheduler: &dspav1.MLMDUpgradeDeployment{UID: "scheduler-uid"},
		},
	}
	_, err := r.prepareMLMDDrain(ctx, dspa, status)
	require.NoError(t, err)
	require.Nil(t, status.Attempt.Drain)
	require.NotEmpty(t, status.TrafficFingerprint)
	require.NoError(t, r.Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "drain-check", Namespace: "operator", UID: "account-uid"},
	}))
	require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "mlmd-drain-qualified-" + string(dspa.UID), Namespace: "operator", UID: "qualification-uid"},
		Immutable:  ptr.To(true),
		Data: map[string]string{
			"inputFingerprint": "source-fingerprint", "sourceAPIUID": "api-uid", "schedulerUID": "scheduler-uid",
			"trafficFingerprint": status.TrafficFingerprint,
			"qualificationRun":   "openshift-test", "checkServiceAccount": "drain-check", "checkServiceAccountUID": "account-uid",
			"maintenanceImage":       "registry.example.test/dspo@sha256:" + strings.Repeat("a", 64),
			"trustedWorkflowWriters": "system:serviceaccount:operator:workflow-controller",
		},
	}))
	_, err = r.prepareMLMDDrain(ctx, dspa, status)
	require.NoError(t, err)
	require.Equal(t, mlmdPrepareDrain, status.Attempt.Step)
	require.Equal(t, "qualification-uid", status.Attempt.Drain.QualificationUID)
	assert.False(t, status.MaintenanceActive)

	peer := &dspav1.DataSciencePipelinesApplication{ObjectMeta: metav1.ObjectMeta{
		Name: "same-project-peer", Namespace: dspa.Namespace, UID: "peer-uid",
	}}
	require.NoError(t, r.Create(ctx, peer))
	qualification, err := r.mlmdQualification(ctx, dspa, status.Attempt, status.TrafficFingerprint)
	require.NoError(t, err)
	require.Nil(t, qualification)
	require.NoError(t, r.Delete(ctx, peer))

	original := mlmdRouteCurrentBackend(route)
	route.Spec.TLS.DestinationCACertificate = "different-ca"
	require.NoError(t, r.Update(ctx, route))
	changed, err := r.mlmdTrafficFingerprint(ctx, dspa, status.Attempt)
	require.NoError(t, err)
	require.NotEqual(t, status.TrafficFingerprint, changed)
	route.Spec.TLS.DestinationCACertificate = original.CA
	require.NoError(t, r.Update(ctx, route))

	data, err := json.Marshal(mlmdDrainSnapshot{RouteUID: string(route.UID), Host: route.Spec.Host, Original: original})
	require.NoError(t, err)
	key := mlmdDrainSnapshotKey(status.Attempt)
	require.NoError(t, r.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: key.Name, Namespace: key.Namespace, UID: "snapshot-uid",
			Labels: map[string]string{mlmdDSPAUIDLabel: string(dspa.UID)},
		},
		Immutable: ptr.To(true), Data: map[string]string{"route": string(data)},
	}))
	status.Attempt.Drain.SnapshotUID = "snapshot-uid"
	require.NoError(t, r.patchMLMDRouteBackend(ctx, route, string(route.UID), route.Spec.Host, original, mlmdMaintenanceBackend(dspa)))
	maintenance, err := r.mlmdTrafficFingerprint(ctx, dspa, status.Attempt)
	require.NoError(t, err)
	require.Equal(t, status.TrafficFingerprint, maintenance)

	require.NoError(t, r.Create(ctx, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: "changed-policy", Namespace: dspa.Namespace,
	}}))
	status.Attempt.Step = mlmdRouteDrain
	dspa.Status.MLMDUpgrade = status
	require.NoError(t, r.Status().Update(ctx, dspa))
	_, held, err := r.reconcileMLMDDrain(ctx, dspa)
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))
	require.Equal(t, mlmdRestoreDrain, dspa.Status.MLMDUpgrade.Attempt.Step)
	require.Equal(t, "DrainBoundaryChanged", dspa.Status.MLMDUpgrade.Reason)
}

func TestMLMDDeferralWaitsForLegacyAPIToRestoreScheduler(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	dspa, api := legacyMLMDTestDSPA()
	api.Status = appsv1.DeploymentStatus{}
	require.NoError(t, r.Create(t.Context(), api))
	for _, step := range []string{mlmdRestoreDrain, mlmdRestoreScale} {
		status := &dspav1.MLMDUpgradeStatus{Attempt: &dspav1.MLMDUpgradeAttempt{
			Step: step, SourceAPI: &dspav1.MLMDUpgradeDeployment{Name: api.Name, UID: string(api.UID)},
			Drain: &dspav1.MLMDDrainCheckpoint{SnapshotUID: "snapshot", SchedulerPaused: true},
		}}
		require.NoError(t, r.advanceMLMDDrain(t.Context(), dspa, status))
		require.Equal(t, step, status.Attempt.Step)
		require.Nil(t, status.Attempt.Drain.Check)
	}
}

func TestMLMDDeletionStopsOnlyActiveReadChecksForTheDSPA(t *testing.T) {
	t.Setenv("DSPO_NAMESPACE", "operator")
	r := NewFakeController()
	ctx := t.Context()
	dspa, _ := legacyMLMDTestDSPA()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "active-read", Namespace: "operator", UID: "read-uid",
		Labels:      map[string]string{mlmdDSPAUIDLabel: string(dspa.UID), config.MLMDCheckLabel: "drain-check"},
		Annotations: map[string]string{mlmdDSPAName: dspa.Name, mlmdDSPANamespace: dspa.Namespace},
	}}
	require.NoError(t, r.Create(ctx, job))
	peer := job.DeepCopy()
	peer.Name, peer.UID, peer.ResourceVersion = "peer-read", "peer-read-uid", ""
	peer.Labels[mlmdDSPAUIDLabel] = "peer-dspa"
	require.NoError(t, r.Create(ctx, peer))
	complete := job.DeepCopy()
	complete.Name, complete.UID, complete.ResourceVersion = "complete-read", "complete-read-uid", ""
	require.NoError(t, r.Create(ctx, complete))
	complete.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, r.Status().Update(ctx, complete))

	pending, err := r.stopMLMDReadChecks(ctx, dspa)
	require.NoError(t, err)
	require.True(t, pending)
	require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(job), job)))
	pending, err = r.stopMLMDReadChecks(ctx, dspa)
	require.NoError(t, err)
	require.False(t, pending)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(peer), peer))
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(complete), complete))
}
