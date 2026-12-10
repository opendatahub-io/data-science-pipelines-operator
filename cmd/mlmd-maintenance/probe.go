// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	probeAPIPrefix = "/apis/v2beta1"
	runEndpoint    = probeAPIPrefix + "/runs"
)

type historicalRead struct {
	Kind           string            `json:"kind"`
	SourcePath     string            `json:"sourcePath"`
	TargetPath     string            `json:"targetPath"`
	SourceFields   []string          `json:"sourceFields"`
	TargetFields   []string          `json:"targetFields"`
	SourceExpected []json.RawMessage `json:"sourceExpected,omitempty"`
	TargetExpected []json.RawMessage `json:"targetExpected,omitempty"`
}

type probeFixture struct {
	Reads []historicalRead `json:"reads"`
	Smoke json.RawMessage  `json:"smokeRun"`
}

type probeAPI struct {
	base, token string
	client      *http.Client
}

func runProbe(ctx context.Context, args []string) error {
	if len(args) != 6 {
		return errors.New("validation requires mode, HTTPS address, server name, project, attempt and operator namespace")
	}
	mode, endpoint, serverName, project, attempt, operatorNamespace := args[0], args[1], args[2], args[3], args[4], args[5]
	base, err := url.Parse(endpoint)
	if err != nil || base.Scheme != "https" || base.User != nil || base.Hostname() == "" || base.Path != "" || base.RawQuery != "" || base.Fragment != "" {
		return errors.New("invalid validation API origin")
	}
	roots, err := trustRoots("/probe/ca.crt")
	if err != nil {
		return err
	}
	token, err := os.ReadFile("/probe/token")
	if err != nil || strings.TrimSpace(string(token)) == "" {
		return errors.New("validation API token is unavailable")
	}
	var fixture probeFixture
	raw, err := os.ReadFile("/probe/fixture.json")
	if err != nil || json.Unmarshal(raw, &fixture) != nil {
		return errors.New("malformed validation fixture")
	}
	api := probeAPI{base: base.String(), token: strings.TrimSpace(string(token)), client: &http.Client{
		Timeout:       30 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	report := struct {
		Version int    `json:"version"`
		Status  string `json:"status"`
		Digest  string `json:"digest,omitempty"`
	}{Version: 1, Status: mode}
	switch mode {
	case "source", "historical", "reopened":
		report.Digest, err = api.readHistory(ctx, fixture.Reads, mode == "source")
		if err == nil && mode == "reopened" {
			err = api.verifyRouteDenial(ctx, fixture.Reads[0].TargetPath)
		}
	case "smoke":
		err = api.smoke(ctx, project, attempt, fixture.Smoke, operatorNamespace)
	default:
		err = errors.New("unknown validation action")
	}
	if err != nil {
		return err
	}
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return os.WriteFile("/dev/termination-log", data, 0600)
}

func (api probeAPI) verifyRouteDenial(ctx context.Context, path string) error {
	denied, err := os.ReadFile("/probe/denied-token")
	token := strings.TrimSpace(string(denied))
	if err != nil || token == "" || token == api.token {
		return errors.New("the separate denied identity is unavailable")
	}
	api.token = token
	status, _, err := api.request(ctx, http.MethodGet, path, nil)
	if err != nil || status != http.StatusForbidden {
		return errors.New("the low-privilege identity did not receive the expected public denial")
	}
	api.token = ""
	status, _, err = api.request(ctx, http.MethodGet, path, nil)
	if err != nil || (status != http.StatusUnauthorized && status != http.StatusForbidden) {
		return errors.New("the public API did not deny unauthenticated access")
	}
	return nil
}

func (api probeAPI) request(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	u, err := url.ParseRequestURI(path)
	if err != nil || u.IsAbs() || !strings.HasPrefix(u.Path, "/apis/") || strings.HasPrefix(path, "//") {
		return 0, nil, errors.New("invalid validation request path")
	}
	req, err := http.NewRequestWithContext(ctx, method, api.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("invalid validation request")
	}
	if api.token != "" {
		req.Header.Set("Authorization", "Bearer "+api.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := api.client.Do(req)
	if err != nil {
		return 0, nil, errors.New("validation request did not complete")
	}
	defer resp.Body.Close()
	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return resp.StatusCode, nil, errors.New("validation API returned an unreadable or oversized response")
	}
	return resp.StatusCode, data, nil
}

func (api probeAPI) get(ctx context.Context, path string, into any) error {
	status, data, err := api.request(ctx, http.MethodGet, path, nil)
	if err != nil || status != http.StatusOK || decodeProbeValue(data, into) != nil {
		return fmt.Errorf("validation API read failed with HTTP status %d", status)
	}
	return nil
}

func decodeProbeValue(data []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(into)
}

func (api probeAPI) readHistory(ctx context.Context, reads []historicalRead, source bool) (string, error) {
	var observations [][]any
	kinds := make(map[string]bool)
	for _, read := range reads {
		path, fields, expected := read.TargetPath, read.TargetFields, read.TargetExpected
		if source {
			path, fields, expected = read.SourcePath, read.SourceFields, read.SourceExpected
		}
		if len(fields) == 0 || len(read.SourceFields) != len(read.TargetFields) || len(reads) > 32 {
			return "", errors.New("historical validation requires bounded, comparable fields")
		}
		var document any
		if err := api.get(ctx, path, &document); err != nil {
			return "", err
		}
		var values []any
		mapped := len(read.SourceExpected) != 0 || len(read.TargetExpected) != 0
		if mapped && (len(read.SourceExpected) != len(fields) || len(read.TargetExpected) != len(fields)) {
			return "", errors.New("historical ID mapping requires a value for each source and target field")
		}
		for index, field := range fields {
			var current = document
			for _, key := range strings.Split(field, ".") {
				switch node := current.(type) {
				case map[string]any:
					current = node[key]
				case []any:
					index := slices.IndexFunc(node, func(item any) bool {
						object, ok := item.(map[string]any)
						name, value, valid := strings.Cut(key, "=")
						return ok && valid && object[name] == value
					})
					current = nil
					if index >= 0 {
						current = node[index]
					}
				default:
					current = nil
				}
			}
			if current == nil || current == "" {
				return "", errors.New("a historical validation field is missing")
			}
			if mapped {
				var want, legacy any
				if decodeProbeValue(expected[index], &want) != nil || !reflect.DeepEqual(current, want) ||
					decodeProbeValue(read.SourceExpected[index], &legacy) != nil {
					return "", errors.New("historical read does not match the qualified ID mapping")
				}
				current = legacy
			}
			values = append(values, current)
		}
		observations = append(observations, values)
		kinds[read.Kind] = true
	}
	for _, kind := range []string{"run", "task", "artifact", "lineage"} {
		if !kinds[kind] {
			return "", errors.New("historical fixture does not cover the required record types")
		}
	}
	data, err := json.Marshal(observations)
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

type smokeRun struct {
	ID         string `json:"run_id"`
	Name       string `json:"display_name"`
	Experiment string `json:"experiment_id"`
	State      string `json:"state"`
}

func (api probeAPI) smoke(ctx context.Context, project, attempt string, raw []byte, operatorNamespace string) error {
	name := "mlmd-smoke-" + attempt
	var payload map[string]json.RawMessage
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		return errors.New("malformed smoke-run fixture")
	}
	var experiment string
	if json.Unmarshal(payload["experiment_id"], &experiment) != nil || experiment == "" {
		return errors.New("smoke-run fixture requires a dedicated experiment")
	}
	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	kube, err := dynamic.NewForConfig(kubeConfig)
	if err != nil {
		return err
	}
	claimed, err := claimSmokeSubmission(ctx, kube, operatorNamespace, name)
	if err != nil {
		return err
	}
	var submitErr error
	if claimed {
		payload["display_name"], _ = json.Marshal(name)
		payload["namespace"], _ = json.Marshal(project)
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		// Claim before POST so a replacement Pod can only look up the run.
		status, _, err := api.request(ctx, http.MethodPost, runEndpoint, body)
		if err != nil {
			submitErr = fmt.Errorf("submit smoke run: %w", err)
		} else if status < 200 || status >= 300 {
			submitErr = fmt.Errorf("smoke run submission returned HTTP status %d", status)
		}
	}
	for {
		run, err := api.findSmokeRun(ctx, project, experiment, name)
		if err != nil {
			return errors.Join(err, submitErr)
		}
		if run != nil {
			switch run.State {
			case "FAILED", "CANCELED", "SKIPPED", "ERROR":
				return errors.New("the native smoke run failed")
			case "SUCCEEDED":
				if err := api.verifySmokeRun(ctx, kube, project, run.ID); err == nil {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), submitErr)
		case <-time.After(5 * time.Second):
		}
	}
}

func claimSmokeSubmission(ctx context.Context, kube dynamic.Interface, namespace, name string) (bool, error) {
	claims := kube.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(namespace)
	claim, err := claims.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if claim.Object["immutable"] == true {
		return false, nil
	}
	claim.Object["immutable"] = true
	claim.Object["data"] = map[string]any{"submission": "claimed"}
	if _, err := claims.Update(ctx, claim, metav1.UpdateOptions{}); err != nil {
		if apierrors.IsConflict(err) {
			// Another Pod may have committed the claim. Do not submit.
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (api probeAPI) findSmokeRun(ctx context.Context, project, experiment, name string) (*smokeRun, error) {
	q := url.Values{"experiment_id": {experiment}, "namespace": {project}, "page_size": {"50"}}
	var found *smokeRun
	for page := 0; page < 20; page++ {
		var result struct {
			Runs []smokeRun `json:"runs"`
			Next string     `json:"next_page_token"`
		}
		if err := api.get(ctx, runEndpoint+"?"+q.Encode(), &result); err != nil {
			return nil, err
		}
		for _, run := range result.Runs {
			if run.Name == name && run.Experiment == experiment {
				if found != nil || run.ID == "" {
					return nil, errors.New("the original smoke run could not be uniquely resolved")
				}
				found = &run
			}
		}
		if result.Next == "" {
			return found, nil
		}
		q.Set("page_token", result.Next)
	}
	return nil, errors.New("smoke-run lookup exceeded the experiment scan limit")
}

func (api probeAPI) verifySmokeRun(ctx context.Context, kube dynamic.Interface, project, run string) error {
	if strings.ContainsAny(run, "/?#") || run == "" {
		return errors.New("invalid native run identity")
	}
	var tasks struct {
		Tasks []json.RawMessage `json:"tasks"`
	}
	if err := api.get(ctx, runEndpoint+"/"+url.PathEscape(run)+"/tasks", &tasks); err != nil {
		return err
	}
	var links struct {
		ArtifactTasks []struct {
			ArtifactID string `json:"artifact_id"`
		} `json:"artifact_tasks"`
	}
	query := url.Values{"run_ids": {run}}
	if err := api.get(ctx, probeAPIPrefix+"/artifact_tasks?"+query.Encode(), &links); err != nil {
		return err
	}
	if len(tasks.Tasks) == 0 || len(links.ArtifactTasks) == 0 || links.ArtifactTasks[0].ArtifactID == "" {
		return errors.New("the successful native smoke run has no persisted task or artifact links")
	}
	var artifact map[string]any
	if err := api.get(ctx, probeAPIPrefix+"/artifacts/"+url.PathEscape(links.ArtifactTasks[0].ArtifactID), &artifact); err != nil || len(artifact) == 0 {
		return errors.New("the smoke-run artifact could not be read")
	}
	workflows, err := kube.Resource(schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}).Namespace(project).List(ctx,
		metav1.ListOptions{LabelSelector: "pipeline/runid=" + run, Limit: 2})
	if err != nil || len(workflows.Items) != 1 || workflows.GetContinue() != "" || workflows.Items[0].GetLabels()["pipeline/persistedFinalState"] != "true" {
		return errors.New("the native Workflow terminal report could not be verified")
	}
	return nil
}

func probeMLEgress(ctx context.Context, address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if _, err := net.DefaultResolver.LookupHost(ctx, host); err != nil {
		return errors.New("the MLMD address did not resolve during the egress check")
	}
	for range 3 {
		connection, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", address)
		if err == nil {
			connection.Close()
			return errors.New("the target API can still reach the legacy MLMD endpoint")
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

func verifyTargetDatabase(ctx context.Context, args []string) error {
	if len(args) != 8 {
		return errors.New("target startup requires the approved database identity and MLMD endpoint")
	}
	address, schemaName, username, serverUUID, identity, legacyWriter, ca, mlmdAddress := args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7]
	if err := probeMLEgress(ctx, mlmdAddress); err != nil {
		return err
	}
	password, err := os.ReadFile("/target-db/password")
	if err != nil || len(password) == 0 {
		return errors.New("the pinned runtime credential is unavailable")
	}
	server, _, err := net.SplitHostPort(address)
	if err != nil || !validDigest(identity) || !safeName.MatchString(username) || !safeName.MatchString(schemaName) || serverUUID == "" {
		return errors.New("invalid pinned runtime database identity")
	}
	roots, err := trustRoots(ca)
	if err != nil {
		return err
	}
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr, cfg.DBName, cfg.User, cfg.Passwd = "tcp", address, schemaName, username, string(password)
	cfg.TLS = &tls.Config{RootCAs: roots, ServerName: server, MinVersion: tls.VersionTLS12}
	cfg.Timeout = 10 * time.Second
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return errors.New("invalid pinned runtime database connection")
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	return verifyDatabase(ctx, db, cfg, serverUUID, identity, legacyWriter)
}
