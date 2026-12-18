//go:build test_all || test_unit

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
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	argoassets "github.com/opendatahub-io/data-science-pipelines-operator/config/argo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// containsWildcard checks if any entry in the slice equals "*".
func containsWildcard(items []string) bool {
	for _, item := range items {
		if item == "*" {
			return true
		}
	}
	return false
}

// checkClusterRoleForWildcards returns true if any rule has a wildcard in verbs,
// resources, or apiGroups. Extracted so both positive and negative tests use the
// same logic.
func checkClusterRoleForWildcards(role *rbacv1.ClusterRole) bool {
	for _, rule := range role.Rules {
		if containsWildcard(rule.Verbs) || containsWildcard(rule.Resources) || containsWildcard(rule.APIGroups) {
			return true
		}
	}
	return false
}

// checkMarkerLineForWildcards returns true if a kubebuilder RBAC marker contains
// verbs=*, resources=*, or groups=*.
func checkMarkerLineForWildcards(line string) bool {
	return strings.Contains(line, "verbs=*") ||
		strings.Contains(line, "resources=*") ||
		strings.Contains(line, "groups=*")
}

// --- Negative tests: verify the detection logic catches wildcards ---

func TestDetectsWildcardVerbs(t *testing.T) {
	role := &rbacv1.ClusterRole{
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"*"}},
		},
	}
	assert.True(t, checkClusterRoleForWildcards(role), "should detect wildcard in verbs")
}

func TestDetectsWildcardResources(t *testing.T) {
	role := &rbacv1.ClusterRole{
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"kubeflow.org"}, Resources: []string{"*"}, Verbs: []string{"get"}},
		},
	}
	assert.True(t, checkClusterRoleForWildcards(role), "should detect wildcard in resources")
}

func TestDetectsWildcardAPIGroups(t *testing.T) {
	role := &rbacv1.ClusterRole{
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"*"}, Resources: []string{"deployments"}, Verbs: []string{"get"}},
		},
	}
	assert.True(t, checkClusterRoleForWildcards(role), "should detect wildcard in apiGroups")
}

func TestPassesCleanRole(t *testing.T) {
	role := &rbacv1.ClusterRole{
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"create", "delete"}},
		},
	}
	assert.False(t, checkClusterRoleForWildcards(role), "should pass a role with no wildcards")
}

func TestDetectsWildcardInMarkerLine(t *testing.T) {
	tests := []struct {
		name   string
		line   string
		expect bool
	}{
		{"verbs wildcard", "//+kubebuilder:rbac:groups=core,resources=pods,verbs=*", true},
		{"resources wildcard", "//+kubebuilder:rbac:groups=kubeflow.org,resources=*,verbs=get", true},
		{"groups wildcard", "//+kubebuilder:rbac:groups=*,resources=deployments,verbs=get", true},
		{"clean marker", "//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch", false},
		{"mixed valid verbs", "//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expect, checkMarkerLineForWildcards(tt.line))
		})
	}
}

func TestDetectsWildcardInTemplateContent(t *testing.T) {
	withWildcard := `rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ['*']`
	assert.Contains(t, withWildcard, "'*'", "should detect YAML wildcard in template content")

	clean := `rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list"]`
	assert.NotContains(t, clean, "'*'", "should pass clean template content")
}

// --- Positive tests: verify the actual project files are clean ---

// TestNoWildcardsInClusterRoles parses both operator ClusterRoles and verifies
// no rule uses a "*" wildcard.
func TestNoWildcardsInClusterRoles(t *testing.T) {
	clusterRoles := []string{
		"../config/rbac/role.yaml",
		"../config/rbac/argo_role.yaml",
	}
	for _, path := range clusterRoles {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			assert.NoError(t, err, "failed to read %s", path)

			var role rbacv1.ClusterRole
			err = yaml.Unmarshal(data, &role)
			assert.NoError(t, err, "failed to unmarshal %s", path)

			assert.False(t, checkClusterRoleForWildcards(&role),
				"%s contains wildcard '*' in verbs, resources, or apiGroups", path)
		})
	}
}

// roleTemplatePaths returns every Role template under config/internal at any
// depth. RoleBinding templates are excluded: they carry no RBAC rules.
func roleTemplatePaths(t *testing.T) []string {
	t.Helper()
	var templates []string
	err := filepath.WalkDir("../config/internal", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if !d.IsDir() && strings.HasPrefix(name, "role") && strings.HasSuffix(name, ".yaml.tmpl") &&
			!strings.HasPrefix(name, "rolebinding") {
			templates = append(templates, path)
		}
		return nil
	})
	assert.NoError(t, err)
	assert.NotEmpty(t, templates, "no role templates found under config/internal — check WalkDir filter")
	return templates
}

// TestNoWildcardsInRoleTemplates discovers all Role templates and
// scans them for YAML-style wildcard entries ('*').
func TestNoWildcardsInRoleTemplates(t *testing.T) {
	templates := roleTemplatePaths(t)

	for _, path := range templates {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			assert.NoError(t, err, "failed to read %s", path)

			assert.NotContains(t, string(data), "'*'",
				"%s contains YAML wildcard '*'; use explicit verbs/resources/apiGroups", path)
		})
	}
}

// TestNoWildcardsInKubebuilderMarkers scans all controller source files that
// contain kubebuilder RBAC markers for wildcard values.
func TestNoWildcardsInKubebuilderMarkers(t *testing.T) {
	sourceFiles := []string{
		"dspipeline_controller.go",
		"webhook.go",
	}
	for _, file := range sourceFiles {
		t.Run(file, func(t *testing.T) {
			data, err := os.ReadFile(file)
			assert.NoError(t, err, "failed to read %s", file)

			scanner := bufio.NewScanner(strings.NewReader(string(data)))
			lineNum := 0
			for scanner.Scan() {
				lineNum++
				line := strings.TrimSpace(scanner.Text())
				if !strings.HasPrefix(line, "//+kubebuilder:rbac:") {
					continue
				}
				assert.False(t, checkMarkerLineForWildcards(line),
					fmt.Sprintf("%s:%d: kubebuilder marker contains wildcard: %s", file, lineNum, line))
			}
			assert.NoError(t, scanner.Err())
		})
	}
}

// collectPermissions extracts all (apiGroup, resource, verb) triples from RBAC rules.
func collectPermissions(rules []rbacv1.PolicyRule) map[string]bool {
	perms := make(map[string]bool)
	for _, rule := range rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				for _, verb := range rule.Verbs {
					perms[fmt.Sprintf("%s/%s/%s", group, resource, verb)] = true
				}
			}
		}
	}
	return perms
}

// loadOperatorPermissions returns the union of all permissions from the
// operator's ClusterRoles (role.yaml + argo_role.yaml).
func loadOperatorPermissions(t *testing.T) map[string]bool {
	t.Helper()
	perms := make(map[string]bool)
	for _, path := range []string{"../config/rbac/role.yaml", "../config/rbac/argo_role.yaml"} {
		data, err := os.ReadFile(path)
		assert.NoError(t, err)

		var role rbacv1.ClusterRole
		assert.NoError(t, yaml.Unmarshal(data, &role))

		for k, v := range collectPermissions(role.Rules) {
			perms[k] = v
		}
	}
	return perms
}

// parseRoleTemplate reads a Role template, strips Go template expressions
// and conditional lines, and returns the parsed rules.
func parseRoleTemplate(t *testing.T, path string) []rbacv1.PolicyRule {
	t.Helper()
	data, err := os.ReadFile(path)
	assert.NoError(t, err)

	// Remove lines that are purely template control flow ({{- if }}, {{- end }})
	// so the remaining YAML is valid.
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "{{-") || trimmed == "{{end}}" {
			continue
		}
		lines = append(lines, line)
	}
	cleaned := regexp.MustCompile(`\{\{[^}]*\}\}`).ReplaceAllString(strings.Join(lines, "\n"), "placeholder")

	var role rbacv1.Role
	if err := yaml.Unmarshal([]byte(cleaned), &role); err != nil {
		t.Fatalf("could not parse %s after stripping template expressions: %v", path, err)
	}
	return role.Rules
}

func parseRole(t *testing.T, path string) []rbacv1.PolicyRule {
	t.Helper()
	data, err := os.ReadFile(path)
	assert.NoError(t, err)

	var role rbacv1.ClusterRole
	assert.NoError(t, yaml.Unmarshal(data, &role))
	return role.Rules
}

func TestOperatorRolesOmitUnusedPermissions(t *testing.T) {
	const dspa = "datasciencepipelinesapplications.opendatahub.io/datasciencepipelinesapplications"
	perms := loadOperatorPermissions(t)
	for _, permission := range []string{
		"/secrets/patch",
		dspa + "/create",
		dspa + "/patch",
		dspa + "/status/get",
		dspa + "/status/patch",
	} {
		assert.False(t, perms[permission], "unexpected operator permission %q", permission)
	}
	assert.Contains(t, perms, dspa+"/update")
	assert.Contains(t, perms, dspa+"/status/update")

	for permission := range perms {
		assert.False(t, strings.HasPrefix(permission, "/persistentvolumes/"), "unexpected operator permission %q", permission)
	}

	// Roles granted to workload ServiceAccounts must not read PersistentVolumes
	// either. The operator ClusterRoles were checked above; cover every Role
	// template shipped in the internal manifests.
	for _, path := range roleTemplatePaths(t) {
		t.Run(path, func(t *testing.T) {
			for _, rule := range parseRoleTemplate(t, path) {
				assert.NotContains(t, rule.Resources, "persistentvolumes",
					"%s must not grant PersistentVolume access", path)
			}
		})
	}
}

func TestOperatorClusterRoleAccessIsScoped(t *testing.T) {
	rules := append(parseRole(t, "../config/rbac/role.yaml"), parseRole(t, "../config/rbac/argo_role.yaml")...)
	var clusterRoleRules []rbacv1.PolicyRule
	for _, rule := range rules {
		if slices.Contains(rule.APIGroups, rbacv1.GroupName) && slices.Contains(rule.Resources, "clusterroles") {
			clusterRoleRules = append(clusterRoleRules, rule)
		}
	}

	assets, err := argoassets.Objects("test-namespace")
	require.NoError(t, err)
	wantNames := map[string]bool{k8sWebhookName: true}
	for _, asset := range assets {
		if asset.GetKind() == "ClusterRole" {
			wantNames[asset.GetName()] = true
		}
	}
	for _, verb := range []string{"get", "update", "delete"} {
		names := make(map[string]bool)
		for _, rule := range clusterRoleRules {
			if !slices.Contains(rule.Verbs, verb) {
				continue
			}
			assert.NotEmpty(t, rule.ResourceNames, "operator can %s arbitrary ClusterRoles", verb)
			for _, name := range rule.ResourceNames {
				names[name] = true
			}
		}
		assert.Equal(t, wantNames, names, "allowed ClusterRole names for %s", verb)
	}

	for _, verb := range []string{"create", "list", "watch"} {
		allowed := slices.ContainsFunc(clusterRoleRules, func(rule rbacv1.PolicyRule) bool {
			return len(rule.ResourceNames) == 0 && slices.Contains(rule.Verbs, verb)
		})
		assert.True(t, allowed, "operator needs ClusterRole %s without a name restriction", verb)
	}
}

func assertPermissionsCovered(t *testing.T, operatorPerms map[string]bool, rules []rbacv1.PolicyRule) {
	t.Helper()
	for perm := range collectPermissions(rules) {
		assert.True(t, operatorPerms[perm],
			"created Role requires permission %q which is missing from the operator service account's ClusterRoles", perm)
	}
}

// TestOperatorRolesAreSupersetOfRoleTemplates verifies that the union of the
// operator's ClusterRoles covers every permission in the namespace-scoped Role
// templates the operator creates. Required by Kubernetes RBAC escalation prevention.
func TestOperatorRolesAreSupersetOfRoleTemplates(t *testing.T) {
	operatorPerms := loadOperatorPermissions(t)

	for _, path := range roleTemplatePaths(t) {
		t.Run(path, func(t *testing.T) {
			assertPermissionsCovered(t, operatorPerms, parseRoleTemplate(t, path))
		})
	}
}

// TestOperatorRolesAreSupersetOfEmbeddedArgoRoles verifies that the ClusterRoles
// bound to the controller-manager service account cover every permission in the
// embedded Argo Roles it creates. Kubernetes rejects privilege escalation when
// a service account creates a Role containing permissions it does not hold.
func TestOperatorRolesAreSupersetOfEmbeddedArgoRoles(t *testing.T) {
	operatorPerms := loadOperatorPermissions(t)

	roles := map[string]string{
		"aggregate-to-admin": "../config/argo/clusterrole.argo-aggregate-to-admin.yaml",
		"aggregate-to-edit":  "../config/argo/clusterrole.argo-aggregate-to-edit.yaml",
		"aggregate-to-view":  "../config/argo/clusterrole.argo-aggregate-to-view.yaml",
		"argo-cluster-role":  "../config/argo/clusterrole.argo-cluster-role.yaml",
		"argo-role":          "../config/argo/role.argo.yaml",
	}

	for name, path := range roles {
		t.Run(name, func(t *testing.T) {
			assertPermissionsCovered(t, operatorPerms, parseRole(t, path))
		})
	}
}
