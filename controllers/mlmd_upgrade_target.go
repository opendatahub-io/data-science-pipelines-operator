// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package controllers

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"

	mf "github.com/manifestival/manifestival"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/util"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdStageCandidate          = "StagingCandidate"
	mlmdCheckCandidate          = "CheckingCandidate"
	mlmdStopForRestart          = "StoppingCandidateForRestart"
	mlmdCheckRestarted          = "CheckingRestartedCandidate"
	mlmdRunSmoke                = "RunningNativeSmoke"
	mlmdCheckSmokeSchedules     = "CheckingSmokeSchedules"
	mlmdPromoteTarget           = "PromotingTarget"
	mlmdCheckCanonical          = "CheckingCanonicalAPI"
	mlmdCheckCanonicalSchedules = "CheckingCanonicalSchedules"
	mlmdReopenScheduler         = "RestoringScheduler"
	mlmdReopenAccess            = "RestoringAccess"
	mlmdVerifyReopened          = "VerifyingAccess"
	mlmdCloseFailedReopen       = "ClosingUnverifiedAccess"
	mlmdCleanupTarget           = "CleaningUpValidation"
)

func mlmdCandidateName(attempt *dspav1.MLMDUpgradeAttempt) string {
	return "mlmd-candidate-" + attempt.ID
}

func (r *DSPAReconciler) mlmdProbe(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, ref **dspav1.MLMDUpgradeJob, inputs *mlmdPostwriteInputs, step, mode, host string) (*mlmdDrainCheckResult, error) {
	name := mlmdPrewriteJobName(attempt, step)
	if *ref == nil {
		*ref = &dspav1.MLMDUpgradeJob{Name: name}
		return nil, nil
	}
	if (*ref).Name != name {
		return nil, fmt.Errorf("validation Job does not match the committed action")
	}
	check := attempt.DeepCopy()
	check.Job = *ref
	job := mlmdPreflightJob(inputs.probe.Namespace, dspa, check, &mlmdPreflightProfile{
		targetImage: inputs.profile.config.Data["image"], secret: inputs.probe.Name, classify: true,
	})
	job.Labels[config.MLMDCheckLabel] = step
	job.Spec.TTLSecondsAfterFinished = nil
	pod := &job.Spec.Template.Spec
	serverName := apiServerDefaultResourceNamePrefix + dspa.Name + "." + dspa.Namespace + ".svc"
	if mode == "reopened" {
		serverName = strings.TrimSuffix(host, ":443")
	}
	if mode == "smoke" {
		pod.ServiceAccountName, pod.AutomountServiceAccountToken = attempt.Drain.CheckAccount, ptr.To(true)
		job.Spec.ActiveDeadlineSeconds = ptr.To(int64(600))
		job.Finalizers = []string{mlmdMigrationJobFinalizer}
	}
	container := &pod.Containers[0]
	container.Command = []string{"/bin/mlmd-maintenance"}
	container.Args = []string{"probe", mode, "https://" + host, serverName, dspa.Namespace, attempt.ID, inputs.probe.Namespace}
	container.Env = nil
	container.VolumeMounts[0].MountPath = "/probe"
	pod.Volumes[0].Secret.Items = []corev1.KeyToPath{{Key: "token", Path: "token"}, {Key: "ca.crt", Path: "ca.crt"}, {Key: "fixture.json", Path: "fixture.json"}}
	if mode == "reopened" {
		pod.Volumes[0].Secret.Items = append(pod.Volumes[0].Secret.Items, corev1.KeyToPath{Key: "denied-token", Path: "denied-token"})
	}

	live := &batchv1.Job{}
	err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(job), live)
	if apierrors.IsNotFound(err) && (*ref).UID == "" {
		if mode == "smoke" {
			if err := r.ensureMLMDSmokeClaim(ctx, dspa, attempt, inputs.probe.Namespace); err != nil {
				return nil, err
			}
		}
		return nil, r.ensureMLMDPreflightJob(ctx, job)
	}
	if err != nil {
		return nil, err
	}
	if live.DeletionTimestamp != nil || (mode == "smoke" && !slices.Contains(live.Finalizers, mlmdMigrationJobFinalizer)) ||
		((*ref).UID != "" && (*ref).UID != string(live.UID)) || !matchesMLMDPreflightJob(live, job) ||
		ptr.Deref(live.Spec.BackoffLimit, -1) != 0 {
		return nil, fmt.Errorf("validation Job identity or specification changed")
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
	return r.readMLMDDrainCheckResult(ctx, live)
}

func (r *DSPAReconciler) mlmdRuntimeDatabase(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (*dspav1.ExternalDB, error) {
	status := dspa.Status.MLMDUpgrade
	if status == nil || status.Attempt == nil || status.Attempt.Postwrite == nil {
		return nil, nil
	}
	attempt := status.Attempt
	if attempt.Prewrite == nil || attempt.DSPAUID != string(dspa.UID) ||
		attempt.DatabaseIdentity == "" || attempt.DatabaseIdentity != mlmdDatabaseIdentity(dspa) {
		return nil, fmt.Errorf("the authorized target database identity changed")
	}
	namespace := os.Getenv("DSPO_NAMESPACE")
	profile := &corev1.ConfigMap{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: "mlmd-cutover-" + string(dspa.UID)}, profile); err != nil {
		return nil, fmt.Errorf("read the protected target binding: %w", err)
	}
	if namespace == "" || namespace == dspa.Namespace || string(profile.UID) != attempt.Prewrite.ProfileUID ||
		!ptr.Deref(profile.Immutable, false) || profile.DeletionTimestamp != nil {
		return nil, fmt.Errorf("the approved target database binding changed")
	}
	secret := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: profile.Data["runtimeSecret"]}, secret); err != nil {
		return nil, fmt.Errorf("read the target runtime credential: %w", err)
	}
	if string(secret.UID) != attempt.Postwrite.RuntimeSecretUID || !ptr.Deref(secret.Immutable, false) ||
		secret.DeletionTimestamp != nil || len(secret.Data[profile.Data["runtimePasswordKey"]]) == 0 {
		return nil, fmt.Errorf("the approved target runtime credential changed")
	}
	db := dspa.Spec.Database.ExternalDB.DeepCopy()
	db.Username = profile.Data["runtimeUsername"]
	db.PasswordSecret = &dspav1.SecretKeyValue{Name: secret.Name, Key: profile.Data["runtimePasswordKey"]}
	return db, nil
}

func (r *DSPAReconciler) mlmdTargetParams(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, inputs *mlmdPostwriteInputs) (*DSPAParams, error) {
	profile, _, adherence, err := r.fetchLiveTLSProfile(ctx)
	if err != nil {
		return nil, err
	}
	binding, err := r.mlmdRuntimeDatabase(ctx, dspa)
	if err != nil {
		return nil, err
	}
	params := &DSPAParams{TLSProfileSpec: profile, TLSAdherence: adherence, WebhookAnnotations: r.WebhookAnnotations, MLMDRuntimeDB: binding}
	params.ResolveMLflowEndpoint = r.retrieveMLflowEndpointCached
	params.ResolvePlatformVersion = func(ctx context.Context) (string, error) { return resolvePlatformVersion(ctx, r.liveReader()) }
	if err := params.ExtractParams(ctx, dspa, r.Client, r.Log); err != nil {
		return nil, err
	}
	if !params.PodToPodTLS || params.APIServer == nil || !params.APIServer.Deploy || !params.APIServer.EnableRoute {
		return nil, fmt.Errorf("the target component configuration is outside the qualified cutover topology")
	}
	params.APIServer.Image = attempt.TargetImage
	params.APIServer.ArgoDriverImage = inputs.profile.config.Data["driverImage"]
	params.APIServer.ArgoLauncherImage = inputs.profile.config.Data["launcherImage"]
	params.APIServer.ManagedPipelines = nil
	params.APIServerConfigHash = attempt.InputFingerprint
	return params, nil
}

func (r *DSPAReconciler) stageMLMDAPI(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, inputs *mlmdPostwriteInputs, target string, source *appsv1.Deployment) error {
	params, err := r.mlmdTargetParams(ctx, dspa, attempt, inputs)
	if err != nil {
		return err
	}
	owner := dspa.DeepCopy()
	owner.SetGroupVersionKind(dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))
	normalName := params.APIServerDefaultResourceName
	private := target != normalName
	if private {
		configCopy := target + "-config"
		if params.APIServer.CustomServerConfig.Name == config.CustomServerConfigMapNamePrefix+dspa.Name {
			if err := r.Apply(owner, params, apiServerServerConfigTemplate, func(obj *unstructured.Unstructured) error {
				obj.SetName(configCopy)
				return nil
			}); err != nil {
				return err
			}
			params.APIServer.CustomServerConfig.Name = configCopy
		}
	} else if err := r.Apply(owner, params, apiServerServerConfigTemplate); err != nil {
		return err
	}
	manifest, err := config.Manifest(r.Client, r.TemplatesPath+"apiserver/default/deployment.yaml.tmpl", params)
	if err != nil {
		return err
	}
	manifest, err = manifest.Transform(mf.InjectOwner(owner), util.AddLabelTransformer(config.DSPVersionk8sLabel, params.DSPVersion),
		util.AddDeploymentPodLabelTransformer(config.DSPVersionk8sLabel, params.DSPVersion))
	if err != nil {
		return err
	}
	resources := manifest.Resources()
	if len(resources) != 1 {
		return fmt.Errorf("expected exactly one rendered API Deployment")
	}
	var deployment appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(resources[0].Object, &deployment); err != nil {
		return err
	}
	deployment.Name = target
	deployment.Spec.Replicas = ptr.To(attempt.SourceAPI.Replicas)
	if private {
		deployment.Labels["app"] = target
		deployment.Spec.Selector.MatchLabels["app"] = target
		deployment.Spec.Template.Labels["app"] = target
		deployment.Spec.Replicas = ptr.To(int32(1))
	}
	for i := range deployment.Spec.Template.Spec.Containers {
		container := &deployment.Spec.Template.Spec.Containers[i]
		if container.Name != mlmdAPIContainer {
			continue
		}
		container.Args = slices.DeleteFunc(container.Args, func(arg string) bool { return strings.HasPrefix(arg, "--sampleconfig=") })
		container.VolumeMounts = slices.DeleteFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
			return mount.Name == "sample-config" || mount.Name == "sample-pipeline"
		})
	}
	deployment.Spec.Template.Spec.Volumes = slices.DeleteFunc(deployment.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Name == "sample-config" || volume.Name == "sample-pipeline"
	})
	db := params.DBConnection
	deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: "cutover-db", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: db.CredentialsSecret.Name, Items: []corev1.KeyToPath{{Key: db.CredentialsSecret.Key, Path: "password"}},
		}},
	})
	ca := "/target-db/optional-ca.crt"
	mounts := []corev1.VolumeMount{{Name: "cutover-db", MountPath: "/target-db", ReadOnly: true}}
	if params.CustomCABundle != nil {
		mounts = append(mounts, corev1.VolumeMount{Name: "ca-bundle", MountPath: "/target-ca", ReadOnly: true})
		ca = "/target-ca/" + params.CustomCABundle.ConfigMapKey
	}
	deployment.Spec.Template.Spec.InitContainers = append(deployment.Spec.Template.Spec.InitContainers, corev1.Container{
		Name: "verify-mlmd-egress", Image: inputs.profile.config.Data["image"],
		Command: []string{"/bin/mlmd-maintenance"}, Args: []string{"verify-target", net.JoinHostPort(db.Host, db.Port), db.DBName, db.Username,
			inputs.serverUUID, attempt.DatabaseIdentity, inputs.profile.config.Data["legacyWriter"], ca, inputs.address},
		VolumeMounts: mounts,
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
			RunAsNonRoot: ptr.To(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
	})
	if private {
		return r.Create(ctx, &deployment)
	}
	if source == nil || source.Name != target || !equality.Semantic.DeepEqual(source.Spec.Selector, deployment.Spec.Selector) {
		return fmt.Errorf("the rendered target does not match the recorded canonical Deployment selector")
	}
	base := source.DeepCopy()
	source.Spec = deployment.Spec
	return r.Patch(ctx, source, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *DSPAReconciler) mlmdTargetPod(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, deployment *appsv1.Deployment, attempt *dspav1.MLMDUpgradeAttempt) (string, error) {
	if deployment.Status.ObservedGeneration < deployment.Generation || !legacyAPIServingReplicas(deployment) ||
		apiDeploymentUsesMLMD(deployment) || mlmdDeploymentImage(deployment) != attempt.TargetImage {
		return "", nil
	}
	replicaSets := &appsv1.ReplicaSetList{}
	if err := r.liveReader().List(ctx, replicaSets, client.InNamespace(dspa.Namespace)); err != nil {
		return "", err
	}
	pods := &corev1.PodList{}
	if err := r.liveReader().List(ctx, pods, client.InNamespace(dspa.Namespace), client.MatchingLabels(deployment.Spec.Selector.MatchLabels)); err != nil {
		return "", err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		for j := range replicaSets.Items {
			rs := &replicaSets.Items[j]
			if pod.DeletionTimestamp != nil || !metav1.IsControlledBy(rs, deployment) || !metav1.IsControlledBy(pod, rs) {
				continue
			}
			isolated := slices.ContainsFunc(pod.Status.InitContainerStatuses, func(status corev1.ContainerStatus) bool {
				return status.Name == "verify-mlmd-egress" && status.State.Terminated != nil && status.State.Terminated.ExitCode == 0
			})
			pinned := slices.ContainsFunc(pod.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
				return status.Name == mlmdAPIContainer && status.ImageID != "" && status.Ready
			})
			if isolated && pinned && slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
				return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
			}) {
				return string(pod.UID), nil
			}
		}
	}
	return "", nil
}

func legacyAPIServingReplicas(d *appsv1.Deployment) bool {
	desired := ptr.Deref(d.Spec.Replicas, 1)
	return desired > 0 && d.Status.UpdatedReplicas == desired && d.Status.ReadyReplicas >= desired
}

func mlmdDeploymentImage(deployment *appsv1.Deployment) string {
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == mlmdAPIContainer {
			return container.Image
		}
	}
	return ""
}

func (r *DSPAReconciler) mlmdRuntimeServices(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, candidate bool) error {
	for _, name := range []string{attempt.SourceAPI.Name, "ml-pipeline"} {
		service := &corev1.Service{}
		if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: name}, service); err != nil {
			return err
		}
		normal, target := attempt.SourceAPI.Name, mlmdCandidateName(attempt)
		if !ownedByThisDSPA(service, dspa) || (service.Spec.Selector["app"] != normal && service.Spec.Selector["app"] != target) {
			return fmt.Errorf("a cutover Service changed ownership or selector")
		}
		if !candidate {
			target = normal
		}
		if service.Spec.Selector["app"] == target {
			continue
		}
		base := service.DeepCopy()
		service.Spec.Selector["app"] = target
		if err := r.Patch(ctx, service, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	return nil
}

func (r *DSPAReconciler) ensureMLMDPrivateService(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt) error {
	target := mlmdCandidateName(attempt)
	svc := &corev1.Service{}
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: target}
	selector := map[string]string{"app": target, "component": "data-science-pipelines", "dspa": dspa.Name}
	err := r.liveReader().Get(ctx, key, svc)
	if apierrors.IsNotFound(err) {
		svc = &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: dspa.Namespace, Name: target,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))}},
			Spec: corev1.ServiceSpec{Selector: selector, Ports: []corev1.ServicePort{{Name: "https", Port: 8888, Protocol: corev1.ProtocolTCP}}}}
		return r.Create(ctx, svc)
	}
	if err != nil {
		return err
	}
	if !ownedByThisDSPA(svc, dspa) || svc.Spec.Type != corev1.ServiceTypeClusterIP || !equality.Semantic.DeepEqual(svc.Spec.Selector, selector) ||
		len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8888 || svc.Spec.Ports[0].TargetPort.IntValue() != 8888 ||
		svc.Spec.Ports[0].Protocol != corev1.ProtocolTCP || len(svc.Spec.ExternalIPs) != 0 || len(svc.Spec.LoadBalancerSourceRanges) != 0 {
		return fmt.Errorf("the private validation Service changed")
	}
	return nil
}

func (r *DSPAReconciler) mlmdTargetSchedule(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt,
	inputs *mlmdPostwriteInputs) (*mlmdDrainCheckResult, error) {
	mode := "api-schedule"
	if attempt.Step == mlmdCheckSmokeSchedules {
		mode = "smoke-schedule"
	}
	return r.reconcileMLMDPostwriteJob(ctx, dspa, attempt, &attempt.Postwrite.Check, inputs, mode)
}

func mlmdServiceHTTPS(service, namespace string) string {
	return net.JoinHostPort(service+"."+namespace+".svc", "8888")
}

func mlmdHistoryMatches(result *mlmdDrainCheckResult, status, expected string) bool {
	return result.Version == 1 && result.Status == status && validMLMDScheduleResult(&mlmdDrainCheckResult{
		Version: 1, Status: "matched", Digest: result.Digest,
	}) && result.Digest == expected
}

func (r *DSPAReconciler) reconcileMLMDTarget(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus, inputs *mlmdPostwriteInputs) (ctrl.Result, bool, error) {
	poll := ctrl.Result{RequeueAfter: mlmdPollInterval}
	if err := r.advanceMLMDTarget(ctx, dspa, status, inputs); err != nil {
		return poll, true, err
	}
	if dspa.Labels[mlmdDeferLabel] == "true" && status.Reason == status.Attempt.Step {
		status.Message = "The defer label arrived after migration writes were authorized. Cutover remains in progress."
	}
	return poll, true, r.commitMLMDStatus(ctx, dspa, status)
}

func (r *DSPAReconciler) advanceMLMDTarget(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, status *dspav1.MLMDUpgradeStatus, inputs *mlmdPostwriteInputs) error {
	attempt := status.Attempt
	checkpoint := attempt.Postwrite
	advance := func(step string) {
		attempt.Step, status.Reason, status.Message, checkpoint.Check = step, step, "MLMD cutover is progressing.", nil
	}
	hold := func(message string) {
		status.Reason, status.Message = "TargetValidationFailed", message
	}
	snapshot, err := r.readMLMDDrainSnapshot(ctx, dspa, attempt)
	if err != nil {
		return err
	}
	route, err := r.liveMLMDRoute(ctx, dspa)
	if err != nil {
		return err
	}
	currentRoute := mlmdRouteCurrentBackend(route)
	inMaintenance := equality.Semantic.DeepEqual(currentRoute, mlmdMaintenanceBackend(dspa))
	opening := attempt.Step == mlmdVerifyReopened || attempt.Step == mlmdCloseFailedReopen || attempt.Step == mlmdCleanupTarget
	if !inMaintenance && (!opening || !equality.Semantic.DeepEqual(currentRoute, snapshot.Original)) {
		return fmt.Errorf("the protected cutover Route changed")
	}
	fingerprint, err := r.mlmdTrafficFingerprint(ctx, dspa, attempt)
	if err != nil {
		return err
	}
	receipt, err := r.mlmdQualification(ctx, dspa, attempt, fingerprint)
	if err != nil {
		return err
	}
	if receipt == nil || string(receipt.UID) != attempt.Drain.QualificationUID {
		return fmt.Errorf("cutover traffic no longer matches the qualified topology")
	}
	if attempt.Step != mlmdReopenScheduler && attempt.Step != mlmdReopenAccess && !opening {
		stopped, err := r.mlmdSchedulerStillStopped(ctx, dspa, attempt.Scheduler)
		if err != nil || !stopped {
			return err
		}
		guarded, err := r.reconcileMLMDTargetAdmission(ctx, dspa, attempt, attempt.Step == mlmdRunSmoke || attempt.Step == mlmdCheckSmokeSchedules)
		if err != nil || !guarded {
			return err
		}
		// Grant updates during maintenance must never re-enable user submissions.
		if err := r.reconcileMLMDWriteBinding(ctx, dspa, true); err != nil {
			return err
		}
		denied, err := r.mlmdDenyProjectSubmissions(ctx, dspa)
		if err != nil || !denied {
			return err
		}
	}
	candidateName := mlmdCandidateName(attempt)
	candidate := &appsv1.Deployment{}
	candidateErr := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: candidateName}, candidate)
	if candidateErr != nil && !(attempt.Step == mlmdStageCandidate && apierrors.IsNotFound(candidateErr)) &&
		!(attempt.Step == mlmdCleanupTarget && apierrors.IsNotFound(candidateErr)) {
		return candidateErr
	}
	if candidateErr == nil && (!ownedByThisDSPA(candidate, dspa) || (candidate.DeletionTimestamp != nil && attempt.Step != mlmdCleanupTarget) ||
		(checkpoint.CandidateUID != "" && checkpoint.CandidateUID != string(candidate.UID))) {
		return fmt.Errorf("the private validation Deployment changed identity")
	}
	source := &appsv1.Deployment{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: attempt.SourceAPI.Name}, source); err != nil {
		return err
	}
	if !ownedByThisDSPA(source, dspa) || string(source.UID) != attempt.SourceAPI.UID || source.DeletionTimestamp != nil {
		return fmt.Errorf("the canonical API Deployment changed identity")
	}
	if status.Phase == dspav1.MLMDUpgradeValidating {
		if err := r.ensureMLMDPrivateService(ctx, dspa, attempt); err != nil {
			return err
		}
		digest, err := mlmdLegacyAPISpecDigest(source)
		if err != nil {
			return err
		}
		if digest != attempt.Prewrite.APISpecDigest || ptr.Deref(source.Spec.Replicas, 1) != 0 {
			return fmt.Errorf("the fenced source Deployment changed during validation")
		}
		stopped, err := r.mlmdDeploymentPodsStopped(ctx, dspa, source)
		if err != nil || !stopped {
			return err
		}
	}
	switch attempt.Step {
	case mlmdStageCandidate:
		if candidateErr != nil {
			return r.stageMLMDAPI(ctx, dspa, attempt, inputs, candidateName, nil)
		}
		if mlmdDeploymentImage(candidate) != attempt.TargetImage {
			return fmt.Errorf("the private candidate image changed")
		}
		checkpoint.CandidateUID = string(candidate.UID)
		advance(mlmdCheckCandidate)
	case mlmdCheckCandidate, mlmdCheckRestarted:
		if attempt.Step == mlmdCheckRestarted {
			ready, err := r.scaleMLMDDeployment(ctx, dspa, candidate, 1, 1)
			if err != nil || !ready {
				return err
			}
		}
		pod, err := r.mlmdTargetPod(ctx, dspa, candidate, attempt)
		if err != nil || pod == "" || (attempt.Step == mlmdCheckRestarted && pod == checkpoint.CandidatePodUID) {
			return err
		}
		result, err := r.mlmdProbe(ctx, dspa, attempt, &checkpoint.Check, inputs, strings.ToLower(attempt.Step), "historical", mlmdServiceHTTPS(candidateName, dspa.Namespace))
		if err != nil || result == nil {
			return err
		}
		if !mlmdHistoryMatches(result, "historical", attempt.Drain.HistoricalDigest) {
			hold("The target API does not match the saved historical baseline.")
			return nil
		}
		if attempt.Step == mlmdCheckCandidate {
			checkpoint.CandidatePodUID = pod
			advance(mlmdStopForRestart)
		} else {
			checkpoint.CandidatePodUID = pod
			advance(mlmdRunSmoke)
		}
	case mlmdStopForRestart:
		stopped, err := r.scaleMLMDDeployment(ctx, dspa, candidate, 1, 0)
		if err != nil || !stopped {
			return err
		}
		advance(mlmdCheckRestarted)
	case mlmdRunSmoke:
		if err := r.mlmdRuntimeServices(ctx, dspa, attempt, true); err != nil {
			return err
		}
		if err := r.stageMLMDPersistence(ctx, dspa, attempt, inputs); err != nil {
			return err
		}
		result, err := r.mlmdProbe(ctx, dspa, attempt, &checkpoint.Check, inputs, "smoke", "smoke", mlmdServiceHTTPS(candidateName, dspa.Namespace))
		if err != nil || result == nil {
			return err
		}
		if result.Version != 1 || result.Status != "smoke" {
			hold("The native smoke run or its terminal report could not be verified.")
			return nil
		}
		checkpoint.SmokeJobUID = checkpoint.Check.UID
		advance(mlmdCheckSmokeSchedules)
	case mlmdCheckSmokeSchedules, mlmdCheckCanonicalSchedules:
		result, err := r.mlmdTargetSchedule(ctx, dspa, attempt, inputs)
		if err != nil || result == nil {
			return err
		}
		if !validMLMDScheduleResult(result) || result.Digest != attempt.Drain.ScheduleDigest {
			hold("The native API changed the approved schedule baseline.")
			return nil
		}
		if attempt.Step == mlmdCheckSmokeSchedules {
			status.Phase = dspav1.MLMDUpgradeReopening
			advance(mlmdPromoteTarget)
		} else {
			advance(mlmdReopenScheduler)
		}
	case mlmdPromoteTarget:
		stopped, err := r.scaleMLMDDeployment(ctx, dspa, candidate, 1, 0)
		if err != nil || !stopped {
			return err
		}
		if mlmdDeploymentImage(source) != attempt.TargetImage {
			digest, err := mlmdLegacyAPISpecDigest(source)
			if err != nil {
				return err
			}
			if digest != attempt.Prewrite.APISpecDigest || ptr.Deref(source.Spec.Replicas, 1) != 0 {
				return fmt.Errorf("the recorded source Deployment changed before promotion")
			}
			isolated, err := r.mlmdDeploymentPodsStopped(ctx, dspa, source)
			if err != nil || !isolated {
				return err
			}
			if err := r.stageMLMDAPI(ctx, dspa, attempt, inputs, source.Name, source); err != nil {
				return err
			}
		}
		if err := r.mlmdRuntimeServices(ctx, dspa, attempt, false); err != nil {
			return err
		}
		advance(mlmdCheckCanonical)
	case mlmdCheckCanonical:
		if err := r.stageMLMDTargetScheduler(ctx, dspa, attempt, inputs); err != nil {
			return err
		}
		pod, err := r.mlmdTargetPod(ctx, dspa, source, attempt)
		if err != nil || pod == "" {
			return err
		}
		result, err := r.mlmdProbe(ctx, dspa, attempt, &checkpoint.Check, inputs, "canonical", "historical", mlmdServiceHTTPS(source.Name, dspa.Namespace))
		if err != nil || result == nil {
			return err
		}
		if !mlmdHistoryMatches(result, "historical", attempt.Drain.HistoricalDigest) {
			hold("The promoted API does not match the saved historical baseline.")
			return nil
		}
		advance(mlmdCheckCanonicalSchedules)
	case mlmdReopenScheduler:
		guarded, err := r.reconcileMLMDTargetAdmission(ctx, dspa, attempt, true)
		if err != nil || !guarded {
			return err
		}
		if err := r.applyMLMDLegacyScheduleRestriction(ctx, dspa, snapshot, true); err != nil {
			return err
		}
		ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, attempt.Scheduler, attempt.Scheduler.Replicas)
		if err != nil || !ready {
			return err
		}
		advance(mlmdReopenAccess)
	case mlmdReopenAccess:
		guarded, err := r.reconcileMLMDTargetAdmission(ctx, dspa, attempt, true)
		if err != nil || !guarded {
			return err
		}
		denied, err := r.mlmdDenyProjectSubmissions(ctx, dspa)
		if err != nil || !denied {
			return err
		}
		advance(mlmdVerifyReopened)
	case mlmdVerifyReopened:
		pod, err := r.mlmdTargetPod(ctx, dspa, source, attempt)
		if err != nil || pod == "" {
			return err
		}
		ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, attempt.Scheduler, attempt.Scheduler.Replicas)
		if err != nil || !ready {
			return err
		}
		if checkpoint.Check == nil {
			if err := r.reconcileMLMDWriteBinding(ctx, dspa, false); err != nil {
				return err
			}
			if err := r.removeMLMDAdmission(ctx, dspa, attempt); err != nil {
				return err
			}
			if err := r.patchMLMDRouteBackend(ctx, route, snapshot.RouteUID, snapshot.Host, mlmdMaintenanceBackend(dspa), snapshot.Original); err != nil {
				return err
			}
			status.MaintenanceActive = false
		} else if inMaintenance {
			advance(mlmdCloseFailedReopen)
			return nil
		}
		result, err := r.mlmdProbe(ctx, dspa, attempt, &checkpoint.Check, inputs, "reopened", "reopened", snapshot.Host)
		if err != nil || result == nil {
			return err
		}
		if !mlmdHistoryMatches(result, "reopened", attempt.Drain.HistoricalDigest) {
			advance(mlmdCloseFailedReopen)
			return nil
		}
		advance(mlmdCleanupTarget)
	case mlmdCloseFailedReopen:
		if err := r.patchMLMDRouteBackend(ctx, route, snapshot.RouteUID, snapshot.Host, snapshot.Original, mlmdMaintenanceBackend(dspa)); err != nil {
			return err
		}
		if err := r.reconcileMLMDWriteBinding(ctx, dspa, true); err != nil {
			return err
		}
		guarded, err := r.reconcileMLMDAdmission(ctx, dspa, attempt, true)
		if err != nil || !guarded {
			return err
		}
		if err := r.applyMLMDLegacyScheduleRestriction(ctx, dspa, snapshot, false); err != nil {
			return err
		}
		ready, err := r.reconcileMLMDDeploymentScale(ctx, dspa, attempt.Scheduler, 0)
		if err != nil || !ready {
			return err
		}
		status.MaintenanceActive = true
		hold("Authenticated public access could not be verified. The target remains available only to qualified runtime callers.")
	case mlmdCleanupTarget:
		if inMaintenance {
			return fmt.Errorf("the verified Route returned to maintenance during cutover cleanup")
		}
		if err := r.cleanMLMDValidation(ctx, dspa, attempt, inputs); err != nil {
			return err
		}
		status.Phase, status.MaintenanceActive = dspav1.MLMDUpgradeComplete, false
		status.Reason, status.Message = "CutoverComplete", "The native API and saved scheduler scale have been verified."
		attempt.Step = string(dspav1.MLMDUpgradeComplete)
	default:
		return fmt.Errorf("unrecognized committed post-write action %q", attempt.Step)
	}
	return nil
}

func (r *DSPAReconciler) stageMLMDPersistence(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, inputs *mlmdPostwriteInputs) error {
	params, err := r.mlmdTargetParams(ctx, dspa, attempt, inputs)
	if err != nil {
		return err
	}
	if !params.PersistenceAgent.Deploy {
		return fmt.Errorf("native smoke requires the dedicated persistence agent")
	}
	owner := dspa.DeepCopy()
	owner.SetGroupVersionKind(dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))
	params.PersistenceAgent.Image = inputs.profile.config.Data["persistenceImage"]
	return r.Apply(owner, params, "persistence-agent/deployment.yaml.tmpl")
}

func (r *DSPAReconciler) stageMLMDTargetScheduler(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, inputs *mlmdPostwriteInputs) error {
	params, err := r.mlmdTargetParams(ctx, dspa, attempt, inputs)
	if err != nil {
		return err
	}
	if !params.ScheduledWorkflow.Deploy || params.ScheduledWorkflowDefaultResourceName != attempt.Scheduler.Name {
		return fmt.Errorf("the qualified target scheduler is unavailable")
	}
	owner := dspa.DeepCopy()
	owner.SetGroupVersionKind(dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))
	params.ScheduledWorkflow.Image = inputs.profile.config.Data["schedulerImage"]
	params.ScheduledWorkflowReplicas = ptr.To(int32(0))
	return r.Apply(owner, params, "scheduled-workflow/deployment.yaml.tmpl")
}

func (r *DSPAReconciler) cleanMLMDValidation(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, inputs *mlmdPostwriteInputs) error {
	name := mlmdCandidateName(attempt)
	for _, resource := range []struct {
		name   string
		object client.Object
	}{
		{name, &appsv1.Deployment{}},
		{name, &corev1.Service{}},
		{name + "-config", &corev1.ConfigMap{}},
	} {
		if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: dspa.Namespace, Name: resource.name}, resource.object); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if !ownedByThisDSPA(resource.object, dspa) {
			return fmt.Errorf("cannot clean up an unowned validation resource")
		}
		uid := resource.object.GetUID()
		if err := client.IgnoreNotFound(r.Delete(ctx, resource.object, client.Preconditions{UID: &uid})); err != nil {
			return err
		}
	}
	if err := r.removeMLMDResponder(ctx, dspa); err != nil {
		return err
	}
	for _, ref := range []dspav1.MLMDUpgradeJob{
		attempt.Postwrite.Migration,
		{Name: mlmdPrewriteJobName(attempt, "smoke"), UID: attempt.Postwrite.SmokeJobUID},
	} {
		job := &batchv1.Job{}
		err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: inputs.probe.Namespace, Name: ref.Name}, job)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !mlmdJobFinished(job) || string(job.UID) != ref.UID {
			return fmt.Errorf("the consumed migration or smoke Job changed identity")
		}
		if slices.Contains(job.Finalizers, mlmdMigrationJobFinalizer) {
			base := job.DeepCopy()
			job.Finalizers = slices.DeleteFunc(job.Finalizers, func(value string) bool { return value == mlmdMigrationJobFinalizer })
			if err := r.Patch(ctx, job, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
		}
	}
	// Keep the immutable submission record as evidence, and revoke the Job's
	// temporary write grant after consuming the smoke result.
	name = mlmdPrewriteJobName(attempt, "smoke")
	for _, object := range []client.Object{&rbacv1.RoleBinding{}, &rbacv1.Role{}} {
		err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: inputs.probe.Namespace, Name: name}, object)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if object.GetLabels()[mlmdDSPAUIDLabel] != string(dspa.UID) {
			return fmt.Errorf("the temporary smoke grant changed identity")
		}
		uid := object.GetUID()
		if err := client.IgnoreNotFound(r.Delete(ctx, object, client.Preconditions{UID: &uid})); err != nil {
			return err
		}
	}
	return nil
}

func (r *DSPAReconciler) ensureMLMDSmokeClaim(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, attempt *dspav1.MLMDUpgradeAttempt, namespace string) error {
	name := "mlmd-smoke-" + attempt.ID
	meta := metav1.ObjectMeta{Name: name, Namespace: namespace,
		Labels: map[string]string{mlmdDSPAUIDLabel: string(dspa.UID)}}
	role := &rbacv1.Role{ObjectMeta: *meta.DeepCopy(), Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{name}, Verbs: []string{"get", "update"},
	}}}
	binding := &rbacv1.RoleBinding{ObjectMeta: *meta.DeepCopy(),
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: attempt.Drain.CheckAccount}},
	}
	claim := &corev1.ConfigMap{ObjectMeta: *meta.DeepCopy()}
	for _, resource := range []struct {
		expected, live client.Object
	}{
		{claim, &corev1.ConfigMap{}},
		{role, &rbacv1.Role{}},
		{binding, &rbacv1.RoleBinding{}},
	} {
		err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(resource.expected), resource.live)
		if apierrors.IsNotFound(err) {
			if attempt.Postwrite.Check != nil && attempt.Postwrite.Check.UID != "" {
				return fmt.Errorf("the smoke submission claim or its access grant disappeared")
			}
			if err := r.Create(ctx, resource.expected); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if resource.live.GetLabels()[mlmdDSPAUIDLabel] != string(dspa.UID) || resource.live.GetDeletionTimestamp() != nil {
			return fmt.Errorf("the smoke submission claim changed identity")
		}
		switch object := resource.live.(type) {
		case *rbacv1.Role:
			if !equality.Semantic.DeepEqual(object.Rules, role.Rules) {
				return fmt.Errorf("the smoke submission claim grant changed")
			}
		case *rbacv1.RoleBinding:
			if object.RoleRef != binding.RoleRef || !equality.Semantic.DeepEqual(object.Subjects, binding.Subjects) {
				return fmt.Errorf("the smoke submission claim binding changed")
			}
		}
	}
	return nil
}
