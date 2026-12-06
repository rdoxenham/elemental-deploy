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

// Package watch follows a deployed cluster until it is usable: the Kubernetes API answers,
// every node is Ready, every enabled chart is installed and, if enabled, Rancher answers.
// It talks to the API with a client certificate (no kubectl), and only reports changes.
package watch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/progress"
)

// Target is what to watch.
type Target struct {
	// Server is the Kubernetes API, https://host:port.
	Server string
	// ServerCA verifies the API's certificate; ClientCert and ClientKey authenticate (PEM).
	ServerCA, ClientCert, ClientKey []byte
	// Nodes are the hostnames that must be Ready.
	Nodes []string
	// Charts are the HelmChart names that must be installed, with their workloads available.
	Charts []string
	// Manifests are the objects that must exist.
	Manifests []Object
	// RancherURL, if set, must answer /ping.
	RancherURL string
	// Interval between checks. Default: 15s.
	Interval time.Duration
}

// Status is the cluster's state at one check.
type Status struct {
	APIVersion   string
	NodesReady   []string
	NodesPending []string
	// NodeSystems are the nodes' distinct kernels and architectures, "<kernel> (<arch>)".
	NodeSystems []string
	ChartsDone  []string
	// ChartsPending are the charts not ready yet, with why: "(failing)" when their last job
	// failed (jobs retry, so it may recover), the workloads not yet available once installed.
	ChartsPending    []string
	ManifestsDone    []string
	ManifestsPending []string
	RancherUp        bool
	// Err is why the API could not be checked, e.g. not reachable yet.
	Err error
}

// Ready reports whether the cluster is usable.
func (s Status) Ready(t Target) bool {
	return s.Err == nil && s.APIVersion != "" && len(s.NodesPending) == 0 && len(s.ChartsPending) == 0 &&
		len(s.ManifestsPending) == 0 && (t.RancherURL == "" || s.RancherUp)
}

// Watch checks the cluster until it is ready or ctx ends, logging what changed.
func Watch(ctx context.Context, t Target, logger log.Logger) error {
	c, err := newClient(t)
	if err != nil {
		return err
	}
	interval := t.Interval
	if interval == 0 {
		interval = 15 * time.Second
	}
	start := time.Now()
	parts := []string{count(len(t.Nodes), "node"), count(len(t.Charts), "chart"), count(len(t.Manifests), "manifest object")}
	if t.RancherURL != "" {
		parts = append(parts, "Rancher")
	}
	logger.Info("Waiting for the cluster at %s: %s", t.Server, joinAnd(parts))

	var last []string
	spinner := progress.Start(logger, "waiting for the Kubernetes API")
	defer spinner.Stop()
	for {
		st := c.check(ctx, t)
		if lines := describe(st, t); !slices.Equal(lines, last) {
			spinner.Log(func() {
				for _, l := range lines {
					if !slices.Contains(last, l) {
						logger.Info("%s", l)
					}
				}
			})
			last = lines
		}
		if st.Ready(t) {
			spinner.Stop()
			logger.Info("The cluster is ready (%s)", time.Since(start).Round(time.Second))
			return nil
		}
		spinner.Status(waitingFor(st, t))
		select {
		case <-ctx.Done():
			return fmt.Errorf("the cluster is not ready after %s: %s", time.Since(start).Round(time.Second), strings.Join(last, "; "))
		case <-time.After(interval):
		}
	}
}

// waitingFor is the spinner's status: what the cluster still lacks.
func waitingFor(st Status, t Target) string {
	if st.Err != nil || st.APIVersion == "" {
		return "waiting for the Kubernetes API"
	}
	pending := append(append([]string{}, st.NodesPending...), st.ChartsPending...)
	if n := len(st.ManifestsPending); n > 0 {
		pending = append(pending, count(n, "manifest object"))
	}
	// Rancher answering is part of "rancher": listed once, as the chart while that is pending.
	if t.RancherURL != "" && !st.RancherUp && !slices.ContainsFunc(st.ChartsPending, func(c string) bool {
		return c == "rancher" || strings.HasPrefix(c, "rancher ")
	}) {
		pending = append(pending, "rancher")
	}
	return "waiting for " + strings.Join(pending, ", ")
}

// describe summarises a status in stable lines, so that only changes are logged.
func describe(st Status, t Target) []string {
	if st.Err != nil {
		return []string{"Kubernetes API is not reachable yet: " + firstLine(st.Err.Error())}
	}
	lines := []string{"Kubernetes API is up (" + st.APIVersion + ")"}
	nodes := fmt.Sprintf("Nodes ready: %d/%d", len(st.NodesReady), len(t.Nodes))
	if len(st.NodeSystems) > 0 {
		nodes += " on " + strings.Join(st.NodeSystems, ", ")
	}
	if len(st.NodesPending) > 0 {
		nodes += ", waiting for " + strings.Join(st.NodesPending, ", ")
	}
	lines = append(lines, nodes)
	if len(t.Charts) > 0 {
		if len(st.ChartsPending) > 0 {
			lines = append(lines, fmt.Sprintf("Charts ready: %d/%d, waiting for %s", len(st.ChartsDone), len(t.Charts), strings.Join(st.ChartsPending, ", ")))
		} else {
			lines = append(lines, fmt.Sprintf("Charts ready: %d/%d", len(st.ChartsDone), len(t.Charts)))
		}
	}
	if len(t.Manifests) > 0 {
		if len(st.ManifestsPending) > 0 {
			lines = append(lines, fmt.Sprintf("Manifests applied: %d/%d, waiting for %s", len(st.ManifestsDone), len(t.Manifests), strings.Join(st.ManifestsPending, ", ")))
		} else {
			lines = append(lines, fmt.Sprintf("Manifests applied: %d/%d", len(st.ManifestsDone), len(t.Manifests)))
		}
	}
	if t.RancherURL != "" {
		if st.RancherUp {
			lines = append(lines, "Rancher answers at "+t.RancherURL)
		} else {
			lines = append(lines, "Waiting for Rancher at "+t.RancherURL)
		}
	}
	return lines
}

// joinAnd is "a and b", "a, b, and c".
func joinAnd(parts []string) string {
	switch len(parts) {
	case 0, 1:
		return strings.Join(parts, "")
	case 2:
		return parts[0] + " and " + parts[1]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1]
}

// count is "1 node", "2 nodes".
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

type client struct {
	api     *http.Client
	rancher *http.Client
}

func newClient(t Target) (*client, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(t.ServerCA) {
		return nil, errors.New("invalid server CA")
	}
	cert, err := tls.X509KeyPair(t.ClientCert, t.ClientKey)
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	return &client{
		api: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		}},
		// Rancher's certificate comes from its own CA (cert-manager): only /ping is read.
		rancher: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // reachability check of a public endpoint
		}},
	}, nil
}

func (c *client) get(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.api.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("GET %s: %s %s", url, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

var errNotFound = errors.New("not found")

func (c *client) check(ctx context.Context, t Target) Status {
	var st Status
	var version struct {
		GitVersion string `json:"gitVersion"`
	}
	if err := c.get(ctx, t.Server+"/version", &version); err != nil {
		st.Err = err
		return st
	}
	st.APIVersion = version.GitVersion

	var nodes struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type, Status string
				} `json:"conditions"`
				NodeInfo struct {
					KernelVersion string `json:"kernelVersion"`
					Architecture  string `json:"architecture"`
				} `json:"nodeInfo"`
			} `json:"status"`
		} `json:"items"`
	}
	ready := map[string]bool{}
	if err := c.get(ctx, t.Server+"/api/v1/nodes", &nodes); err == nil {
		for _, n := range nodes.Items {
			if info := n.Status.NodeInfo; info.KernelVersion != "" {
				system := fmt.Sprintf("%s (%s)", info.KernelVersion, info.Architecture)
				if !slices.Contains(st.NodeSystems, system) {
					st.NodeSystems = append(st.NodeSystems, system)
				}
			}
			for _, cond := range n.Status.Conditions {
				if cond.Type == "Ready" && cond.Status == "True" {
					ready[n.Metadata.Name] = true
				}
			}
		}
	}
	slices.Sort(st.NodeSystems)
	for _, n := range t.Nodes {
		if ready[n] {
			st.NodesReady = append(st.NodesReady, n)
		} else {
			st.NodesPending = append(st.NodesPending, n)
		}
	}

	if len(t.Charts) > 0 {
		st.ChartsDone, st.ChartsPending = c.charts(ctx, t)
	}
	if len(t.Manifests) > 0 {
		st.ManifestsDone, st.ManifestsPending = c.manifests(ctx, t)
	}

	if t.RancherURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.RancherURL+"/ping", nil)
		if err == nil {
			if resp, err := c.rancher.Do(req); err == nil {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 16))
				_ = resp.Body.Close()
				st.RancherUp = resp.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "pong"
			}
		}
	}
	return st
}

// charts sorts the expected charts into ready (their HelmChart's job completed and their
// workloads are available) and pending.
func (c *client) charts(ctx context.Context, t Target) (done, pending []string) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				TargetNamespace string `json:"targetNamespace"`
			} `json:"spec"`
			Status struct {
				JobName string `json:"jobName"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := c.get(ctx, t.Server+"/apis/helm.cattle.io/v1/helmcharts", &list); err != nil {
		return nil, slices.Clone(t.Charts)
	}
	for _, name := range t.Charts {
		state, targetNamespace := "pending", ""
		for _, hc := range list.Items {
			if hc.Metadata.Name != name || hc.Status.JobName == "" {
				continue
			}
			var job struct {
				Status struct {
					Succeeded int `json:"succeeded"`
					Failed    int `json:"failed"`
				} `json:"status"`
			}
			if err := c.get(ctx, fmt.Sprintf("%s/apis/batch/v1/namespaces/%s/jobs/%s", t.Server, hc.Metadata.Namespace, hc.Status.JobName), &job); err == nil {
				switch {
				case job.Status.Succeeded > 0:
					state, targetNamespace = "done", hc.Spec.TargetNamespace
				case job.Status.Failed > 0:
					state = "failing"
				}
			}
		}
		if state == "done" {
			if starting := c.unavailableWorkloads(ctx, t, name, targetNamespace); len(starting) > 0 {
				pending = append(pending, fmt.Sprintf("%s (%s)", name, strings.Join(starting, ", ")))
				continue
			}
		}
		switch state {
		case "done":
			done = append(done, name)
		case "failing":
			pending = append(pending, name+" (failing)")
		default:
			pending = append(pending, name)
		}
	}
	return done, pending
}

// unavailableWorkloads lists the Deployments, StatefulSets and DaemonSets of a chart's Helm
// release that are not available yet, as "deployment rancher 1/3". Helm annotates what it
// installs with the release name, which tells the chart's workloads from others in the
// namespace.
func (c *client) unavailableWorkloads(ctx context.Context, t Target, release, namespace string) []string {
	if namespace == "" {
		namespace = "default"
	}
	type workload struct {
		Metadata struct {
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Replicas *int `json:"replicas"`
		} `json:"spec"`
		Status struct {
			AvailableReplicas      int `json:"availableReplicas"`
			ReadyReplicas          int `json:"readyReplicas"`
			DesiredNumberScheduled int `json:"desiredNumberScheduled"`
			NumberAvailable        int `json:"numberAvailable"`
		} `json:"status"`
	}
	var starting []string
	for _, kind := range []string{"deployments", "statefulsets", "daemonsets"} {
		var list struct {
			Items []workload `json:"items"`
		}
		if err := c.get(ctx, fmt.Sprintf("%s/apis/apps/v1/namespaces/%s/%s", t.Server, namespace, kind), &list); err != nil {
			continue
		}
		for _, w := range list.Items {
			if w.Metadata.Annotations["meta.helm.sh/release-name"] != release {
				continue
			}
			want, have := 1, 0
			if w.Spec.Replicas != nil {
				want = *w.Spec.Replicas
			}
			switch kind {
			case "deployments":
				have = w.Status.AvailableReplicas
			case "statefulsets":
				have = w.Status.ReadyReplicas
			case "daemonsets":
				want, have = w.Status.DesiredNumberScheduled, w.Status.NumberAvailable
			}
			if have < want {
				starting = append(starting, fmt.Sprintf("%s %s %d/%d", strings.TrimSuffix(kind, "s"), w.Metadata.Name, have, want))
			}
		}
	}
	return starting
}

// Object is a Kubernetes object of a manifest.
type Object struct {
	APIVersion, Kind, Namespace, Name string
}

func (o Object) String() string {
	if o.Namespace != "" {
		return fmt.Sprintf("%s %s/%s", o.Kind, o.Namespace, o.Name)
	}
	return o.Kind + " " + o.Name
}

// ParseManifest returns the objects of a (multi-document) manifest. Lists are expanded;
// documents without a kind and name are skipped.
func ParseManifest(data []byte) ([]Object, error) {
	type doc struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   struct {
			Name      string `yaml:"name"`
			Namespace string `yaml:"namespace"`
		} `yaml:"metadata"`
		Items []doc `yaml:"items"`
	}
	var objects []Object
	var add func(d doc)
	add = func(d doc) {
		if strings.HasSuffix(d.Kind, "List") {
			for _, item := range d.Items {
				add(item)
			}
			return
		}
		if d.APIVersion != "" && d.Kind != "" && d.Metadata.Name != "" {
			objects = append(objects, Object{APIVersion: d.APIVersion, Kind: d.Kind, Namespace: d.Metadata.Namespace, Name: d.Metadata.Name})
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var d doc
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			return nil, err
		}
		add(d)
	}
}

// manifests sorts the expected objects into existing and pending. Each object's API path
// comes from discovery, so custom resources work; a kind whose API is not served yet (its
// CRD not installed) is pending.
func (c *client) manifests(ctx context.Context, t Target) (done, pending []string) {
	discovered := map[string][]apiResource{}
	for _, o := range t.Manifests {
		resources, ok := discovered[o.APIVersion]
		if !ok {
			resources = c.discover(ctx, t, o.APIVersion)
			discovered[o.APIVersion] = resources
		}
		i := slices.IndexFunc(resources, func(r apiResource) bool { return r.Kind == o.Kind && !strings.Contains(r.Name, "/") })
		if i < 0 {
			pending = append(pending, o.String())
			continue
		}
		r := resources[i]
		base := t.Server + "/apis/" + o.APIVersion
		if !strings.Contains(o.APIVersion, "/") {
			base = t.Server + "/api/" + o.APIVersion
		}
		path := fmt.Sprintf("%s/%s/%s", base, r.Name, o.Name)
		if r.Namespaced {
			ns := o.Namespace
			if ns == "" {
				ns = "default"
			}
			path = fmt.Sprintf("%s/namespaces/%s/%s/%s", base, ns, r.Name, o.Name)
		}
		var obj map[string]any
		if err := c.get(ctx, path, &obj); err != nil {
			pending = append(pending, o.String())
			continue
		}
		done = append(done, o.String())
	}
	return done, pending
}

type apiResource struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Namespaced bool   `json:"namespaced"`
}

func (c *client) discover(ctx context.Context, t Target, apiVersion string) []apiResource {
	url := t.Server + "/apis/" + apiVersion
	if !strings.Contains(apiVersion, "/") {
		url = t.Server + "/api/" + apiVersion
	}
	var list struct {
		Resources []apiResource `json:"resources"`
	}
	if err := c.get(ctx, url, &list); err != nil {
		return nil
	}
	return list.Resources
}
