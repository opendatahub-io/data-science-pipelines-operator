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

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMLMDMaintenanceHTTP(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		r := httptest.NewRequest(method, "/apis/v2/runs", nil)
		w := httptest.NewRecorder()
		mlmdMaintenance(w, r)
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != `{"code":14,"message":"Service down while migration underway"}` {
			t.Fatalf("%s returned %d %q", method, w.Code, w.Body.String())
		}
	}
}

func TestMLMDMaintenanceGRPC(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api.RunService/CreateRun", nil)
	r.ProtoMajor = 2
	r.Header.Set("Content-Type", "application/grpc")
	w := httptest.NewRecorder()
	mlmdMaintenance(w, r)
	if w.Code != http.StatusOK || w.Header().Get("Grpc-Status") != "14" || w.Body.Len() != 0 {
		t.Fatalf("gRPC response was %d with headers %v and body %q", w.Code, w.Header(), w.Body.String())
	}
}
