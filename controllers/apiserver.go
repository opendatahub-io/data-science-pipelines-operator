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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/util"
	v1 "github.com/openshift/api/route/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var apiServerTemplatesDir = "apiserver/default"

const (
	apiServerDefaultResourceNamePrefix = "ds-pipeline-"
	apiServerServerConfigTemplate      = "apiserver/default/server-config.yaml.tmpl"
)

// serverRoute is a resource deployed conditionally
// as such it is handled separately
const serverRoute = "apiserver/route/route.yaml.tmpl"

// Sample Pipeline and Config are resources deployed conditionally
// as such it is handled separately
var samplePipelineTemplates = map[string]string{
	"sample-pipeline": "apiserver/sample-pipeline/sample-pipeline.yaml.tmpl",
	"sample-config":   "apiserver/sample-pipeline/sample-config.yaml.tmpl",
}

func (r *DSPAReconciler) GenerateSamplePipelineMetadataBlock(pipeline string, platformVersion string) (map[string]string, error) {

	item := make(map[string]string)

	// Get Required Fields
	pName, err := config.GetStringConfig(fmt.Sprintf("ManagedPipelinesMetadata.%s.Name", pipeline))
	if err != nil {
		return nil, err
	}
	pFile, err := config.GetStringConfig(fmt.Sprintf("ManagedPipelinesMetadata.%s.Filepath", pipeline))
	if err != nil {
		return nil, err
	}

	// Get optional fields
	pDesc := config.GetStringConfigWithDefault(fmt.Sprintf("ManagedPipelinesMetadata.%s.Description", pipeline), "")
	pVerName := config.GetStringConfigWithDefault(fmt.Sprintf("ManagedPipelinesMetadata.%s.VersionName", pipeline), pName)
	pVerDesc := config.GetStringConfigWithDefault(fmt.Sprintf("ManagedPipelinesMetadata.%s.VersionDescription", pipeline), "")

	// Create Sample Config item
	item["name"] = pName
	item["file"] = pFile
	item["description"] = pDesc
	item["versionName"] = fmt.Sprintf("%s - %s", pVerName, platformVersion)
	item["versionDescription"] = pVerDesc

	return item, nil
}

// managedPipelineSampleEntry returns a sample_config pipeline entry for the named managed pipeline.
// Uses config (ManagedPipelinesMetadata.<name>) when present; otherwise a minimal entry for volume-loaded YAML.
func (r *DSPAReconciler) managedPipelineSampleEntry(pipelineName string, platformVersion string) map[string]string {
	item, err := r.GenerateSamplePipelineMetadataBlock(pipelineName, platformVersion)
	if err == nil {
		item["versionName"] = platformVersion
		return item
	}
	r.Log.Info("Managed pipeline metadata not found in operator config; using minimal sample_config entry",
		"pipeline", pipelineName, "error", err)
	// No config metadata: use minimal entry so API server loads from /config/managed-pipelines/<name>.yaml
	return map[string]string{
		"name":               pipelineName,
		"file":               fmt.Sprintf("/config/managed-pipelines/%s.yaml", pipelineName),
		"description":        "",
		"versionName":        platformVersion,
		"versionDescription": "",
	}
}

func (r *DSPAReconciler) generateSampleConfigJSON(dsp *dspav1.DataSciencePipelinesApplication, platformVersion string) (string, error) {
	pipelineConfig := make([]map[string]string, 0)

	if dsp.Spec.APIServer.EnableSamplePipeline {
		item, err := r.GenerateSamplePipelineMetadataBlock("iris", platformVersion)
		if err != nil {
			return "", err
		}
		pipelineConfig = append(pipelineConfig, item)
	}

	// Explicit managed pipeline list: add each to sample_config (API server loads these from sample_config).
	// Omitted list ("all"): do not add managed entries here; API server loads from managed-pipelines.json in volume.
	if mp := dsp.Spec.APIServer.ManagedPipelines; dsp.ManagedPipelinesEnabled() && mp != nil && len(mp.Pipelines) > 0 {
		seenManaged := make(map[string]struct{})
		for _, p := range mp.Pipelines {
			key := strings.ToLower(p.Name)
			if _, exists := seenManaged[key]; exists {
				return "", fmt.Errorf("duplicate managed pipeline name %q", p.Name)
			}
			seenManaged[key] = struct{}{}
			if dsp.Spec.APIServer.EnableSamplePipeline && strings.EqualFold(p.Name, "iris") {
				continue // Iris already included above from EnableSamplePipeline
			}
			pipelineConfig = append(pipelineConfig, r.managedPipelineSampleEntry(p.Name, platformVersion))
		}
	}

	sampleConfig := map[string]any{
		"pipelines":            pipelineConfig,
		"loadSamplesOnRestart": true,
	}
	outputJSON, err := json.Marshal(sampleConfig)
	if err != nil {
		return "", err
	}
	return string(outputJSON), nil
}

func (r *DSPAReconciler) ReconcileAPIServer(ctx context.Context, dsp *dspav1.DataSciencePipelinesApplication, params *DSPAParams) error {
	log := r.Log.WithValues("namespace", dsp.Namespace).WithValues("dspa_name", dsp.Name)

	if !dsp.Spec.APIServer.Deploy {
		r.Log.Info("Skipping Application of APIServer Resources")
		return nil
	}

	log.Info("Generating Sample Config")
	sampleConfigJSON, err := r.generateSampleConfigJSON(dsp, params.PlatformVersion)
	if err != nil {
		return err
	}
	params.SampleConfigJSON = sampleConfigJSON

	combinedConfigHashInput := sampleConfigJSON
	if params.APIServerWorkspaceJSON != "" {
		combinedConfigHashInput = sampleConfigJSON + params.APIServerWorkspaceJSON
	}
	if params.APIServerPluginsJson != "" {
		combinedConfigHashInput += params.APIServerPluginsJson
	}
	combinedConfigHashInput += params.PlatformVersion
	if params.APIServer != nil && params.APIServer.ManagedPipelines != nil {
		managedSpec, err := json.Marshal(params.APIServer.ManagedPipelines)
		if err != nil {
			return err
		}
		combinedConfigHashInput = combinedConfigHashInput + string(managedSpec)

		imgEnv, err := json.Marshal(params.ManagedPipelineImageEnvVars)
		if err != nil {
			return fmt.Errorf("failed to marshal managed pipeline image env vars: %w", err)
		}
		combinedConfigHashInput = combinedConfigHashInput + string(imgEnv)
	}

	// Config hash for pod rollout when sample config, workspace, plugins, managed pipelines, or platform version change.
	params.APIServerConfigHash = fmt.Sprintf("%x", sha256.Sum256([]byte(combinedConfigHashInput)))

	log.Info("Applying APIServer Resources")
	if err := r.Apply(dsp, params, apiServerServerConfigTemplate); err != nil {
		return err
	}
	templates, err := util.GetTemplatesInDir(r.TemplatesPath, apiServerTemplatesDir)
	if err != nil {
		return err
	}
	// The DSPO-managed pipeline-runner ServiceAccount, Role, and RoleBinding are
	// only deployed when the default pipeline runner is the DSPO-managed one.
	// A custom defaultPipelineRunnerServiceAccount must pre-exist with its own RBAC.
	managedRunnerName := "pipeline-runner-" + dsp.Name
	deployManagedRunner := params.DefaultPipelineRunnerServiceAccount == managedRunnerName
	pipelineRunnerTemplates := map[string]bool{
		"apiserver/default/sa_pipeline-runner.yaml.tmpl":          true,
		"apiserver/default/role_pipeline-runner.yaml.tmpl":        true,
		"apiserver/default/rolebinding_pipeline-runner.yaml.tmpl": true,
	}
	remainingTemplates := make([]string, 0, len(templates))
	for _, template := range templates {
		if template != apiServerServerConfigTemplate && (deployManagedRunner || !pipelineRunnerTemplates[template]) {
			remainingTemplates = append(remainingTemplates, template)
		}
	}
	err = r.ApplyAll(dsp, params, remainingTemplates)
	if err != nil {
		return err
	}

	if !deployManagedRunner {
		// Remove the DSPO-managed runner RBAC left over from a previous
		// reconcile with the default runner. Only objects owned by this DSPA
		// are deleted: a user-managed object that happens to carry the
		// managed name (e.g. allowlisted via allowedServiceAccounts) must
		// survive.
		for _, obj := range []client.Object{
			&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{},
		} {
			namespacedName := types.NamespacedName{Name: managedRunnerName, Namespace: dsp.Namespace}
			if err := r.Client.Get(ctx, namespacedName, obj); err != nil {
				if !apierrs.IsNotFound(err) && !meta.IsNoMatchError(err) {
					return err
				}
				continue
			}
			if !metav1.IsControlledBy(obj, dsp) {
				continue
			}
			// Delete the object that was inspected, pinned by UID and
			// ResourceVersion: if another actor replaces the object or strips
			// its controller reference after the ownership check, the
			// precondition fails and the next reconcile re-evaluates ownership
			// instead of deleting the modified object.
			uid := obj.GetUID()
			resourceVersion := obj.GetResourceVersion()
			preconditions := client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}
			if err := r.Client.Delete(ctx, obj, preconditions); err != nil && !apierrs.IsNotFound(err) {
				return err
			}
		}
	}

	if dsp.Spec.APIServer.EnableRoute {
		err := r.Apply(dsp, params, serverRoute)
		if err != nil {
			return err
		}
	} else {
		route := &v1.Route{}
		namespacedNamed := types.NamespacedName{Name: "ds-pipeline-" + dsp.Name, Namespace: dsp.Namespace}
		err := r.DeleteResourceIfItExists(ctx, route, namespacedNamed)
		if err != nil {
			return err
		}
	}

	for _, template := range samplePipelineTemplates {
		err := r.Apply(dsp, params, template)
		if err != nil {
			return err
		}
	}

	log.Info("Finished applying APIServer Resources")
	return nil
}

// deleteAPIServerMetricsResources removes the authenticated metrics scrape
// resources when the DSPA is deleted. Namespaced owner refs do not cover every
// scrape object, so the finalizer deletes them explicitly.
func (r *DSPAReconciler) deleteAPIServerMetricsResources(ctx context.Context, dsp *dspav1.DataSciencePipelinesApplication) error {
	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "monitoring.coreos.com",
		Version: "v1",
		Kind:    "ServiceMonitor",
	})
	resources := []client.Object{
		monitor,
		&rbacv1.Role{},
		&rbacv1.RoleBinding{},
		&corev1.ConfigMap{},
	}
	names := []string{
		apiServerDefaultResourceNamePrefix + dsp.Name,
		"ds-pipeline-metrics-" + dsp.Name,
		"ds-pipeline-metrics-" + dsp.Name,
		"ds-pipeline-proxy-ca-" + dsp.Name,
	}
	for i, obj := range resources {
		namespacedName := types.NamespacedName{Name: names[i], Namespace: dsp.Namespace}
		if err := r.DeleteResourceIfItExists(ctx, obj, namespacedName); err != nil && !apierrs.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return err
		}
	}
	return nil
}
