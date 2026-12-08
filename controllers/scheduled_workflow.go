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
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"k8s.io/utils/ptr"
)

var scheduledWorkflowTemplatesDir = "scheduled-workflow"

const scheduledWorkflowDefaultResourceNamePrefix = "ds-pipeline-scheduledworkflow-"

func (r *DSPAReconciler) ReconcileScheduledWorkflow(dsp *dspav1.DataSciencePipelinesApplication,
	params *DSPAParams) error {

	log := r.Log.WithValues("namespace", dsp.Namespace).WithValues("dspa_name", dsp.Name)

	if !dsp.Spec.ScheduledWorkflow.Deploy {
		log.Info("Skipping Application of ScheduledWorkflow Resources")
		return nil
	}

	log.Info("Applying ScheduledWorkflow Resources")

	params.ScheduledWorkflowReplicas = nil
	if upgrade := dsp.Status.MLMDUpgrade; upgrade != nil && upgrade.Phase == dspav1.MLMDUpgradeComplete {
		if attempt := upgrade.Attempt; attempt != nil && attempt.DSPAUID == string(dsp.UID) &&
			attempt.DatabaseIdentity != "" && attempt.DatabaseIdentity == mlmdDatabaseIdentity(dsp) && attempt.Scheduler != nil {
			params.ScheduledWorkflowReplicas = ptr.To(attempt.Scheduler.Replicas)
		}
	}

	err := r.ApplyDir(dsp, params, scheduledWorkflowTemplatesDir)
	if err != nil {
		return err
	}

	log.Info("Finished applying ScheduledWorkflow Resources")
	return nil
}
