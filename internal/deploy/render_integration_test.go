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

package deploy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/vincent-petithory/dataurl"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	_ "github.com/suse/elemental-deploy/internal/providers/aws"
	_ "github.com/suse/elemental-deploy/internal/providers/gcp"
	_ "github.com/suse/elemental-deploy/internal/providers/libvirt"
	_ "github.com/suse/elemental-deploy/internal/providers/metal3"
	_ "github.com/suse/elemental-deploy/internal/providers/nico"
	_ "github.com/suse/elemental-deploy/internal/providers/oci"
	"github.com/suse/elemental-deploy/internal/release"
	"github.com/suse/elemental-deploy/internal/spec"
)

// TestRenderIntegration renders a real configuration directory (with a deploy.yaml for
// aws) and checks that the deployment's values reach the nodes. It fetches the release
// manifest, so it only runs with ELEMENTAL_DEPLOY_TEST_CONFIG=<dir>. It never prints the
// rendered files: they contain secrets.
func TestRenderIntegration(t *testing.T) {
	dir := os.Getenv("ELEMENTAL_DEPLOY_TEST_CONFIG")
	if dir == "" {
		t.Skip("set ELEMENTAL_DEPLOY_TEST_CONFIG to an Elemental configuration directory with a deploy.yaml")
	}
	t.Setenv("TF_BIN", "true")

	d, err := Load(Options{ConfigDir: dir, StateDir: t.TempDir(), Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	infra := providers.Infra{Endpoints: configdir.Endpoints{
		APIVIP:        "10.0.128.10",
		APIHost:       "api.internal.example.com",
		PublicAPIHost: "public.example.com",
		IngressHost:   "public.example.com",
	}, ServerFiles: map[string]providers.NodeFile{"/etc/elemental-deploy-test": {Contents: "platform\n"}}}
	result, _, err := d.configure(context.Background(), infra, false)
	if err != nil {
		t.Fatal(err)
	}
	userData := result.userData
	sel, err := release.ParseSelection([]byte(d.files[configdir.ReleasePath]))
	if err != nil {
		t.Fatal(err)
	}
	rancher := slices.Contains(sel.Charts, "rancher")
	var rancherPassword string
	if rancher {
		if rancherPassword, err = d.secret(rancherPasswordFile, 16); err != nil {
			t.Fatal(err)
		}
	}
	token, err := d.secret(tokenFile, 32)
	if err != nil {
		t.Fatal(err)
	}

	for _, n := range d.spec.Nodes() {
		files := decodeUserData(t, userData[n.Hostname])
		check := func(ok bool, what string) {
			t.Helper()
			if !ok {
				t.Errorf("%s: %s", n.Hostname, what)
			}
		}

		check(files["/etc/hostname"] == n.Hostname+"\n", "hostname not set")
		runtimeEnv := files["/var/lib/elemental/runtime.env"]
		check(strings.Contains(runtimeEnv, "NODETYPE="+n.Type), "wrong node type in runtime.env")
		check(strings.Contains(runtimeEnv, "IS_INIT_NODE="+map[bool]string{true: "true", false: "false"}[n.Init]),
			"wrong init flag in runtime.env")

		var tokenFound, serverURL, sanFound, traefik, ingressController, rancherHost, rancherPass bool
		for path, contents := range files {
			traefik = traefik || strings.Contains(contents, "name: rke2-traefik")
			ingressController = ingressController || strings.Contains(contents, "ingress-controller: traefik")
			rancherHost = rancherHost || strings.Contains(contents, "hostname: public.example.com")
			rancherPass = rancherPass || (rancherPassword != "" && strings.Contains(contents, rancherPassword))
			check(!strings.Contains(contents, "${ELEMENTAL_DEPLOY_"), "unsubstituted variable in "+path)
			tokenFound = tokenFound || strings.Contains(contents, token)
			serverURL = serverURL || strings.Contains(contents, "server: https://10.0.128.10:9345")
			sanFound = sanFound || strings.Contains(contents, "public.example.com")
		}
		// The cluster's CAs, for kubeconfig: on the first server only, in both modes.
		_, hasCA := files["/var/lib/rancher/rke2/server/tls/client-ca.crt"]
		check(hasCA == n.Init, "the CA files must be on the init node only")
		// The platform's files: on every control-plane node, in both modes.
		check((files["/etc/elemental-deploy-test"] == "platform\n") == (n.Type == spec.NodeTypeServer), "the platform's files must be on the control planes only")
		if d.spec.Image.Build() {
			// The rest of the configuration is in the built image, not in the user data.
			continue
		}
		check(tokenFound, "the persisted cluster token is not used")
		check(serverURL, "no join URL on the apiVIP")
		check(sanFound, "the public host is missing (tls-san, ingress variables)")
		check(ingressController, "RKE2 is not set to the Traefik ingress controller")
		if n.Init {
			// Manifests are applied by the init node only.
			check(traefik, "the Traefik HelmChartConfig for the load balancer is missing")
		}
		if rancher && n.Init {
			// The user's values win: only check what deploy filled in.
			if slices.Contains(result.defaulted["rancher"], "hostname") {
				check(rancherHost, "Rancher's hostname is not the ingress host")
			}
			if slices.Contains(result.defaulted["rancher"], "bootstrapPassword") {
				check(rancherPass, "Rancher's bootstrap password is not the persisted one")
			}
		}
	}
}

// decodeUserData returns the files of an Ignition config: plain JSON (libvirt), or JSON whose
// ignition.config.replace source is the config, gzipped (gcp; base64 on aws and oci).
func decodeUserData(t *testing.T, encoded string) map[string]string {
	t.Helper()
	data := []byte(encoded)
	if !strings.HasPrefix(encoded, "{") {
		var err error
		if data, err = base64.StdEncoding.DecodeString(encoded); err != nil {
			t.Fatal(err)
		}
	}
	var wrapper struct {
		Ignition struct {
			Config struct {
				Replace struct {
					Source string `json:"source"`
				} `json:"replace"`
			} `json:"config"`
		} `json:"ignition"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		t.Fatal(err)
	}
	var zr io.Reader = bytes.NewReader(data)
	if source := wrapper.Ignition.Config.Replace.Source; source != "" {
		u, err := dataurl.DecodeString(source)
		if err != nil {
			t.Fatal(err)
		}
		if zr, err = gzip.NewReader(bytes.NewReader(u.Data)); err != nil {
			t.Fatal(err)
		}
	}
	var cfg struct {
		Storage struct {
			Files []struct {
				Path     string `json:"path"`
				Contents struct {
					Source      *string `json:"source"`
					Compression *string `json:"compression"`
				} `json:"contents"`
			} `json:"files"`
		} `json:"storage"`
	}
	if err := json.NewDecoder(zr).Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range cfg.Storage.Files {
		if f.Contents.Source == nil {
			continue
		}
		u, err := dataurl.DecodeString(*f.Contents.Source)
		if err != nil {
			t.Fatalf("%s: %v", f.Path, err)
		}
		data := u.Data
		if f.Contents.Compression != nil && *f.Contents.Compression == "gzip" {
			r, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if data, err = io.ReadAll(r); err != nil {
				t.Fatal(err)
			}
		}
		files[f.Path] = string(data)
	}
	return files
}
