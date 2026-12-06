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

package oci

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/coreos/ignition/v2/config/v3_5"
	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

const base = "cluster: {name: demo}\ncloud: {provider: oci, region: eu-frankfurt-1, compartment: ocid1.compartment.oc1..aaaa}\ncontrolPlane: {count: 3, instanceType: 'VM.Standard.E5.Flex:4x32'}\n"

func parse(t *testing.T, extra string) *spec.Spec {
	t.Helper()
	s, err := spec.Parse([]byte(base + extra))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseShape(t *testing.T) {
	if s, err := ParseShape("VM.Standard.E5.Flex:4x32"); err != nil || s != (Shape{Name: "VM.Standard.E5.Flex", OCPUs: 4, MemoryGB: 32}) {
		t.Errorf("unexpected %+v %v", s, err)
	}
	if s, err := ParseShape("VM.GPU.A10.1"); err != nil || s != (Shape{Name: "VM.GPU.A10.1"}) {
		t.Errorf("unexpected %+v %v", s, err)
	}
	for _, bad := range []string{"VM.Standard.E5.Flex", "VM.GPU.A10.1:2x16", "m7i.xlarge:"} {
		if _, err := ParseShape(bad); err == nil {
			t.Errorf("%s: expected an error", bad)
		}
	}
	if Arch("VM.Standard.A1.Flex:4x24") != "arm64" || Arch("VM.GPU.A10.1") != "x86_64" {
		t.Error("Ampere shapes are arm64, others x86_64 (A10 is a GPU, not an Ampere CPU)")
	}
}

func TestValidate(t *testing.T) {
	if err := (provider{}).Validate(parse(t, "")); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	for name, extra := range map[string]string{
		"small disk": "pools: [{name: w, count: 1, instanceType: 'VM.Standard.E5.Flex:2x16', diskSizeGB: 40}]\n",
		"mixed arch": "pools: [{name: arm, count: 1, instanceType: 'VM.Standard.A1.Flex:4x24'}]\n",
		"image id":   "image: {id: ami-123}\n",
		"owner":      "image: {owner: x, name: y}\n",
		"zone":       "",
	} {
		s := parse(t, extra)
		if name == "zone" {
			s.Cloud.Zones = []string{"eu-frankfurt-1a"}
		}
		if err := (provider{}).Validate(s); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestEncodeUserData(t *testing.T) {
	encoded, size, err := provider{}.EncodeUserData([]byte(strings.Repeat(`{"ignition":{"version":"3.5.0"}}`, 100)))
	if err != nil || size != len(encoded) {
		t.Fatal(err, size)
	}
	userData, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, report, err := v3_5.Parse(userData); err != nil || report.IsFatal() || cfg.Ignition.Config.Replace.Source == nil {
		t.Fatalf("Ignition must read the user data as a config with a replace source: %v %s", err, report)
	}
	random := make([]byte, userDataLimit)
	_, _ = rand.Read(random)
	if _, _, err := (provider{}).EncodeUserData(random); err == nil {
		t.Error("expected the limit to be enforced on the base64 size")
	}
}

func TestInfra(t *testing.T) {
	infra, err := provider{}.Infra(map[string]json.RawMessage{
		"api_vip":            json.RawMessage(`"198.51.100.130"`),
		"control_plane_arch": json.RawMessage(`"arm64"`),
	})
	if err != nil {
		t.Fatal(err)
	}
	ep := infra.Endpoints
	if infra.Platform != "linux/arm64" || ep.APIVIP != "198.51.100.130" || ep.PublicAPIHost != "198.51.100.130.sslip.io" ||
		ep.ServiceHost("rancher") != "rancher-198.51.100.130.sslip.io" || len(infra.ServerFiles) != 0 {
		t.Errorf("unexpected infra %+v", infra)
	}
	if _, err := (provider{}).Infra(map[string]json.RawMessage{}); err == nil {
		t.Error("expected an error for missing outputs")
	}
}

func TestVars(t *testing.T) {
	s := parse(t, "pools: [{name: gpu, count: 1, instanceType: VM.GPU.A10.1}]\n")
	data, _ := json.Marshal(provider{}.InfraVars(s))
	if strings.Contains(strings.ReplaceAll(string(data), `"profile":null`, ""), "null") {
		t.Errorf("Terraform list and map variables must not be null: %s", data)
	}
	nodes, _ := json.Marshal(provider{}.NodesVars(s, spec.Image{ID: "ocid1.image.oc1..x"}, map[string]string{}, nil)["nodes"])
	if !strings.Contains(string(nodes), `"shape":{"name":"VM.Standard.E5.Flex","ocpus":4,"memory_gb":32}`) ||
		!strings.Contains(string(nodes), `"shape":{"name":"VM.GPU.A10.1","ocpus":0,"memory_gb":0}`) {
		t.Errorf("unexpected nodes %s", nodes)
	}
	s.Cloud.Profile = "frankfurt"
	if got := (provider{}).InfraVars(s)["profile"]; got != "frankfurt" {
		t.Errorf("Terraform gets the profile as a variable, got %v", got)
	}
}

func TestModulesEmbedded(t *testing.T) {
	for _, f := range []string{"infra/network.tf", "nodes/instances.tf", "image/build.tf", "image/build.sh.tftpl", "image/cloud-init.yaml.tftpl"} {
		if _, err := fs.Stat(provider{}.Modules(), f); err != nil {
			t.Errorf("%s not embedded: %v", f, err)
		}
	}
	if _, err := providers.Get("oci"); err != nil {
		t.Fatal(err)
	}
}

func TestSpecTemplate(t *testing.T) {
	var buf bytes.Buffer
	if err := template.Must(template.New("").Funcs(template.FuncMap{"join": strings.Join}).Parse(provider{}.SpecTemplate())).Execute(&buf, map[string]any{
		"Name": "demo", "Region": "eu-frankfurt-1", "Compartment": "ocid1.compartment.oc1..aaaa", "ImageMode": "build",
		"ControlPlanes": 1, "AllowFrom": []string{},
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

func TestAuthMethod(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte(`[DEFAULT]
user=ocid1.user.oc1..a
fingerprint=aa:bb
key_file=~/.oci/key.pem
tenancy=ocid1.tenancy.oc1..t
region=eu-frankfurt-1

[sso]
fingerprint=cc:dd
key_file=~/.oci/sessions/sso/oci_api_key.pem
tenancy=ocid1.tenancy.oc1..t
region=eu-frankfurt-1
security_token_file=~/.oci/sessions/sso/token
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OCI_CLI_CONFIG_FILE", config)
	if AuthMethod("") != AuthAPIKey || AuthMethod("sso") != AuthSecurityToken || AuthMethod("missing") != AuthAPIKey {
		t.Error("a profile with security_token_file is a session token profile, others API keys")
	}

	s := parse(t, "")
	s.Cloud.Profile = "sso"
	vars := provider{}.InfraVars(s)
	if vars["auth"] != AuthSecurityToken || vars["profile"] != "sso" {
		t.Errorf("Terraform must get the profile and its auth method: %v", vars)
	}
	s.Cloud.Profile = ""
	if vars := (provider{}).InfraVars(s); vars["auth"] != AuthAPIKey || vars["profile"] != DefaultProfile {
		t.Errorf("unexpected default auth %v", vars)
	}
}

// fakeOCI records the calls.
type fakeOCI struct {
	calls    []string
	existing *existingImage
	schema   bool
	region   string
}

func (f *fakeOCI) call(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeOCI) FindImage(_ context.Context, compartment, name string) (*existingImage, error) {
	f.call("find-image %s %s", compartment, name)
	return f.existing, nil
}
func (f *fakeOCI) Namespace(context.Context) (string, error) { return "ns", nil }
func (f *fakeOCI) CreateBucket(_ context.Context, _, namespace, bucket string) error {
	f.call("create-bucket %s/%s", namespace, bucket)
	return nil
}
func (f *fakeOCI) EmptyBucket(_ context.Context, namespace, bucket string) error {
	f.call("empty-bucket %s/%s", namespace, bucket)
	return nil
}
func (f *fakeOCI) DeleteBucket(_ context.Context, namespace, bucket string) error {
	f.call("delete-bucket %s/%s", namespace, bucket)
	return nil
}
func (f *fakeOCI) Upload(_ context.Context, namespace, bucket, object, path string, report func(int64)) error {
	f.call("upload %s %s/%s/%s", path, namespace, bucket, object)
	report(1)
	return nil
}
func (f *fakeOCI) DeleteObject(_ context.Context, namespace, bucket, object string) error {
	f.call("delete-object %s/%s/%s", namespace, bucket, object)
	return nil
}
func (f *fakeOCI) ImportImage(_ context.Context, _, namespace, bucket, object, name string, tags map[string]string) (string, error) {
	f.call("import %s/%s/%s as %s sha256=%s", namespace, bucket, object, name, tags["elemental-sha256"])
	return "ocid1.image.oc1..new", nil
}
func (f *fakeOCI) ImageState(context.Context, string) (string, error) { return "AVAILABLE", nil }
func (f *fakeOCI) HasCapabilitySchema(_ context.Context, _, image string) (bool, error) {
	f.call("has-schema %s", image)
	return f.schema, nil
}
func (f *fakeOCI) SetUEFI(_ context.Context, _, image, _ string) error {
	f.call("set-uefi %s", image)
	return nil
}
func (f *fakeOCI) AddShapeCompatibility(_ context.Context, image, shape string) error {
	f.call("add-shape %s %s", image, shape)
	return nil
}
func (f *fakeOCI) DeleteImage(_ context.Context, id string) error {
	f.call("delete-image %s", id)
	return nil
}

func use(t *testing.T, f *fakeOCI) {
	t.Helper()
	orig := newAPI
	newAPI = func(_ context.Context, region, _ string) (api, error) {
		f.region = region
		return f, nil
	}
	t.Cleanup(func() { newAPI = orig })
}

func uploadRequest(t *testing.T) providers.UploadRequest {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.qcow2")
	if err := os.WriteFile(path, []byte("qcow"), 0o644); err != nil {
		t.Fatal(err)
	}
	return providers.UploadRequest{
		Path: path, Name: "elemental-generic-1.0-oci-x86_64", Arch: "x86_64", SHA256: "abc",
		Region: "eu-frankfurt-1", Compartment: "ocid1.compartment.oc1..aaaa", Logger: log.New(log.WithDiscardAll()),
	}
}

func TestUploadImage(t *testing.T) {
	importPollInterval = time.Millisecond
	f := &fakeOCI{}
	use(t, f)
	r := uploadRequest(t)
	img, err := provider{}.UploadImage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if img.ID != "ocid1.image.oc1..new" || img.Location != "eu-frankfurt-1" || f.region != "eu-frankfurt-1" {
		t.Errorf("unexpected upload %+v", img)
	}
	joined := strings.Join(f.calls, "\n")
	for _, want := range []string{"create-bucket ns/elemental-upload-", "upload " + r.Path + " ns/elemental-upload-",
		"import ns/elemental-upload-", "sha256=abc", "set-uefi ocid1.image.oc1..new", "delete-bucket ns/elemental-upload-"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "add-shape") {
		t.Error("x86_64 images need no shape compatibility entries")
	}
}

func TestUploadImageFinishesAnEarlierImport(t *testing.T) {
	f := &fakeOCI{existing: &existingImage{ID: "ocid1.image.oc1..old", State: "AVAILABLE", SHA256: "abc"}}
	use(t, f)
	img, err := provider{}.UploadImage(context.Background(), uploadRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(f.calls, "\n")
	if img.ID != "ocid1.image.oc1..old" || strings.Contains(joined, "upload ") || !strings.Contains(joined, "set-uefi ocid1.image.oc1..old") {
		t.Errorf("an imported image of the same file must be finished, not uploaded again: %+v\n%s", img, joined)
	}

	// Already finished: nothing to change.
	f = &fakeOCI{existing: &existingImage{ID: "ocid1.image.oc1..old", State: "AVAILABLE", SHA256: "abc"}, schema: true}
	use(t, f)
	if _, err := (provider{}).UploadImage(context.Background(), uploadRequest(t)); err != nil || strings.Contains(strings.Join(f.calls, "\n"), "set-uefi") {
		t.Errorf("a finished image must be left as it is: %v %v", err, f.calls)
	}

	// Another file under the same name is refused.
	f = &fakeOCI{existing: &existingImage{ID: "ocid1.image.oc1..old", State: "AVAILABLE", SHA256: "other"}}
	use(t, f)
	if _, err := (provider{}).UploadImage(context.Background(), uploadRequest(t)); err == nil {
		t.Error("expected an error for another image of the same name")
	}
}

func TestUploadImageNeedsACompartmentOCID(t *testing.T) {
	f := &fakeOCI{}
	use(t, f)
	r := uploadRequest(t)
	r.Compartment = "ocid1.image.oc1.uk-london-1.aaaa"
	if _, err := (provider{}).UploadImage(context.Background(), r); err == nil || !strings.Contains(err.Error(), "compartment OCID") || len(f.calls) > 0 {
		t.Errorf("expected a compartment OCID error before any call, got %v %v", err, f.calls)
	}
}

func TestWaitForBuild(t *testing.T) {
	buildPollInterval = time.Millisecond
	var checks int
	result := "done abc"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/log":
			_, _ = io.WriteString(w, "build starting\nuploading\n")
		case "/result":
			if checks++; checks < 2 {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, result)
		}
	}))
	defer srv.Close()
	outputs := map[string]json.RawMessage{
		"result_url": json.RawMessage(`"` + srv.URL + `/result"`), "log_url": json.RawMessage(`"` + srv.URL + `/log"`),
		"build_id": json.RawMessage(`"abc"`),
	}
	var out strings.Builder
	logger := log.New(log.WithDiscardAll())
	logger.SetOutput(&out)
	if err := (provider{}).WaitForBuild(context.Background(), parse(t, ""), outputs, logger); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "build: build starting") != 1 || strings.Contains(out.String(), srv.URL) {
		t.Errorf("the log must be printed once, the URLs never:\n%s", out.String())
	}

	checks, result = 5, "failed abc"
	if err := (provider{}).WaitForBuild(context.Background(), parse(t, ""), outputs, logger); err == nil || !strings.Contains(err.Error(), "--rebuild") {
		t.Errorf("expected a failed build: %v", err)
	}
}

func TestBeforeImageDestroy(t *testing.T) {
	f := &fakeOCI{}
	use(t, f)
	outputs := map[string]json.RawMessage{"namespace": json.RawMessage(`"ns"`), "bucket": json.RawMessage(`"demo-build"`)}
	if err := (provider{}).BeforeImageDestroy(context.Background(), parse(t, ""), outputs, log.New(log.WithDiscardAll())); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.calls, "\n") != "empty-bucket ns/demo-build" {
		t.Errorf("the build bucket must be emptied: %v", f.calls)
	}
	if err := (provider{}).BeforeImageDestroy(context.Background(), parse(t, ""), map[string]json.RawMessage{}, log.New(log.WithDiscardAll())); err != nil {
		t.Errorf("an image root without a bucket needs nothing: %v", err)
	}
}

func TestKeepSession(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("[DEFAULT]\nuser=ocid1.user.oc1..a\n\n[sso]\nsecurity_token_file=/t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OCI_CLI_CONFIG_FILE", config)
	var refreshed []string
	expiry := time.Now().Add(30 * time.Minute)
	defer func(e func(string) (time.Time, error), r func(context.Context, string, string) error) {
		tokenExpiry, refreshToken = e, r
	}(tokenExpiry, refreshToken)
	tokenExpiry = func(string) (time.Time, error) { return expiry, nil }
	refreshToken = func(_ context.Context, profile, region string) error {
		refreshed = append(refreshed, profile+" "+region)
		return nil
	}
	logger := log.New(log.WithDiscardAll())

	s := parse(t, "")
	stop, err := provider{}.KeepSession(context.Background(), s, logger)
	if err != nil || len(refreshed) != 0 {
		t.Fatalf("API key profiles need nothing: %v %v", err, refreshed)
	}
	stop()

	s.Cloud.Profile = "sso"
	stop, err = provider{}.KeepSession(context.Background(), s, logger)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if len(refreshed) != 1 || refreshed[0] != "sso eu-frankfurt-1" {
		t.Errorf("expected one refresh for the run, got %v", refreshed)
	}

	expiry = time.Now().Add(-time.Minute)
	if _, err := (provider{}).KeepSession(context.Background(), s, logger); err == nil || !strings.Contains(err.Error(), "oci session authenticate --profile-name sso") {
		t.Errorf("an expired session must fail with how to log in: %v", err)
	}
}

func TestJWTExpiry(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1800000000,"sub":"x"}`))
	if got, err := jwtExpiry("h." + payload + ".sig"); err != nil || got.Unix() != 1800000000 {
		t.Errorf("jwtExpiry = %v, %v", got, err)
	}
	if _, err := jwtExpiry("not-a-token"); err == nil {
		t.Error("expected an error")
	}
}
