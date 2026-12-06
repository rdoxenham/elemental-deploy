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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"
)

func TestBuildInstall(t *testing.T) {
	for name, tc := range map[string]struct {
		install, want, err string
	}{
		"none":         {"", "kernelCmdLine: console=ttyS0 ignition.platform.id=qemu", ""},
		"user cmdline": {"kernelCmdLine: console=ttyS0 quiet\nraw: {diskSize: 64G}\ncryptoPolicy: fips\n", "kernelCmdLine: console=ttyS0 quiet ignition.platform.id=qemu", ""},
		"same id":      {"kernelCmdLine: ignition.platform.id=qemu\n", "kernelCmdLine: ignition.platform.id=qemu\n", ""},
		"other id":     {"kernelCmdLine: ignition.platform.id=aws\n", "", "must use ignition.platform.id=qemu"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{}
			if tc.install != "" {
				files[InstallPath] = tc.install
			}
			out, err := BuildInstall(files, "qemu", 40)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("expected %q, got %v", tc.err, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, tc.want) || !strings.Contains(out, "schema: v0") {
				t.Errorf("unexpected install.yaml:\n%s", out)
			}
			if strings.Contains(tc.install, "64G") != strings.Contains(out, "64G") || (!strings.Contains(tc.install, "diskSize") && !strings.Contains(out, "diskSize: 40G")) {
				t.Errorf("disk size: the user's wins, else the default:\n%s", out)
			}
			if strings.Contains(tc.install, "fips") && !strings.Contains(out, "cryptoPolicy: fips") {
				t.Errorf("the user's settings must be kept:\n%s", out)
			}
		})
	}
}

func TestBundle(t *testing.T) {
	files := map[string]string{"release.yaml": "a", "kubernetes/config/server.yaml": "b"}
	first, err := Bundle(files)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := Bundle(files)
	if !bytes.Equal(first, second) {
		t.Error("the bundle must be reproducible")
	}

	zr, err := gzip.NewReader(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		got[h.Name] = string(data)
	}
	if got["release.yaml"] != "a" || got["kubernetes/config/server.yaml"] != "b" {
		t.Errorf("unexpected contents: %v", got)
	}
	if _, ok := got["kubernetes/config/"]; !ok {
		t.Error("parent directories must be included")
	}
}
