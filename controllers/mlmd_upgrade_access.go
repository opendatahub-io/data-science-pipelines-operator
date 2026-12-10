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
	"fmt"
	"os"
	"slices"
	"time"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdRBACReleaseConfig = "mlmd-upgrade-rbac"
	mlmdRBACResync        = time.Minute
	mlmdWriteGrantSeeded  = "MLMDWriteGrantSeeded"
)

var dspAPIWriteVerbs = []string{"create", "delete", "patch", "update"}

func (r *DSPAReconciler) mlmdRBACStage(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (string, error) {
	namespace := os.Getenv("DSPO_NAMESPACE")
	if namespace == "" || namespace == dspa.Namespace {
		return "", nil
	}
	rollout := &corev1.ConfigMap{}
	err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: mlmdRBACReleaseConfig}, rollout)
	if err != nil {
		return "", client.IgnoreNotFound(err)
	}
	switch stage := rollout.Data["stage"]; stage {
	case "seed", "enforce":
		return stage, nil
	default:
		return "", fmt.Errorf("unrecognized MLMD RBAC rollout stage")
	}
}

func (r *DSPAReconciler) mlmdWriteSubjects(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) ([]rbacv1.Subject, error) {
	bindings := &rbacv1.RoleBindingList{}
	if err := r.liveReader().List(ctx, bindings, client.InNamespace(dspa.Namespace)); err != nil {
		return nil, err
	}
	seen := make(map[rbacv1.Subject]struct{})
	for _, binding := range bindings.Items {
		ref := binding.RoleRef
		if ref.APIGroup != rbacv1.GroupName || ref.Kind != "ClusterRole" || (ref.Name != "admin" && ref.Name != "edit") {
			continue
		}
		for _, subject := range binding.Subjects {
			seen[subject] = struct{}{}
		}
	}
	var subjects []rbacv1.Subject
	for subject := range seen {
		subjects = append(subjects, subject)
	}
	slices.SortFunc(subjects, func(a, b rbacv1.Subject) int {
		return slices.Compare([]string{a.Kind, a.APIGroup, a.Namespace, a.Name}, []string{b.Kind, b.APIGroup, b.Namespace, b.Name})
	})
	return subjects, nil
}

func (r *DSPAReconciler) publishMLMDWriteGrantSeed(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, ready bool) error {
	condition := metav1.Condition{
		Type: mlmdWriteGrantSeeded, Status: metav1.ConditionTrue, ObservedGeneration: dspa.Generation,
		Reason: "GrantReconciled", Message: "The per-DSPA write Role and RoleBinding match the current project bindings.",
	}
	if !ready {
		condition.Status, condition.Reason = metav1.ConditionFalse, "GrantUnverified"
		condition.Message = "DSPO could not verify the replacement write grant."
	}
	base := dspa.DeepCopy()
	if !meta.SetStatusCondition(&dspa.Status.Conditions, condition) {
		return nil
	}
	return r.Status().Patch(ctx, dspa, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *DSPAReconciler) reconcileMLMDWriteBinding(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, suppressed bool) error {
	// Keep this write-only Role separate from existing user-access read grants.
	name := "ds-pipeline-api-write-" + dspa.Name
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: name}
	metadata := metav1.ObjectMeta{
		Name: name, Namespace: dspa.Namespace,
		Labels:          map[string]string{config.DSPVersionk8sLabel: dspa.Spec.DSPVersion},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))},
	}
	role := &rbacv1.Role{}
	rule := rbacv1.PolicyRule{
		APIGroups: []string{dspav1.GroupVersion.Group}, Resources: []string{"datasciencepipelinesapplications/api"},
		ResourceNames: []string{dspa.Name}, Verbs: dspAPIWriteVerbs,
	}
	switch err := r.liveReader().Get(ctx, key, role); {
	case apierrs.IsNotFound(err):
		if err := r.Create(ctx, &rbacv1.Role{ObjectMeta: *metadata.DeepCopy(), Rules: []rbacv1.PolicyRule{rule}}); err != nil {
			return err
		}
	case err != nil:
		return err
	case !ownedByThisDSPA(role, dspa) || !equality.Semantic.DeepEqual(role.Rules, []rbacv1.PolicyRule{rule}):
		return fmt.Errorf("DSPA write Role %s has unexpected ownership or permissions", key)
	}

	var subjects []rbacv1.Subject
	if !suppressed {
		var err error
		subjects, err = r.mlmdWriteSubjects(ctx, dspa)
		if err != nil {
			return err
		}
	}
	ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}
	binding := &rbacv1.RoleBinding{}
	switch err := r.liveReader().Get(ctx, key, binding); {
	case apierrs.IsNotFound(err):
		return r.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metadata, RoleRef: ref, Subjects: subjects})
	case err != nil:
		return err
	case !ownedByThisDSPA(binding, dspa) || binding.RoleRef != ref:
		return fmt.Errorf("DSPA write RoleBinding %s has unexpected ownership or role reference", key)
	}
	if equality.Semantic.DeepEqual(binding.Subjects, subjects) {
		return nil
	}
	base := binding.DeepCopy()
	binding.Subjects = subjects
	return r.Patch(ctx, binding, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// mlmdAggregateWritesRemoved checks the effective aggregated roles, rather
// than the release manifest, so aggregation-controller lag cannot start drain.
func (r *DSPAReconciler) mlmdAggregateWritesRemoved(ctx context.Context) (bool, error) {
	for _, roleName := range []string{"admin", "edit"} {
		role := &rbacv1.ClusterRole{}
		if err := r.liveReader().Get(ctx, client.ObjectKey{Name: roleName}, role); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		for _, rule := range role.Rules {
			if !includesRBAC(rule.APIGroups, dspav1.GroupVersion.Group) {
				continue
			}
			for _, candidate := range []string{"datasciencepipelinesapplications/api", "*/api"} {
				if includesRBAC(rule.Resources, candidate) && slices.ContainsFunc(dspAPIWriteVerbs, func(verb string) bool {
					return includesRBAC(rule.Verbs, verb)
				}) {
					return false, nil
				}
			}
		}
	}
	return true, nil
}

func includesRBAC(values []string, value string) bool {
	return slices.Contains(values, value) || slices.Contains(values, "*")
}

func restrictMLMDLegacyScheduleRules(original []rbacv1.PolicyRule) ([]rbacv1.PolicyRule, error) {
	var restricted []rbacv1.PolicyRule
	for _, rule := range original {
		if !includesRBAC(rule.APIGroups, "kubeflow.org") ||
			!slices.ContainsFunc(rule.Resources, func(resource string) bool {
				return resource == "*" || resource == "scheduledworkflows" || resource == "scheduledworkflows/finalizers"
			}) {
			restricted = append(restricted, rule)
			continue
		}
		if slices.Contains(rule.Resources, "*") || slices.Contains(rule.APIGroups, "*") || slices.Contains(rule.Verbs, "*") {
			return nil, fmt.Errorf("legacy API has wildcard schedule permissions")
		}
		otherGroups := slices.DeleteFunc(slices.Clone(rule.APIGroups), func(group string) bool {
			return group == "kubeflow.org"
		})
		if len(otherGroups) > 0 {
			other := rule
			other.APIGroups = otherGroups
			restricted = append(restricted, other)
		}
		scheduleResource := func(resource string) bool {
			return resource == "scheduledworkflows" || resource == "scheduledworkflows/finalizers"
		}
		other := rule
		other.APIGroups = []string{"kubeflow.org"}
		other.Resources = slices.DeleteFunc(slices.Clone(rule.Resources), scheduleResource)
		if len(other.Resources) > 0 {
			restricted = append(restricted, other)
		}
		rule.APIGroups = []string{"kubeflow.org"}
		rule.Resources = slices.DeleteFunc(slices.Clone(rule.Resources), func(resource string) bool {
			return !scheduleResource(resource)
		})
		rule.Verbs = slices.DeleteFunc(slices.Clone(rule.Verbs), func(verb string) bool {
			return verb == "create" || verb == "update" || verb == "patch"
		})
		if len(rule.Verbs) > 0 {
			restricted = append(restricted, rule)
		}
	}
	return restricted, nil
}

func (r *DSPAReconciler) loadMLMDLegacyRole(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (*rbacv1.Role, error) {
	role := &rbacv1.Role{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: apiServerDefaultResourceNamePrefix + dspa.Name}, role); err != nil {
		return nil, err
	}
	if !ownedByThisDSPA(role, dspa) {
		return nil, fmt.Errorf("the legacy API Role is not owned by the DSPA")
	}
	return role, nil
}

func (r *DSPAReconciler) patchMLMDLegacyRole(ctx context.Context, role *rbacv1.Role, uid string, from, to []rbacv1.PolicyRule) error {
	if string(role.UID) != uid {
		return fmt.Errorf("the legacy API Role was replaced during drain")
	}
	if equality.Semantic.DeepEqual(role.Rules, to) {
		return nil
	}
	if !equality.Semantic.DeepEqual(role.Rules, from) {
		return fmt.Errorf("the legacy API Role was edited during drain")
	}
	base := role.DeepCopy()
	role.Rules = to
	return r.Patch(ctx, role, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// Check the named KFP API permission for subjects from standard project
// bindings. Workflows and schedules are checked separately at admission.
func (r *DSPAReconciler) mlmdDenyProjectSubmissions(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (bool, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	subjects, err := r.mlmdWriteSubjects(ctx, dspa)
	if err != nil {
		return false, fmt.Errorf("list project subjects for the MLMD API write check: %w", err)
	}
	totalReviews := len(subjects) * len(dspAPIWriteVerbs)
	completedReviews := 0
	for _, subject := range subjects {
		spec := authorizationv1.SubjectAccessReviewSpec{
			Groups: []string{"system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: dspa.Namespace, Group: dspav1.GroupVersion.Group,
				Resource: "datasciencepipelinesapplications", Subresource: "api", Name: dspa.Name,
			},
		}
		switch subject.Kind {
		case rbacv1.UserKind:
			spec.User = subject.Name
		case rbacv1.GroupKind:
			spec.User = "ds-po:mlmd-project-access-probe"
			spec.Groups = append(spec.Groups, subject.Name)
		case rbacv1.ServiceAccountKind:
			spec.User = "system:serviceaccount:" + subject.Namespace + ":" + subject.Name
			spec.Groups = append(spec.Groups, "system:serviceaccounts", "system:serviceaccounts:"+subject.Namespace)
		default:
			return false, fmt.Errorf("unsupported subject kind %q in project RBAC", subject.Kind)
		}
		for _, verb := range dspAPIWriteVerbs {
			sar := &authorizationv1.SubjectAccessReview{Spec: *spec.DeepCopy()}
			sar.Spec.ResourceAttributes.Verb = verb
			if err := r.Create(ctx, sar); err != nil {
				return false, fmt.Errorf("check project API write denial after %d of %d SubjectAccessReviews: %w", completedReviews, totalReviews, err)
			}
			completedReviews++
			if sar.Status.Allowed || sar.Status.EvaluationError != "" {
				return false, nil
			}
		}
	}
	r.Log.V(1).Info("Verified MLMD project API write denial", "namespace", dspa.Namespace, "dspa", dspa.Name,
		"subjects", len(subjects), "reviews", completedReviews, "duration", time.Since(started))
	return true, nil
}
