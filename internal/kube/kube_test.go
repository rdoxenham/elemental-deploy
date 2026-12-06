/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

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

package kube

import (
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClient(t *testing.T) {
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("Authorization")+" "+string(body))
		switch {
		case strings.HasSuffix(r.URL.Path, "/missing"):
			http.Error(w, `{"message":"not here"}`, http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/forbidden"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"kind":"Status","message":"secrets is forbidden"}`)
		default:
			_, _ = io.WriteString(w, `{"metadata":{"name":"host-0"}}`)
		}
	}))
	defer srv.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
current-context: mgmt
clusters:
- name: mgmt
  cluster:
    server: `+srv.URL+`
    certificate-authority-data: `+base64.StdEncoding.EncodeToString(ca)+`
users:
- name: admin
  user:
    token: secret-token
contexts:
- name: mgmt
  context: {cluster: mgmt, user: admin}
`), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(kubeconfig, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var obj struct {
		Metadata struct{ Name string } `json:"metadata"`
	}
	if err := c.Get(ctx, "/apis/x/host-0", &obj); err != nil || obj.Metadata.Name != "host-0" {
		t.Fatalf("Get: %+v %v", obj, err)
	}
	if err := c.Get(ctx, "/apis/x/missing", &obj); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
	var apiErr *APIError
	if err := c.Get(ctx, "/apis/x/forbidden", &obj); !errors.As(err, &apiErr) || apiErr.Message != "secrets is forbidden" {
		t.Errorf("expected the API's message, got %v", err)
	}
	if err := c.MergePatch(ctx, "/apis/x/host-0", map[string]any{"spec": map[string]any{"image": nil}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(ctx, "/api/v1/namespaces/n/secrets/s", "elemental3-deploy", map[string]string{"kind": "Secret"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "/apis/x/missing"); err != nil {
		t.Errorf("deleting a missing object is not an error: %v", err)
	}
	all := strings.Join(seen, "\n")
	for _, want := range []string{
		"Bearer secret-token",
		`PATCH /apis/x/host-0 application/merge-patch+json Bearer secret-token {"spec":{"image":null}}`,
		"PATCH /api/v1/namespaces/n/secrets/s?fieldManager=elemental3-deploy&force=true application/apply-patch+yaml",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}

	if _, err := Load(kubeconfig, "other"); err == nil {
		t.Error("expected an error for a missing context")
	}
}

func TestExecPluginsAreRefused(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	_ = os.WriteFile(kubeconfig, []byte(`current-context: c
clusters: [{name: c, cluster: {server: "https://h"}}]
users: [{name: u, user: {exec: {command: aws}}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
`), 0o600)
	if _, err := Load(kubeconfig, ""); err == nil || !strings.Contains(err.Error(), "exec credential plugin") {
		t.Errorf("expected the exec plugin to be refused: %v", err)
	}
}
