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

package aws

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"strings"
	"testing"

	"github.com/coreos/ignition/v2/config/v3_5"
	"github.com/vincent-petithory/dataurl"

	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

func TestEncodeUserData(t *testing.T) {
	p := provider{}
	ign := []byte(strings.Repeat(`{"ignition":{"version":"3.5.0"}}`, 100))

	encoded, size, err := p.EncodeUserData(ign)
	if err != nil {
		t.Fatal(err)
	}
	userData, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(userData) != size {
		t.Fatalf("size %d does not match the user data (%d bytes, %v)", size, len(userData), err)
	}
	if userData[0] != '{' {
		t.Fatal("Ignition on EC2 needs JSON user data, not gzip")
	}

	// Ignition's own parser must accept it.
	cfg, report, err := v3_5.Parse(userData)
	if err != nil || report.IsFatal() {
		t.Fatalf("Ignition rejects the user data: %v %s", err, report)
	}
	replace := cfg.Ignition.Config.Replace
	if replace.Compression == nil || *replace.Compression != "gzip" || replace.Source == nil {
		t.Fatalf("expected a gzipped replace source: %+v", replace)
	}
	u, err := dataurl.DecodeString(*replace.Source)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(u.Data))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if !bytes.Equal(plain, ign) {
		t.Error("the replace source must be the original config")
	}
}

func TestEncodeUserDataLimit(t *testing.T) {
	random := make([]byte, 2*userDataLimit) // incompressible
	_, _ = rand.Read(random)
	if _, _, err := (provider{}).EncodeUserData(random); err == nil {
		t.Error("expected the limit to be enforced")
	}
}

func TestInfra(t *testing.T) {
	outputs := map[string]json.RawMessage{
		"api_vip":            json.RawMessage(`"10.0.128.10"`),
		"api_host":           json.RawMessage(`"api.example.com"`),
		"public_host":        json.RawMessage(`"public.example.com"`),
		"control_plane_arch": json.RawMessage(`"arm64"`),
		"config_bucket":      json.RawMessage(`"demo-config-123456789012-eu-west-2"`),
	}
	infra, err := provider{}.Infra(outputs)
	if err != nil {
		t.Fatal(err)
	}
	if infra.Platform != "linux/arm64" || infra.Endpoints.APIVIP != "10.0.128.10" || infra.Endpoints.PublicAPIHost != "public.example.com" ||
		infra.ClusterConfigURL != "s3://demo-config-123456789012-eu-west-2/cluster.ign" {
		t.Errorf("unexpected infra: %+v", infra)
	}

	// Infrastructure from before the config bucket: still readable, without the fallback.
	delete(outputs, "config_bucket")
	older, err := provider{}.Infra(outputs)
	if err != nil || older.ClusterConfigURL != "" {
		t.Errorf("a missing config_bucket output must only disable the fallback: %+v, %v", older, err)
	}

	delete(outputs, "api_vip")
	if _, err := (provider{}).Infra(outputs); err == nil {
		t.Error("expected an error for a missing output")
	}
}

func TestModulesEmbedded(t *testing.T) {
	for _, root := range []string{"infra", "nodes"} {
		matches, err := fs.Glob(provider{}.Modules(), root+"/*.tf")
		if err != nil || len(matches) == 0 {
			t.Errorf("no %s module embedded: %v", root, err)
		}
	}
}

func TestRegistered(t *testing.T) {
	if _, err := providers.Get("aws"); err != nil {
		t.Fatal(err)
	}
}

func TestVarsHaveNoNullLists(t *testing.T) {
	s, err := spec.Parse([]byte("cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-1}\ncontrolPlane: {count: 1, instanceType: m7i.xlarge}\n"))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(provider{}.InfraVars(s))
	if strings.Contains(string(data), "null") {
		t.Errorf("Terraform list and map variables must not be null: %s", data)
	}
}

func TestPlatform(t *testing.T) {
	s, err := spec.Parse([]byte("cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-1}\ncontrolPlane: {count: 1, instanceType: m7i.xlarge}\nnetwork: {vpcCIDR: 10.20.0.0/16}\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := provider{}.Platform(s)
	if err != nil {
		t.Fatal(err)
	}
	if p.ServerDefaults["ingress-controller"] != "traefik" {
		t.Errorf("unexpected server defaults: %v", p.ServerDefaults)
	}
	manifest := p.Files[TraefikManifest]
	if !strings.Contains(manifest, "- 10.20.0.0/16") || !strings.Contains(manifest, "hostPort: 8080") {
		t.Errorf("unexpected Traefik manifest:\n%s", manifest)
	}
}

func TestImageVars(t *testing.T) {
	s, err := spec.Parse([]byte("cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-1}\ncontrolPlane: {count: 1, instanceType: m7g.xlarge}\nimage: {mode: build}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := (provider{}).Validate(s); err != nil {
		t.Fatalf("build mode must be accepted on aws: %v", err)
	}
	if vars, err := (provider{}).ImageVars(s, spec.Image{ID: "ami-1"}, nil); err != nil || vars != nil {
		t.Errorf("prebuilt AMIs need no image step: %v, %v", vars, err)
	}
	vars, err := provider{}.ImageVars(s, spec.Image{}, &providers.Build{
		Bundle: []byte("tar"), ElementalImage: "registry.example.com/elemental:3.1", Platform: "linux/arm64", Hash: "abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	b := vars["build"].(map[string]any)
	if vars["region"] != "eu-west-1" || b["platform"] != "linux/arm64" || b["bundle_base64"] != base64.StdEncoding.EncodeToString([]byte("tar")) {
		t.Errorf("unexpected image vars: %v", vars)
	}
	p, _ := provider{}.Platform(s)
	if p.ImageDiskSizeGB != 8 {
		t.Errorf("the built raw image must stay small: %d", p.ImageDiskSizeGB)
	}
}

func TestImageModuleEmbedded(t *testing.T) {
	for _, f := range []string{"image/build.tf", "image/iam.tf", "image/storage.tf", "image/build.sh.tftpl", "image/cloud-init.yaml.tftpl"} {
		if _, err := fs.Stat(provider{}.Modules(), f); err != nil {
			t.Errorf("%s not embedded: %v", f, err)
		}
	}
}

func TestNodesVarsClusterConfig(t *testing.T) {
	s, err := spec.Parse([]byte("cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-2}\ncontrolPlane: {count: 1, instanceType: m7i.xlarge}\n"))
	if err != nil {
		t.Fatal(err)
	}
	inline := provider{}.NodesVars(s, spec.Image{ID: "ami-1"}, map[string]string{}, nil)
	if inline["cluster_config"] != nil {
		t.Errorf("everything in the user data: cluster_config must be null, got %v", inline["cluster_config"])
	}
	data, _ := json.Marshal(inline)
	if !strings.Contains(string(data), `"cluster_config":null`) {
		t.Errorf("cluster_config must be passed as null: %s", data)
	}
	remote := provider{}.NodesVars(s, spec.Image{ID: "ami-1"}, map[string]string{}, []byte(`{"ignition":{}}`))
	if remote["cluster_config"] != `{"ignition":{}}` {
		t.Errorf("unexpected cluster_config %v", remote["cluster_config"])
	}
	if !strings.HasPrefix(provider{}.PlaceholderInfra(s).ClusterConfigURL, "s3://demo-config-") {
		t.Error("the placeholder must point at the config bucket, for size checks before the first apply")
	}
}

func TestEnvironment(t *testing.T) {
	s, err := spec.Parse([]byte("cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-2}\ncontrolPlane: {count: 1, instanceType: m7i.xlarge}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if env := (provider{}).Environment(s); env != nil {
		t.Errorf("without cloud.profile the environment's credentials are used as they are: %v", env)
	}
	s.Cloud.Profile = "sandbox"
	if env := (provider{}).Environment(s); len(env) != 1 || env[0] != "AWS_PROFILE=sandbox" {
		t.Errorf("unexpected environment %v", env)
	}
}

func TestHostnamesSSLIP(t *testing.T) {
	outputs := map[string]json.RawMessage{
		"api_vip":            json.RawMessage(`"10.0.128.10"`),
		"api_host":           json.RawMessage(`"api.example.com"`),
		"public_host":        json.RawMessage(`"public.example.com"`),
		"control_plane_arch": json.RawMessage(`"x86_64"`),
	}
	infra, err := provider{}.Infra(outputs)
	if err != nil {
		t.Fatal(err)
	}
	if ep := infra.Endpoints; ep.WildcardIngress || ep.ServiceHost("rancher") != "public.example.com" {
		t.Errorf("by default services share the load balancer's name: %+v", ep)
	}

	outputs["public_address"] = json.RawMessage(`"198.51.100.7"`)
	infra, err = provider{}.Infra(outputs)
	if err != nil {
		t.Fatal(err)
	}
	ep := infra.Endpoints
	if ep.ServiceHost("rancher") != "rancher-198.51.100.7.sslip.io" || ep.PublicAPIHost != "public.example.com" {
		t.Errorf("services get sslip.io names, the API keeps the load balancer's name (every zone): %+v", ep)
	}

	s, err := spec.Parse([]byte("cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-1}\ncontrolPlane: {count: 1, instanceType: m7i.xlarge}\nnetwork: {hostnames: sslip}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if (provider{}).InfraVars(s)["public_eips"] != true || !(provider{}).PlaceholderInfra(s).Endpoints.WildcardIngress {
		t.Error("network.hostnames: sslip must ask for Elastic IPs and plan with sslip.io names")
	}
}
