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

package libvirt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"reflect"
	"strings"
	"testing"

	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

const base = `
cluster: {name: lab}
cloud:
  provider: libvirt
  libvirt: {uri: "qemu+ssh://admin@kvm.example.com:2222/system"}
network: {vpcCIDR: 192.168.150.0/24}
controlPlane: {count: 3, instanceType: 4x8, diskSizeGB: 40}
pools:
  - {name: worker, count: 1, instanceType: 8x16, diskSizeGB: 60}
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
	if err := (provider{}).Validate(parse(t, base+"image: {mode: build}\n")); err != nil {
		t.Errorf("valid build spec rejected: %v", err)
	}
	if err := (provider{}).Validate(parse(t, base+"image: {id: ./generic.qcow2}\n")); err != nil {
		t.Errorf("valid prebuilt spec rejected: %v", err)
	}
	for name, tc := range map[string]struct{ yaml, message string }{
		"no image":      {base, "image.id must be"},
		"bad uri":       {strings.Replace(base, "qemu+ssh://admin@kvm.example.com:2222/system", "qemu:///system", 1) + "image: {mode: build}\n", "must be qemu+ssh://"},
		"bad size":      {strings.Replace(base, "instanceType: 4x8", "instanceType: m7i.xlarge", 1) + "image: {mode: build}\n", "<vcpus>x<memory GiB>"},
		"region":        {strings.Replace(base, "provider: libvirt", "provider: libvirt\n  region: x", 1) + "image: {mode: build}\n", "not used by the libvirt provider"},
		"profile":       {strings.Replace(base, "provider: libvirt", "provider: libvirt\n  profile: x", 1) + "image: {mode: build}\n", "not used by the libvirt provider"},
		"small network": {strings.Replace(base, "/24", "/26", 1) + "image: {mode: build}\n", "between /16 and /24"},
	} {
		t.Run(name, func(t *testing.T) {
			err := provider{}.Validate(parse(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected %q, got %v", tc.message, err)
			}
		})
	}
}

func TestAddressesAndEndpoints(t *testing.T) {
	s := parse(t, base+"image: {mode: build}\n")
	api, ingress, dhcp := addresses(s)
	if api != "192.168.150.10" || ingress != "192.168.150.11" || dhcp != "192.168.150.100" {
		t.Errorf("addresses = %s %s %s", api, ingress, dhcp)
	}
	infra := provider{}.PlaceholderInfra(s)
	ep := infra.Endpoints
	if ep.APIVIPMode != "managed" || ep.APIHost != "192.168.150.10.sslip.io" || ep.IngressHost != "192.168.150.11.sslip.io" ||
		ep.ServiceHost("rancher") != "rancher-192.168.150.11.sslip.io" {
		t.Errorf("unexpected endpoints %+v", ep)
	}

	// The real infra outputs give the same endpoints.
	real, err := provider{}.Infra(map[string]json.RawMessage{
		"api_vip": json.RawMessage(`"192.168.150.10"`), "ingress_vip": json.RawMessage(`"192.168.150.11"`),
	})
	if err != nil || !reflect.DeepEqual(real, infra) {
		t.Errorf("Infra = %+v, %v; want %+v", real, err, infra)
	}
}

func TestImageVars(t *testing.T) {
	s := parse(t, base+"image: {mode: build}\n")
	vars, err := provider{}.ImageVars(s, spec.Image{}, &providers.Build{
		Bundle: []byte("tar"), ElementalImage: "registry.example.com/elemental:3.1", Platform: "linux/amd64", Hash: "abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	b := vars["build"].(map[string]any)
	if b["ssh_user"] != "admin" || b["ssh_host"] != "kvm.example.com" || b["ssh_port"] != 2222 {
		t.Errorf("unexpected SSH target: %v", b)
	}
	if b["bundle_base64"] != base64.StdEncoding.EncodeToString([]byte("tar")) || vars["image_source"] != nil {
		t.Errorf("unexpected build vars: %v", vars)
	}

	vars, err = provider{}.ImageVars(parse(t, base+"image: {id: ./generic.qcow2}\n"), spec.Image{ID: "./generic.qcow2"}, nil)
	if err != nil || vars["image_source"] != "./generic.qcow2" || vars["build"] != nil {
		t.Errorf("unexpected prebuilt vars: %v, %v", vars, err)
	}
}

func TestExistingVolume(t *testing.T) {
	s := parse(t, base+"image: {id: \"volume:elemental-generic.qcow2\"}\n")
	if err := (provider{}).Validate(s); err != nil {
		t.Fatal(err)
	}
	vars, err := provider{}.ImageVars(s, s.Image, nil)
	if err != nil || vars != nil {
		t.Errorf("an existing volume needs no image step: %v, %v", vars, err)
	}
	if v := (provider{}).NodesVars(s, s.Image, nil, nil)["base_volume"]; v != "elemental-generic.qcow2" {
		t.Errorf("base_volume = %v", v)
	}
	if err := (provider{}).Validate(parse(t, base+"image: {id: \"volume:\"}\n")); err == nil {
		t.Error("an empty volume name must be rejected")
	}
}

func TestNodesVars(t *testing.T) {
	vars := provider{}.NodesVars(parse(t, base+"image: {mode: build}\n"), spec.Image{ID: "lab-abc.qcow2"}, map[string]string{}, nil)
	nodes := vars["nodes"].([]node)
	if len(nodes) != 4 || nodes[0].VCPUs != 4 || nodes[0].MemoryMiB != 8192 || nodes[3].VCPUs != 8 || nodes[3].MemoryMiB != 16384 {
		t.Errorf("unexpected nodes: %+v", nodes)
	}
	if vars["ignition_pool"] != "default" {
		t.Errorf("the Ignition pool defaults to the pool: %v", vars["ignition_pool"])
	}
	if vars["base_volume"] != "lab-abc.qcow2" || vars["firmware"] != "/usr/share/qemu/ovmf-x86_64-4m-code.bin" {
		t.Errorf("unexpected vars: %v", vars)
	}
	data, _ := json.Marshal(nodes[0])
	if !strings.Contains(string(data), `"hostname":"lab-cp-01"`) || !strings.Contains(string(data), `"vcpus":4`) {
		t.Errorf("node JSON must flatten the spec node: %s", data)
	}
}

func TestPlatform(t *testing.T) {
	p, err := provider{}.Platform(parse(t, base+"image: {mode: build}\n"))
	if err != nil {
		t.Fatal(err)
	}
	m := p.Files[TraefikManifest]
	if !strings.Contains(m, "- 192.168.150.11/32") || !strings.Contains(m, "type: LoadBalancer") || p.FiltersSources {
		t.Errorf("unexpected platform: %+v", p)
	}
}

func TestModulesEmbedded(t *testing.T) {
	for _, f := range []string{"infra/network.tf", "image/image.tf", "image/build.sh.tftpl", "nodes/nodes.tf", "upload/upload.tf"} {
		if _, err := fs.Stat(provider{}.Modules(), f); err != nil {
			t.Errorf("%s not embedded: %v", f, err)
		}
	}
}

func TestUploadRequiresURI(t *testing.T) {
	if _, err := (provider{}).UploadImage(context.Background(), providers.UploadRequest{}); err == nil || !strings.Contains(err.Error(), "--libvirt-uri") {
		t.Errorf("expected a pointer to --libvirt-uri, got %v", err)
	}
	var _ providers.ImageUploader = provider{}
}
