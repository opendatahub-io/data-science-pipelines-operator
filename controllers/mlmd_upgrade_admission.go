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
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies,verbs=get;create;delete;patch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicybindings,verbs=get;create;delete

func mlmdTrustedWorkflowWriters(value string) []string {
	users := strings.Fields(value)
	if len(users) == 0 {
		return nil
	}
	for _, user := range users {
		parts := strings.Split(user, ":")
		if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" ||
			len(validation.IsDNS1123Label(parts[2])) != 0 || len(validation.IsDNS1123Subdomain(parts[3])) != 0 {
			return nil
		}
	}
	slices.Sort(users)
	return slices.Compact(users)
}

func (r *DSPAReconciler) mlmdHasDedicatedNamespace(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (bool, error) {
	installations := &dspav1.DataSciencePipelinesApplicationList{}
	if err := r.liveReader().List(ctx, installations, client.InNamespace(dspa.Namespace)); err != nil {
		return false, err
	}
	return len(installations.Items) == 1 && installations.Items[0].UID == dspa.UID, nil
}

func mlmdAdmissionResources(dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, users []string) (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding) {
	metadata := metav1.ObjectMeta{
		Name:        "mlmd-drain-" + attempt.ID,
		Labels:      map[string]string{mlmdDSPAUIDLabel: string(dspa.UID)},
		Annotations: map[string]string{mlmdDSPAName: dspa.Name, mlmdDSPANamespace: dspa.Namespace},
	}
	namespace := &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": dspa.Namespace}}
	match := func() *admissionv1.MatchResources {
		return &admissionv1.MatchResources{
			NamespaceSelector: namespace.DeepCopy(), ObjectSelector: &metav1.LabelSelector{},
			MatchPolicy: ptr.To(admissionv1.Equivalent),
		}
	}
	rule := func(group string, resources ...string) admissionv1.NamedRuleWithOperations {
		return admissionv1.NamedRuleWithOperations{RuleWithOperations: admissionv1.RuleWithOperations{
			Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
			Rule: admissionv1.Rule{
				APIGroups: []string{group}, APIVersions: []string{"*"}, Resources: resources,
				Scope: ptr.To(admissionv1.NamespacedScope),
			},
		}}
	}
	constraints := match()
	constraints.ResourceRules = []admissionv1.NamedRuleWithOperations{
		rule("argoproj.io", "workflows", "cronworkflows", "workfloweventbindings"),
		rule("kubeflow.org", "scheduledworkflows"),
	}
	// The release receipt only permits qualified service account usernames.
	encoded, _ := json.Marshal(users)
	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: *metadata.DeepCopy(),
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionv1.Fail), MatchConstraints: constraints,
			Validations: []admissionv1.Validation{{
				Expression: "request.userInfo.username in " + string(encoded),
				Message:    mlmdAdmissionMessage(attempt),
				Reason:     ptr.To(metav1.StatusReasonForbidden),
			}},
		},
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metadata,
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: policy.Name, MatchResources: match(),
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	return policy, binding
}

func mlmdAdmissionMessage(attempt *dspav1.MLMDUpgradeAttempt) string {
	return "MLMD drain restricts Workflow and schedule writes for attempt " + attempt.ID
}

func (r *DSPAReconciler) reconcileMLMDAdmission(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, install bool) (bool, error) {
	return r.reconcileMLMDAdmissionPolicy(ctx, dspa, attempt, install, false, false)
}

func (r *DSPAReconciler) reconcileMLMDTargetAdmission(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, allowAPICreate bool) (bool, error) {
	return r.reconcileMLMDAdmissionPolicy(ctx, dspa, attempt, false, true, allowAPICreate)
}

func (r *DSPAReconciler) reconcileMLMDAdmissionPolicy(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, install, cutover, allowAPICreate bool) (bool, error) {
	users, err := r.mlmdQualifiedWorkflowWriters(ctx, dspa, attempt)
	if err != nil {
		return false, err
	}
	if len(users) == 0 {
		return false, fmt.Errorf("release qualification lacks trusted Workflow writers")
	}
	policy, binding := mlmdAdmissionResources(dspa, attempt, users)
	baseSpec := policy.Spec.DeepCopy()
	if cutover {
		identity, _ := json.Marshal("system:serviceaccount:" + dspa.Namespace + ":" + attempt.SourceAPI.Name)
		policy.Spec.Validations[0].Expression += " || (request.userInfo.username == " + string(identity) +
			" && request.operation == 'CREATE' && request.resource.group == 'argoproj.io' && request.resource.resource == 'workflows')"
	}
	cutoverSpec := policy.Spec.DeepCopy()
	if !allowAPICreate {
		policy.Spec = *baseSpec.DeepCopy()
	}
	livePolicy := &admissionv1.ValidatingAdmissionPolicy{}
	liveBinding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	for _, object := range []struct{ live, expected client.Object }{{livePolicy, policy}, {liveBinding, binding}} {
		if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(object.expected), object.live); err != nil {
			if apierrors.IsNotFound(err) {
				if !install {
					return false, nil
				}
				err := r.Create(ctx, object.expected)
				return false, client.IgnoreAlreadyExists(err)
			}
			return false, err
		}
		if !mlmdAdmissionOwnedBy(object.live, dspa) || object.live.GetDeletionTimestamp() != nil {
			return false, fmt.Errorf("MLMD drain admission resource %s changed identity", object.live.GetName())
		}
	}
	if !equality.Semantic.DeepEqual(liveBinding.Spec, binding.Spec) {
		return false, fmt.Errorf("MLMD drain admission configuration changed")
	}
	if !equality.Semantic.DeepEqual(livePolicy.Spec, policy.Spec) {
		if !cutover || (!equality.Semantic.DeepEqual(livePolicy.Spec, *baseSpec) && !equality.Semantic.DeepEqual(livePolicy.Spec, *cutoverSpec)) {
			return false, fmt.Errorf("MLMD drain admission configuration changed")
		}
		base := livePolicy.DeepCopy()
		livePolicy.Spec = policy.Spec
		return false, r.Patch(ctx, livePolicy, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	}
	// A policy object alone does not prove that the API server has activated
	// its binding. Exercise admission without persisting a Workflow.
	err = r.Create(ctx, mlmdAdmissionProbe(dspa.Namespace), client.DryRunAll)
	if apierrors.IsForbidden(err) && strings.Contains(err.Error(), mlmdAdmissionMessage(attempt)) {
		return true, nil
	}
	return false, err
}

func mlmdAdmissionProbe(namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata":   map[string]any{"generateName": "mlmd-admission-probe-", "namespace": namespace},
		"spec": map[string]any{"entrypoint": "probe", "templates": []any{map[string]any{
			"name": "probe", "suspend": map[string]any{},
		}}},
	}}
}

func mlmdAdmissionOwnedBy(object client.Object, dspa *dspav1.DataSciencePipelinesApplication) bool {
	return object.GetLabels()[mlmdDSPAUIDLabel] == string(dspa.UID) &&
		object.GetAnnotations()[mlmdDSPAName] == dspa.Name &&
		object.GetAnnotations()[mlmdDSPANamespace] == dspa.Namespace
}

func (r *DSPAReconciler) removeMLMDAdmission(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) error {
	// Cluster-scoped admission resources cannot be owned by a DSPA. Remove
	// the binding first, and verify the installation identity before deletion.
	key := client.ObjectKey{Name: "mlmd-drain-" + attempt.ID}
	for _, object := range []client.Object{&admissionv1.ValidatingAdmissionPolicyBinding{}, &admissionv1.ValidatingAdmissionPolicy{}} {
		if err := r.liveReader().Get(ctx, key, object); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if !mlmdAdmissionOwnedBy(object, dspa) {
			return fmt.Errorf("cannot remove an unowned MLMD admission resource %s", key.Name)
		}
		uid := object.GetUID()
		if err := client.IgnoreNotFound(r.Delete(ctx, object, client.Preconditions{UID: &uid})); err != nil {
			return err
		}
	}
	return nil
}

func (r *DSPAReconciler) mlmdQualifiedWorkflowWriters(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) ([]string, error) {
	receipt := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: os.Getenv("DSPO_NAMESPACE"), Name: "mlmd-drain-qualified-" + string(dspa.UID)}
	if err := r.liveReader().Get(ctx, key, receipt); err != nil {
		return nil, err
	}
	if string(receipt.UID) != attempt.Drain.QualificationUID || !ptr.Deref(receipt.Immutable, false) {
		return nil, fmt.Errorf("MLMD drain qualification changed")
	}
	return mlmdTrustedWorkflowWriters(receipt.Data["trustedWorkflowWriters"]), nil
}
