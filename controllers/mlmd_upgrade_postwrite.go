// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/go-containerregistry/pkg/name"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdMigrating             = "Migrating"
	mlmdVerifyNative          = "VerifyingNative"
	mlmdMigrationJobFinalizer = "datasciencepipelinesapplications.opendatahub.io/mlmd-result"
	mlmdApprovedInputsVersion = 1
	mlmdCompletedMigrationTTL = int32(86400)
)

var errMLMDPreparationChanged = errors.New("the approved MLMD preparation ConfigMap changed")

func (r *DSPAReconciler) reconcileCompletedMLMDMigrationRetention(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) error {
	status := dspa.Status.MLMDUpgrade
	if status == nil || status.Phase != dspav1.MLMDUpgradeComplete || status.Attempt == nil {
		return nil
	}
	attempt := status.Attempt
	namespace := os.Getenv("DSPO_NAMESPACE")
	if attempt.Postwrite == nil || attempt.Step != string(dspav1.MLMDUpgradeComplete) ||
		attempt.DSPAUID == "" || attempt.DSPAUID != string(dspa.UID) || attempt.DatabaseIdentity == "" ||
		namespace == "" || namespace == dspa.Namespace {
		return nil
	}
	ref := attempt.Postwrite.Migration
	if ref.UID == "" || ref.Name != mlmdPrewriteJobName(attempt, "migrate") {
		return nil
	}
	job := &batchv1.Job{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, job); err != nil {
		return client.IgnoreNotFound(err)
	}
	if string(job.UID) != ref.UID || job.Labels[config.MLMDCheckLabel] != "migrate" ||
		job.Labels[mlmdDSPAUIDLabel] != attempt.DSPAUID || job.Annotations[mlmdDSPAName] != dspa.Name ||
		job.Annotations[mlmdDSPANamespace] != dspa.Namespace {
		return errors.New("the completed migration Job identity changed")
	}
	if !slices.ContainsFunc(job.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Status == corev1.ConditionTrue && condition.Type == batchv1.JobComplete
	}) {
		return errors.New("the recorded migration Job has no successful terminal condition")
	}

	// Retain only sanitized evidence in the operator namespace. The receipt has
	// no DSPA owner reference and survives Job or DSPA deletion.
	receipt := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: mlmdPrewriteJobName(attempt, "migration-result")},
		Immutable:  ptr.To(true),
		Data: map[string]string{
			"version": "1", "status": "complete", "schema": "native",
			"attemptID": attempt.ID, "dspaUID": attempt.DSPAUID, "databaseIdentity": attempt.DatabaseIdentity,
			"jobName": ref.Name, "jobUID": ref.UID,
		},
	}
	recorded := &corev1.ConfigMap{}
	err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(receipt), recorded)
	if apierrors.IsNotFound(err) {
		result, err := r.readMLMDDrainCheckResult(ctx, job)
		if err != nil {
			return err
		}
		if result.Version != 1 || result.Status != "complete" {
			return errors.New("the completed migration Job has no verified result to retain")
		}
		if err := r.Create(ctx, receipt); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !ptr.Deref(recorded.Immutable, false) || recorded.DeletionTimestamp != nil ||
		len(recorded.OwnerReferences) != 0 || !maps.Equal(recorded.Data, receipt.Data) {
		return errors.New("the retained migration completion receipt does not match the recorded Job")
	}

	if job.Spec.TTLSecondsAfterFinished != nil && !slices.Contains(job.Finalizers, mlmdMigrationJobFinalizer) {
		return nil
	}
	base := job.DeepCopy()
	if job.Spec.TTLSecondsAfterFinished == nil {
		job.Spec.TTLSecondsAfterFinished = ptr.To(mlmdCompletedMigrationTTL)
	}
	job.Finalizers = slices.DeleteFunc(job.Finalizers, func(value string) bool { return value == mlmdMigrationJobFinalizer })
	return r.Patch(ctx, job, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

type mlmdPostwriteInputs struct {
	profile                                       *mlmdCutoverProfile
	preparation                                   *corev1.ConfigMap
	migration, runtime, probe, read               *corev1.Secret
	address                                       string
	serverUUID                                    string
	availableBytes, sourceBytes, legacyTasksBytes uint64
}

func mlmdApprovedInputDigest(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode approved MLMD inputs: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func mlmdPreparationDataDigest(prepared *corev1.ConfigMap) (string, error) {
	return mlmdApprovedInputDigest(struct {
		Data       map[string]string `json:"data,omitempty"`
		BinaryData map[string][]byte `json:"binaryData,omitempty"`
	}{Data: prepared.Data, BinaryData: prepared.BinaryData})
}

func mlmdSnapshotApprovedInputs(dspa *dspav1.DataSciencePipelinesApplication, prepared *corev1.ConfigMap) (*dspav1.MLMDApprovedInputs, error) {
	if prepared == nil || prepared.UID == "" {
		return nil, fmt.Errorf("the approved MLMD preparation ConfigMap has no verified identity")
	}
	spec, err := mlmdApprovedInputDigest(dspa.Spec)
	if err != nil {
		return nil, err
	}
	data, err := mlmdPreparationDataDigest(prepared)
	if err != nil {
		return nil, err
	}
	return &dspav1.MLMDApprovedInputs{
		Version: mlmdApprovedInputsVersion, DSPASpecDigest: spec,
		PreparationUID: string(prepared.UID), PreparationDataDigest: data,
	}, nil
}

func mlmdApprovedDSPASpecMatches(dspa *dspav1.DataSciencePipelinesApplication, checkpoint *dspav1.MLMDPostwriteCheckpoint) (bool, error) {
	if checkpoint.ApprovedInputs == nil {
		return checkpoint.Generation == dspa.Generation, nil
	}
	if checkpoint.ApprovedInputs.Version != mlmdApprovedInputsVersion {
		return false, nil
	}
	digest, err := mlmdApprovedInputDigest(dspa.Spec)
	return err == nil && digest == checkpoint.ApprovedInputs.DSPASpecDigest, err
}

func mlmdApprovedPreparationMatches(prepared *corev1.ConfigMap, approvedVersion string, checkpoint *dspav1.MLMDPostwriteCheckpoint) (bool, error) {
	if prepared.UID == "" || prepared.DeletionTimestamp != nil {
		return false, nil
	}
	if checkpoint == nil || checkpoint.ApprovedInputs == nil {
		return prepared.ResourceVersion == approvedVersion, nil
	}
	approved := checkpoint.ApprovedInputs
	if approved.Version != mlmdApprovedInputsVersion || string(prepared.UID) != approved.PreparationUID {
		return false, nil
	}
	digest, err := mlmdPreparationDataDigest(prepared)
	return err == nil && digest == approved.PreparationDataDigest, err
}

func (r *DSPAReconciler) readMLMDPostwriteInputs(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, profile *mlmdCutoverProfile) (*mlmdPostwriteInputs, error) {
	data := profile.config.Data
	for _, image := range []string{"persistenceImage", "schedulerImage", "driverImage", "launcherImage"} {
		if _, err := name.NewDigest(data[image], name.StrictValidation); err != nil {
			return nil, nil
		}
	}
	if mlmdDatabaseIdentity(dspa) != attempt.DatabaseIdentity || attempt.DatabaseIdentity == "" {
		return nil, nil
	}
	if matches, err := r.mlmdManagedDatabaseBindingMatches(ctx, dspa, attempt); err != nil || !matches {
		return nil, err
	}
	var verifiedDatabase struct {
		ServerUUID string `json:"serverUUID"`
	}
	if err := json.Unmarshal(profile.secret.Data["profile.json"], &verifiedDatabase); err != nil || verifiedDatabase.ServerUUID == "" {
		return nil, nil
	}
	if dspa.Spec.APIServer == nil || !dspa.Spec.APIServer.Deploy || !dspa.Spec.APIServer.EnableRoute ||
		!ptr.Deref(dspa.Spec.PodToPodTLS, true) || len(validation.IsDNS1123Subdomain(data["candidateNetworkPolicy"])) != 0 {
		return nil, nil
	}
	policy := &networkingv1.NetworkPolicy{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: data["candidateNetworkPolicy"]}, policy); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil || selector.Empty() || policy.UID == "" || string(policy.UID) != data["candidateNetworkPolicyUID"] || policy.DeletionTimestamp != nil ||
		!selector.Matches(labels.Set{"app": mlmdCandidateName(attempt), "component": "data-science-pipelines", "dspa": dspa.Name, config.DSPVersionk8sLabel: dspa.Spec.DSPVersion}) ||
		!slices.Contains(policy.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) || !slices.Contains(policy.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) ||
		len(policy.Spec.Ingress) == 0 || slices.ContainsFunc(policy.Spec.Ingress, func(rule networkingv1.NetworkPolicyIngressRule) bool { return len(rule.From) == 0 }) {
		return nil, nil
	}
	if len(validation.IsDNS1123Subdomain(data["migrationSecret"])) != 0 ||
		len(validation.IsDNS1123Subdomain(data["runtimeSecret"])) != 0 ||
		len(validation.IsConfigMapKey(data["runtimePasswordKey"])) != 0 ||
		len(validation.IsDNS1123Subdomain(data["probeSecret"])) != 0 ||
		data["runtimeUsername"] == "" || data["runtimeUsername"] == data["legacyWriter"] ||
		data["runtimeUsername"] == data["mlmdReader"] || data["targetQualification"] == "" ||
		data["migrationSecret"] == profile.secret.Name || data["sourceMode"] != "single-user" {
		return nil, nil
	}
	prepared, err := r.getMLMDPreparation(ctx, profile.secret.Namespace, dspa)
	if err != nil || prepared == nil {
		return nil, err
	}
	matches, err := mlmdApprovedPreparationMatches(prepared, data["preparationResourceVersion"], attempt.Postwrite)
	if err != nil {
		return nil, err
	}
	if !matches {
		if attempt.Postwrite != nil {
			return nil, errMLMDPreparationChanged
		}
		return nil, nil
	}
	inputs := &mlmdPostwriteInputs{profile: profile, preparation: prepared, migration: &corev1.Secret{}, runtime: &corev1.Secret{}, probe: &corev1.Secret{}, read: &corev1.Secret{}}
	inputs.serverUUID = verifiedDatabase.ServerUUID
	if prepared.Data["targetImage"] != attempt.TargetImage ||
		data["migrationSecret"] == prepared.Data["preflightSecret"] {
		return nil, nil
	}
	inputs.address = prepared.Data["mlmdAddress"]
	inputs.availableBytes, _ = strconv.ParseUint(prepared.Data["availableBytes"], 10, 64)
	inputs.sourceBytes, _ = strconv.ParseUint(prepared.Data["mlmdDatabaseBytes"], 10, 64)
	if attempt.Postwrite != nil && managedMLMDPreparationFor(prepared, dspa) {
		inputs.availableBytes, inputs.sourceBytes = attempt.Postwrite.AvailableBytes, attempt.Postwrite.MLMDDatabaseBytes
		if inputs.availableBytes == 0 || inputs.sourceBytes == 0 {
			return nil, errors.New("missing authorized managed database capacity measurements")
		}
	}
	inputs.legacyTasksBytes, err = mlmdLegacyTasksBytes(prepared.Data)
	if err != nil {
		return nil, nil
	}
	if _, _, err := net.SplitHostPort(inputs.address); err != nil || inputs.availableBytes == 0 || inputs.sourceBytes == 0 {
		return nil, nil
	}
	for _, ref := range []struct {
		key    client.ObjectKey
		secret *corev1.Secret
		uid    string
	}{
		{client.ObjectKey{Namespace: profile.secret.Namespace, Name: data["migrationSecret"]}, inputs.migration, data["migrationSecretUID"]},
		{client.ObjectKey{Namespace: dspa.Namespace, Name: data["runtimeSecret"]}, inputs.runtime, data["runtimeSecretUID"]},
		{client.ObjectKey{Namespace: profile.secret.Namespace, Name: data["probeSecret"]}, inputs.probe, data["probeSecretUID"]},
	} {
		if err := r.liveReader().Get(ctx, ref.key, ref.secret); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		if ref.uid == "" || ref.uid != string(ref.secret.UID) || !ptr.Deref(ref.secret.Immutable, false) || ref.secret.DeletionTimestamp != nil {
			return nil, nil
		}
	}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: profile.secret.Namespace, Name: prepared.Data["preflightSecret"]}, inputs.read); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !ptr.Deref(inputs.read.Immutable, false) || inputs.read.DeletionTimestamp != nil ||
		(attempt.Prewrite != nil && string(inputs.read.UID) != attempt.Prewrite.ReadSecretUID) {
		return nil, nil
	}
	dsn, err := mysql.ParseDSN(strings.TrimSpace(string(inputs.migration.Data["mysql-dsn"])))
	runtimeDSN, runtimeErr := mysql.ParseDSN(strings.TrimSpace(string(inputs.migration.Data["runtime-dsn"])))
	fenceDSN, fenceErr := mysql.ParseDSN(strings.TrimSpace(string(profile.secret.Data["mysql-fence-dsn"])))
	backupDSN, backupErr := mysql.ParseDSN(strings.TrimSpace(string(profile.secret.Data["mysql-backup-dsn"])))
	readDSN, readErr := mysql.ParseDSN(strings.TrimSpace(string(inputs.read.Data["mysql-dsn"])))
	db := mlmdDatabaseEndpoint(dspa)
	if err != nil || dsn.Net != "tcp" || dsn.Addr != net.JoinHostPort(db.Host, db.Port) || dsn.DBName != db.DBName ||
		dsn.User == data["legacyWriter"] || dsn.User == data["mlmdReader"] || dsn.User == data["runtimeUsername"] ||
		dsn.TLSConfig != "true" || runtimeErr != nil || runtimeDSN.User != data["runtimeUsername"] ||
		runtimeDSN.Net != "tcp" || runtimeDSN.Addr != dsn.Addr || runtimeDSN.DBName != dsn.DBName || runtimeDSN.TLSConfig != "true" ||
		runtimeDSN.Passwd == "" || runtimeDSN.Passwd != string(inputs.runtime.Data[data["runtimePasswordKey"]]) ||
		len(inputs.probe.Data["token"]) == 0 || len(inputs.probe.Data["denied-token"]) == 0 ||
		len(inputs.probe.Data["fixture.json"]) == 0 || len(inputs.probe.Data["ca.crt"]) == 0 {
		return nil, nil
	}
	if fenceErr != nil || backupErr != nil || readErr != nil || fenceDSN.User == "" || backupDSN.User == "" || readDSN.User == "" ||
		slices.Contains([]string{fenceDSN.User, backupDSN.User, readDSN.User}, dsn.User) ||
		slices.Contains([]string{fenceDSN.User, backupDSN.User, readDSN.User}, runtimeDSN.User) {
		return nil, nil
	}
	return inputs, nil
}

func mlmdAuthorizeWrites(dspa *dspav1.DataSciencePipelinesApplication, now time.Time, inputs *mlmdPostwriteInputs) (*dspav1.MLMDUpgradeStatus, error) {
	status := dspa.Status.MLMDUpgrade
	if status == nil || status.Attempt == nil || status.Phase != dspav1.MLMDUpgradeDraining {
		return nil, nil
	}
	attempt := status.Attempt
	if attempt.Step != mlmdBackupVerified || attempt.Postwrite != nil || attempt.Prewrite == nil || attempt.DSPAUID != string(dspa.UID) ||
		attempt.Prewrite.Generation != dspa.Generation || attempt.Drain == nil || attempt.Drain.HistoricalDigest == "" ||
		dspa.DeletionTimestamp != nil || dspa.Labels[mlmdDeferLabel] == "true" || !now.Before(attempt.Prewrite.Deadline.Time) ||
		attempt.DatabaseIdentity != mlmdDatabaseIdentity(dspa) || !validMLMDMaintenanceArtifact(attempt.Prewrite.Backup) ||
		!validMLMDMaintenanceArtifact(attempt.Prewrite.FenceSnapshot) {
		return nil, nil
	}
	approved, err := mlmdSnapshotApprovedInputs(dspa, inputs.preparation)
	if err != nil {
		return nil, err
	}
	next := status.DeepCopy()
	next.Attempt.Postwrite = &dspav1.MLMDPostwriteCheckpoint{
		AuthorizedAt:       metav1.NewTime(now),
		Generation:         dspa.Generation,
		Migration:          dspav1.MLMDUpgradeJob{Name: mlmdPrewriteJobName(attempt, "migrate")},
		MigrationSecretUID: string(inputs.migration.UID),
		RuntimeSecretUID:   string(inputs.runtime.UID),
		ApprovedInputs:     approved,
	}
	if managedMLMDPreparationFor(inputs.preparation, dspa) {
		next.Attempt.Postwrite.AvailableBytes = inputs.availableBytes
		next.Attempt.Postwrite.MLMDDatabaseBytes = inputs.sourceBytes
	}
	next.Phase, next.Attempt.Step = dspav1.MLMDUpgradeMigrating, mlmdMigrating
	next.Reason, next.Message = mlmdMigrating, "Migration writes are authorized. Waiting for the pinned migration Job."
	return next, nil
}

func (r *DSPAReconciler) reconcileMLMDWriteAuthorization(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus, profile *mlmdCutoverProfile) error {
	if reason, message := mlmdManagedRuntimeRequirement(dspa); reason != "" {
		mlmdBeginPrewriteRestore(status)
		status.Reason, status.Message = reason, message
		return nil
	}
	attempt := status.Attempt
	if message := mlmdTargetImageMismatch(dspa, attempt, profile); message != "" {
		mlmdBeginPrewriteRestore(status)
		status.Reason, status.Message = "TargetImagesUnqualified", message
		return nil
	}
	inputs, err := r.readMLMDPostwriteInputs(ctx, dspa, attempt, profile)
	if err != nil {
		return err
	}
	if inputs == nil || attempt.Drain.HistoricalDigest == "" {
		status.Message = "Backup verified. Waiting for pinned target credentials, target qualification and source validation evidence."
		return nil
	}
	result, err := r.reconcileMLMDPostwriteJob(ctx, dspa, attempt, &attempt.Prewrite.Job, inputs, "authorize")
	if err != nil || result == nil {
		return err
	}
	if result.Status != "fenced" {
		mlmdBeginPrewriteRestore(status)
		return nil
	}
	if managedMLMDPreparationFor(inputs.preparation, dspa) {
		api := &appsv1.Deployment{}
		if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.SourceAPI.Name}, api); err != nil {
			return err
		}
		if !ownedByThisDSPA(api, dspa) || string(api.UID) != attempt.SourceAPI.UID {
			mlmdBeginPrewriteRestore(status)
			return nil
		}
		measureCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		available, sourceBytes, reason, err := r.measureMLMDManagedCapacity(measureCtx, dspa, api, inputs.preparation.Data, inputs.read)
		cancel()
		if err != nil {
			status.Reason = reason
			status.Message = "Waiting for fresh managed database capacity measurements before authorizing migration writes."
			return nil
		}
		inputs.availableBytes, inputs.sourceBytes = available, sourceBytes
	}
	// The outer optimistic-lock patch must use this exact version. A status or
	// metadata change, including the defer label, invalidates the decision.
	live := &dspav1.DataSciencePipelinesApplication{}
	if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(dspa), live); err != nil {
		return err
	}
	if live.UID != dspa.UID || live.ResourceVersion != dspa.ResourceVersion {
		return fmt.Errorf("the DSPA changed during MLMD write authorization")
	}
	if matches, err := r.mlmdManagedDatabaseBindingMatches(ctx, live, attempt); err != nil || !matches {
		return err
	}
	next, err := mlmdAuthorizeWrites(live, time.Now(), inputs)
	if err != nil {
		return err
	}
	if next != nil {
		*status = *next
	}
	return nil
}

func mlmdPostwriteJob(dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, jobRef *dspav1.MLMDUpgradeJob, inputs *mlmdPostwriteInputs, mode string) *batchv1.Job {
	check := attempt.DeepCopy()
	check.Job = jobRef
	credentials := inputs.migration
	checksBackup := mode == "authorize" || mode == "migrate"
	if !checksBackup {
		credentials = inputs.read
	}
	profile := &mlmdPreflightProfile{targetImage: attempt.TargetImage, secret: credentials.Name,
		classify: true, customCA: len(credentials.Data["ca.crt"]) > 0}
	job := mlmdPreflightJob(credentials.Namespace, dspa, check, profile)
	job.Labels[config.MLMDCheckLabel] = mode
	job.Spec.ActiveDeadlineSeconds = ptr.To(int64(inputs.profile.budget / time.Second))
	job.Spec.TTLSecondsAfterFinished = nil
	pod := &job.Spec.Template.Spec
	container := &pod.Containers[0]
	if mode != "verify-native" {
		pod.AutomountServiceAccountToken = ptr.To(true)
		pod.ServiceAccountName = attempt.Drain.CheckAccount
	}
	base := "--mysql-dsn-file=/scratch/dsn"
	script := `umask 077; cp /credentials/mysql-dsn /scratch/dsn; `
	switch mode {
	case "smoke-schedule", "api-schedule":
		container.Args = []string{script + `exec /bin/mlmd-migrate "$@" >/dev/termination-log`, "schedule", base,
			"--schedule-inventory", "--namespace=" + dspa.Namespace, "--deployment=" + attempt.SourceAPI.Name}
	case "authorize":
		container.Args = []string{script + `exec /bin/mlmd-migrate "$@" >/dev/termination-log`, "check", base,
			"--gate-only", "--namespace=" + dspa.Namespace, "--deployment=" + attempt.SourceAPI.Name, "--recurring-deployment=" + attempt.Scheduler.Name}
	case "migrate":
		job.Finalizers = []string{mlmdMigrationJobFinalizer}
		job.Spec.BackoffLimit = ptr.To(int32(2))
		container.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
		args := []string{base, "--namespace=" + dspa.Namespace, "--deployment=" + attempt.SourceAPI.Name,
			"--recurring-deployment=" + attempt.Scheduler.Name, "--mlmd-tls", "--mlmd-address=" + inputs.address,
			"--source-single-user", "--multi-user=false", "--available-disk-bytes=" + strconv.FormatUint(inputs.availableBytes, 10),
			"--mlmd-database-bytes=" + strconv.FormatUint(inputs.sourceBytes, 10)}
		if inputs.legacyTasksBytes > 0 {
			args = append(args, "--legacy-tasks-bytes="+strconv.FormatUint(inputs.legacyTasksBytes, 10))
		}
		if len(inputs.migration.Data["mlmd-headers"]) > 0 {
			pod.Volumes[0].Secret.Items = append(pod.Volumes[0].Secret.Items, corev1.KeyToPath{Key: "mlmd-headers", Path: "mlmd-headers"})
			script += `cp /credentials/mlmd-headers /scratch/mlmd-headers; `
			args = append(args, "--mlmd-header-file=/scratch/mlmd-headers")
		}
		container.Args = append([]string{script + `exec /scratch/mlmd-maintenance migration-result "$@"`, "migrate", inputs.profile.config.Data["approvedSkips"]}, args...)
	}
	init := *container.DeepCopy()
	init.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("64Mi")
	init.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("256Mi")
	init.Name = "verify-backup"
	init.Image = inputs.profile.config.Data["image"]
	init.Command = []string{"/bin/mlmd-maintenance"}
	data := inputs.profile.config.Data
	init.Args = []string{"verify-backup", "--credentials=/verify", "--scratch=/scratch",
		"--attempt=" + attempt.ID, "--database-identity=" + attempt.DatabaseIdentity, "--namespace=" + dspa.Namespace,
		"--api=" + attempt.SourceAPI.Name, "--api-uid=" + attempt.SourceAPI.UID,
		"--scheduler=" + attempt.Scheduler.Name, "--scheduler-uid=" + attempt.Scheduler.UID,
		"--legacy-writer=" + data["legacyWriter"], "--mlmd-reader=" + data["mlmdReader"],
		"--mlmd-database-identity=" + data["mlmdDatabaseIdentity"],
		"--snapshot-version=" + attempt.Prewrite.FenceSnapshot.VersionID, "--snapshot-sha256=" + attempt.Prewrite.FenceSnapshot.Digest,
		"--backup-version=" + attempt.Prewrite.Backup.VersionID, "--backup-sha256=" + attempt.Prewrite.Backup.Digest,
		"--minimum-retention=" + inputs.profile.budget.String(), "--result=/dev/termination-log"}
	if mode == "migrate" {
		init.Args = append(init.Args, "--install-runner")
	}
	if mode == "authorize" {
		init.Args = append(init.Args, "--runtime-user="+data["runtimeUsername"])
	}
	init.Env = nil
	init.VolumeMounts = []corev1.VolumeMount{{Name: "verification", MountPath: "/verify", ReadOnly: true}, {Name: "scratch", MountPath: "/scratch"}}
	pod.InitContainers = []corev1.Container{init}
	items := []corev1.KeyToPath{{Key: "profile.json", Path: "profile.json"}}
	migrationItems := []corev1.KeyToPath{{Key: "mysql-dsn", Path: "mysql-dsn"}}
	if checksBackup {
		migrationItems = append(migrationItems, corev1.KeyToPath{Key: "s3-access-key", Path: "s3-access-key"}, corev1.KeyToPath{Key: "s3-secret-key", Path: "s3-secret-key"})
		if len(inputs.migration.Data["s3-ca.crt"]) > 0 {
			migrationItems = append(migrationItems, corev1.KeyToPath{Key: "s3-ca.crt", Path: "s3-ca.crt"})
		}
	} else {
		pod.InitContainers[0].Args[0] = "verify-database"
	}
	if mode == "authorize" {
		migrationItems = append(migrationItems, corev1.KeyToPath{Key: "runtime-dsn", Path: "runtime-dsn"})
	}
	if profile.customCA {
		migrationItems = append(migrationItems, corev1.KeyToPath{Key: "ca.crt", Path: "mysql-ca.crt"})
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "verification", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: ptr.To(int32(0444)),
		Sources: []corev1.VolumeProjection{
			{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: inputs.profile.secret.Name}, Items: items}},
			{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: credentials.Name}, Items: migrationItems}},
		},
	}}})
	return job
}

func (r *DSPAReconciler) reconcileMLMDPostwriteJob(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, ref **dspav1.MLMDUpgradeJob, inputs *mlmdPostwriteInputs, mode string) (*mlmdDrainCheckResult, error) {
	jobName := mlmdPrewriteJobName(attempt, strings.ToLower(mode))
	if *ref == nil {
		*ref = &dspav1.MLMDUpgradeJob{Name: jobName}
		return nil, nil
	}
	if (*ref).Name != jobName {
		return nil, fmt.Errorf("post-write Job name does not match the recorded action")
	}
	expected := mlmdPostwriteJob(dspa, attempt, *ref, inputs, mode)
	live := &batchv1.Job{}
	err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(expected), live)
	if apierrors.IsNotFound(err) && (*ref).UID == "" {
		return nil, r.ensureMLMDPreflightJob(ctx, expected)
	}
	if err != nil {
		return nil, err
	}
	if live.DeletionTimestamp != nil || (mode == "migrate" && !slices.Contains(live.Finalizers, mlmdMigrationJobFinalizer)) ||
		((*ref).UID != "" && (*ref).UID != string(live.UID)) || !matchesMLMDPostwriteJob(live, expected) {
		return nil, fmt.Errorf("MLMD Job identity or specification changed")
	}
	(*ref).UID = string(live.UID)
	if !mlmdJobFinished(live) {
		return nil, nil
	}
	if !slices.ContainsFunc(live.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue
	}) {
		return &mlmdDrainCheckResult{Status: "failed"}, nil
	}
	if mode == "verify-native" {
		report, err := r.readMLMDPreflightResult(ctx, live)
		return &mlmdDrainCheckResult{Version: report.Version, Status: report.Status, Schema: report.Schema}, err
	}
	return r.readMLMDDrainCheckResult(ctx, live)
}

func matchesMLMDPostwriteJob(actual, expected *batchv1.Job) bool {
	pod, template := actual.Spec.Template.Spec.DeepCopy(), expected.Spec.Template.Spec.DeepCopy()
	if len(pod.InitContainers) != 1 || len(pod.Volumes) != len(template.Volumes) ||
		ptr.Deref(actual.Spec.BackoffLimit, -1) != *expected.Spec.BackoffLimit ||
		actual.Spec.TTLSecondsAfterFinished != nil {
		return false
	}
	a, e := pod.InitContainers[0], template.InitContainers[0]
	if a.Name != e.Name || a.Image != e.Image || !slices.Equal(a.Command, e.Command) || !slices.Equal(a.Args, e.Args) ||
		!equality.Semantic.DeepEqual(a.VolumeMounts, e.VolumeMounts) ||
		!equality.Semantic.DeepEqual(pod.Volumes[len(pod.Volumes)-1], template.Volumes[len(template.Volumes)-1]) {
		return false
	}
	// Check the common container and pod inputs with the existing matcher.
	actual, expected = actual.DeepCopy(), expected.DeepCopy()
	for _, job := range []*batchv1.Job{actual, expected} {
		job.Spec.Template.Spec.InitContainers = nil
		job.Spec.Template.Spec.Volumes = job.Spec.Template.Spec.Volumes[:2]
	}
	return matchesMLMDPreflightJob(actual, expected)
}

func (r *DSPAReconciler) reconcileMLMDPostwrite(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (result ctrl.Result, held bool, reconcileErr error) {
	status := dspa.Status.MLMDUpgrade.DeepCopy()
	attempt := status.Attempt
	checkpoint := attempt.Postwrite
	poll := ctrl.Result{RequeueAfter: mlmdPollInterval}
	hold := func(reason, message string) (ctrl.Result, bool, error) {
		status.Reason, status.Message = reason, message
		return poll, true, r.commitMLMDStatus(ctx, dspa, status)
	}
	if checkpoint.AuthorizedAt.IsZero() || attempt.DSPAUID != string(dspa.UID) || attempt.Prewrite == nil || attempt.Drain == nil ||
		attempt.SourceAPI == nil || attempt.Scheduler == nil {
		return hold("CutoverRecoveryRequired", "The authorized DSPA or its cutover checkpoint could not be verified.")
	}
	// Close using the saved Route identity even if inputs used only for forward
	// validation have disappeared or the DSPA has changed since authorization.
	switch attempt.Step {
	case mlmdCloseFailedReopen:
		closeErr := r.closeMLMDReopenedAccess(ctx, dspa, status)
		statusErr := r.commitMLMDStatus(ctx, dspa, status)
		return poll, true, errors.Join(closeErr, statusErr)
	case mlmdVerifyReopened:
		if checkpoint.ReopenDeadline != nil {
			// Verification API calls and retries share the persisted deadline.
			// controller-runtime ignores RequeueAfter when a reconcile returns an error.
			deadline := checkpoint.ReopenDeadline.Time
			defer func() {
				remaining := time.Until(deadline)
				if reconcileErr != nil {
					r.Log.Error(reconcileErr, "Cannot reconcile MLMD public reopening", "dspa", client.ObjectKeyFromObject(dspa))
					result = ctrl.Result{RequeueAfter: max(time.Second, min(mlmdPollInterval, remaining))}
					reconcileErr = nil
				} else if attempt.Step == mlmdVerifyReopened && result.RequeueAfter > 0 {
					result.RequeueAfter = min(result.RequeueAfter, max(time.Millisecond, remaining))
				}
			}()
		}
		if mlmdReopenVerificationElapsed(checkpoint) {
			expireMLMDReopenVerification(status)
			commitCtx, cancel := context.WithTimeout(ctx, mlmdPollInterval)
			defer cancel()
			return ctrl.Result{RequeueAfter: time.Millisecond}, true, r.commitMLMDStatus(commitCtx, dspa, status)
		}
		if checkpoint.ReopenDeadline == nil {
			// Older checkpoints can already be public, including when the Route
			// patch succeeded before the previous status update was persisted.
			route, err := r.liveMLMDRoute(ctx, dspa)
			if err != nil {
				return poll, true, err
			}
			if !equality.Semantic.DeepEqual(mlmdRouteCurrentBackend(route), mlmdMaintenanceBackend(dspa)) {
				snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
				if err != nil {
					return poll, true, err
				}
				if string(route.UID) != snapshot.RouteUID || route.Spec.Host != snapshot.Host ||
					!equality.Semantic.DeepEqual(mlmdRouteCurrentBackend(route), snapshot.Original) {
					return poll, true, fmt.Errorf("the recorded DSPA Route changed during reopening")
				}
				checkpoint.ReopenDeadline = ptr.To(metav1.NewTime(time.Now().Add(mlmdReopenVerificationBudget)))
				status.MaintenanceActive = false
				return poll, true, r.commitMLMDStatus(ctx, dspa, status)
			}
		} else {
			verificationCtx, cancel := context.WithDeadline(ctx, checkpoint.ReopenDeadline.Time)
			defer cancel()
			ctx = verificationCtx
		}
	}
	specMatches, err := mlmdApprovedDSPASpecMatches(dspa, checkpoint)
	if err != nil {
		return poll, true, err
	}
	if !specMatches || attempt.DatabaseIdentity != mlmdDatabaseIdentity(dspa) {
		return hold("CutoverRecoveryRequired", "The approved DSPA spec or database identity changed.")
	}
	if dspa.DeletionTimestamp != nil {
		return hold("CutoverRecoveryRequired", "DSPA deletion requires recovery of the authorized cutover. Existing Jobs retain their configured deadline.")
	}
	if dspa.Labels[mlmdDeferLabel] == "true" && status.Reason == attempt.Step {
		status.Message = "The defer label arrived after migration writes were authorized. Cutover remains in progress."
	}
	profile, err := r.readMLMDCutoverProfile(ctx, dspa, attempt)
	if err != nil {
		return poll, true, err
	}
	if profile == nil || string(profile.config.UID) != attempt.Prewrite.ProfileUID || string(profile.secret.UID) != attempt.Prewrite.SecretUID {
		return hold("CutoverRecoveryRequired", "The approved cutover profile is unavailable.")
	}
	inputs, err := r.readMLMDPostwriteInputs(ctx, dspa, attempt, profile)
	if errors.Is(err, errMLMDPreparationChanged) {
		return hold("CutoverRecoveryRequired", "The preflight ConfigMap no longer matches the approved revision or data and identity.")
	}
	if err != nil {
		return poll, true, err
	}
	if inputs == nil || checkpoint.MigrationSecretUID != string(inputs.migration.UID) || checkpoint.RuntimeSecretUID != string(inputs.runtime.UID) {
		return hold("CutoverRecoveryRequired", "The approved migration or target runtime binding is unavailable.")
	}
	if checkpoint.ApprovedInputs == nil {
		// Both legacy revision checks passed. Commit the baseline before taking any forward action.
		checkpoint.ApprovedInputs, err = mlmdSnapshotApprovedInputs(dspa, inputs.preparation)
		if err != nil {
			return poll, true, err
		}
		return poll, true, r.commitMLMDStatus(ctx, dspa, status)
	}
	if attempt.Step != mlmdMigrating && attempt.Step != mlmdVerifyNative {
		return r.reconcileMLMDTarget(ctx, dspa, status, inputs)
	}
	verified, err := r.mlmdPrewriteBoundary(ctx, dspa, attempt)
	if err != nil {
		return poll, true, err
	}
	source := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.SourceAPI.Name}, source); err != nil {
		return poll, true, err
	}
	digest, err := mlmdLegacyAPISpecDigest(source)
	if err != nil {
		return poll, true, err
	}
	stopped, err := r.mlmdDeploymentPodsStopped(ctx, dspa, source)
	if err != nil {
		return poll, true, err
	}
	if !verified || !stopped || !ownedByThisDSPA(source, dspa) || string(source.UID) != attempt.SourceAPI.UID ||
		digest != attempt.Prewrite.APISpecDigest || ptr.Deref(source.Spec.Replicas, 1) != 0 || source.Status.ObservedGeneration < source.Generation {
		return hold("CutoverRecoveryRequired", "The verified writer isolation changed during cutover.")
	}
	switch attempt.Step {
	case mlmdMigrating:
		ref := &checkpoint.Migration
		result, err := r.reconcileMLMDPostwriteJob(ctx, dspa, attempt, &ref, inputs, "migrate")
		if apierrors.IsNotFound(err) && checkpoint.Migration.UID != "" {
			return hold("MigrationRecoveryRequired", "The recorded migration Job disappeared. Its outcome is unknown.")
		}
		if err != nil {
			return poll, true, err
		}
		if result != nil {
			if result.Version != 1 || result.Status != "complete" {
				return hold("MigrationRecoveryRequired", "The migration Job did not return verified completion. Maintenance remains active.")
			}
			attempt.Step = mlmdVerifyNative
			status.Reason, status.Message = mlmdVerifyNative, "Migration Job completed. Checking the native schema."
		}
	case mlmdVerifyNative:
		result, err := r.reconcileMLMDPostwriteJob(ctx, dspa, attempt, &checkpoint.Check, inputs, "verify-native")
		if err != nil {
			return poll, true, err
		}
		if result != nil {
			if result.Version != 1 || result.Status != "classified" || result.Schema != "native" {
				return hold("MigrationRecoveryRequired", "The authorized database did not verify as native.")
			}
			checkpoint.Check = nil
			attempt.Step, status.Phase = mlmdStageCandidate, dspav1.MLMDUpgradeValidating
			status.Reason, status.Message = mlmdStageCandidate, "Native schema verified. Preparing isolated target validation."
		}
	}
	return poll, true, r.commitMLMDStatus(ctx, dspa, status)
}
