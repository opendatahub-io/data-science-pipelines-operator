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
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/uuid"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdDSPAName      = "datasciencepipelinesapplications.opendatahub.io/dspa-name"
	mlmdDSPANamespace = "datasciencepipelinesapplications.opendatahub.io/dspa-namespace"
	mlmdDSPAUIDLabel  = "datasciencepipelinesapplications.opendatahub.io/dspa-uid"
	mlmdMaxPreflights = 4
	mlmdPollInterval  = 10 * time.Second

	mlmdPersistenceDeploymentRequired = "PersistenceDeploymentRequired"
	mlmdSchedulerDeploymentRequired   = "SchedulerDeploymentRequired"
	mlmdPreflightTLSRequired          = "PreflightTLSRequired"
)

type mlmdPreflightProfile struct {
	managedDatabaseBinding, managedDatabaseImage  string
	managedDatabaseRuntimeDigests                 []string
	targetImage, address, secret                  string
	availableBytes, sourceBytes, legacyTasksBytes uint64
	fingerprint                                   string
	classify, customCA, headers                   bool
	scheduler                                     *dspav1.MLMDUpgradeDeployment
}

func mlmdTargetImageMatchesRelease(image string) bool {
	return mlmdImageMatchesRelease(image, config.ResolveImage(config.APIServerImagePath))
}

func mlmdImageMatchesRelease(image, configured string) bool {
	if _, err := name.NewDigest(configured, name.StrictValidation); err != nil {
		// The release-qualified profile supplies a digest even when the
		// operator default is a development tag.
		return true
	}
	return mlmdSameImageDigest(image, configured)
}

func mlmdSameImageDigest(left, right string) bool {
	a, err := name.NewDigest(left, name.StrictValidation)
	b, otherErr := name.NewDigest(right, name.StrictValidation)
	return err == nil && otherErr == nil && a.DigestStr() == b.DigestStr()
}

// mlmdTargetImageMismatch checks the handoff to ordinary reconciliation before
// cutover commits. An authorized attempt continues using its pinned profile.
func mlmdTargetImageMismatch(dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, profile *mlmdCutoverProfile) string {
	data := profile.config.Data
	if data["targetQualification"] == "" {
		return "The cutover profile must identify the release qualification for its target image set."
	}
	api := ptr.Deref(dspa.Spec.APIServer, dspav1.APIServer{})
	persistence := ptr.Deref(dspa.Spec.PersistenceAgent, dspav1.PersistenceAgent{})
	scheduler := ptr.Deref(dspa.Spec.ScheduledWorkflow, dspav1.ScheduledWorkflow{})
	for _, operand := range []struct {
		label, configPath, approved, override string
	}{
		{"API server", config.APIServerImagePath, attempt.TargetImage, api.Image},
		{"persistence agent", config.PersistenceAgentImagePath, data["persistenceImage"], persistence.Image},
		{"scheduler", config.ScheduledWorkflowImagePath, data["schedulerImage"], scheduler.Image},
		{"driver", config.DriverImagePath, data["driverImage"], api.ArgoDriverImage},
		{"launcher", config.LauncherImagePath, data["launcherImage"], api.ArgoLauncherImage},
	} {
		configured := config.ResolveImage(operand.configPath)
		if !mlmdImageMatchesRelease(operand.approved, configured) {
			return fmt.Sprintf("The approved %s image digest differs from the operator's release digest.", operand.label)
		}
		effective := operand.override
		setStringDefault(configured, &effective)
		if !mlmdSameImageDigest(effective, operand.approved) {
			return fmt.Sprintf("Ordinary reconciliation must select the approved digest-pinned %s image.", operand.label)
		}
	}
	if attempt.ManagedDatabaseImage != "" {
		databaseImage := config.ResolveImage(config.MariaDBImagePath)
		if dspa.Spec.Database != nil && dspa.Spec.Database.MariaDB != nil && dspa.Spec.Database.MariaDB.Image != "" {
			databaseImage = dspa.Spec.Database.MariaDB.Image
		}
		qualified, err := name.NewDigest(attempt.ManagedDatabaseImage, name.StrictValidation)
		if err != nil || databaseImage != qualified.Name() {
			return "Ordinary reconciliation must retain the qualified managed MariaDB image reference."
		}
	}
	return ""
}

func (r *DSPAReconciler) getMLMDPreparation(ctx context.Context, namespace string, dspa *dspav1.DataSciencePipelinesApplication) (*corev1.ConfigMap, error) {
	if namespace == "" || namespace == dspa.Namespace || dspa.UID == "" {
		return nil, nil
	}
	profile := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: namespace, Name: "mlmd-upgrade-" + string(dspa.UID)}
	if err := r.liveReader().Get(ctx, key, profile); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return profile, nil
}

func (r *DSPAReconciler) readMLMDProfile(ctx context.Context, namespace string, dspa *dspav1.DataSciencePipelinesApplication, api *appsv1.Deployment, classify bool) (result *mlmdPreflightProfile, blockedReason string, err error) {
	profile, err := r.getMLMDPreparation(ctx, namespace, dspa)
	if err != nil || mlmdDatabaseIdentity(dspa) == "" {
		return nil, "", err
	}
	if profile == nil {
		return nil, "", nil
	}
	d := profile.Data
	runtimeDigests := strings.Fields(d["managedDatabaseRuntimeDigests"])
	var databaseBinding string
	if mlmdManagedDatabase(dspa) {
		var reason string
		databaseBinding, reason, err = r.mlmdManagedDatabaseBinding(ctx, dspa, d["managedDatabaseImage"], runtimeDigests...)
		if err != nil || reason != "" {
			return nil, reason, err
		}
	}
	spec := &mlmdPreflightProfile{targetImage: d["targetImage"], address: d["mlmdAddress"], secret: d["preflightSecret"], classify: classify}
	if _, err := name.NewDigest(spec.targetImage, name.StrictValidation); err != nil {
		return nil, "", nil
	}
	if !mlmdTargetImageMatchesRelease(spec.targetImage) {
		return nil, "", nil
	}
	if len(validation.IsDNS1123Subdomain(spec.secret)) != 0 {
		return nil, "", nil
	}
	db := mlmdDatabaseEndpoint(dspa)
	var sourceIdentity string
	if api != nil {
		sourceIdentity = fmt.Sprintf("%s/%d", api.UID, api.Generation)
	}
	if databaseBinding != "" {
		sourceIdentity += "/" + databaseBinding
		spec.managedDatabaseBinding = databaseBinding
		spec.managedDatabaseImage = d["managedDatabaseImage"]
		spec.managedDatabaseRuntimeDigests = runtimeDigests
	}
	if !classify {
		spec.availableBytes, _ = strconv.ParseUint(d["availableBytes"], 10, 64)
		spec.sourceBytes, _ = strconv.ParseUint(d["mlmdDatabaseBytes"], 10, 64)
		spec.legacyTasksBytes, err = mlmdLegacyTasksBytes(d)
		if err != nil {
			return nil, "", nil
		}
		if spec.availableBytes == 0 || spec.sourceBytes == 0 {
			return nil, "", nil
		}
		source, err := r.verifyMLMDSource(ctx, dspa, api, d["sourceImage"], d["sourceImageDigest"], spec.address)
		if err != nil || source == "" {
			return nil, "", err
		}
		scheduler := &appsv1.Deployment{}
		key := client.ObjectKey{Namespace: dspa.Namespace, Name: scheduledWorkflowDefaultResourceNamePrefix + dspa.Name}
		if err := r.liveReader().Get(ctx, key, scheduler); err != nil {
			if apierrs.IsNotFound(err) {
				return nil, mlmdSchedulerDeploymentRequired, nil
			}
			return nil, "", err
		}
		if !ownedByThisDSPA(scheduler, dspa) {
			return nil, mlmdSchedulerDeploymentRequired, nil
		}
		spec.scheduler = &dspav1.MLMDUpgradeDeployment{
			Name: scheduler.Name, UID: string(scheduler.UID), Replicas: ptr.Deref(scheduler.Spec.Replicas, 1),
		}
		sourceIdentity += fmt.Sprintf("/%s/%s", source, scheduler.UID)
	}
	secret := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: spec.secret}, secret); err != nil {
		return nil, "", client.IgnoreNotFound(err)
	}
	if binding := secret.Annotations[mlmdCredentialBinding]; binding != "" &&
		(!ownsMLMDPreflightCredential(profile, secret) || binding != databaseBinding || mlmdCredentialPending(secret)) {
		return nil, "PreflightCredentialsUnavailable", nil
	}
	dsn, err := mysql.ParseDSN(strings.TrimSpace(string(secret.Data["mysql-dsn"])))
	if err != nil || dsn.Net != "tcp" || dsn.Addr != net.JoinHostPort(db.Host, db.Port) || dsn.DBName != db.DBName {
		return nil, "", nil
	}
	if dsn.TLS == nil || dsn.TLS.InsecureSkipVerify || dsn.TLS.ServerName == "" || dsn.AllowFallbackToPlaintext {
		return nil, mlmdPreflightTLSRequired, nil
	}
	spec.customCA = len(secret.Data["ca.crt"]) > 0
	spec.headers = !classify && len(secret.Data["mlmd-headers"]) > 0
	spec.fingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s/%s/%s/%d/%t",
		profile.UID, profile.ResourceVersion, secret.UID, secret.ResourceVersion, sourceIdentity, dspa.UID, dspa.Generation, classify))))
	return spec, "", nil
}

func mlmdManagedRuntimeRequirement(dspa *dspav1.DataSciencePipelinesApplication) (reason, message string) {
	if dspa.Spec.ScheduledWorkflow != nil && !dspa.Spec.ScheduledWorkflow.Deploy {
		return mlmdSchedulerDeploymentRequired, "MLMD cutover requires scheduledWorkflow.deploy to be enabled."
	}
	if dspa.Spec.PersistenceAgent != nil && !dspa.Spec.PersistenceAgent.Deploy {
		return mlmdPersistenceDeploymentRequired, "MLMD cutover requires persistenceAgent.deploy to be enabled."
	}
	return "", ""
}

func (r *DSPAReconciler) reconcileMLMDPreflight(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, api *appsv1.Deployment, classify bool, status *dspav1.MLMDUpgradeStatus) (ctrl.Result, error) {
	slow := ctrl.Result{RequeueAfter: mlmdHeldRequeue}
	block := func(reason, message string) (ctrl.Result, error) {
		status.Phase = dspav1.MLMDUpgradePreflightBlocked
		status.Reason = reason
		status.Message = message
		status.Attempt = nil
		return slow, nil
	}
	if !classify {
		if reason, message := mlmdManagedRuntimeRequirement(dspa); reason != "" {
			return block(reason, message)
		}
	}
	namespace := os.Getenv("DSPO_NAMESPACE")
	if !classify && mlmdManagedDatabase(dspa) && api != nil && ownedByThisDSPA(api, dspa) {
		reason, message, err := r.reconcileManagedMLMDPreparation(ctx, namespace, dspa, api)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason != "" {
			return block(reason, message)
		}
	}
	profile, blockedReason, err := r.readMLMDProfile(ctx, namespace, dspa, api, classify)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("read MLMD preflight preparation: %w", err)
	}
	switch blockedReason {
	case mlmdManagedDatabaseUnverified:
		return block(blockedReason, "Verify the managed MariaDB Service, Deployment, PVC, and pinned image in the upgrade preparation profile.")
	case mlmdSchedulerDeploymentRequired:
		return block(blockedReason, "MLMD cutover requires an existing scheduler Deployment owned by this DSPA.")
	case "PreflightCredentialsUnavailable":
		return block(blockedReason, "The generated read-only credential no longer matches the verified managed database.")
	case mlmdPreflightTLSRequired:
		return block(blockedReason, "The preflight MySQL DSN must verify the server certificate and hostname. Set tls=true and disable plaintext fallback.")
	}
	if profile == nil {
		return block("PreflightProfileUnavailable", "The database preflight profile or live source identity could not be verified.")
	}
	poll := ctrl.Result{RequeueAfter: mlmdPollInterval}
	attempt := status.Attempt
	if attempt == nil || attempt.Job == nil || attempt.DSPAUID != string(dspa.UID) || attempt.InputFingerprint != profile.fingerprint {
		id := uuid.NewString()
		step := mlmdPreflightStep
		if classify {
			step = mlmdClassifyStep
		}
		status.Attempt = &dspav1.MLMDUpgradeAttempt{
			ID: id, DSPAUID: string(dspa.UID), Step: step,
			TargetImage: profile.targetImage, InputFingerprint: profile.fingerprint,
			DatabaseIdentity: mlmdDatabaseIdentity(dspa), FreshCandidate: status.FreshCandidate,
			ManagedDatabaseBinding: profile.managedDatabaseBinding, ManagedDatabaseImage: profile.managedDatabaseImage,
			ManagedDatabaseRuntimeDigests: profile.managedDatabaseRuntimeDigests,
			Scheduler:                     profile.scheduler, Job: &dspav1.MLMDUpgradeJob{Name: "mlmd-preflight-" + id},
		}
		if api != nil {
			status.Attempt.SourceAPI = &dspav1.MLMDUpgradeDeployment{
				Name: api.Name, UID: string(api.UID), Replicas: ptr.Deref(api.Spec.Replicas, 1),
			}
		}
		return ctrl.Result{Requeue: true}, nil
	}
	expected := mlmdPreflightJob(namespace, dspa, attempt, profile)
	job := &batchv1.Job{}
	err = r.liveReader().Get(ctx, client.ObjectKeyFromObject(expected), job)
	if apierrs.IsNotFound(err) {
		if attempt.Job.UID == "" {
			return poll, r.ensureMLMDPreflightJob(ctx, expected)
		}
		// A read-only Job can be repeated after its retained result expires.
		status.Attempt = nil
		return ctrl.Result{Requeue: true}, nil
	}
	if err != nil && !apierrs.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if !matchesMLMDPreflightJob(job, expected) || (attempt.Job.UID != "" && attempt.Job.UID != string(job.UID)) {
		status.Phase = dspav1.MLMDUpgradePreflightBlocked
		status.Reason = "PreflightJobIdentityUnknown"
		status.Message = "The recorded preflight Job could not be verified."
		return slow, nil
	}
	attempt.Job.UID = string(job.UID)
	status.Reason = "PreflightRunning"
	status.Message = "Running read-only checks before applying target operands."
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobFailed:
			status.Phase = dspav1.MLMDUpgradePreflightBlocked
			status.Reason = "PreflightFailed"
			status.Message = "The read-only preflight Job failed. Inspect it in the operator namespace."
			return slow, nil
		case batchv1.JobComplete:
			result, err := r.readMLMDPreflightResult(ctx, job)
			if err != nil {
				return ctrl.Result{}, err
			}
			if classify {
				if result.Status == "classified" && (result.Schema == "native" || result.Schema == "fresh" && status.FreshCandidate) {
					status.FreshCandidate, attempt.FreshCandidate = false, false
					status.Phase = dspav1.MLMDUpgradeComplete
					status.Reason = "NativeSchemaConfirmed"
					status.Message = "The database schema does not require MLMD migration."
					if result.Schema == "fresh" {
						status.Reason = "FreshSchemaConfirmed"
					}
					return ctrl.Result{Requeue: true}, nil
				}
				status.Phase = dspav1.MLMDUpgradePreflightBlocked
				status.Reason = "SourceIdentityUnknown"
				status.Message = "The database schema or legacy operands could not be safely classified. Verify the original installation."
				return slow, nil
			}
			status.Phase = dspav1.MLMDUpgradePreflightBlocked
			if result.Status != "validated" || result.Schema != "migrationRequired" {
				status.Reason = "PreflightResultUnverified"
				status.Message = "The preflight Job did not report a qualified legacy schema."
				return slow, nil
			}
			status.Reason = "DrainBoundaryUnqualified"
			status.Message = "Source preflight passed. The release RBAC and internal reporting boundary must be qualified before drain."
			return r.prepareMLMDDrain(ctx, dspa, status)
		}
	}
	return poll, nil
}

func mlmdLegacyTasksBytes(data map[string]string) (uint64, error) {
	if raw := data["legacyTasksBytes"]; raw != "" {
		return strconv.ParseUint(raw, 10, 64)
	}
	return 0, nil
}

func mlmdPreflightJob(namespace string, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, profile *mlmdPreflightProfile) *batchv1.Job {
	labels := map[string]string{
		config.MLMDCheckLabel: "preflight", mlmdDSPAUIDLabel: attempt.DSPAUID,
		"dsp-version": "v2", "component": "data-science-pipelines",
	}
	script := `umask 077; cp /credentials/mysql-dsn /scratch/dsn; `
	items := []corev1.KeyToPath{{Key: "mysql-dsn", Path: "mysql-dsn"}}
	args := []string{"preflight", "validate", "--source-only", "--mysql-dsn-file=/scratch/dsn"}
	var env []corev1.EnvVar
	if profile.classify {
		env = append(env, corev1.EnvVar{Name: "KFP_MLMD_ADDRESS", Value: ""})
	} else {
		args = append(args,
			"--mlmd-tls", "--mlmd-address="+profile.address,
			fmt.Sprintf("--available-disk-bytes=%d", profile.availableBytes),
			fmt.Sprintf("--mlmd-database-bytes=%d", profile.sourceBytes),
		)
	}
	if profile.legacyTasksBytes > 0 {
		args = append(args, fmt.Sprintf("--legacy-tasks-bytes=%d", profile.legacyTasksBytes))
	}
	if profile.headers {
		items = append(items, corev1.KeyToPath{Key: "mlmd-headers", Path: "mlmd-headers"})
		script += `cp /credentials/mlmd-headers /scratch/mlmd-headers; `
		args = append(args, "--mlmd-header-file=/scratch/mlmd-headers")
	}
	if profile.customCA {
		items = append(items, corev1.KeyToPath{Key: "ca.crt", Path: "ca.crt"})
		env = append(env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/credentials/ca.crt"})
	}
	script += `exec /bin/mlmd-migrate "$@" > /dev/termination-log`
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: attempt.Job.Name, Namespace: namespace, Labels: labels,
			Annotations: map[string]string{mlmdDSPAName: dspa.Name, mlmdDSPANamespace: dspa.Namespace},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To(int32(0)), ActiveDeadlineSeconds: ptr.To(int64(180)), TTLSecondsAfterFinished: ptr.To(int32(86400)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr.To(false),
					RestartPolicy:                corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name: "preflight", Image: profile.targetImage,
						Command: []string{"/bin/sh", "-ec"},
						Args:    append([]string{script}, args...), Env: env,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "credentials", MountPath: "/credentials", ReadOnly: true},
							{Name: "scratch", MountPath: "/scratch"},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "credentials", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName: profile.secret, DefaultMode: ptr.To(int32(0444)), Items: items,
						}}},
						{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
					},
				},
			},
		},
	}
}

func matchesMLMDPreflightJob(actual, expected *batchv1.Job) bool {
	pod := actual.Spec.Template.Spec
	if actual.Labels[mlmdDSPAUIDLabel] != expected.Labels[mlmdDSPAUIDLabel] || actual.Labels[config.MLMDCheckLabel] != expected.Labels[config.MLMDCheckLabel] ||
		actual.Annotations[mlmdDSPAName] != expected.Annotations[mlmdDSPAName] ||
		actual.Annotations[mlmdDSPANamespace] != expected.Annotations[mlmdDSPANamespace] ||
		len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || len(pod.Volumes) != 2 ||
		ptr.Deref(pod.AutomountServiceAccountToken, true) != ptr.Deref(expected.Spec.Template.Spec.AutomountServiceAccountToken, true) ||
		(expected.Spec.Template.Spec.ServiceAccountName != "" && pod.ServiceAccountName != expected.Spec.Template.Spec.ServiceAccountName) ||
		ptr.Deref(actual.Spec.ActiveDeadlineSeconds, 0) != *expected.Spec.ActiveDeadlineSeconds {
		return false
	}
	a, e := pod.Containers[0], expected.Spec.Template.Spec.Containers[0]
	return a.Image == e.Image && a.Name == e.Name && slices.Equal(a.Command, e.Command) && slices.Equal(a.Args, e.Args) &&
		equality.Semantic.DeepEqual(a.Env, e.Env) && equality.Semantic.DeepEqual(a.VolumeMounts, e.VolumeMounts) &&
		equality.Semantic.DeepEqual(pod.Volumes, expected.Spec.Template.Spec.Volumes)
}

func (r *DSPAReconciler) ensureMLMDPreflightJob(ctx context.Context, job *batchv1.Job) error {
	r.mlmdPreflightMu.Lock()
	defer r.mlmdPreflightMu.Unlock()
	jobs := &batchv1.JobList{}
	if err := r.liveReader().List(ctx, jobs, client.InNamespace(job.Namespace), client.HasLabels{config.MLMDCheckLabel}); err != nil {
		return err
	}
	active := 0
	for _, current := range jobs.Items {
		if mlmdJobFinished(&current) {
			continue
		}
		if current.Labels[mlmdDSPAUIDLabel] == job.Labels[mlmdDSPAUIDLabel] {
			return nil
		}
		active++
	}
	if active < mlmdMaxPreflights {
		err := r.Create(ctx, job)
		if !apierrs.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

func mlmdJobFinished(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Status == corev1.ConditionTrue && (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed)
	})
}

func (r *DSPAReconciler) stopMLMDReadChecks(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (bool, error) {
	namespace := os.Getenv("DSPO_NAMESPACE")
	if namespace == "" || namespace == dspa.Namespace || dspa.UID == "" {
		return false, nil
	}
	jobs := &batchv1.JobList{}
	if err := r.liveReader().List(ctx, jobs, client.InNamespace(namespace),
		client.MatchingLabels{mlmdDSPAUIDLabel: string(dspa.UID)}, client.HasLabels{config.MLMDCheckLabel}); err != nil {
		return false, err
	}
	pending := false
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.Annotations[mlmdDSPAName] != dspa.Name || job.Annotations[mlmdDSPANamespace] != dspa.Namespace || mlmdJobFinished(job) {
			continue
		}
		switch job.Labels[config.MLMDCheckLabel] {
		case "preflight", mlmdBackupReadiness, "schedule-inventory", "drain-check", "validate-drain", "source":
			pending = true
			if job.DeletionTimestamp == nil {
				uid := job.UID
				if err := client.IgnoreNotFound(r.Delete(ctx, job, client.Preconditions{UID: &uid},
					client.PropagationPolicy(metav1.DeletePropagationForeground))); err != nil {
					return true, err
				}
			}
		}
	}
	return pending, nil
}

type mlmdPreflightResult struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
	Schema  string `json:"schema"`
}

func (r *DSPAReconciler) readMLMDPreflightResult(ctx context.Context, job *batchv1.Job) (mlmdPreflightResult, error) {
	pods := &corev1.PodList{}
	if err := r.liveReader().List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.ControllerUidLabel: string(job.UID)}); err != nil {
		return mlmdPreflightResult{}, err
	}
	for _, pod := range pods.Items {
		owner := metav1.GetControllerOf(&pod)
		if owner == nil || owner.Kind != "Job" || owner.UID != job.UID || pod.Status.Phase != corev1.PodSucceeded {
			continue
		}
		for _, container := range pod.Status.ContainerStatuses {
			terminated := container.State.Terminated
			if container.Name != "preflight" || terminated == nil || terminated.ExitCode != 0 {
				continue
			}
			var result mlmdPreflightResult
			if json.Unmarshal([]byte(terminated.Message), &result) == nil && result.Version == 1 {
				return result, nil
			}
		}
	}
	return mlmdPreflightResult{}, nil
}
