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

package watch

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/pki"
)

// fakeAPI answers like a Kubernetes API whose cluster comes up over successive checks
// (each check reads /version first).
func fakeAPI(t *testing.T) *httptest.Server {
	var checks atomic.Int32
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := checks.Load()
		p := r.URL.Path
		switch {
		case p == "/version":
			if checks.Add(1) == 1 {
				http.Error(w, "starting", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"gitVersion": "v1.37.2+rke2r1"}`)
		case p == "/api/v1/nodes":
			ready := "False"
			if n >= 3 {
				ready = "True"
			}
			fmt.Fprintf(w, `{"items": [
				{"metadata": {"name": "lab-cp-01"}, "status": {"conditions": [{"type": "Ready", "status": "True"}],
					"nodeInfo": {"kernelVersion": "6.12.0-160100.9-default", "architecture": "amd64"}}},
				{"metadata": {"name": "lab-worker-01"}, "status": {"conditions": [{"type": "Ready", "status": %q}],
					"nodeInfo": {"kernelVersion": "6.12.0-160100.9-default", "architecture": "arm64"}}}]}`, ready)
		case p == "/apis/helm.cattle.io/v1/helmcharts":
			fmt.Fprint(w, `{"items": [
				{"metadata": {"name": "cert-manager", "namespace": "kube-system"}, "spec": {"targetNamespace": "cert-manager"}, "status": {"jobName": "helm-install-cert-manager"}},
				{"metadata": {"name": "rancher", "namespace": "kube-system"}, "spec": {"targetNamespace": "cattle-system"}, "status": {"jobName": "helm-install-rancher"}}]}`)
		case strings.HasSuffix(p, "/helm-install-cert-manager"), strings.HasSuffix(p, "/helm-install-rancher") && n >= 4:
			fmt.Fprint(w, `{"status": {"succeeded": 1}}`)
		case strings.HasSuffix(p, "/helm-install-rancher"):
			fmt.Fprint(w, `{"status": {"failed": 1}}`)
		case p == "/apis/apps/v1/namespaces/cattle-system/deployments":
			available := 0
			if n >= 5 {
				available = 1
			}
			// Another release's workload in the same namespace must not count.
			fmt.Fprintf(w, `{"items": [
				{"metadata": {"name": "rancher", "annotations": {"meta.helm.sh/release-name": "rancher"}}, "spec": {"replicas": 1}, "status": {"availableReplicas": %d}},
				{"metadata": {"name": "other", "annotations": {"meta.helm.sh/release-name": "other"}}, "spec": {"replicas": 1}, "status": {"availableReplicas": 0}}]}`, available)
		case strings.HasPrefix(p, "/apis/apps/v1/namespaces/"):
			fmt.Fprint(w, `{"items": []}`)
		case p == "/apis/metallb.io/v1beta1":
			if n < 3 { // the CRD is not installed yet
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, `{"resources": [{"name": "ipaddresspools", "kind": "IPAddressPool", "namespaced": true},
				{"name": "ipaddresspools/status", "kind": "IPAddressPool", "namespaced": true}]}`)
		case p == "/apis/metallb.io/v1beta1/namespaces/metallb-system/ipaddresspools/ingress-ippool" && n >= 4:
			fmt.Fprint(w, `{"kind": "IPAddressPool"}`)
		case p == "/api/v1":
			fmt.Fprint(w, `{"resources": [{"name": "configmaps", "kind": "ConfigMap", "namespaced": true}]}`)
		case p == "/api/v1/namespaces/default/configmaps/settings":
			fmt.Fprint(w, `{"kind": "ConfigMap"}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func target(t *testing.T, api, rancher *httptest.Server) Target {
	t.Helper()
	p, err := pki.Generate(t.TempDir(), "lab")
	if err != nil {
		t.Fatal(err)
	}
	cert, key, err := p.ClientCertificate(pki.AdminUser, pki.AdminGroup)
	if err != nil {
		t.Fatal(err)
	}
	return Target{
		Server:     api.URL,
		ServerCA:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw}),
		ClientCert: cert,
		ClientKey:  key,
		Nodes:      []string{"lab-cp-01", "lab-worker-01"},
		Charts:     []string{"cert-manager", "rancher"},
		Manifests: []Object{
			{APIVersion: "metallb.io/v1beta1", Kind: "IPAddressPool", Namespace: "metallb-system", Name: "ingress-ippool"},
			{APIVersion: "v1", Kind: "ConfigMap", Name: "settings"},
		},
		RancherURL: rancher.URL,
		Interval:   time.Millisecond,
	}
}

func TestWatch(t *testing.T) {
	api := fakeAPI(t)
	defer api.Close()
	rancher := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "pong") }))
	defer rancher.Close()

	var buf bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Watch(ctx, target(t, api, rancher), log.New(log.WithBuffer(&buf))); err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	out := buf.String()
	for _, want := range []string{
		"2 nodes, 2 charts, 2 manifest objects, and Rancher",
		"Kubernetes API is not reachable yet",
		"Kubernetes API is up (v1.37.2+rke2r1)",
		"Nodes ready: 1/2 on 6.12.0-160100.9-default (amd64), 6.12.0-160100.9-default (arm64), waiting for lab-worker-01",
		"Charts ready: 1/2, waiting for rancher (failing)",
		"Charts ready: 1/2, waiting for rancher (deployment rancher 0/1)",
		"Manifests applied: 1/2, waiting for IPAddressPool metallb-system/ingress-ippool",
		"Nodes ready: 2/2 on 6.12.0-160100.9-default (amd64), 6.12.0-160100.9-default (arm64)",
		"Charts ready: 2/2",
		"Manifests applied: 2/2",
		"Rancher answers at",
		"The cluster is ready",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "Kubernetes API is up") != 1 {
		t.Errorf("unchanged lines must be logged once:\n%s", out)
	}
}

func TestWatchTimeout(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	defer api.Close()
	rancher := httptest.NewTLSServer(http.NotFoundHandler())
	defer rancher.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := Watch(ctx, target(t, api, rancher), log.New(log.WithDiscardAll()))
	if err == nil || !strings.Contains(err.Error(), "not ready after") || !strings.Contains(err.Error(), "is not reachable yet") {
		t.Errorf("expected a timeout naming what is missing, got %v", err)
	}
}

func TestJoinAnd(t *testing.T) {
	for want, parts := range map[string][]string{
		"":                              nil,
		"1 node":                        {"1 node"},
		"1 node and 2 charts":           {"1 node", "2 charts"},
		"1 node, 2 charts, and Rancher": {"1 node", "2 charts", "Rancher"},
	} {
		if got := joinAnd(parts); got != want {
			t.Errorf("joinAnd(%v) = %q, want %q", parts, got, want)
		}
	}
}

func TestCount(t *testing.T) {
	for n, want := range map[int]string{0: "0 charts", 1: "1 chart", 3: "3 charts"} {
		if got := count(n, "chart"); got != want {
			t.Errorf("count(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestParseManifest(t *testing.T) {
	objects, err := ParseManifest([]byte(`apiVersion: v1
kind: ConfigMap
metadata: {name: a, namespace: x}
---
# a comment only
---
apiVersion: v1
kind: List
items:
  - {apiVersion: v1, kind: Secret, metadata: {name: b}}
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata: {name: c, namespace: metallb-system}
`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range objects {
		got = append(got, o.String())
	}
	if strings.Join(got, "; ") != "ConfigMap x/a; Secret b; L2Advertisement metallb-system/c" {
		t.Errorf("unexpected objects: %v", got)
	}
}

func TestWaitingFor(t *testing.T) {
	tg := Target{RancherURL: "https://rancher.example.com"}
	if got := waitingFor(Status{Err: fmt.Errorf("refused")}, tg); got != "waiting for the Kubernetes API" {
		t.Errorf("waitingFor = %q", got)
	}
	st := Status{APIVersion: "v1", NodesPending: []string{"w-1"}, ChartsPending: []string{"rancher (deployment rancher 0/1)"}, ManifestsPending: []string{"a", "b"}}
	if got := waitingFor(st, tg); got != "waiting for w-1, rancher (deployment rancher 0/1), 2 manifest objects" {
		t.Errorf("waitingFor = %q", got)
	}
	// The chart is installed, Rancher does not answer yet.
	st = Status{APIVersion: "v1"}
	if got := waitingFor(st, tg); got != "waiting for rancher" {
		t.Errorf("waitingFor = %q", got)
	}
}
