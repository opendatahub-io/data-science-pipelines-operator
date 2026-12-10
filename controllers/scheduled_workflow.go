/*
Copyright 2023.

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

	mf "github.com/manifestival/manifestival"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var scheduledWorkflowTemplatesDir = "scheduled-workflow"

const scheduledWorkflowDefaultResourceNamePrefix = "ds-pipeline-scheduledworkflow-"
const scheduledWorkflowDeploymentTemplate = "scheduled-workflow/deployment.yaml.tmpl"

func (r *DSPAReconciler) ReconcileScheduledWorkflow(dsp *dspav1.DataSciencePipelinesApplication,
	params *DSPAParams) error {

	log := r.Log.WithValues("namespace", dsp.Namespace).WithValues("dspa_name", dsp.Name)

	if !dsp.Spec.ScheduledWorkflow.Deploy {
		log.Info("Skipping Application of ScheduledWorkflow Resources")
		return nil
	}

	log.Info("Applying ScheduledWorkflow Resources")

	params.ScheduledWorkflowReplicas = nil
	var savedReplicas *int32
	if upgrade := dsp.Status.MLMDUpgrade; upgrade != nil && upgrade.Phase == dspav1.MLMDUpgradeComplete {
		if attempt := upgrade.Attempt; attempt != nil && attempt.DSPAUID == string(dsp.UID) &&
			attempt.DatabaseIdentity != "" && attempt.DatabaseIdentity == mlmdDatabaseIdentity(dsp) && attempt.Scheduler != nil {
			savedReplicas = &attempt.Scheduler.Replicas
		}
	}

	if err := r.applyScheduledWorkflow(dsp, params, savedReplicas); err != nil {
		return err
	}

	log.Info("Finished applying ScheduledWorkflow Resources")
	return nil
}

func (r *DSPAReconciler) applyScheduledWorkflow(dspa *dspav1.DataSciencePipelinesApplication, params *DSPAParams, savedReplicas *int32) error {
	if savedReplicas != nil {
		dspa = dspa.DeepCopy()
		dspa.SetGroupVersionKind(dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))
	}
	templates, err := util.GetTemplatesInDir(r.TemplatesPath, scheduledWorkflowTemplatesDir)
	if err != nil {
		return err
	}
	for _, template := range templates {
		manifest, err := r.renderOwnedManifest(dspa, params, template)
		if err != nil {
			return err
		}
		if savedReplicas != nil && template == scheduledWorkflowDeploymentTemplate {
			manifest.Client = &schedulerScaleHandoff{
				Client: manifest.Client, reader: r.liveReader(), writer: r.Client,
				dspa: dspa, savedReplicas: *savedReplicas,
			}
		}
		if err := manifest.Apply(); err != nil {
			return err
		}
	}
	return nil
}

// schedulerScaleHandoff preserves live scale and seeds the saved scale only on creation.
type schedulerScaleHandoff struct {
	mf.Client
	reader        client.Reader
	writer        client.Writer
	dspa          *dspav1.DataSciencePipelinesApplication
	savedReplicas int32
}

func (s *schedulerScaleHandoff) Get(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	ctx := context.Background()
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(obj.GroupVersionKind())
	if err := s.reader.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
		return nil, err
	}
	if !ownedByThisDSPA(live, s.dspa) {
		return nil, fmt.Errorf("scheduler Deployment %s is not owned by the completed DSPA", live.GetName())
	}
	annotations := live.GetAnnotations()
	lastApplied := annotations[corev1.LastAppliedConfigAnnotation]
	if lastApplied == "" {
		return live, nil
	}
	var previous map[string]interface{}
	if err := json.Unmarshal([]byte(lastApplied), &previous); err != nil {
		return nil, fmt.Errorf("decode the scheduler's last-applied configuration: %w", err)
	}
	if _, found, err := unstructured.NestedFieldNoCopy(previous, "spec", "replicas"); err != nil || !found {
		return live, err
	}
	// Removing replicas from both the apply history and the desired manifest
	// prevents the three-way merge from deleting the Deployment's live count.
	unstructured.RemoveNestedField(previous, "spec", "replicas")
	encoded, err := json.Marshal(previous)
	if err != nil {
		return nil, err
	}
	base := live.DeepCopy()
	annotations[corev1.LastAppliedConfigAnnotation] = string(encoded)
	live.SetAnnotations(annotations)
	if err := s.writer.Patch(ctx, live, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, err
	}
	return live, nil
}

func (s *schedulerScaleHandoff) Create(obj *unstructured.Unstructured, options ...mf.ApplyOption) error {
	// Manifestival has already recorded the desired configuration. Keep
	// replicas out of that history so subsequent applies leave scale alone.
	if err := unstructured.SetNestedField(obj.Object, int64(s.savedReplicas), "spec", "replicas"); err != nil {
		return err
	}
	return s.Client.Create(obj, options...)
}
