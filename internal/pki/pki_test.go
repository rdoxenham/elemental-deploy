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

package pki

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v3"
)

func parseCert(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestGenerateAndLoad(t *testing.T) {
	dir := t.TempDir()
	p, err := Generate(dir, "lab")
	if err != nil {
		t.Fatal(err)
	}

	files := p.NodeFiles()
	for _, name := range names() {
		f, ok := files[filepath.Join(TLSDir, name)]
		if !ok {
			t.Errorf("%s missing from the node files", name)
			continue
		}
		wantMode := 0o600
		if filepath.Ext(name) == ".crt" {
			wantMode = 0o644
		}
		if f.Mode != wantMode {
			t.Errorf("%s: mode %o, want %o", name, f.Mode, wantMode)
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s must be kept 0600: %v %v", name, info, err)
		}
	}
	for _, ca := range cas {
		cert := parseCert(t, p.files[ca+".crt"])
		if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
			t.Errorf("%s is not a CA", ca)
		}
	}

	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if string(loaded.ServerCA()) != string(p.ServerCA()) {
		t.Error("Load must return the generated PKI")
	}
	if _, err := Load(t.TempDir()); !os.IsNotExist(err) {
		t.Errorf("Load of an empty directory must report fs.ErrNotExist, got %v", err)
	}
}

func TestAdminKubeconfig(t *testing.T) {
	p, err := Generate(t.TempDir(), "lab")
	if err != nil {
		t.Fatal(err)
	}
	data, err := p.AdminKubeconfig("lab", "https://192.168.150.10.sslip.io:6443")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Clusters []struct {
			Cluster struct {
				Server string `yaml:"server"`
				CA     string `yaml:"certificate-authority-data"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
		Users []struct {
			User struct {
				Cert string `yaml:"client-certificate-data"`
			} `yaml:"user"`
		} `yaml:"users"`
		CurrentContext string `yaml:"current-context"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Clusters[0].Cluster.Server != "https://192.168.150.10.sslip.io:6443" || cfg.CurrentContext != "lab" {
		t.Errorf("unexpected kubeconfig:\n%s", data)
	}

	certPEM, _ := base64.StdEncoding.DecodeString(cfg.Users[0].User.Cert)
	cert := parseCert(t, certPEM)
	if cert.Subject.CommonName != AdminUser || len(cert.Subject.Organization) != 1 || cert.Subject.Organization[0] != AdminGroup {
		t.Errorf("unexpected subject %v", cert.Subject)
	}
	// The client certificate must verify against the client CA RKE2 will use.
	roots := x509.NewCertPool()
	roots.AddCert(parseCert(t, p.files["client-ca.crt"]))
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("client certificate does not verify against the client CA: %v", err)
	}
}
