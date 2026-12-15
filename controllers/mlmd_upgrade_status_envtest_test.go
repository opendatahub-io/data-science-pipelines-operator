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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func newMLMDStatusTestClient(t *testing.T) client.Client {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{filepath.Join("..", "config", "crd", "bases",
			"datasciencepipelinesapplications.opendatahub.io_datasciencepipelinesapplications.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, dspav1.AddToScheme(scheme))
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return kube
}

func TestMLMDFreshCandidateStatusRoundTrip(t *testing.T) {
	kube := newMLMDStatusTestClient(t)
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

func TestMLMDApprovedInputsStatusRoundTrip(t *testing.T) {
	kube := newMLMDStatusTestClient(t)
	ctx := t.Context()
	r := &DSPAReconciler{Client: kube}
	dspa := &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: "approved-inputs", Namespace: "default"},
		Spec:       dspav1.DSPASpec{DSPVersion: "v2", ObjectStorage: &dspav1.ObjectStorage{}},
	}
	require.NoError(t, kube.Create(ctx, dspa))
	key := client.ObjectKeyFromObject(dspa)
	prepared := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "preparation", Namespace: "default"},
		Data:       map[string]string{"mlmdAddress": "mlmd.example:8080"},
		BinaryData: map[string][]byte{"fixture": {1, 2, 3}},
	}
	require.NoError(t, kube.Create(ctx, prepared))

	legacy := &dspav1.MLMDUpgradeStatus{
		Phase: dspav1.MLMDUpgradeMigrating, Reason: mlmdMigrating,
		Attempt: &dspav1.MLMDUpgradeAttempt{
			ID: "attempt", DSPAUID: string(dspa.UID), Step: mlmdMigrating,
			TargetImage: "target-image", InputFingerprint: "preflight-fingerprint",
			Postwrite: &dspav1.MLMDPostwriteCheckpoint{
				AuthorizedAt: metav1.Now(), Generation: dspa.Generation,
				Migration:          dspav1.MLMDUpgradeJob{Name: "mlmd-migrate-attempt"},
				MigrationSecretUID: "migration-secret", RuntimeSecretUID: "runtime-secret",
			},
		},
	}
	require.NoError(t, r.commitMLMDStatus(ctx, dspa, legacy))
	stored := &dspav1.DataSciencePipelinesApplication{}
	require.NoError(t, kube.Get(ctx, key, stored))
	require.Nil(t, stored.Status.MLMDUpgrade.Attempt.Postwrite.ApprovedInputs)

	approved, err := mlmdSnapshotApprovedInputs(stored, prepared)
	require.NoError(t, err)
	next := stored.Status.MLMDUpgrade.DeepCopy()
	next.Attempt.Postwrite.ApprovedInputs = approved
	require.NoError(t, r.commitMLMDStatus(ctx, stored, next))

	readBack := &dspav1.DataSciencePipelinesApplication{}
	require.NoError(t, kube.Get(ctx, key, readBack))
	require.Equal(t, approved, readBack.Status.MLMDUpgrade.Attempt.Postwrite.ApprovedInputs)
	matched, err := mlmdApprovedDSPASpecMatches(readBack, readBack.Status.MLMDUpgrade.Attempt.Postwrite)
	require.NoError(t, err)
	require.True(t, matched)
}
