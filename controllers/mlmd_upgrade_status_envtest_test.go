//go:build test_all || test_functional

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
	"path/filepath"
	"testing"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestMLMDFreshCandidateStatusRoundTrip(t *testing.T) {
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{filepath.Join("..", "config", "crd", "bases",
			"datasciencepipelinesapplications.opendatahub.io_datasciencepipelinesapplications.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, dspav1.AddToScheme(scheme))
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	ctx := t.Context()
	r := &DSPAReconciler{Client: kube}
	dspa := &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: "fresh-preflight", Namespace: "default"},
		Spec:       dspav1.DSPASpec{DSPVersion: "v2", ObjectStorage: &dspav1.ObjectStorage{}},
	}
	require.NoError(t, kube.Create(ctx, dspa))
	key := client.ObjectKeyFromObject(dspa)

	checkStoredCandidate := func(want bool) {
		t.Helper()
		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(dspav1.GroupVersion.WithKind("DataSciencePipelinesApplication"))
		require.NoError(t, kube.Get(ctx, key, stored))
		candidate, present, err := unstructured.NestedBool(stored.Object, "status", "mlmdUpgrade", "freshCandidate")
		require.NoError(t, err)
		require.Equal(t, want, present)
		require.Equal(t, want, candidate)

		dspa = &dspav1.DataSciencePipelinesApplication{}
		require.NoError(t, kube.Get(ctx, key, dspa))
		require.NotNil(t, dspa.Status.MLMDUpgrade)
		require.Equal(t, want, dspa.Status.MLMDUpgrade.FreshCandidate)
		require.Nil(t, dspa.Status.MLMDUpgrade.Attempt)
	}

	blocked := &dspav1.MLMDUpgradeStatus{
		Phase:  dspav1.MLMDUpgradePreflightBlocked,
		Reason: "PreflightProfileUnavailable",
	}
	require.NoError(t, r.commitMLMDStatus(ctx, dspa, blocked))
	checkStoredCandidate(false)

	eligible := dspa.Status.MLMDUpgrade.DeepCopy()
	eligible.FreshCandidate = true
	require.NoError(t, r.commitMLMDStatus(ctx, dspa, eligible))
	checkStoredCandidate(true)

	cleared := dspa.Status.MLMDUpgrade.DeepCopy()
	cleared.FreshCandidate = false
	require.NoError(t, r.commitMLMDStatus(ctx, dspa, cleared))
	checkStoredCandidate(false)
}
