// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func TestVerifyMigrationReportRequiresOriginalEvidence(t *testing.T) {
	for _, test := range []struct {
		name, report string
		allowed      []string
		fails        bool
	}{
		{"counts from already-native retry", `{"status":"complete","tasks":3}`, nil, true},
		{"empty but verified migration", `{"status":"complete","migrated_by_kind":{"execution":0,"artifact":0,"event":0},"skipped":null}`, nil, false},
		{"unapproved skip", `{"status":"complete","migrated_by_kind":{"execution":0,"artifact":0,"event":0},"skipped":[{"kind":"execution","reason":"unrelated"}]}`, nil, true},
		{"approved skip", `{"status":"complete","migrated_by_kind":{"execution":0,"artifact":0,"event":0},"skipped":[{"kind":"execution","reason":"unrelated"}]}`, []string{"execution/unrelated"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := verifyMigrationReport(strings.NewReader(test.report), test.allowed)
			require.Equal(t, test.fails, err != nil, "report error: %v", err)
		})
	}
}

func TestMLMDSmokeJobClaimSurvivesPodReplacement(t *testing.T) {
	ctx := context.Background()
	claim := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "mlmd-smoke-attempt", "namespace": "operator"},
	}}
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme(), claim)
	claimed, err := claimSmokeSubmission(ctx, kube, "operator", "mlmd-smoke-attempt")
	require.NoError(t, err)
	require.True(t, claimed)
	claimed, err = claimSmokeSubmission(ctx, kube, "operator", "mlmd-smoke-attempt")
	require.NoError(t, err)
	require.False(t, claimed)
}

func TestMLMDSmokeReadsUseODHDSPAPI(t *testing.T) {
	responses := map[string]string{
		"/apis/v2beta1/runs?experiment_id=exp&namespace=project&page_size=50": `{"runs":[{"run_id":"run","display_name":"smoke","experiment_id":"exp","state":"SUCCEEDED"}]}`,
		"/apis/v2beta1/runs/run/tasks":                                        `{"tasks":[{"task_id":"task"}]}`,
		"/apis/v2beta1/artifact_tasks?run_ids=run":                            `{"artifact_tasks":[{"artifact_id":"artifact"}]}`,
		"/apis/v2beta1/artifacts/artifact":                                    `{"artifact_id":"artifact"}`,
	}
	transport := probeTestTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		body, ok := responses[req.URL.RequestURI()]
		if req.Method != http.MethodGet || !ok {
			w.WriteHeader(http.StatusNotFound)
			return w.Result(), nil
		}
		_, _ = fmt.Fprint(w, body)
		return w.Result(), nil
	})
	api := probeAPI{base: "https://api.example", client: &http.Client{Transport: transport}}
	workflow := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata": map[string]any{
			"name":      "workflow",
			"namespace": "project",
			"labels":    map[string]any{"pipeline/runid": "run", "pipeline/persistedFinalState": "true"},
		},
	}}
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme(), workflow)
	run, err := api.findSmokeRun(t.Context(), "project", "exp", "smoke")
	require.NoError(t, err)
	require.NotNil(t, run)
	require.Equal(t, "SUCCEEDED", run.State)
	require.NoError(t, api.verifySmokeRun(t.Context(), kube, "project", run.ID))
}

func TestMLMDHistoricalReadsCompareSelectedFields(t *testing.T) {
	transport := probeTestTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Header.Get("Authorization") != "Bearer probe" {
			w.WriteHeader(http.StatusForbidden)
			return w.Result(), nil
		}
		switch req.URL.Path {
		case "/apis/source":
			_, _ = fmt.Fprint(w, `{"legacy":[{"name":"wanted","value":"same"},{"name":"other","value":"ignore"}]}`)
		case "/apis/target":
			_, _ = fmt.Fprint(w, `{"native":{"value":"same","mapped":"native-id"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return w.Result(), nil
	})
	api := probeAPI{base: "https://api.example", token: "probe", client: &http.Client{Transport: transport}}
	var reads []historicalRead
	for _, kind := range []string{"run", "task", "artifact", "lineage"} {
		reads = append(reads, historicalRead{Kind: kind, SourcePath: "/apis/source", TargetPath: "/apis/target",
			SourceFields: []string{"legacy.name=wanted.value"}, TargetFields: []string{"native.value"}})
	}
	ctx := context.Background()
	source, err := api.readHistory(ctx, reads, true)
	require.NoError(t, err)
	target, err := api.readHistory(ctx, reads, false)
	require.NoError(t, err)
	require.Equal(t, source, target)
	reads[1].TargetFields = []string{"native.missing"}
	_, err = api.readHistory(ctx, reads, false)
	require.Error(t, err)
	reads[1].TargetFields = []string{"native.mapped"}
	reads[1].SourceExpected = []json.RawMessage{json.RawMessage(`"same"`)}
	reads[1].TargetExpected = []json.RawMessage{json.RawMessage(`"native-id"`)}
	target, err = api.readHistory(ctx, reads, false)
	require.NoError(t, err)
	require.Equal(t, source, target)
}

type probeTestTransport func(*http.Request) (*http.Response, error)

func (transport probeTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}
