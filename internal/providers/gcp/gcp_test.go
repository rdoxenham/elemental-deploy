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

package gcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/coreos/ignition/v2/config/v3_5"
	"github.com/suse/elemental/v3/pkg/log"
	"google.golang.org/api/compute/v1"

	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

const base = "cluster: {name: demo}\ncloud: {provider: gcp, project: my-project-1, region: europe-west4}\ncontrolPlane: {count: 3, instanceType: n2-standard-4}\n"

func parse(t *testing.T, extra string) *spec.Spec {
	t.Helper()
	s, err := spec.Parse([]byte(base + extra))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidate(t *testing.T) {
	if err := (provider{}).Validate(parse(t, "")); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	for name, extra := range map[string]string{
		"mixed arch":     "pools: [{name: arm, count: 1, instanceType: c4a-standard-4}]\n",
		"bad zone":       "",
		"label":          "tags: {Team: x}\n",
		"family pattern": "image: {owner: p, name: elemental-*}\n",
	} {
		s := parse(t, extra)
		if name == "bad zone" {
			s.Cloud.Zones = []string{"us-east1-b"}
		}
		if err := (provider{}).Validate(s); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	s := parse(t, "")
	s.Cloud.Profile = "x"
	s.Cloud.Project = "My Project"
	err := provider{}.Validate(s)
	if err == nil || !strings.Contains(err.Error(), "cloud.project") || !strings.Contains(err.Error(), "cloud.profile") {
		t.Errorf("expected project and profile errors, got %v", err)
	}
}

func TestEncodeUserData(t *testing.T) {
	ign := []byte(strings.Repeat(`{"ignition":{"version":"3.5.0"}}`, 100))
	encoded, size, err := provider{}.EncodeUserData(ign)
	if err != nil || size != len(encoded) {
		t.Fatal(err, size)
	}
	if cfg, report, err := v3_5.Parse([]byte(encoded)); err != nil || report.IsFatal() || cfg.Ignition.Config.Replace.Source == nil {
		t.Fatalf("Ignition must read the user data as a config with a replace source: %v %s", err, report)
	}
	random := make([]byte, 2*userDataLimit)
	_, _ = rand.Read(random)
	if _, _, err := (provider{}).EncodeUserData(random); err == nil {
		t.Error("expected the limit to be enforced")
	}
}

func TestInfra(t *testing.T) {
	infra, err := provider{}.Infra(map[string]json.RawMessage{
		"api_vip":            json.RawMessage(`"10.0.0.10"`),
		"public_address":     json.RawMessage(`"198.51.100.34"`),
		"control_plane_arch": json.RawMessage(`"x86_64"`),
	})
	if err != nil {
		t.Fatal(err)
	}
	ep := infra.Endpoints
	if infra.Platform != "linux/amd64" || ep.APIVIP != "10.0.0.10" || ep.PublicAPIHost != "198.51.100.34.sslip.io" ||
		ep.ServiceHost("rancher") != "rancher-198.51.100.34.sslip.io" || ep.APIVIPMode != "" {
		t.Errorf("unexpected infra %+v", infra)
	}
	dropIn := infra.ServerFiles[LocalRoutesDropIn].Contents
	if !strings.Contains(dropIn, "ExecStartPre=-/usr/bin/bash "+LocalRoutesScript+" 198.51.100.34\n") ||
		!strings.Contains(dropIn, "ExecStartPost=-/usr/bin/bash "+LocalRoutesScript+" 10.0.0.10\n") {
		t.Errorf("the external address must be routed before RKE2 starts, the apiVIP once it runs:\n%s", dropIn)
	}
	if f := infra.ServerFiles[LocalRoutesScript]; f.Mode != 0o755 || !strings.Contains(f.Contents, "ip route replace to local") {
		t.Errorf("unexpected script %+v", f)
	}

	// The placeholder has the real apiVIP: the internal address is fixed.
	if got := (provider{}).PlaceholderInfra(parse(t, "")).Endpoints.APIVIP; got != "10.0.0.10" {
		t.Errorf("placeholder apiVIP %s", got)
	}
}

func TestVars(t *testing.T) {
	s := parse(t, "")
	data, _ := json.Marshal(provider{}.InfraVars(s))
	if strings.Contains(string(data), "null") {
		t.Errorf("Terraform list and map variables must not be null: %s", data)
	}
	if got := (provider{}).NodesVars(s, spec.Image{Owner: "imgs", Name: "elemental"}, nil, nil)["image"]; got != "projects/imgs/global/images/family/elemental" {
		t.Errorf("unexpected image %v", got)
	}
	if got := (provider{}).NodesVars(s, spec.Image{ID: "my-image"}, nil, nil)["image"]; got != "my-image" {
		t.Errorf("unexpected image %v", got)
	}
	if got := (provider{}).NodesVars(s, spec.Image{ID: "elemental-generic-rke2-1.37.2-gcp-x86_64"}, nil, nil)["image"]; got != "elemental-generic-rke2-1-37-2-gcp-x86-64" {
		t.Errorf("the image file's name must find the uploaded image, got %v", got)
	}
	if vars, err := (provider{}).ImageVars(s, spec.Image{ID: "x"}, nil); vars != nil || err != nil {
		t.Errorf("prebuilt images need no image step: %v %v", vars, err)
	}
	if _, err := (provider{}).ImageVars(s, spec.Image{}, &providers.Build{Platform: "linux/arm64", Hash: "abc"}); err == nil {
		t.Error("arm64 builds are not supported on gcp")
	}
}

func TestModulesEmbedded(t *testing.T) {
	for _, f := range []string{"infra/network.tf", "nodes/instances.tf", "image/build.tf", "image/build.sh.tftpl"} {
		if _, err := fs.Stat(provider{}.Modules(), f); err != nil {
			t.Errorf("%s not embedded: %v", f, err)
		}
	}
	if _, err := providers.Get("gcp"); err != nil {
		t.Fatal(err)
	}
}

func TestSpecTemplate(t *testing.T) {
	var buf bytes.Buffer
	if err := template.Must(template.New("").Funcs(template.FuncMap{"join": strings.Join}).Parse(provider{}.SpecTemplate())).Execute(&buf, map[string]any{
		"Name": "demo", "Region": "europe-west4", "Project": "my-project-1", "ImageMode": "build", "ControlPlanes": 1,
		"AllowFrom": []string{"203.0.113.0/24"},
	}); err != nil {
		t.Fatal(err)
	}
	s, err := spec.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if err := (provider{}).Validate(s); err != nil {
		t.Errorf("init's deploy.yaml must be valid: %v\n%s", err, buf.String())
	}
}

func TestImageName(t *testing.T) {
	for in, want := range map[string]string{
		"elemental-generic-rke2-manifest-1.37.2-gcp-x86_64": "elemental-generic-rke2-manifest-1-37-2-gcp-x86-64",
		"1.2":                   "elemental-1-2",
		strings.Repeat("a", 70): strings.Repeat("a", 63),
	} {
		if got := ImageName(in); got != want {
			t.Errorf("ImageName(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeGCP records the calls.
type fakeGCP struct {
	calls   []string
	exists  bool
	project string
	console []string // serial output per check
	status  string
	checks  int
}

func (f *fakeGCP) call(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeGCP) ImageExists(_ context.Context, name string) (bool, error) {
	f.call("image-exists %s", name)
	return f.exists, nil
}
func (f *fakeGCP) CreateImage(_ context.Context, i *compute.Image) error {
	var features []string
	for _, g := range i.GuestOsFeatures {
		features = append(features, g.Type)
	}
	f.call("create-image %s source=%s arch=%s features=%s", i.Name, i.RawDisk.Source, i.Architecture, strings.Join(features, ","))
	return nil
}
func (f *fakeGCP) DeleteImage(_ context.Context, name string) error {
	f.call("delete-image %s", name)
	return nil
}
func (f *fakeGCP) CreateBucket(_ context.Context, bucket, location string) error {
	f.call("create-bucket %s %s", bucket, location)
	return nil
}
func (f *fakeGCP) DeleteBucket(_ context.Context, bucket string) error {
	f.call("delete-bucket %s", bucket)
	return nil
}
func (f *fakeGCP) Upload(_ context.Context, bucket, object, path string, report func(int64)) error {
	f.call("upload %s gs://%s/%s", path, bucket, object)
	report(1)
	return nil
}
func (f *fakeGCP) DeleteObject(_ context.Context, bucket, object string) error {
	f.call("delete-object gs://%s/%s", bucket, object)
	return nil
}
func (f *fakeGCP) SerialOutput(_ context.Context, _, _ string, start int64) (string, int64, error) {
	if f.checks >= len(f.console) {
		return "", start, nil
	}
	c := f.console[f.checks]
	f.checks++
	return c, start + int64(len(c)), nil
}
func (f *fakeGCP) InstanceStatus(context.Context, string, string) (string, error) {
	return f.status, nil
}

func use(t *testing.T, f *fakeGCP) {
	t.Helper()
	orig := newAPI
	newAPI = func(_ context.Context, project, _ string) (api, error) {
		f.project = project
		return f, nil
	}
	t.Cleanup(func() { newAPI = orig })
}

func TestUploadImage(t *testing.T) {
	f := &fakeGCP{}
	use(t, f)
	path := filepath.Join(t.TempDir(), "x.tar.gz")
	if err := os.WriteFile(path, []byte("tgz"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := providers.UploadRequest{
		Path: path, Name: "elemental-generic-1.0-gcp-x86_64", Arch: "x86_64", SHA256: "abc",
		Project: "my-project-1", Region: "europe-west4", Logger: log.New(log.WithDiscardAll()),
	}
	img, err := provider{}.UploadImage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if img.ID != "projects/my-project-1/global/images/elemental-generic-1-0-gcp-x86-64" || img.Location != "my-project-1" || f.project != "my-project-1" {
		t.Errorf("unexpected upload %+v", img)
	}
	joined := strings.Join(f.calls, "\n")
	for _, want := range []string{"create-bucket elemental-upload-my-project-1-", " europe-west4", "upload " + path + " gs://",
		"create-image elemental-generic-1-0-gcp-x86-64 source=https://storage.googleapis.com/elemental-upload-",
		"features=UEFI_COMPATIBLE,GVNIC,VIRTIO_SCSI_MULTIQUEUE", "delete-bucket elemental-upload-"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}

	f = &fakeGCP{exists: true}
	use(t, f)
	if _, err := (provider{}).UploadImage(context.Background(), r); err == nil || len(f.calls) != 1 {
		t.Errorf("an existing image must be refused before anything else: %v %v", err, f.calls)
	}
}

func TestWaitForBuild(t *testing.T) {
	buildPollInterval = time.Millisecond
	s := parse(t, "image: {mode: build}\n")
	outputs := map[string]json.RawMessage{
		"build_instance": json.RawMessage(`"demo-build-abc"`), "build_zone": json.RawMessage(`"projects/p/zones/europe-west4-a"`),
		"build_id": json.RawMessage(`"abc"`),
	}
	logger := log.New(log.WithDiscardAll())

	f := &fakeGCP{status: "RUNNING", console: []string{"boot\nelemental-build: starting\n", "elemental-build: ELEMENTAL_BUILD_DONE abc\n"}}
	use(t, f)
	if err := (provider{}).WaitForBuild(context.Background(), s, outputs, logger); err != nil {
		t.Fatal(err)
	}

	f = &fakeGCP{status: "RUNNING", console: []string{"elemental-build: ELEMENTAL_BUILD_FAILED abc\n"}}
	use(t, f)
	if err := (provider{}).WaitForBuild(context.Background(), s, outputs, logger); err == nil || !strings.Contains(err.Error(), "--rebuild") {
		t.Errorf("expected a failed build: %v", err)
	}

	f = &fakeGCP{status: "TERMINATED", console: []string{"zypper: error\n"}}
	use(t, f)
	if err := (provider{}).WaitForBuild(context.Background(), s, outputs, logger); err == nil || !strings.Contains(err.Error(), "zypper: error") {
		t.Errorf("a stopped host must show its console: %v", err)
	}
}

func TestProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gcloud-personal")

	s := parse(t, "")
	s.Cloud.Profile = "personal"
	if err := (provider{}).Validate(s); err == nil || !strings.Contains(err.Error(), "gcloud auth application-default login") {
		t.Errorf("a profile without credentials must say how to log in: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "application_default_credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (provider{}).Validate(s); err != nil {
		t.Fatalf("profile with credentials rejected: %v", err)
	}
	want := []string{"GOOGLE_APPLICATION_CREDENTIALS=" + filepath.Join(dir, "application_default_credentials.json")}
	if env := (provider{}).Environment(s); !reflect.DeepEqual(env, want) {
		t.Errorf("Environment = %v, want %v", env, want)
	}

	for profile, want := range map[string]string{"~/gc": filepath.Join(home, "gc"), "/opt/gc": "/opt/gc"} {
		if got, err := ConfigDir(profile); err != nil || got != want {
			t.Errorf("ConfigDir(%q) = %q, %v; want %q", profile, got, err, want)
		}
	}
	if _, err := ConfigDir("bad name"); err == nil {
		t.Error("expected an error for an invalid name")
	}
	if env := (provider{}).Environment(parse(t, "")); len(env) != 0 {
		t.Errorf("without a profile the environment's credentials are used: %v", env)
	}
}
