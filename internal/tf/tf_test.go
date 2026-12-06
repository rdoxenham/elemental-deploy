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

package tf

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

func TestParseOutputs(t *testing.T) {
	out, err := ParseOutputs([]byte(`{"api_vip":{"sensitive":false,"type":"string","value":"10.0.0.10"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(out["api_vip"]) != `"10.0.0.10"` {
		t.Errorf("unexpected outputs: %s", out["api_vip"])
	}
}

func TestExtractKeepsState(t *testing.T) {
	r := Root{Dir: t.TempDir()}
	for name, contents := range map[string]string{"stale.tf": "x", "terraform.tfstate": `{"resources": [{"type": "x"}]}`} {
		if err := os.WriteFile(filepath.Join(r.Dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	src := fstest.MapFS{
		"infra/main.tf":        {Data: []byte("main")},
		"infra/build.sh.tftpl": {Data: []byte("tpl")},
		"infra/README.md":      {Data: []byte("doc")},
	}
	sub, _ := fs.Sub(src, "infra")
	if err := r.Extract(sub); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(r.Dir, "stale.tf")); !os.IsNotExist(err) {
		t.Error("stale .tf files must be removed")
	}
	if data, _ := os.ReadFile(filepath.Join(r.Dir, "main.tf")); string(data) != "main" {
		t.Error("main.tf not extracted")
	}
	if _, err := os.Stat(filepath.Join(r.Dir, "README.md")); !os.IsNotExist(err) {
		t.Error("only module files are extracted")
	}
	if data, _ := os.ReadFile(filepath.Join(r.Dir, "build.sh.tftpl")); string(data) != "tpl" {
		t.Error("templates must be extracted")
	}
	if !r.HasState() {
		t.Error("state must be kept")
	}

	if err := r.WriteVars(map[string]string{"a": "b"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(r.Dir, VarsFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("vars file must be 0600: %v %v", info, err)
	}
}

func TestHasState(t *testing.T) {
	for name, tc := range map[string]struct {
		state string
		want  bool
	}{
		"never applied": {"", false},
		"destroyed":     {`{"version": 4, "serial": 7, "resources": [], "outputs": {}}`, false},
		"resources":     {`{"version": 4, "resources": [{"type": "libvirt_network"}]}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := Root{Dir: t.TempDir()}
			if tc.state != "" {
				if err := os.WriteFile(filepath.Join(r.Dir, "terraform.tfstate"), []byte(tc.state), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := r.HasState(); got != tc.want {
				t.Errorf("HasState = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEnv(t *testing.T) {
	r := Root{Bin: "terraform", Dir: t.TempDir(), Env: []string{"AWS_PROFILE=sandbox"}}
	cmd := r.command(context.Background(), "plan")
	// Later entries win, so the root's environment overrides an exported AWS_PROFILE.
	if cmd.Env[len(cmd.Env)-1] != "AWS_PROFILE=sandbox" {
		t.Errorf("the root's environment must be passed last: %v", cmd.Env[len(cmd.Env)-3:])
	}
}
