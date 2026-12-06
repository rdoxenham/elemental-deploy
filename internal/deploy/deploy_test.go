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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/coreos/ignition/v2/config/v3_5"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/vincent-petithory/dataurl"

	"github.com/suse/elemental-deploy/internal/pki"
	"github.com/suse/elemental-deploy/internal/providers"
	_ "github.com/suse/elemental-deploy/internal/providers/libvirt"
	"github.com/suse/elemental-deploy/internal/spec"
	"github.com/suse/elemental-deploy/internal/tf"
)

func TestTokenIsPersisted(t *testing.T) {
	d := &Deployment{stateDir: t.TempDir()}

	first, err := d.secret(tokenFile, 32)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 64 {
		t.Errorf("unexpected token length %d", len(first))
	}
	second, err := d.secret(tokenFile, 32)
	if err != nil || second != first {
		t.Errorf("the token must not change between renders: %q, %v", second, err)
	}

	info, err := os.Stat(filepath.Join(d.stateDir, tokenFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("token file must be 0600: %v, %v", info, err)
	}
}

func TestDefaultStateDir(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/state")
	dir, err := DefaultStateDir("demo")
	if err != nil || dir != "/state/elemental-deploy/demo" {
		t.Errorf("DefaultStateDir = %q, %v", dir, err)
	}
}

func TestNodeIgnition(t *testing.T) {
	nodes := []spec.Node{
		{Hostname: "demo-cp-01", Type: spec.NodeTypeServer, Init: true},
		{Hostname: "demo-worker-01", Type: spec.NodeTypeAgent},
	}
	out, err := nodeIgnition(nodes, func(n spec.Node) map[string]pki.File {
		if !n.Init {
			return nil
		}
		return map[string]pki.File{"/var/lib/rancher/rke2/server/tls/server-ca.key": {Contents: "key", Mode: 0o600}}
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		cfg, report, err := v3_5.Parse(out[n.Hostname])
		if err != nil || report.IsFatal() {
			t.Fatalf("%s: invalid Ignition: %v %s", n.Hostname, err, report)
		}
		files := map[string]string{}
		for _, f := range cfg.Storage.Files {
			u, err := dataurl.DecodeString(*f.Contents.Source)
			if err != nil {
				t.Fatal(err)
			}
			files[f.Path] = string(u.Data)
		}
		want := "NODETYPE=agent\nIS_INIT_NODE=false\n"
		if n.Init {
			want = "NODETYPE=server\nIS_INIT_NODE=true\n"
		}
		if files["/etc/hostname"] != n.Hostname+"\n" || files[runtimeEnv] != want {
			t.Errorf("%s: unexpected files %v", n.Hostname, files)
		}
		_, hasCA := files["/var/lib/rancher/rke2/server/tls/server-ca.key"]
		if hasCA != n.Init {
			t.Errorf("%s: the CA files go to the init node only (has them: %v)", n.Hostname, hasCA)
		}
	}
}

func TestRelativeImagePath(t *testing.T) {
	dir := t.TempDir()
	d := &Deployment{
		opts:     Options{ConfigDir: dir},
		spec:     &spec.Spec{Image: spec.Image{Mode: spec.ImagePrebuilt, ID: "./images/generic.qcow2"}},
		files:    map[string]string{"release.yaml": "manifestURI: oci://example.com/release:1.0\n"},
		provider: fakeProvider{},
	}
	img, err := d.image()
	if err != nil {
		t.Fatal(err)
	}
	if img.ID != filepath.Join(dir, "images", "generic.qcow2") {
		t.Errorf("image path must be relative to the configuration directory: %s", img.ID)
	}
}

// fakeProvider only answers Name, for code paths that need nothing else.
type fakeProvider struct{ providers.Provider }

func (fakeProvider) Name() string { return "libvirt" }

func TestRebuildCounter(t *testing.T) {
	dir := t.TempDir()
	d := &Deployment{stateDir: dir}
	if n, err := d.rebuildCounter(); err != nil || n != 0 {
		t.Fatalf("rebuildCounter = %d, %v", n, err)
	}

	d = &Deployment{stateDir: dir, opts: Options{Rebuild: true}}
	first, _ := d.rebuildCounter()
	again, _ := d.rebuildCounter()
	if first != 1 || again != 1 {
		t.Errorf("--rebuild must count once per run: %d, %d", first, again)
	}

	// The next run without --rebuild keeps the new value: no further rebuild.
	if n, _ := (&Deployment{stateDir: dir}).rebuildCounter(); n != 1 {
		t.Errorf("the counter must persist: %d", n)
	}
}

func TestClusterPKI(t *testing.T) {
	newDeployment := func(t *testing.T, nodesExist bool) *Deployment {
		dir := t.TempDir()
		d := &Deployment{
			stateDir: dir,
			spec:     &spec.Spec{Cluster: spec.Cluster{Name: "lab"}},
			nodes:    tf.Root{Dir: filepath.Join(dir, "nodes")},
		}
		if nodesExist {
			if err := os.MkdirAll(d.nodes.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d.nodes.Dir, "terraform.tfstate"), []byte(`{"resources": [{"type": "x"}]}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}

	// A new cluster gets CAs, the same ones on every later render.
	d := newDeployment(t, false)
	first, err := d.clusterPKI(true)
	if err != nil || first == nil {
		t.Fatalf("a new cluster must get CAs: %v", err)
	}
	again, _ := d.clusterPKI(true)
	if string(again.ServerCA()) != string(first.ServerCA()) {
		t.Error("the CAs must be kept")
	}

	// A cluster deployed before kubeconfig support made its own CAs: none are invented.
	d = newDeployment(t, true)
	if p, err := d.clusterPKI(true); err != nil || p != nil {
		t.Errorf("existing clusters must not get new CAs: %v, %v", p, err)
	}
	if err := d.Kubeconfig(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "rke2.yaml") {
		t.Errorf("expected a pointer to rke2.yaml, got %v", err)
	}
	if err := d.Watch(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "rke2.yaml") {
		t.Errorf("watch needs the CA too: expected a pointer to rke2.yaml, got %v", err)
	}
}

func TestRecordBuildInputs(t *testing.T) {
	var buf bytes.Buffer
	d := &Deployment{stateDir: t.TempDir(), logger: log.New(log.WithBuffer(&buf))}
	first := buildInputs{Hash: "a", ElementalImage: "e:3.1", Platform: "linux/amd64", Files: map[string]string{"release.yaml": "1", "install.yaml": "1"}}
	if err := d.recordBuildInputs(first); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("nothing to explain on the first build: %s", buf.String())
	}
	if err := d.recordBuildInputs(first); err != nil || buf.Len() != 0 {
		t.Errorf("an unchanged hash needs no explanation: %s", buf.String())
	}
	second := buildInputs{Hash: "b", ElementalImage: "e:3.1", Platform: "linux/amd64", Rebuilds: 1,
		Files: map[string]string{"release.yaml": "2", "butane.yaml": "1"}}
	if err := d.recordBuildInputs(second); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--rebuild", "release.yaml changed", "butane.yaml added", "install.yaml removed"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("explanation lacks %q: %s", want, buf.String())
		}
	}
}

func TestManifestObjects(t *testing.T) {
	s, err := spec.Parse([]byte("cluster: {name: lab}\ncloud: {provider: libvirt, libvirt: {uri: \"qemu+ssh://u@h/system\"}}\n" +
		"network: {vpcCIDR: 192.168.150.0/24}\ncontrolPlane: {count: 1, instanceType: 4x8}\nimage: {mode: build}\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := providers.Get("libvirt")
	if err != nil {
		t.Fatal(err)
	}
	d := &Deployment{spec: s, provider: p, files: map[string]string{
		"release.yaml":                   "manifestURI: oci://example.com/release:1.0\n",
		"kubernetes/manifests/app.yaml":  "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: ${ELEMENTAL_DEPLOY_CLUSTER_NAME}-settings, namespace: apps}\n",
		"kubernetes/manifests/README.md": "not a manifest",
	}}
	objects, err := d.manifestObjects(p.PlaceholderInfra(s))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range objects {
		got = append(got, o.String())
	}
	want := []string{"ConfigMap apps/lab-settings", "HelmChartConfig kube-system/rke2-traefik",
		"IPAddressPool metallb-system/ingress-ippool", "L2Advertisement metallb-system/ingress-l2-adv"}
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("manifest objects:\n got %v\nwant %v", got, want)
	}
}

func TestClaimStateDir(t *testing.T) {
	state := t.TempDir()
	newDeployment := func(configDir string) *Deployment {
		return &Deployment{
			opts: Options{ConfigDir: configDir}, stateDir: state, provider: fakeProvider{}, logger: log.New(log.WithDiscardAll()),
			infra: tf.Root{Dir: filepath.Join(state, "infra")}, imageRoot: tf.Root{Dir: filepath.Join(state, "image")},
			nodes: tf.Root{Dir: filepath.Join(state, "nodes")},
		}
	}
	first := newDeployment("/configs/a")
	if err := first.claimStateDir(); err != nil {
		t.Fatal(err)
	}
	token, _ := first.secret(tokenFile, 32)
	if err := first.claimStateDir(); err != nil {
		t.Fatalf("the owner must be accepted again: %v", err)
	}

	// While cluster a exists, b may not use its state directory.
	if err := os.MkdirAll(filepath.Join(state, "infra"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "infra", "terraform.tfstate"), []byte(`{"resources":[{}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newDeployment("/configs/b").claimStateDir(); err == nil || !strings.Contains(err.Error(), "/configs/a") {
		t.Errorf("expected the state directory to be refused: %v", err)
	}

	// Once a is gone, b starts with new secrets.
	if err := os.RemoveAll(filepath.Join(state, "infra")); err != nil {
		t.Fatal(err)
	}
	second := newDeployment("/configs/b")
	if err := second.claimStateDir(); err != nil {
		t.Fatal(err)
	}
	if newToken, _ := second.secret(tokenFile, 32); newToken == token {
		t.Error("a new cluster must not inherit a destroyed cluster's token")
	}
}

// waitingProvider is a provider whose image is built on a build host.
type waitingProvider struct {
	fakeProvider
	waited int
}

func (w *waitingProvider) Modules() fs.FS {
	return fstest.MapFS{"image/main.tf": {Data: []byte("# fake\n")}}
}

func (w *waitingProvider) WaitForBuild(_ context.Context, _ *spec.Spec, outputs map[string]json.RawMessage, _ log.Logger) error {
	if string(outputs["build_id"]) != `"abc"` {
		return fmt.Errorf("unexpected outputs %s", outputs)
	}
	w.waited++
	return nil
}

// fakeTF stands in for tofu: the image root's image_id is set once ready_build is "abc".
const fakeTF = `#!/bin/sh
case "$1" in
  apply)
    if grep -q '"ready_build": *"abc"' elemental-deploy.auto.tfvars.json; then id='"img-1"'; else id=null; fi
    echo "{\"image_id\":{\"value\":$id},\"build_id\":{\"value\":\"abc\"}}" > outputs.json
    echo '{"resources":[{}]}' > terraform.tfstate
    echo apply >> applies ;;
  output) cat outputs.json ;;
esac
`

func TestApplyImageWaitsForTheBuild(t *testing.T) {
	state := t.TempDir()
	bin := filepath.Join(t.TempDir(), "tofu")
	if err := os.WriteFile(bin, []byte(fakeTF), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &waitingProvider{}
	d := &Deployment{
		opts: Options{AutoApprove: true}, stateDir: state, provider: p, spec: &spec.Spec{}, logger: log.New(log.WithDiscardAll()),
		imageRoot: tf.Root{Bin: bin, Dir: filepath.Join(state, "image"), Stdout: io.Discard, Stderr: io.Discard},
	}
	build := &providers.Build{Hash: "abc0123456789"}

	id, err := d.applyImage(context.Background(), map[string]any{}, build, "")
	if err != nil {
		t.Fatal(err)
	}
	applies, _ := os.ReadFile(filepath.Join(state, "image", "applies"))
	if id != "img-1" || p.waited != 1 || strings.Count(string(applies), "apply") != 2 {
		t.Errorf("expected a wait between two applies: id %q, waited %d, applies %q", id, p.waited, applies)
	}
	if data, _ := os.ReadFile(filepath.Join(state, readyBuildFile)); strings.TrimSpace(string(data)) != "abc" {
		t.Errorf("the finished build must be recorded, got %q", data)
	}

	// The next apply of the same build: no wait, one apply.
	if id, err = d.applyImage(context.Background(), map[string]any{}, build, ""); err != nil || id != "img-1" || p.waited != 1 {
		t.Errorf("a finished build must not be waited for again: %q %v (waited %d)", id, err, p.waited)
	}
}

func TestReadyBuildOfAnEarlierVersion(t *testing.T) {
	state := t.TempDir()
	bin := filepath.Join(t.TempDir(), "tofu")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '{\"image_id\":{\"value\":\"ami-old\"}}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &Deployment{stateDir: state, imageRoot: tf.Root{Bin: bin, Dir: filepath.Join(state, "image")}}
	if err := os.MkdirAll(d.imageRoot.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := d.readyBuild(context.Background(), "abc0123456789ff"); got != "" {
		t.Errorf("without state nothing is ready, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(d.imageRoot.Dir, "terraform.tfstate"), []byte(`{"resources":[{}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := d.readyBuild(context.Background(), "abc0123456789ff"); got != "abc012345678" {
		t.Errorf("an image made before ready-build records is the last build's, got %q", got)
	}
}
