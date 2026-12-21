//go:build test_all || test_unit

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
	"testing"

	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func caBundleDSPA(name, namespace, dspVersion string, caBundle *dspav1.CABundle) *dspav1.DataSciencePipelinesApplication {
	return &dspav1.DataSciencePipelinesApplication{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: dspav1.DSPASpec{
			DSPVersion: dspVersion,
			APIServer:  &dspav1.APIServer{CABundle: caBundle},
		},
	}
}

func TestIndexAPIServerCABundleConfigMap(t *testing.T) {
	for _, tc := range []struct {
		name string
		dspa *dspav1.DataSciencePipelinesApplication
		want []string
	}{
		{name: "no API server", dspa: &dspav1.DataSciencePipelinesApplication{}},
		{name: "no CA bundle", dspa: caBundleDSPA("a", "ns", "v2", nil)},
		{name: "empty ConfigMap name", dspa: caBundleDSPA("a", "ns", "v2", &dspav1.CABundle{ConfigMapKey: "ca.crt"})},
		{
			name: "CA bundle",
			dspa: caBundleDSPA("a", "ns", "v2", &dspav1.CABundle{ConfigMapName: "db-ca", ConfigMapKey: "ca.crt"}),
			want: []string{"db-ca"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, indexAPIServerCABundleConfigMap(tc.dspa))
		})
	}
	assert.Nil(t, indexAPIServerCABundleConfigMap(&corev1.ConfigMap{}))
}

func TestDSPAsReferencingCABundle(t *testing.T) {
	reconciler := NewFakeController()
	dbCA := &dspav1.CABundle{ConfigMapName: "db-ca", ConfigMapKey: "ca.crt"}
	reader := fake.NewClientBuilder().
		WithScheme(reconciler.Scheme).
		WithIndex(&dspav1.DataSciencePipelinesApplication{}, apiServerCABundleConfigMapIndex, indexAPIServerCABundleConfigMap).
		WithObjects(
			caBundleDSPA("uses-ca", "team-a", "v2", dbCA),
			caBundleDSPA("also-uses-ca", "team-a", "v2", dbCA),
			caBundleDSPA("other-ca", "team-a", "v2", &dspav1.CABundle{ConfigMapName: "other-ca", ConfigMapKey: "ca.crt"}),
			caBundleDSPA("no-ca", "team-a", "v2", nil),
			caBundleDSPA("unsupported-version", "team-a", "v1", dbCA),
			caBundleDSPA("other-namespace", "team-b", "v2", dbCA),
		).
		Build()
	mapFunc := reconciler.dspasReferencingCABundle(reader)

	requests := mapFunc(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-ca", Namespace: "team-a"}})
	assert.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "uses-ca"}},
		{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "also-uses-ca"}},
	}, requests)

	requests = mapFunc(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "unreferenced", Namespace: "team-a"}})
	require.Empty(t, requests)
}
