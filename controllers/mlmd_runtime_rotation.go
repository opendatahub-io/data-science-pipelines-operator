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
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const mlmdRuntimeRequestPrefix = "mlmd-runtime-rotation-"
const mlmdRuntimeVerificationMaxAge = 5 * time.Minute

func (r *DSPAReconciler) reconcileMLMDRuntimeRotation(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (ctrl.Result, error) {
	status := dspa.Status.MLMDUpgrade
	if status == nil || status.Phase != dspav1.MLMDUpgradeComplete || status.Attempt == nil || dspa.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	attempt := status.Attempt
	if attempt.Postwrite == nil || attempt.Prewrite == nil || attempt.DSPAUID != string(dspa.UID) {
		return ctrl.Result{}, nil
	}
	namespace := os.Getenv("DSPO_NAMESPACE")
	if namespace == "" || namespace == dspa.Namespace {
		return ctrl.Result{}, nil
	}
	request := &corev1.Secret{}
	requestKey := client.ObjectKey{Namespace: namespace, Name: mlmdRuntimeRequestPrefix + string(dspa.UID)}
	if err := r.liveReader().Get(ctx, requestKey, request); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	replacement := dspav1.MLMDRuntimeCredential{
		SecretName: string(request.Data["secretName"]), SecretUID: string(request.Data["secretUID"]),
	}
	if active := attempt.Postwrite.RuntimeCredential; active != nil && *active == replacement {
		return ctrl.Result{}, nil
	}
	if request.UID == "" || request.DeletionTimestamp != nil || !ptr.Deref(request.Immutable, false) ||
		replacement.SecretUID == "" || len(validation.IsDNS1123Subdomain(replacement.SecretName)) != 0 {
		return ctrl.Result{}, fmt.Errorf("the rotation request must be immutable and identify the replacement Secret by name and UID")
	}
	if attempt.SourceAPI == nil || attempt.Scheduler == nil || attempt.DatabaseIdentity == "" || attempt.DatabaseIdentity != mlmdDatabaseIdentity(dspa) {
		return ctrl.Result{}, fmt.Errorf("the completed rotation does not match the authorized database and source identities")
	}
	if matches, err := r.mlmdManagedDatabaseBindingMatches(ctx, dspa, attempt); err != nil || !matches {
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, fmt.Errorf("the authorized managed database binding changed")
	}
	profile, err := r.readMLMDCutoverProfile(ctx, dspa, attempt)
	if err != nil {
		return ctrl.Result{}, err
	}
	if profile == nil || string(profile.config.UID) != attempt.Prewrite.ProfileUID || string(profile.secret.UID) != attempt.Prewrite.SecretUID ||
		profile.config.DeletionTimestamp != nil || profile.secret.DeletionTimestamp != nil {
		return ctrl.Result{}, fmt.Errorf("rotation requires the original protected cutover profile and database identity")
	}
	activeName := profile.config.Data["runtimeSecret"]
	if active := attempt.Postwrite.RuntimeCredential; active != nil {
		activeName = active.SecretName
	}
	if replacement.SecretName == activeName {
		return ctrl.Result{}, fmt.Errorf("the replacement Secret must have a different name to trigger an API rollout")
	}
	secret := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: replacement.SecretName}, secret); err != nil {
		return ctrl.Result{}, fmt.Errorf("read the replacement runtime Secret: %w", err)
	}
	dsn, err := mysql.ParseDSN(strings.TrimSpace(string(request.Data["mysql-dsn"])))
	endpoint := mlmdDatabaseEndpoint(dspa)
	if string(secret.UID) != replacement.SecretUID || !ptr.Deref(secret.Immutable, false) || secret.DeletionTimestamp != nil ||
		err != nil || dsn.Net != "tcp" || dsn.Addr != net.JoinHostPort(endpoint.Host, endpoint.Port) || dsn.DBName != endpoint.DBName ||
		dsn.User != profile.config.Data["runtimeUsername"] || dsn.TLSConfig != "true" || dsn.AllowFallbackToPlaintext ||
		dsn.Passwd == "" || dsn.Passwd != string(secret.Data[profile.config.Data["runtimePasswordKey"]]) {
		return ctrl.Result{}, fmt.Errorf("the replacement Secret and TLS connection must match the approved runtime account and database")
	}

	job := mlmdRuntimeRotationJob(dspa, attempt, profile, request)
	live := &batchv1.Job{}
	err = r.liveReader().Get(ctx, client.ObjectKeyFromObject(job), live)
	poll := ctrl.Result{RequeueAfter: mlmdPollInterval}
	if apierrors.IsNotFound(err) {
		return poll, r.ensureMLMDPreflightJob(ctx, job)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if live.UID == "" || live.DeletionTimestamp != nil || !matchesMLMDPreflightJob(live, job) ||
		ptr.Deref(live.Spec.BackoffLimit, -1) != 0 || live.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		return ctrl.Result{}, fmt.Errorf("runtime credential verification Job identity or specification changed")
	}
	if !mlmdJobFinished(live) {
		return poll, nil
	}
	if !slices.ContainsFunc(live.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue
	}) || live.Status.CompletionTime == nil || time.Since(live.Status.CompletionTime.Time) > mlmdRuntimeVerificationMaxAge {
		return ctrl.Result{}, fmt.Errorf("the replacement runtime credential did not complete recent database verification")
	}
	result, err := r.readMLMDDrainCheckResult(ctx, live)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !mlmdPrewriteResultMatches(attempt, result, "database-verified") {
		return ctrl.Result{}, fmt.Errorf("the replacement runtime credential lacks a verified database result")
	}
	currentRequest := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, requestKey, currentRequest); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if currentRequest.UID != request.UID || currentRequest.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	next := status.DeepCopy()
	next.Attempt.Postwrite.RuntimeCredential = &replacement
	if err := r.commitMLMDStatus(ctx, dspa, next); err != nil {
		return poll, err
	}
	return ctrl.Result{Requeue: true}, nil
}

func mlmdRuntimeRotationJob(dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, profile *mlmdCutoverProfile, request *corev1.Secret) *batchv1.Job {
	identity := sha256.Sum256([]byte(attempt.ID + "/" + string(request.UID)))
	check := attempt.DeepCopy()
	check.Job = &dspav1.MLMDUpgradeJob{Name: fmt.Sprintf("mlmd-runtime-%x", identity[:16])}
	job := mlmdPreflightJob(request.Namespace, dspa, check, &mlmdPreflightProfile{
		targetImage: profile.config.Data["image"], secret: request.Name, classify: true,
	})
	job.Labels[config.MLMDCheckLabel] = "runtime-rotation"
	configureMLMDMaintenanceJob(job, dspa, attempt, profile, "verify-database")
	// Mount only the candidate DSN and the original database identity and CA.
	// The Job never receives the old password or maintenance account access.
	items := []corev1.KeyToPath{{Key: "profile.json", Path: "profile.json"}}
	if len(profile.secret.Data["mysql-ca.crt"]) != 0 {
		items = append(items, corev1.KeyToPath{Key: "mysql-ca.crt", Path: "mysql-ca.crt"})
	}
	job.Spec.Template.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: ptr.To(int32(0444)), Sources: []corev1.VolumeProjection{
			{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: profile.secret.Name}, Items: items}},
			{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: request.Name}, Items: []corev1.KeyToPath{{Key: "mysql-dsn", Path: "mysql-dsn"}}}},
		},
	}}
	return job
}
