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

package configdir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

var endpoints = Endpoints{
	APIVIP:        "10.0.128.10",
	APIHost:       "api.internal.example.com",
	PublicAPIHost: "public.example.com",
	IngressHost:   "public.example.com",
}

func parse(t *testing.T, s string) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestServiceHost(t *testing.T) {
	ep := Endpoints{IngressHost: "192.168.150.11.sslip.io"}
	if got := ep.ServiceHost("rancher"); got != "192.168.150.11.sslip.io" {
		t.Errorf("without wildcard ingress, the ingress host itself: %s", got)
	}
	ep.WildcardIngress = true
	if got := ep.ServiceHost("rancher"); got != "rancher-192.168.150.11.sslip.io" {
		t.Errorf("with wildcard ingress, a name of its own: %s", got)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(path, contents string) {
		p := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("release.yaml", "manifestURI: oci://example.com/release:1.0\n")
	write("kubernetes/cluster.yaml", "{}\n")
	write("deploy.yaml", "cluster: {}\n")
	write(".git/config", "x")

	files, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files["kubernetes/cluster.yaml"] != "{}\n" {
		t.Errorf("unexpected files: %v", files)
	}

	uri, err := ManifestURI(files)
	if err != nil || uri != "oci://example.com/release:1.0" {
		t.Errorf("ManifestURI = %q, %v", uri, err)
	}

	if _, err := Load(t.TempDir()); err == nil {
		t.Error("expected an error for a directory without release.yaml")
	}
}

func TestPrepare(t *testing.T) {
	files := map[string]string{
		ReleasePath:                     "manifestURI: oci://example.com/release:1.0\n",
		ClusterPath:                     "helm: {}\n",
		ServerPath:                      "tls-san:\n  - extra.example.com\n",
		"kubernetes/helm/values/x.yaml": "host: rancher.${ELEMENTAL_DEPLOY_INGRESS_HOST}\nname: ${ELEMENTAL_DEPLOY_CLUSTER_NAME}\n",
		"custom/script.sh":              "echo ${HOME} $PATH\n",
	}
	prep, err := Prepare(files, Values{ClusterName: "demo", Endpoints: endpoints, Token: "s3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	out := prep.Files

	if out["kubernetes/helm/values/x.yaml"] != "host: rancher.public.example.com\nname: demo\n" {
		t.Errorf("variables not substituted: %q", out["kubernetes/helm/values/x.yaml"])
	}
	if out["custom/script.sh"] != files["custom/script.sh"] {
		t.Errorf("other ${...} references must be left alone: %q", out["custom/script.sh"])
	}
	if files[ClusterPath] != "helm: {}\n" {
		t.Error("the input must not be modified")
	}

	cluster := parse(t, out[ClusterPath])
	if _, ok := cluster["helm"]; !ok {
		t.Error("existing cluster.yaml content was lost")
	}
	network := cluster["network"].(map[string]any)
	if network["apiVIP"] != endpoints.APIVIP || network["apiHost"] != endpoints.APIHost || network["apiVIPMode"] != "external" {
		t.Errorf("unexpected network: %v", network)
	}

	server := parse(t, out[ServerPath])
	if server["token"] != "s3cr3t" {
		t.Error("token not set")
	}
	sans := server["tls-san"].([]any)
	if len(sans) != 2 || sans[0] != "extra.example.com" || sans[1] != "public.example.com" {
		t.Errorf("unexpected tls-san: %v", sans)
	}
}

func TestPrepareKeepsUserToken(t *testing.T) {
	prep, err := Prepare(map[string]string{ServerPath: "token: mine\n"}, Values{ClusterName: "demo", Endpoints: endpoints, Token: "generated"})
	if err != nil {
		t.Fatal(err)
	}
	out := prep.Files
	if parse(t, out[ServerPath])["token"] != "mine" {
		t.Error("the user's token must win")
	}
}

func TestPrepareErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		files   map[string]string
		message string
	}{
		"network set":      {map[string]string{ClusterPath: "network:\n  apiHost: x\n"}, "remove the network"},
		"nodes set":        {map[string]string{ClusterPath: "nodes:\n  - hostname: a\n"}, "remove the nodes"},
		"unknown variable": {map[string]string{"a.yaml": "${ELEMENTAL_DEPLOY_TYPO}"}, "ELEMENTAL_DEPLOY_TYPO} in a.yaml"},
		"invalid tls-san":  {map[string]string{ServerPath: "tls-san: {a: b}\n"}, "tls-san must be a list"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Prepare(tc.files, Values{ClusterName: "demo", Endpoints: endpoints, Token: "t"})
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected error containing %q, got %v", tc.message, err)
			}
		})
	}
}

func TestInstallYAML(t *testing.T) {
	prep, err := Prepare(map[string]string{}, Values{ClusterName: "demo", Endpoints: endpoints, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	out := prep.Files
	if out[InstallPath] != minimalInstall {
		t.Errorf("a missing install.yaml must be added: %q", out[InstallPath])
	}

	ignored, err := IgnoredInstallSettings(map[string]string{
		InstallPath: "schema: v0\ncryptoPolicy: fips\nraw:\n  diskSize: 128G\nkernelCmdLine: x\n",
	})
	if err != nil || strings.Join(ignored, ",") != "cryptoPolicy,kernelCmdLine,raw" {
		t.Errorf("IgnoredInstallSettings = %v, %v", ignored, err)
	}
}

const releaseWithRancher = `manifestURI: oci://example.com/release:1.0
components:
  kubernetes: {}
  helm:
    - chart: cert-manager
    - chart: rancher
`

func rancherValues() map[string]map[string]any {
	return map[string]map[string]any{
		"rancher":   {"hostname": "public.example.com", "bootstrapPassword": "generated"},
		"not-there": {"x": 1},
	}
}

func TestChartValuesDefaults(t *testing.T) {
	prep, err := Prepare(map[string]string{ReleasePath: releaseWithRancher}, Values{Token: "t", ChartValues: rancherValues()})
	if err != nil {
		t.Fatal(err)
	}
	rel := parse(t, prep.Files[ReleasePath])
	charts := rel["components"].(map[string]any)["helm"].([]any)
	if charts[1].(map[string]any)["valuesFile"] != "rancher.yaml" {
		t.Errorf("rancher must reference a values file: %v", charts[1])
	}
	if _, ok := charts[0].(map[string]any)["valuesFile"]; ok {
		t.Error("charts without defaults must be left alone")
	}
	values := parse(t, prep.Files[HelmValuesDir+"/rancher.yaml"])
	if values["hostname"] != "public.example.com" || values["bootstrapPassword"] != "generated" {
		t.Errorf("unexpected values: %v", values)
	}
	if strings.Join(prep.Defaulted["rancher"], ",") != "bootstrapPassword,hostname" {
		t.Errorf("Defaulted = %v", prep.Defaulted)
	}
	if _, ok := prep.Defaulted["not-there"]; ok {
		t.Error("charts that are not enabled must not get values")
	}
}

func TestChartValuesKeepUserValues(t *testing.T) {
	files := map[string]string{
		ReleasePath:                  strings.Replace(releaseWithRancher, "- chart: rancher", "- chart: rancher\n      valuesFile: mine.yaml", 1),
		HelmValuesDir + "/mine.yaml": "hostname: rancher.${ELEMENTAL_DEPLOY_INGRESS_HOST}\nreplicas: 1\n",
	}
	prep, err := Prepare(files, Values{Endpoints: endpoints, Token: "t", ChartValues: rancherValues()})
	if err != nil {
		t.Fatal(err)
	}
	values := parse(t, prep.Files[HelmValuesDir+"/mine.yaml"])
	if values["hostname"] != "rancher.public.example.com" || values["replicas"] != 1 || values["bootstrapPassword"] != "generated" {
		t.Errorf("the user's values must win and only missing keys be added: %v", values)
	}
	if strings.Join(prep.Defaulted["rancher"], ",") != "bootstrapPassword" {
		t.Errorf("Defaulted = %v", prep.Defaulted)
	}
}

func TestServerDefaultsAndPlatformFiles(t *testing.T) {
	files := map[string]string{
		ServerPath:                           "cni: calico\n",
		"kubernetes/manifests/override.yaml": "mine",
	}
	prep, err := Prepare(files, Values{
		Token:          "t",
		ServerDefaults: map[string]any{"ingress-controller": "traefik", "cni": "canal"},
		Files: map[string]string{
			"kubernetes/manifests/override.yaml": "platform",
			"kubernetes/manifests/traefik.yaml":  "platform",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := parse(t, prep.Files[ServerPath])
	if server["ingress-controller"] != "traefik" || server["cni"] != "calico" {
		t.Errorf("server defaults must only fill unset keys: %v", server)
	}
	if prep.Files["kubernetes/manifests/override.yaml"] != "mine" || prep.Files["kubernetes/manifests/traefik.yaml"] != "platform" {
		t.Error("platform files must not replace the user's")
	}
}

func TestChartValue(t *testing.T) {
	files := map[string]string{
		ReleasePath:                     "manifestURI: oci://x:1\ncomponents:\n  helm:\n    - chart: rancher\n      valuesFile: rancher.yaml\n    - chart: cert-manager\n",
		HelmValuesDir + "/rancher.yaml": "hostname: rancher.${ELEMENTAL_DEPLOY_INGRESS_HOST}\nreplicas: 1\n",
	}
	got, err := ChartValue(files, "rancher", "hostname", "demo", endpoints)
	if err != nil || got != "rancher.public.example.com" {
		t.Errorf("ChartValue = %q, %v", got, err)
	}
	for chart, key := range map[string]string{"cert-manager": "hostname", "rancher": "missing", "absent": "hostname"} {
		if got, err := ChartValue(files, chart, key, "demo", endpoints); err != nil || got != "" {
			t.Errorf("ChartValue(%s, %s) = %q, %v; want empty", chart, key, got, err)
		}
	}
}
