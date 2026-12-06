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

package capi

import (
	"slices"
	"strings"
	"testing"

	"github.com/coreos/butane/config"
	"github.com/coreos/butane/config/common"
	"github.com/vincent-petithory/dataurl"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/spec"
)

// renderedIgnition is a node's Ignition as Elemental's pkg/render produces it (the files and
// units of a managed-VIP configuration with a chart; contents shortened).
func renderedIgnition(t *testing.T, nodeType string) []byte {
	t.Helper()
	file := func(path, content string) string {
		return `{"path":"` + path + `","overwrite":true,"contents":{"source":"` + dataurl.EncodeBytes([]byte(content)) + `"}}`
	}
	k8s := "/var/lib/elemental/kubernetes/"
	files := []string{
		file(k8s+"helm/metallb.yaml", "kind: HelmChart\nmetadata: {name: metallb}\n"),
		file("/var/lib/elemental/runtime.env", "NODETYPE="+nodeType+"\nIS_INIT_NODE=true\n"),
		file(k8s+"k8s_res_deploy.sh", "#!/bin/bash\n# charts and manifests\n"),
		file(k8s+"k8s_conf_deploy.sh", "#!/bin/bash\n# RKE2 configuration\n"),
		file(k8s+"server.yaml", "server: https://192.168.125.20:9345\ntoken: elemental-token\n"),
		file(k8s+"init.yaml", "token: elemental-token\n"),
		file(k8s+"agent.yaml", "token: elemental-token\n"),
		file(k8s+"registries.yaml", "mirrors: {}\n"),
		file(k8s+"manifests/k8s-vip.yaml", "kind: Service\nmetadata: {name: kubernetes-vip}\n"),
		file("/etc/hostname", "cp-tpl\n"),
		file("/etc/motd", "hello\n"),
	}
	units := `[{"name":"k8s-resource-installer.service","enabled":true,"contents":"[Service]\nEnvironmentFile=/var/lib/elemental/runtime.env\n"},` +
		`{"name":"k8s-config-installer.service","enabled":true,"contents":"[Service]\nExecStart=/bin/true\n"}]`
	return []byte(`{"ignition":{"version":"3.5.0"},"storage":{"files":[` + strings.Join(files, ",") + `]},"systemd":{"units":` + units + `}}`)
}

type butaneDoc struct {
	Variant string `yaml:"variant"`
	Storage struct {
		Files []struct {
			Path     string `yaml:"path"`
			Contents struct {
				Inline string `yaml:"inline"`
			} `yaml:"contents"`
		} `yaml:"files"`
		Filesystems []struct {
			Path string `yaml:"path"`
		} `yaml:"filesystems"`
	} `yaml:"storage"`
	Systemd struct {
		Units []struct {
			Name     string `yaml:"name"`
			Contents string `yaml:"contents"`
			Enabled  *bool  `yaml:"enabled"`
			Dropins  []struct {
				Contents string `yaml:"contents"`
			} `yaml:"dropins"`
		} `yaml:"units"`
	} `yaml:"systemd"`
}

func parseButane(t *testing.T, out string) (map[string]string, []string, butaneDoc) {
	t.Helper()
	var doc butaneDoc
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not valid Butane YAML: %v\n%s", err, out)
	}
	files := map[string]string{}
	for _, f := range doc.Storage.Files {
		files[f.Path] = f.Contents.Inline
	}
	var units []string
	for _, u := range doc.Systemd.Units {
		units = append(units, u.Name)
	}
	return files, units, doc
}

func TestControlPlanePayload(t *testing.T) {
	out, err := extractCAPRKE2Payload(renderedIgnition(t, "server"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	files, units, doc := parseButane(t, out)

	// Elemental's chart and manifest installer stays: MetalLB and the API VIP come from it.
	for _, keep := range []string{"/var/lib/elemental/kubernetes/k8s_res_deploy.sh", "/var/lib/elemental/kubernetes/helm/metallb.yaml",
		"/var/lib/elemental/kubernetes/manifests/k8s-vip.yaml", "/etc/motd"} {
		if _, ok := files[keep]; !ok {
			t.Errorf("%s must be kept", keep)
		}
	}
	if !slices.Contains(units, "k8s-resource-installer.service") {
		t.Error("the resource installer must stay on control planes")
	}
	// Its condition needs runtime.env, saying init node.
	if files["/var/lib/elemental/runtime.env"] != "NODETYPE=server\nIS_INIT_NODE=true\n" {
		t.Errorf("unexpected runtime.env %q", files["/var/lib/elemental/runtime.env"])
	}

	// CAPRKE2 owns RKE2: Elemental's configuration step and its token are dropped.
	for _, drop := range []string{"/var/lib/elemental/kubernetes/k8s_conf_deploy.sh", "/var/lib/elemental/kubernetes/server.yaml",
		"/var/lib/elemental/kubernetes/init.yaml", "/var/lib/elemental/kubernetes/agent.yaml", "/etc/hostname"} {
		if _, ok := files[drop]; ok {
			t.Errorf("%s must be dropped", drop)
		}
	}
	if strings.Contains(out, "elemental-token") {
		t.Error("Elemental's RKE2 configuration (and its token) must not reach CAPRKE2")
	}
	checkConfigInstallerOff(t, doc)
	// Joining control planes share the user data: only the one CAPRKE2 initialised the
	// cluster with (no server: in config.yaml) installs the charts and manifests.
	if !strings.Contains(out, `ExecCondition=/bin/sh -c '! grep -q \"^server:\" /etc/rancher/rke2/config.yaml'`) &&
		!strings.Contains(out, `ExecCondition=/bin/sh -c '! grep -q "^server:" /etc/rancher/rke2/config.yaml'`) {
		t.Error("k8s-resource-installer.service must run on the initialising control plane only")
	}
	if _, ok := files["/etc/rancher/rke2/registries.yaml"]; !ok {
		t.Error("registries.yaml must go where Elemental puts it")
	}

	// /opt/install.sh installs RKE2 from the image's artifacts (with the units CAPRKE2
	// restorecons); CAPRKE2 configures, enables and starts it.
	shim := files["/opt/install.sh"]
	for _, want := range []string{"INSTALL_RKE2_ARTIFACT_PATH=\"$ARTIFACTS\"", "INSTALL_RKE2_TAR_PREFIX=/opt/rke2", "/opt/rke2/bin/rke2", "/etc/systemd/system/rke2-server.service", "/etc/systemd/system/rke2-agent.service"} {
		if !strings.Contains(shim, want) {
			t.Errorf("/opt/install.sh: missing %q", want)
		}
	}
	for _, not := range []string{"systemctl enable", "systemctl start", "systemctl restart", "config.yaml"} {
		if strings.Contains(shim, not) {
			t.Errorf("/opt/install.sh must leave %q to CAPRKE2", not)
		}
	}
	if !slices.Contains(units, "rke2-preinstall.service") {
		t.Error("the metal3 preinstall unit is missing")
	}
	// CAPM3 only accepts its own provider ID (from the metadata's providerid), and finds the
	// node by the label; RKE2's cloud controller would set rke2://<node> otherwise.
	pre := files["/usr/local/bin/rke2-preinstall.sh"]
	for _, want := range []string{"metal3.io/uuid=", `"providerid"`, "kubelet-arg+:", "provider-id=metal3://%s", "config.yaml.d/40-metal3-provider-id.yaml"} {
		if !strings.Contains(pre, want) {
			t.Errorf("preinstall: missing %q", want)
		}
	}
	if strings.Contains(out, "BAREMETALHOST_UUID") {
		t.Error("the legacy metal3://<uuid> provider ID is rejected by CAPM3")
	}
	// The image's RKE2 units may start on their own: the provider ID must be filled in first.
	if !strings.Contains(out, "Before=rke2-install.service rke2-server.service rke2-agent.service") {
		t.Error("the metal3 preinstall must run before RKE2 starts")
	}
	if len(doc.Storage.Filesystems) != 1 || doc.Storage.Filesystems[0].Path != "/opt" {
		t.Errorf("only /opt must be mounted for Ignition (filesystems are keyed by device): %+v", doc.Storage.Filesystems)
	}
}

func TestWorkerPayload(t *testing.T) {
	out, err := extractCAPRKE2Payload(renderedIgnition(t, "agent"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	files, units, doc := parseButane(t, out)
	for path := range files {
		if strings.HasPrefix(path, "/var/lib/elemental/kubernetes/") {
			t.Errorf("workers install no charts: %s must be dropped", path)
		}
	}
	if slices.Contains(units, "k8s-resource-installer.service") {
		t.Errorf("workers install no charts: %v", units)
	}
	// Otherwise the image's installer would start rke2-server on workers.
	checkConfigInstallerOff(t, doc)
	if files["/var/lib/elemental/runtime.env"] != "NODETYPE=agent\nIS_INIT_NODE=false\n" {
		t.Errorf("unexpected runtime.env %q", files["/var/lib/elemental/runtime.env"])
	}
	if _, ok := files["/etc/motd"]; !ok {
		t.Error("the configuration's own files must be kept")
	}
}

// checkConfigInstallerOff checks that the image's k8s-config-installer.service only gets the
// drop-in that keeps it from running: no unit file, not enabled.
func checkConfigInstallerOff(t *testing.T, doc butaneDoc) {
	t.Helper()
	for _, u := range doc.Systemd.Units {
		if u.Name != "k8s-config-installer.service" {
			continue
		}
		if u.Contents != "" || u.Enabled != nil || len(u.Dropins) != 1 || !strings.Contains(u.Dropins[0].Contents, "ConditionPathExists=/run/") {
			t.Errorf("k8s-config-installer.service must only get the drop-in that switches it off: %+v", u)
		}
		return
	}
	t.Error("the image's k8s-config-installer.service is not switched off")
}

// TestPayloadTranslates translates the payloads with Butane, as CAPRKE2's webhook does.
func TestPayloadTranslates(t *testing.T) {
	for _, c := range []struct {
		nodeType string
		server   bool
	}{{"server", true}, {"agent", false}} {
		out, err := extractCAPRKE2Payload(renderedIgnition(t, c.nodeType), c.server, true)
		if err != nil {
			t.Fatal(err)
		}
		// CAPRKE2 uses a newer Butane (flatcar 1.4.0) than this module's; the payload only
		// uses fields flatcar 1.1.0 has, and the checks (e.g. duplicate entries) are the same.
		if !strings.Contains(out, "version: 1.4.0") {
			t.Fatalf("%s: the payload is not flatcar 1.4.0", c.nodeType)
		}
		out = strings.Replace(out, "version: 1.4.0", "version: 1.1.0", 1)
		_, report, err := config.TranslateBytes([]byte(out), common.TranslateBytesOptions{})
		if err != nil {
			t.Errorf("%s: %v", c.nodeType, err)
		}
		if report.IsFatal() {
			t.Errorf("%s: %s", c.nodeType, report.String())
		}
	}
}

func TestManagedVIP(t *testing.T) {
	s, err := spec.Parse([]byte(`cluster: {name: edge}
cloud: {provider: capi, capi: {infrastructure: {name: metal3}}}
network: {apiVIP: 192.168.125.20, ingressVIP: 192.168.125.21}
controlPlane: {count: 1}
image: {mode: prebuilt, id: "http://h/e.qcow2", checksum: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if ep := (provider{}).PlaceholderInfra(s).Endpoints; ep.APIVIPMode != "managed" {
		t.Errorf("the API VIP must be Elemental's managed one (MetalLB, endpoint-copier), got %q", ep.APIVIPMode)
	}
	p, err := provider{}.Platform(s)
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range p.Files {
		if strings.Contains(content, "kubernetes-vip") {
			t.Errorf("%s: the API VIP Service is Elemental's own (k8s-vip.yaml), not the provider's", path)
		}
	}
	if !strings.Contains(p.Files[traefikManifest], "192.168.125.21/32") {
		t.Error("Traefik must get the ingress address from MetalLB")
	}
}

func TestValidateAndBuildDocsMetal3AndAWS(t *testing.T) {
	m3YAML := `
cluster: {name: edge-capi}
cloud:
  provider: capi
  capi:
    infrastructure: {name: metal3}
network:
  apiVIP: 192.168.125.20
  ingressVIP: 192.168.125.21
controlPlane:
  count: 1
pools:
  - name: worker
    count: 2
    hostSelector: {matchLabels: {cluster-role: worker}}
image:
  mode: prebuilt
  id: http://192.168.125.1:8080/elemental.qcow2
  checksum: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`
	sM3, err := spec.Parse([]byte(m3YAML))
	if err != nil {
		t.Fatalf("spec.Parse metal3: %v", err)
	}
	if err := (provider{}).Validate(sM3); err != nil {
		t.Fatalf("Validate metal3: %v", err)
	}
	m3Docs := buildMetal3ClusterDocs(sM3, "v1.37.2+rke2r1", true, map[string]any{"ingressController": []string{"traefik"}},
		nil, "variant: fcos\nversion: 1.4.0\n", "", nil)
	if len(m3Docs) != 9 {
		t.Fatalf("expected 9 CAPI Metal3 objects (Cluster, Metal3Cluster, CP MT/DT, RKE2CP, Worker MT/DT/RKE2ConfigTemplate/MD), got %d", len(m3Docs))
	}

	awsYAML := `
cluster: {name: aws-capi}
cloud:
  provider: capi
  region: eu-west-2
  capi:
    infrastructure: {name: aws}
controlPlane: {count: 3, instanceType: m7i.xlarge}
pools:
  - {name: worker, count: 2, instanceType: m7i.xlarge}
image:
  mode: prebuilt
  id: ami-0123456789abcdef0
`
	sAWS, err := spec.Parse([]byte(awsYAML))
	if err != nil {
		t.Fatalf("spec.Parse aws: %v", err)
	}
	if err := (provider{}).Validate(sAWS); err != nil {
		t.Fatalf("Validate aws: %v", err)
	}
	awsDocs := buildAWSClusterDocs(sAWS, "v1.37.2+rke2r1", true, nil, nil, "variant: fcos\nversion: 1.4.0\n", "", nil)
	if len(awsDocs) != 7 {
		t.Fatalf("expected 7 CAPI AWS objects, got %d", len(awsDocs))
	}
}

func TestMachineStates(t *testing.T) {
	var ms []machine
	add := func(name, phase, node, deleting, failure string) {
		var m machine
		m.Metadata.Name = name
		if deleting != "" {
			m.Metadata.DeletionTimestamp = &deleting
		}
		m.Status.Phase = phase
		if node != "" {
			m.Status.NodeRef = &struct {
				Name string `json:"name"`
			}{node}
		}
		m.Status.Deprecated.V1Beta1.FailureMessage = failure
		ms = append(ms, m)
	}
	add("cp-b", "Running", "cp-b", "", "")
	add("cp-a", "Provisioned", "", "", "")
	add("w-a", "Running", "", "", "")                        // no node yet: not running
	add("old", "Running", "old", "2026-12-06T00:00:00Z", "") // being deleted: ignored
	add("w-b", "Failed", "", "", "no host available")
	add("w-c", "", "", "", "")

	nodes, lines, pending := machineStates(ms)
	if !slices.Equal(nodes, []string{"cp-b"}) {
		t.Errorf("nodes: %v", nodes)
	}
	if pending != 4 {
		t.Errorf("pending: %d", pending)
	}
	want := []string{"cp-a: Provisioned", "cp-b: Running as node cp-b", "w-a: Running", "w-b: Failed (no host available)", "w-c: Pending"}
	if !slices.Equal(lines, want) {
		t.Errorf("lines:\n%v\nwant\n%v", lines, want)
	}
}
