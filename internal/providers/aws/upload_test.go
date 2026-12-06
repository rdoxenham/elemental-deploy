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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// fakeAWS answers like a fresh account and records the calls.
type fakeAWS struct {
	calls      []string
	existing   string // AMI with the same name
	roleExists bool
	importFail bool
	objectSize int64 // size of a staged image, 0: none
	region     string

	// Build: what the console shows and what the bucket holds, per check.
	console []string
	raw     []bool
	failed  string
	stopped bool
	checks  int
}

func (f *fakeAWS) call(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeAWS) FindImage(_ context.Context, name string) (string, []string, error) {
	f.call("describe-images %s", name)
	if f.existing == "" {
		return "", nil, nil
	}
	return f.existing, []string{"snap-old"}, nil
}
func (f *fakeAWS) AccountID(context.Context) (string, error) {
	f.call("get-caller-identity")
	return "123456789012", nil
}
func (f *fakeAWS) RoleExists(_ context.Context, name string) (bool, error) {
	f.call("get-role %s", name)
	return f.roleExists, nil
}
func (f *fakeAWS) CreateRole(_ context.Context, name, _ string) error {
	f.call("create-role %s", name)
	return nil
}
func (f *fakeAWS) PutRolePolicy(_ context.Context, role, name, _ string) error {
	f.call("put-role-policy %s %s", role, name)
	return nil
}
func (f *fakeAWS) CreateBucket(_ context.Context, bucket string) error {
	f.call("create-bucket %s", bucket)
	return nil
}
func (f *fakeAWS) DeleteBucket(_ context.Context, bucket string) error {
	f.call("delete-bucket %s", bucket)
	return nil
}
func (f *fakeAWS) ObjectSize(_ context.Context, bucket, key string) (int64, bool, error) {
	f.call("head-object %s/%s", bucket, key)
	if strings.HasSuffix(key, ".failed") {
		return 1, f.failed != "", nil
	}
	if f.raw != nil {
		ready := f.raw[min(f.checks, len(f.raw)-1)]
		f.checks++
		return 1, ready, nil
	}
	return f.objectSize, f.objectSize > 0, nil
}
func (f *fakeAWS) GetObject(_ context.Context, bucket, key string) ([]byte, error) {
	f.call("get-object %s/%s", bucket, key)
	return []byte(f.failed), nil
}
func (f *fakeAWS) Upload(_ context.Context, bucket, key, path string, report func(int64)) error {
	f.call("upload %s s3://%s/%s", path, bucket, key)
	report(1)
	return nil
}
func (f *fakeAWS) DeleteObject(_ context.Context, bucket, key string) error {
	f.call("delete-object s3://%s/%s", bucket, key)
	return nil
}
func (f *fakeAWS) ImportSnapshot(_ context.Context, role, description, format, bucket, key string) (string, error) {
	f.call("import-snapshot role=%s description=%s format=%s s3://%s/%s", role, description, format, bucket, key)
	if f.importFail {
		return "", errors.New("InvalidParameter: not authorized to perform: s3:GetObject")
	}
	return "import-snap-1", nil
}
func (f *fakeAWS) ImportStatus(context.Context, string) (string, string, string, string, error) {
	return "completed", "100", "snap-1", "", nil
}
func (f *fakeAWS) RegisterImage(_ context.Context, name, description, arch, snapshot string) (string, error) {
	f.call("register-image %s arch=%s snapshot=%s", name, arch, snapshot)
	return "ami-1", nil
}
func (f *fakeAWS) CreateTags(_ context.Context, resources []string, _ [][2]string) error {
	f.call("create-tags %s", strings.Join(resources, " "))
	return nil
}
func (f *fakeAWS) DeregisterImage(_ context.Context, id string) error {
	f.call("deregister-image %s", id)
	return nil
}
func (f *fakeAWS) DeleteSnapshot(_ context.Context, id string) error {
	f.call("delete-snapshot %s", id)
	return nil
}
func (f *fakeAWS) ConsoleOutput(context.Context, string) (string, error) {
	if len(f.console) == 0 {
		return "", nil
	}
	return f.console[min(f.checks, len(f.console)-1)], nil
}
func (f *fakeAWS) InstanceState(context.Context, string) (string, error) {
	if f.stopped {
		return "stopped", nil
	}
	return "running", nil
}

// use makes newAPI return f, for the test.
func use(t *testing.T, f *fakeAWS) {
	t.Helper()
	orig := newAPI
	newAPI = func(_ context.Context, region, _ string) (api, error) {
		f.region = region
		return f, nil
	}
	t.Cleanup(func() { newAPI = orig })
}

func request(t *testing.T, f *fakeAWS) providers.UploadRequest {
	use(t, f)
	return providers.UploadRequest{
		Path: "/images/elemental-generic-x-aws-arm64.raw", Name: "elemental-generic-x-aws-arm64", Arch: "arm64",
		Release: "oci://example.com/rke2-manifest:1.37.2", SHA256: "abc", Format: "vmdk", Region: "eu-west-2",
		Logger: log.New(log.WithDiscardAll()),
	}
}

func indexOf(t *testing.T, calls []string, part string) int {
	t.Helper()
	for i, c := range calls {
		if strings.Contains(c, part) {
			return i
		}
	}
	t.Fatalf("no call containing %q in:\n%s", part, strings.Join(calls, "\n"))
	return -1
}

func TestUploadImage(t *testing.T) {
	f := &fakeAWS{}
	dir := t.TempDir()
	r := request(t, f)
	r.Path = dir + "/elemental-generic-x-aws-arm64.raw"
	if err := os.WriteFile(r.Path, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.CreateRole = true
	img, err := provider{}.UploadImage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if img.ID != "ami-1" || img.Snapshot != "snap-1" || img.Location != "eu-west-2" || img.Provider != "aws" || f.region != "eu-west-2" {
		t.Errorf("unexpected image %+v (region %s)", img, f.region)
	}
	// The order that matters: nothing is uploaded before the checks, the temporary bucket
	// is deleted at the end.
	order := []string{"describe-images", "create-role elemental-vmimport", "put-role-policy elemental-vmimport",
		"create-bucket elemental-upload-123456789012-eu-west-2-", "upload " + r.Path,
		"import-snapshot", "register-image elemental-generic-x-aws-arm64", "create-tags ami-1 snap-1", "delete-bucket elemental-upload-"}
	last := -1
	for _, part := range order {
		i := indexOf(t, f.calls, part)
		if i <= last {
			t.Errorf("%q is out of order:\n%s", part, strings.Join(f.calls, "\n"))
		}
		last = i
	}
	if !strings.Contains(f.calls[indexOf(t, f.calls, "import-snapshot")], "format=VMDK") {
		t.Error("the import must use the image's format")
	}
	if !strings.Contains(f.calls[indexOf(t, f.calls, "register-image")], "arch=arm64 snapshot=snap-1") {
		t.Error("the AMI must be registered for the image's architecture from the imported snapshot")
	}
}

func TestUploadImageRefusals(t *testing.T) {
	f := &fakeAWS{existing: "ami-old"}
	if _, err := (provider{}).UploadImage(context.Background(), request(t, f)); err == nil || !strings.Contains(err.Error(), "exists in eu-west-2 already") {
		t.Errorf("expected a refusal for an existing AMI name, got %v", err)
	}
	if len(f.calls) != 1 {
		t.Errorf("nothing may happen after the name check: %v", f.calls)
	}

	f = &fakeAWS{}
	_, err := provider{}.UploadImage(context.Background(), request(t, f))
	if err == nil || !strings.Contains(err.Error(), "--create-role") {
		t.Errorf("expected a pointer to --create-role, got %v", err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "upload ") {
			t.Error("nothing may be uploaded without the VM Import role")
		}
	}
	for _, c := range f.calls {
		if strings.Contains(c, "create-bucket") {
			t.Error("without the VM Import role, nothing may be created")
		}
	}
}

func TestUploadImageRoles(t *testing.T) {
	// The default role exists: its policy is refreshed, it is not created again.
	f := &fakeAWS{roleExists: true}
	if _, err := (provider{}).UploadImage(context.Background(), withFile(t, request(t, f))); err != nil {
		t.Fatal(err)
	}
	indexOf(t, f.calls, "put-role-policy elemental-vmimport")
	for _, c := range f.calls {
		if strings.Contains(c, "create-role") {
			t.Error("an existing role must not be created again")
		}
	}

	// A role of the user's: used as it is, never modified.
	f = &fakeAWS{roleExists: true}
	r := withFile(t, request(t, f))
	r.RoleName = "vmimport"
	if _, err := (provider{}).UploadImage(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "put-role-policy") || strings.Contains(c, "create-role") {
			t.Errorf("a user's role must not be modified: %s", c)
		}
	}
	if !strings.Contains(f.calls[indexOf(t, f.calls, "import-snapshot")], "role=vmimport") {
		t.Error("the user's role must be used for the import")
	}
}

func TestUploadImageKeepsUploadOnFailure(t *testing.T) {
	f := &fakeAWS{roleExists: true, importFail: true}
	if _, err := (provider{}).UploadImage(context.Background(), withFile(t, request(t, f))); err == nil {
		t.Fatal("expected the import to fail")
	}
	for _, c := range f.calls {
		if strings.Contains(c, "delete-bucket") {
			t.Error("a failed import must keep the uploaded image for a retry")
		}
	}

	// The retry with --bucket reuses the uploaded image.
	f = &fakeAWS{roleExists: true, objectSize: 4}
	r := request(t, f)
	r.Bucket = "elemental-upload-123456789012-eu-west-2-abc"
	dir := t.TempDir()
	r.Path = dir + "/elemental-generic-x-aws-arm64.raw"
	if err := os.WriteFile(r.Path, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := (provider{}).UploadImage(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "upload ") || strings.Contains(c, "create-bucket") {
			t.Errorf("an uploaded image of the same size must be reused: %s", c)
		}
	}
	indexOf(t, f.calls, "delete-object s3://elemental-upload-123456789012-eu-west-2-abc/") // removed once imported
}

func TestDeleteImage(t *testing.T) {
	f := &fakeAWS{}
	err := provider{}.DeleteImage(context.Background(), request(t, f), providers.UploadedImage{ID: "ami-1", Snapshot: "snap-1", Location: "eu-west-2"})
	if err != nil {
		t.Fatal(err)
	}
	if indexOf(t, f.calls, "deregister-image ami-1") > indexOf(t, f.calls, "delete-snapshot snap-1") {
		t.Error("the AMI must be deregistered before its snapshot is deleted")
	}
}

func TestImportStatus(t *testing.T) {
	for want, fields := range map[string][3]string{
		"active":                            {"active", "None", "None"},
		"active 19%":                        {"active", "19", "None"},
		"active 19% downloading/converting": {"active", "19", "downloading/converting"},
		"pending":                           {"pending", "", ""},
	} {
		if got := importStatus(fields[0], fields[1], fields[2]); got != want {
			t.Errorf("importStatus(%v) = %q, want %q", fields, got, want)
		}
	}
}

// withFile gives the request a real image file (for the upload's size).
func withFile(t *testing.T, r providers.UploadRequest) providers.UploadRequest {
	t.Helper()
	r.Path = t.TempDir() + "/elemental-generic-x-aws-arm64.raw"
	if err := os.WriteFile(r.Path, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	return r
}

func buildOutputs() map[string]json.RawMessage {
	return map[string]json.RawMessage{
		"build_bucket": json.RawMessage(`"demo-build-1"`), "raw_key": json.RawMessage(`"images/demo-abc.raw"`),
		"build_instance": json.RawMessage(`"i-1"`), "build_id": json.RawMessage(`"abc"`),
	}
}

func TestWaitForBuild(t *testing.T) {
	buildPollInterval = time.Millisecond
	s, _ := spec.Parse([]byte("cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-2}\ncontrolPlane: {count: 1, instanceType: m7i.xlarge}\nimage: {mode: build}\n"))
	var out strings.Builder
	logger := log.New(log.WithDiscardAll())
	logger.SetOutput(&out)

	f := &fakeAWS{
		console: []string{"boot\nelemental-build: build starting\n", "boot\nelemental-build: build starting\nelemental-build: uploading\n"},
		raw:     []bool{false, true},
	}
	use(t, f)
	if err := (provider{}).WaitForBuild(context.Background(), s, buildOutputs(), logger); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "build: build starting") != 1 || !strings.Contains(out.String(), "build: uploading") {
		t.Errorf("each build line must be printed once:\n%s", out.String())
	}

	f = &fakeAWS{raw: []bool{false}, failed: "tar: command not found"}
	use(t, f)
	err := provider{}.WaitForBuild(context.Background(), s, buildOutputs(), logger)
	if err == nil || !strings.Contains(err.Error(), "tar: command not found") || !strings.Contains(err.Error(), "--rebuild") {
		t.Errorf("a failed build must show its log tail and how to rebuild: %v", err)
	}

	f = &fakeAWS{raw: []bool{false}, stopped: true, console: []string{"kernel panic"}}
	use(t, f)
	if err := (provider{}).WaitForBuild(context.Background(), s, buildOutputs(), logger); err == nil || !strings.Contains(err.Error(), "kernel panic") {
		t.Errorf("a stopped host must show its console: %v", err)
	}
}

func TestFindUploadedImage(t *testing.T) {
	f := &fakeAWS{existing: "ami-old"}
	img, found, err := provider{}.FindUploadedImage(context.Background(), request(t, f))
	if err != nil || !found || img.ID != "ami-old" || img.Snapshot != "snap-old" || img.Location != "eu-west-2" {
		t.Errorf("unexpected %+v %v %v", img, found, err)
	}
	f = &fakeAWS{}
	if _, found, err := (provider{}).FindUploadedImage(context.Background(), request(t, f)); found || err != nil {
		t.Errorf("expected nothing found: %v %v", found, err)
	}
}
