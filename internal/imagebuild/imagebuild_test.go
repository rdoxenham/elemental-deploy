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

package imagebuild

import (
	"archive/tar"
	stdgzip "compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	_ "github.com/suse/elemental-deploy/internal/providers/aws"
	_ "github.com/suse/elemental-deploy/internal/providers/libvirt"
	"github.com/suse/elemental-deploy/internal/release"
)

func catalog(uri string) *release.Catalog {
	return &release.Catalog{
		URI:        uri,
		Kubernetes: "v1.37.2+rke2r1",
		Charts: []release.Chart{
			{Name: "elemental-lifecycle-manager", Version: "0.2.0"},
			{Name: "rancher", Version: "2.16.0"},
		},
		Extensions: []release.Extension{{Name: "longhorn"}},
	}
}

func provider(t *testing.T, name string) providers.Provider {
	t.Helper()
	p, err := providers.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultName(t *testing.T) {
	for uri, want := range map[string]string{
		"oci://registry.suse.com/elemental/rke2/rke2-manifest:1.37.2": "elemental-generic-rke2-manifest-1.37.2-aws-x86_64",
		"file:///home/me/manifests/rancher-rke2-1.37.2.yaml":          "elemental-generic-rancher-rke2-1.37.2-aws-x86_64",
	} {
		if got := DefaultName(uri, "aws", "amd64"); got != want {
			t.Errorf("DefaultName(%s) = %s, want %s", uri, got, want)
		}
	}
}

func TestConfigFiles(t *testing.T) {
	files, err := ConfigFiles(Options{
		Provider: provider(t, "aws"), Catalog: catalog("oci://example.com/rke2-manifest:1.37.2"),
		Extensions: []string{"longhorn"}, Arch: "amd64",
		Install: "kernelCmdLine: console=ttyS0 hugepages=16\ncryptoPolicy: fips\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	sel, err := release.ParseSelection([]byte(files[configdir.ReleasePath]))
	if err != nil {
		t.Fatal(err)
	}
	if !sel.Kubernetes || strings.Join(sel.Extensions, ",") != "longhorn" || strings.Join(sel.Charts, ",") != "elemental-lifecycle-manager" {
		t.Errorf("the image holds Kubernetes, the extensions and the required lifecycle manager only: %+v", sel)
	}
	install := files[configdir.InstallPath]
	for _, want := range []string{"ignition.platform.id=aws", "hugepages=16", "cryptoPolicy: fips", "diskSize: 8G"} {
		if !strings.Contains(install, want) {
			t.Errorf("install.yaml lacks %q:\n%s", want, install)
		}
	}
	for path := range files {
		if strings.HasPrefix(path, "kubernetes/") {
			t.Errorf("no cluster configuration in a generic image: %s", path)
		}
	}
}

func TestConfigFilesLocalManifest(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "rancher-rke2-1.37.2.yaml")
	if err := os.WriteFile(manifest, []byte("metadata: {name: test}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := ConfigFiles(Options{Provider: provider(t, "libvirt"), Catalog: catalog("file://" + manifest), Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if files["rancher-rke2-1.37.2.yaml"] == "" || !strings.Contains(files[configdir.ReleasePath], "manifestURI: file://./rancher-rke2-1.37.2.yaml") {
		t.Errorf("a file:// manifest must be copied into the configuration directory: %v", files[configdir.ReleasePath])
	}
	if !strings.Contains(files[configdir.InstallPath], "ignition.platform.id=qemu") || !strings.Contains(files[configdir.InstallPath], "diskSize: 40G") {
		t.Errorf("unexpected install.yaml:\n%s", files[configdir.InstallPath])
	}
}

func TestConfigFilesErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		o       Options
		message string
	}{
		"chart":    {Options{Extensions: []string{"rancher"}, Arch: "amd64"}, "installed from the cluster configuration"},
		"unknown":  {Options{Extensions: []string{"nvidia"}, Arch: "amd64"}, "not in the release"},
		"bad arch": {Options{Arch: "s390x"}, "unsupported architecture"},
		"other id": {Options{Arch: "amd64", Install: "kernelCmdLine: ignition.platform.id=qemu\n"}, "must use ignition.platform.id=aws"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.o.Provider = provider(t, "aws")
			tc.o.Catalog = catalog("oci://example.com/rke2-manifest:1.37.2")
			_, err := ConfigFiles(tc.o)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected %q, got %v", tc.message, err)
			}
		})
	}
}

func TestBuild(t *testing.T) {
	out := t.TempDir()
	var calls []string
	// Stands in for podman: customize writes image-<time>.raw into the mounted directory,
	// qemu-img convert writes its last argument.
	run := func(_ context.Context, name string, a ...string) error {
		calls = append(calls, strings.Join(append([]string{name}, a...), " "))
		var dir string
		for i, arg := range a {
			if arg == "-v" {
				dir = strings.TrimSuffix(a[i+1], ":/config")
			}
		}
		if dir == "" {
			t.Fatal("no -v argument")
		}
		if slices.Contains(a, "qemu-img") {
			if _, err := os.Stat(filepath.Join(dir, "image-2026-12-05T12-00-00.raw")); err != nil {
				t.Errorf("the conversion reads the raw image: %v", err)
			}
			return os.WriteFile(filepath.Join(dir, strings.TrimPrefix(a[len(a)-1], "/config/")), []byte("vmdk"), 0o644)
		}
		if _, err := os.Stat(filepath.Join(dir, configdir.InstallPath)); err != nil {
			t.Errorf("install.yaml must be in the mounted directory: %v", err)
		}
		return os.WriteFile(filepath.Join(dir, "image-2026-12-05T12-00-00.raw"), []byte("disk"), 0o644)
	}
	res, err := Build(context.Background(), Options{
		Provider: provider(t, "aws"), Catalog: catalog("oci://example.com/rke2-manifest:1.37.2"),
		Arch: "arm64", OutputDir: out, ElementalImage: "registry.example.com/elemental:3.1",
		Run: run, Logger: log.New(log.WithDiscardAll()),
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(calls) != 2 {
		t.Fatalf("expected customize, then the conversion: %v", calls)
	}
	for i, want := range []string{
		"registry.example.com/elemental:3.1 customize --type raw --platform linux/arm64",
		"--entrypoint qemu-img registry.example.com/elemental:3.1 convert -f raw -O vmdk -o subformat=streamOptimized /config/image-2026-12-05T12-00-00.raw /config/elemental-generic-rke2-manifest-1.37.2-aws-arm64.vmdk",
	} {
		if !strings.Contains(calls[i], "podman run --rm --security-opt label=disable -v ") || !strings.Contains(calls[i], want) {
			t.Errorf("call %d %q lacks %q", i, calls[i], want)
		}
	}
	if res.Path != filepath.Join(out, "elemental-generic-rke2-manifest-1.37.2-aws-arm64.vmdk") {
		t.Errorf("unexpected path %s", res.Path)
	}
	sum := sha256.Sum256([]byte("vmdk"))
	var md Metadata
	data, _ := os.ReadFile(res.MetadataPath)
	if err := json.Unmarshal(data, &md); err != nil {
		t.Fatal(err)
	}
	if md.SHA256 != hex.EncodeToString(sum[:]) || md.Arch != "arm64" || md.PlatformID != "aws" || md.Format != "vmdk" || md.SizeBytes != 4 {
		t.Errorf("unexpected metadata %+v", md)
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 2 {
		t.Errorf("only the image and its metadata must remain: %v", entries)
	}

	// An existing image is never overwritten.
	if _, err := Build(context.Background(), Options{
		Provider: provider(t, "aws"), Catalog: catalog("oci://example.com/rke2-manifest:1.37.2"),
		Arch: "arm64", OutputDir: out, Run: run, Logger: log.New(log.WithDiscardAll()),
	}); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Errorf("expected an error for an existing image, got %v", err)
	}
}

func TestMetadataRoundTrip(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "img.raw")
	if err := os.WriteFile(image, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("disk"))
	md := &Metadata{Name: "img", File: "img.raw", SHA256: hex.EncodeToString(sum[:])}
	if err := WriteMetadata(image, md); err != nil {
		t.Fatal(err)
	}
	if MetadataPath(image) != filepath.Join(dir, "img.json") || MetadataPath(filepath.Join(dir, "img.json")) != filepath.Join(dir, "img.json") {
		t.Error("the metadata sits next to the image as <name>.json")
	}
	read, err := ReadMetadata(image)
	if err != nil || read.SHA256 != md.SHA256 {
		t.Fatalf("ReadMetadata = %+v, %v", read, err)
	}
	if err := VerifyChecksum(image, read); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(image, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyChecksum(image, read); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("a changed image must be refused, got %v", err)
	}
}

func TestWorkBaseResolvesSymlinks(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got, err := workBase(link)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(real)
	// On macOS a directory outside podman machine's shares goes to the cache instead.
	if got != want && !strings.Contains(got, "elemental-deploy") {
		t.Errorf("workBase(%s) = %s, want %s", link, got, want)
	}
}

func TestMoveFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(src, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := moveFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "disk" {
		t.Error("moved file content differs")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("the source must be gone")
	}
}

func TestTarGz(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "image.raw")
	if err := os.WriteFile(src, []byte("raw image"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "image.tar.gz")
	if err := tarGz(src, dst, "disk.raw"); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := stdgzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	h, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(tr)
	if h.Name != "disk.raw" || h.Format != tar.FormatGNU || string(data) != "raw image" {
		t.Errorf("unexpected entry %s (%v): %q", h.Name, h.Format, data)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Errorf("expected disk.raw only: %v", err)
	}
	if err := tarGz(src, dst, "disk.raw"); err == nil {
		t.Error("an existing archive must not be overwritten")
	}
}

func TestMetadataPath(t *testing.T) {
	for in, want := range map[string]string{
		"/i/elemental-generic-rke2-1.37.2-gcp-x86_64.tar.gz": "/i/elemental-generic-rke2-1.37.2-gcp-x86_64.json",
		"/i/elemental-generic-rke2-1.37.2-aws-x86_64.vmdk":   "/i/elemental-generic-rke2-1.37.2-aws-x86_64.json",
		"/i/elemental-generic-rke2-1.37.2-oci-x86_64.qcow2":  "/i/elemental-generic-rke2-1.37.2-oci-x86_64.json",
		"/i/elemental-generic-rke2-1.37.2-oci-x86_64.json":   "/i/elemental-generic-rke2-1.37.2-oci-x86_64.json",
	} {
		if got := MetadataPath(in); got != want {
			t.Errorf("MetadataPath(%q) = %q, want %q", in, got, want)
		}
	}
}
