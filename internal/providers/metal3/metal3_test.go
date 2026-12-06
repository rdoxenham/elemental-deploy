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

package metal3

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

const sum = "4ae6ff013efe4ae6ff013efe4ae6ff013efe4ae6ff013efe4ae6ff013efe4ae6"

const base = `cluster: {name: lab}
cloud: {provider: metal3, metal3: {kubeconfig: /k, namespace: metal3}}
network: {apiVIP: 192.168.125.20, ingressVIP: 192.168.125.21}
controlPlane: {hosts: [{bmh: lab-host-0}], rootDeviceHints: {deviceName: /dev/vda}}
pools: [{name: worker, hosts: [{bmh: lab-host-1}, {bmh: lab-host-2}]}]
image: {mode: prebuilt, id: "http://192.168.125.1:8080/elemental.qcow2", checksum: "` + sum + `"}
`

func parse(t *testing.T, yaml string) *spec.Spec {
	t.Helper()
	s, err := spec.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidate(t *testing.T) {
	if err := (provider{}).Validate(parse(t, base)); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	for name, change := range map[string][2]string{
		"no hosts":    {"controlPlane: {hosts: [{bmh: lab-host-0}], rootDeviceHints: {deviceName: /dev/vda}}", "controlPlane: {count: 1, instanceType: x}"},
		"vip":         {"apiVIP: 192.168.125.20", "apiVIP: nope"},
		"same vips":   {"ingressVIP: 192.168.125.21", "ingressVIP: 192.168.125.20"},
		"build":       {"mode: prebuilt", "mode: build"},
		"not a url":   {`id: "http://192.168.125.1:8080/elemental.qcow2"`, "id: ami-123"},
		"no checksum": {`checksum: "` + sum + `"`, `checksum: ""`},
		"bad sum":     {`checksum: "` + sum + `"`, `checksum: "xyz"`},
	} {
		yaml := strings.Replace(base, change[0], change[1], 1)
		s, err := spec.Parse([]byte(yaml))
		if err == nil {
			err = provider{}.Validate(s)
		}
		if err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// Other providers refuse bare-metal fields.
	if p, _ := providers.Get("libvirt"); p != nil {
		s := parse(t, strings.Replace(base, "provider: metal3, metal3: {kubeconfig: /k, namespace: metal3}", "provider: libvirt, libvirt: {uri: \"qemu+ssh://u@h/system\"}", 1))
		if err := p.Validate(s); err == nil || !strings.Contains(err.Error(), "only used by the metal3 provider") {
			t.Errorf("libvirt must refuse hosts: %v", err)
		}
	}
}

func TestEndpointsAndImage(t *testing.T) {
	s := parse(t, base)
	ep := provider{}.PlaceholderInfra(s).Endpoints
	if ep.APIVIP != "192.168.125.20" || ep.APIVIPMode != "managed" || ep.ServiceHost("rancher") != "rancher-192.168.125.21.sslip.io" {
		t.Errorf("unexpected endpoints %+v", ep)
	}
	infra, err := provider{}.Infra(map[string]json.RawMessage{"api_vip": json.RawMessage(`"192.168.125.20"`), "ingress_vip": json.RawMessage(`"192.168.125.21"`)})
	if err != nil || infra.Endpoints != ep {
		t.Errorf("Infra = %+v, %v", infra, err)
	}
	if imageFormat("http://h/a.qcow2?x=1") != "qcow2" || imageFormat("http://h/a.raw") != "raw" || imageFormat("http://h/a") != "" {
		t.Error("unexpected image formats")
	}
	if checksumType(sum) != "sha256" || checksumType("http://h/sum") != "" {
		t.Error("unexpected checksum types")
	}
	p, err := provider{}.Platform(s)
	if err != nil || !strings.Contains(p.Files[TraefikManifest], "192.168.125.21/32") {
		t.Errorf("Traefik must get the ingress address from MetalLB: %v", err)
	}
	if (provider{}).IgnitionPlatformID() != "openstack" {
		t.Error("Ignition reads Ironic's config drive with the openstack platform")
	}
}

func TestSpecTemplate(t *testing.T) {
	var buf bytes.Buffer
	if err := template.Must(template.New("").Parse(provider{}.SpecTemplate())).Execute(&buf, map[string]any{
		"Name": "lab", "Metal3Kubeconfig": "~/metal3.kubeconfig", "ControlPlaneHosts": []string{"lab-host-0"},
		"Pools":  []map[string]any{{"Name": "worker", "Hosts": []string{"lab-host-1", "lab-host-2"}}},
		"APIVIP": "192.168.125.20", "IngressVIP": "192.168.125.21",
		"ImageID": "http://192.168.125.1:8080/elemental.qcow2", "ImageChecksum": sum,
	}); err != nil {
		t.Fatal(err)
	}
	s, err := spec.Parse(buf.Bytes())
	if err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	if err := (provider{}).Validate(s); err != nil {
		t.Errorf("init's deploy.yaml must be valid: %v\n%s", err, buf.String())
	}
	if n := s.Nodes(); len(n) != 3 || n[2].Host.BMH != "lab-host-2" {
		t.Errorf("unexpected nodes %+v", n)
	}
}

// fakeMetal3 is a management cluster: hosts by name, which move a step towards the state they
// were asked for at every read.
type fakeMetal3 struct {
	hosts   map[string]*bmh
	calls   []string
	secrets map[string]map[string]string
	fail    string // host that ends in error
}

func newFake(names ...string) *fakeMetal3 {
	f := &fakeMetal3{hosts: map[string]*bmh{}, secrets: map[string]map[string]string{}}
	for _, n := range names {
		f.add(n, "available", nil)
	}
	return f
}

func (f *fakeMetal3) add(name, state string, labels map[string]string) *bmh {
	h := &bmh{}
	h.Metadata.Name = name
	h.Metadata.Labels = labels
	h.Status.Provisioning.State = state
	f.hosts[name] = h
	return h
}

func (f *fakeMetal3) Namespace() string { return "metal3" }

func (f *fakeMetal3) GetHost(_ context.Context, name string) (*bmh, error) {
	h, ok := f.hosts[name]
	if !ok {
		return nil, fmt.Errorf("BareMetalHost %s in namespace metal3: %w", name, errHostNotFound)
	}
	// Progress: registering -> inspecting -> available, provisioning -> provisioned,
	// deprovisioning -> available.
	switch h.state() {
	case "registering":
		h.Status.Provisioning.State = "inspecting"
	case "inspecting":
		h.Status.Provisioning.State = "available"
	case "provisioning":
		h.Status.Provisioning.State = "provisioned"
		if name == f.fail {
			h.Status.OperationalStatus, h.Status.ErrorType, h.Status.ErrorMessage = "error", "provisioning error", "image download failed"
		}
	case "deprovisioning":
		h.Status.Provisioning.State = "available"
	}
	c := *h
	return &c, nil
}

func (f *fakeMetal3) ListHosts(_ context.Context, sel string) ([]bmh, error) {
	var out []bmh
	for _, name := range slices.Sorted(maps.Keys(f.hosts)) {
		h := f.hosts[name]
		match := true
		for _, kv := range strings.Split(sel, ",") {
			k, v, _ := strings.Cut(kv, "=")
			if h.Metadata.Labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, *h)
		}
	}
	return out, nil
}

func (f *fakeMetal3) CreateHost(_ context.Context, object map[string]any) error {
	data, _ := json.Marshal(object)
	md := object["metadata"].(map[string]any)
	name := md["name"].(string)
	f.calls = append(f.calls, "create "+name+" "+string(data))
	h := f.add(name, "registering", md["labels"].(map[string]string))
	h.Metadata.Annotations = md["annotations"].(map[string]string)
	return nil
}

func (f *fakeMetal3) DeleteHost(_ context.Context, name string) error {
	f.calls = append(f.calls, "delete "+name)
	delete(f.hosts, name)
	return nil
}

func (f *fakeMetal3) PatchHost(_ context.Context, name string, patch any) error {
	data, _ := json.Marshal(patch)
	f.calls = append(f.calls, "patch "+name+" "+string(data))
	h := f.hosts[name]
	var p struct {
		Metadata *struct {
			Labels      map[string]*string `json:"labels"`
			Annotations map[string]*string `json:"annotations"`
		} `json:"metadata"`
		Spec map[string]json.RawMessage `json:"spec"`
	}
	_ = json.Unmarshal(data, &p)
	if p.Metadata != nil {
		if v := p.Metadata.Labels[labelCluster]; v == nil {
			delete(h.Metadata.Labels, labelCluster)
			delete(h.Metadata.Annotations, annotationNode)
		} else {
			if h.Metadata.Labels == nil {
				h.Metadata.Labels = map[string]string{}
			}
			if h.Metadata.Annotations == nil {
				h.Metadata.Annotations = map[string]string{}
			}
			h.Metadata.Labels[labelCluster] = *v
			h.Metadata.Annotations[annotationNode] = *p.Metadata.Annotations[annotationNode]
		}
	}
	if img, ok := p.Spec["image"]; ok {
		if string(img) == "null" {
			h.Spec.Image = nil
			h.Status.Provisioning.State = "deprovisioning"
		} else {
			h.Spec.Image = &struct {
				URL string `json:"url"`
			}{}
			h.Status.Provisioning.State = "provisioning"
		}
	}
	return nil
}

func (f *fakeMetal3) ApplySecret(_ context.Context, name, _ string, data map[string]string) error {
	f.calls = append(f.calls, "secret "+name)
	f.secrets[name] = data
	return nil
}

func (f *fakeMetal3) DeleteSecret(_ context.Context, name string) error {
	f.calls = append(f.calls, "delete-secret "+name)
	delete(f.secrets, name)
	return nil
}

func use(t *testing.T, f *fakeMetal3) {
	t.Helper()
	orig := newAPI
	newAPI = func(*spec.Spec) (api, error) { return f, nil }
	pollInterval = time.Millisecond
	t.Cleanup(func() { newAPI = orig })
}

func userData() map[string]string {
	return map[string]string{"lab-cp-01": `{"ignition":{}}`, "lab-worker-01": `{"w":1}`, "lab-worker-02": `{"w":2}`}
}

func call(t *testing.T, calls []string, prefix string) string {
	t.Helper()
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return c
		}
	}
	t.Fatalf("no call %q in:\n%s", prefix, strings.Join(calls, "\n"))
	return ""
}

func TestApplyAndDestroyNodes(t *testing.T) {
	f := newFake("lab-host-0", "lab-host-1", "lab-host-2")
	use(t, f)
	s := parse(t, base)
	logger := log.New(log.WithDiscardAll())
	if exists, _ := (provider{}).NodesExist(context.Background(), s); exists {
		t.Fatal("no node exists yet")
	}
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(), logger); err != nil {
		t.Fatal(err)
	}
	for _, h := range f.hosts {
		if h.state() != "provisioned" || h.Metadata.Labels[labelCluster] != "lab" {
			t.Errorf("%s: %s %v", h.Metadata.Name, h.state(), h.Metadata.Labels)
		}
	}
	if f.secrets["lab-worker-02-userdata"]["userData"] != `{"w":2}` {
		t.Errorf("each node gets its own user data: %v", f.secrets)
	}
	patch := call(t, f.calls, "patch lab-host-0")
	for _, want := range []string{`"url":"http://192.168.125.1:8080/elemental.qcow2"`, `"checksumType":"sha256"`, `"format":"qcow2"`,
		`"userData":{"name":"lab-cp-01-userdata","namespace":"metal3"}`, `"consumerRef":{"apiVersion":"v1","kind":"Secret"`,
		`"rootDeviceHints":{"deviceName":"/dev/vda"}`, `"online":true`, `"elemental-deploy.suse.com/node":"lab-cp-01"`} {
		if !strings.Contains(patch, want) {
			t.Errorf("the host patch lacks %s:\n%s", want, patch)
		}
	}

	// Applying again changes nothing: provisioned hosts are left alone.
	f.calls = nil
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(), logger); err != nil || len(f.calls) != 0 {
		t.Errorf("a second apply must not touch provisioned hosts: %v %v", err, f.calls)
	}

	if err := (provider{}).DestroyNodes(context.Background(), s, logger); err != nil {
		t.Fatal(err)
	}
	if len(f.hosts) != 3 {
		t.Error("hosts an admin enrolled must stay enrolled")
	}
	for _, h := range f.hosts {
		if h.state() != "available" || len(h.Metadata.Labels) != 0 || h.Spec.Image != nil {
			t.Errorf("%s must be deprovisioned and released: %s %v", h.Metadata.Name, h.state(), h.Metadata.Labels)
		}
	}
	if len(f.secrets) != 0 {
		t.Errorf("the user data Secrets must be deleted: %v", f.secrets)
	}
}

const enrolSpec = `cluster: {name: lab}
cloud: {provider: metal3, metal3: {kubeconfig: /k, bmcCredentials: CREDS}}
network: {apiVIP: 192.168.125.20, ingressVIP: 192.168.125.21}
controlPlane:
  hosts: [{bmc: "redfish-virtualmedia+http://192.168.125.1:8000/redfish/v1/Systems/abc", bootMACAddress: "52:54:00:12:51:10"}]
pools:
  - name: worker
    count: 2
    hostSelector: {matchLabels: {cluster-role: worker}}
image: {mode: prebuilt, id: "http://192.168.125.1:8080/elemental.qcow2", checksum: "` + sum + `"}
`

func TestEnrolAndSelect(t *testing.T) {
	creds := filepath.Join(t.TempDir(), "bmc.yaml")
	if err := os.WriteFile(creds, []byte("username: admin\npassword: secret\nbmcs:\n  10.9.9.9: {username: other, password: x}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFake()
	f.add("w-b", "available", map[string]string{"cluster-role": "worker"})
	f.add("w-a", "available", map[string]string{"cluster-role": "worker"})
	f.add("w-c", "externally provisioned", map[string]string{"cluster-role": "worker"}) // not free
	f.add("cp-x", "available", map[string]string{"cluster-role": "control-plane"})
	use(t, f)
	s := parse(t, strings.Replace(enrolSpec, "CREDS", creds, 1))
	if err := (provider{}).Validate(s); err != nil {
		t.Fatal(err)
	}
	logger := log.New(log.WithDiscardAll())
	if err := (provider{}).CheckNodes(context.Background(), s); err != nil {
		t.Fatalf("plan must accept it: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("plan must change nothing: %v", f.calls)
	}
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(), logger); err != nil {
		t.Fatal(err)
	}
	created := call(t, f.calls, "create lab-cp-01")
	for _, want := range []string{`"bootMACAddress":"52:54:00:12:51:10"`, `"credentialsName":"lab-cp-01-bmc"`, `"disableCertificateVerification":true`,
		`"elemental-deploy.suse.com/enrolled":"true"`, `"bootMode":"UEFI"`} {
		if !strings.Contains(created, want) {
			t.Errorf("the enrolled host lacks %s:\n%s", want, created)
		}
	}
	if f.secrets["lab-cp-01-bmc"]["username"] != "admin" || f.secrets["lab-cp-01-bmc"]["password"] != "secret" {
		t.Errorf("BMC credentials from the file: %v", f.secrets["lab-cp-01-bmc"])
	}
	// The selector picked the available workers, by name; not the inspecting one.
	for host, node := range map[string]string{"lab-cp-01": "lab-cp-01", "w-a": "lab-worker-01", "w-b": "lab-worker-02"} {
		h := f.hosts[host]
		if h == nil || h.state() != "provisioned" || h.Metadata.Annotations[annotationNode] != node {
			t.Errorf("%s must be provisioned as %s: %+v", host, node, h)
		}
	}
	if f.hosts["w-c"].Metadata.Labels[labelCluster] != "" {
		t.Error("a host that is not available must not be picked")
	}

	// Picks are stable: a second plan keeps the nodes on their hosts.
	slots, err := plan(context.Background(), f, s)
	if err != nil || slots[1].host != "w-a" || slots[2].host != "w-b" || slots[1].provision {
		t.Errorf("unstable picks: %+v %v", slots, err)
	}

	// Destroy removes the enrolled host and its credentials, releases the picked ones.
	if err := (provider{}).DestroyNodes(context.Background(), s, logger); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.hosts["lab-cp-01"]; ok {
		t.Error("an enrolled host must be removed by destroy")
	}
	if _, ok := f.secrets["lab-cp-01-bmc"]; ok {
		t.Error("its BMC credentials must be deleted")
	}
	if f.hosts["w-a"].state() != "available" || f.hosts["w-a"].Metadata.Labels[labelCluster] != "" || f.hosts["w-a"].Metadata.Labels["cluster-role"] != "worker" {
		t.Errorf("a picked host must be released, its own labels kept: %+v", f.hosts["w-a"].Metadata.Labels)
	}
}

func TestEnrolRefusals(t *testing.T) {
	s := parse(t, strings.Replace(enrolSpec, "CREDS", filepath.Join(t.TempDir(), "missing.yaml"), 1))
	f := newFake()
	f.add("w-a", "available", map[string]string{"cluster-role": "worker"})
	use(t, f)
	err := provider{}.CheckNodes(context.Background(), s)
	if err == nil || !strings.Contains(err.Error(), "no available BareMetalHost matching cluster-role=worker is left for node lab-worker-02") {
		t.Errorf("too few matching hosts must be reported: %v", err)
	}
	f.add("w-b", "available", map[string]string{"cluster-role": "worker"})
	if err := (provider{}).CheckNodes(context.Background(), s); err == nil || !strings.Contains(err.Error(), "BMC credentials") {
		t.Errorf("a missing credentials file must be reported: %v", err)
	}
	f.add("lab-cp-01", "available", nil)
	if err := (provider{}).CheckNodes(context.Background(), s); err == nil || !strings.Contains(err.Error(), "a BareMetalHost named lab-cp-01 exists already") {
		t.Errorf("enrolling over an existing host must be refused: %v", err)
	}
}

func TestCredentials(t *testing.T) {
	c := &credentials{credential: credential{Username: "admin", Password: "a"}, BMCs: map[string]credential{"10.0.0.2": {Username: "root", Password: "b"}}, path: "f"}
	if got, _ := c.For("redfish://10.0.0.2:443/redfish/v1/Systems/1"); got.Username != "root" {
		t.Errorf("per-BMC credentials by host: %v", got)
	}
	if got, _ := c.For("redfish://10.0.0.3/redfish/v1/Systems/1"); got.Username != "admin" {
		t.Errorf("default credentials: %v", got)
	}
	t.Setenv(envBMCUsername, "ci")
	t.Setenv(envBMCPassword, "p")
	if got, err := (&credentials{path: "f"}).For("redfish://h/1"); err != nil || got.Username != "ci" {
		t.Errorf("credentials from the environment: %v %v", got, err)
	}
}

func TestApplyNodesRefusals(t *testing.T) {
	logger := log.New(log.WithDiscardAll())
	s := parse(t, base)

	f := newFake("lab-host-0", "lab-host-1", "lab-host-2")
	f.hosts["lab-host-2"].Status.Provisioning.State = "externally provisioned"
	use(t, f)
	err := provider{}.ApplyNodes(context.Background(), s, s.Image, userData(), logger)
	if err == nil || !strings.Contains(err.Error(), `lab-host-2 is "externally provisioned"`) || len(f.calls) != 0 {
		t.Errorf("a host that is not available must stop everything before any change: %v %v", err, f.calls)
	}

	f = newFake("lab-host-0", "lab-host-1", "lab-host-2")
	f.hosts["lab-host-1"].Metadata.Labels = map[string]string{labelCluster: "other"}
	use(t, f)
	if err := (provider{}).CheckNodes(context.Background(), s); err == nil || !strings.Contains(err.Error(), "belongs to cluster other") {
		t.Errorf("another cluster's host must be refused: %v", err)
	}

	f = newFake("lab-host-0", "lab-host-1")
	use(t, f)
	if err := (provider{}).CheckNodes(context.Background(), s); err == nil || !strings.Contains(err.Error(), "lab-host-2 in namespace metal3: not found") {
		t.Errorf("a missing host must be reported: %v", err)
	}

	f = newFake("lab-host-0", "lab-host-1", "lab-host-2")
	f.fail = "lab-host-1"
	use(t, f)
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(), logger); err == nil || !strings.Contains(err.Error(), "image download failed") {
		t.Errorf("a host in error must fail the apply with its message: %v", err)
	}
}

func TestScaleOutAndIn(t *testing.T) {
	f := newFake("lab-host-0", "lab-host-1", "lab-host-2", "lab-host-3")
	use(t, f)
	logger := log.New(log.WithDiscardAll())
	ud := userData()
	ud["lab-worker-03"] = `{"w":3}`

	s := parse(t, base)
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, ud, logger); err != nil {
		t.Fatal(err)
	}

	// Scale out: a host appended to the pool. Only it is provisioned.
	out := parse(t, strings.Replace(base, "{bmh: lab-host-2}]", "{bmh: lab-host-2}, {bmh: lab-host-3}]", 1))
	changes, err := provider{}.Changes(context.Background(), out)
	if err != nil || len(changes) != 1 || changes[0] != "provision lab-worker-03 on BareMetalHost lab-host-3" {
		t.Errorf("plan must show the one new host: %v %v", changes, err)
	}
	f.calls = nil
	if err := (provider{}).ApplyNodes(context.Background(), out, out.Image, ud, logger); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || !strings.HasPrefix(f.calls[1], "patch lab-host-3") {
		t.Errorf("only the new host may be touched: %v", f.calls)
	}

	// Scale in: the pool shrinks to its first host. The others are deprovisioned, released.
	in := parse(t, strings.Replace(base, ", {bmh: lab-host-2}]", "]", 1))
	changes, err = provider{}.Changes(context.Background(), in)
	if err != nil || len(changes) != 2 || !strings.Contains(strings.Join(changes, ";"), "deprovision lab-worker-02 (BareMetalHost lab-host-2)") {
		t.Errorf("plan must show the hosts to deprovision: %v %v", changes, err)
	}
	if err := (provider{}).ApplyNodes(context.Background(), in, in.Image, ud, logger); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lab-host-2", "lab-host-3"} {
		if h := f.hosts[name]; h.state() != "available" || h.Metadata.Labels[labelCluster] != "" {
			t.Errorf("%s must be deprovisioned and released: %s %v", name, h.state(), h.Metadata.Labels)
		}
	}
	if f.hosts["lab-host-1"].state() != "provisioned" {
		t.Error("the remaining worker must stay")
	}
	if _, ok := f.secrets["lab-worker-02-userdata"]; ok {
		t.Error("a removed node's user data must be deleted")
	}

	// Inserting a host in the middle would move nodes: refused.
	moved := parse(t, strings.Replace(base, "[{bmh: lab-host-1}, {bmh: lab-host-2}]", "[{bmh: lab-host-3}, {bmh: lab-host-1}]", 1))
	if err := (provider{}).CheckNodes(context.Background(), moved); err == nil || !strings.Contains(err.Error(), "cannot change places") {
		t.Errorf("nodes must not move between hosts: %v", err)
	}
}

func TestEnrolledAlready(t *testing.T) {
	creds := filepath.Join(t.TempDir(), "bmc.yaml")
	_ = os.WriteFile(creds, []byte("username: admin\npassword: secret\n"), 0o600)
	f := newFake()
	// The control plane's server, enrolled by an admin as lab-host-0 (same boot MAC).
	h := f.add("lab-host-0", "available", nil)
	h.Spec.BootMACAddress = "52:54:00:12:51:10"
	f.add("w-a", "available", map[string]string{"cluster-role": "worker"})
	f.add("w-b", "available", map[string]string{"cluster-role": "worker"})
	use(t, f)
	s := parse(t, strings.Replace(enrolSpec, "CREDS", creds, 1))

	changes, err := provider{}.Changes(context.Background(), s)
	if err != nil || !strings.Contains(changes[0], "provision lab-cp-01 on BareMetalHost lab-host-0 (its server is enrolled already)") {
		t.Fatalf("an enrolled server must be used, not enrolled again: %v %v", changes, err)
	}
	logger := log.New(log.WithDiscardAll())
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(), logger); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "create ") {
			t.Errorf("nothing may be enrolled: %s", c)
		}
	}
	if f.hosts["lab-host-0"].state() != "provisioned" {
		t.Error("the enrolled server must be provisioned")
	}
	if err := (provider{}).DestroyNodes(context.Background(), s, logger); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.hosts["lab-host-0"]; !ok {
		t.Error("a server enrolled by an admin must stay enrolled after destroy")
	}
}

func TestWaitsForHostsBecomingAvailable(t *testing.T) {
	f := newFake("lab-host-0", "lab-host-1", "lab-host-2")
	f.hosts["lab-host-1"].Status.Provisioning.State = "registering"
	f.hosts["lab-host-2"].Status.Provisioning.State = "inspecting"
	use(t, f)
	s := parse(t, base)
	changes, err := provider{}.Changes(context.Background(), s)
	if err != nil || !strings.Contains(strings.Join(changes, ";"), "provision lab-worker-01 on BareMetalHost lab-host-1 once it is available (now") {
		t.Fatalf("plan must accept hosts on their way to available: %v %v", changes, err)
	}
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(), log.New(log.WithDiscardAll())); err != nil {
		t.Fatal(err)
	}
	for _, h := range f.hosts {
		if h.state() != "provisioned" {
			t.Errorf("%s: %s", h.Metadata.Name, h.state())
		}
	}

	// A host in error is refused.
	f = newFake("lab-host-0", "lab-host-1", "lab-host-2")
	f.hosts["lab-host-2"].Status.Provisioning.State = "inspecting"
	f.hosts["lab-host-2"].Status.OperationalStatus, f.hosts["lab-host-2"].Status.ErrorType = "error", "inspection error"
	use(t, f)
	if err := (provider{}).CheckNodes(context.Background(), s); err == nil || !strings.Contains(err.Error(), "lab-host-2 is in error: inspection error") {
		t.Errorf("a host in error must be refused: %v", err)
	}
}
