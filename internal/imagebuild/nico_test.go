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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suse/elemental/v3/pkg/log"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers/nico"
)

const configURL = "http://10.0.0.5:8080/api/v0/cloud-init/tenant/user-data"

func TestConfigFilesNico(t *testing.T) {
	files, err := ConfigFiles(Options{
		Provider: nico.Image, Catalog: catalog("oci://example.com/rke2-manifest:1.37.2"), Arch: "arm64",
		Install:    "kernelCmdLine: console=ttyS0\n",
		KernelArgs: []string{"rd.neednet=1", "ip=dhcp", "ignition.config.url=" + configURL},
		ISODevice:  "/dev/nvme0n1", NetbootURL: "http://10.0.0.1:8080/elemental.iso",
	})
	if err != nil {
		t.Fatal(err)
	}
	var install struct {
		KernelCmdLine string            `yaml:"kernelCmdLine"`
		ISO           map[string]string `yaml:"iso"`
	}
	if err := yaml.Unmarshal([]byte(files[configdir.InstallPath]), &install); err != nil {
		t.Fatal(err)
	}
	if want := "console=ttyS0 ignition.platform.id=metal rd.neednet=1 ip=dhcp ignition.config.url=" + configURL; install.KernelCmdLine != want {
		t.Errorf("kernelCmdLine = %q, want %q", install.KernelCmdLine, want)
	}
	if install.ISO["device"] != "/dev/nvme0n1" || install.ISO["netbootURL"] != "http://10.0.0.1:8080/elemental.iso" {
		t.Errorf("unexpected iso settings %v", install.ISO)
	}
}

func TestConfigFilesNicoErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		o       Options
		message string
	}{
		"no device":       {Options{Provider: nico.Image}, "install device is required"},
		"bad netboot url": {Options{Provider: nico.Image, ISODevice: "/dev/sda", NetbootURL: "tftp://x/e.iso"}, "http(s) URL"},
		"spaced arg":      {Options{Provider: nico.Image, ISODevice: "/dev/sda", KernelArgs: []string{"a b"}}, "without spaces"},
		"device not iso":  {Options{Provider: provider(t, "aws"), ISODevice: "/dev/sda"}, "only used for installer ISOs"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.o.Arch = "amd64"
			tc.o.Catalog = catalog("oci://example.com/rke2-manifest:1.37.2")
			_, err := ConfigFiles(tc.o)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected %q, got %v", tc.message, err)
			}
		})
	}
}

func TestBuildNicoNetboot(t *testing.T) {
	out := t.TempDir()
	// Stands in for podman: customize writes the ISO and its netboot directory, as
	// elemental3 customize --type iso does with iso.netbootURL.
	run := func(_ context.Context, _ string, a ...string) error {
		var dir string
		for i, arg := range a {
			if arg == "-v" {
				dir = strings.TrimSuffix(a[i+1], ":/config")
			}
		}
		nb := filepath.Join(dir, "image-2026-12-07T12-00-00-netboot", "boot")
		if err := os.MkdirAll(filepath.Join(nb, "grub2"), 0o755); err != nil {
			return err
		}
		for name, data := range map[string]string{
			"vmlinuz": "kernel", "initrd": "initrd",
			"grub2/grub.cfg": "menuentry \"Elemental (Netboot Installer)\" {\n" +
				"    linux /boot/vmlinuz root=live:http://10.0.0.1:8080/elemental.iso rd.live.overlay.overlayfs=1 rd.neednet=1 console=ttyS0\n" +
				"    initrd /boot/initrd\n}\n",
		} {
			if err := os.WriteFile(filepath.Join(nb, name), []byte(data), 0o644); err != nil {
				return err
			}
		}
		return os.WriteFile(filepath.Join(dir, "image-2026-12-07T12-00-00.iso"), []byte("iso"), 0o644)
	}
	res, err := Build(context.Background(), Options{
		Provider: nico.Image, Catalog: catalog("oci://example.com/rke2-manifest:1.37.2"), Arch: "amd64",
		ISODevice: "/dev/vda", NetbootURL: "http://10.0.0.1:8080/elemental.iso",
		KernelArgs: []string{"ignition.config.url=" + configURL},
		OutputDir:  out, Run: run, Logger: log.New(log.WithDiscardAll()),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != filepath.Join(out, "elemental-generic-rke2-manifest-1.37.2-nico-x86_64.iso") {
		t.Errorf("unexpected path %s", res.Path)
	}
	var md Metadata
	data, _ := os.ReadFile(res.MetadataPath)
	if err := json.Unmarshal(data, &md); err != nil {
		t.Fatal(err)
	}
	want := Netboot{
		Dir:     "elemental-generic-rke2-manifest-1.37.2-nico-x86_64-netboot",
		Kernel:  "elemental-generic-rke2-manifest-1.37.2-nico-x86_64-netboot/boot/vmlinuz",
		Initrd:  "elemental-generic-rke2-manifest-1.37.2-nico-x86_64-netboot/boot/initrd",
		Cmdline: "root=live:http://10.0.0.1:8080/elemental.iso rd.live.overlay.overlayfs=1 rd.neednet=1 console=ttyS0",
		URL:     "http://10.0.0.1:8080/elemental.iso",
	}
	if md.Netboot == nil || *md.Netboot != want {
		t.Errorf("netboot = %+v, want %+v", md.Netboot, want)
	}
	if md.PlatformID != "metal" || md.Format != "iso" || len(md.KernelArgs) != 1 {
		t.Errorf("unexpected metadata %+v", md)
	}
	if _, err := os.Stat(filepath.Join(out, want.Kernel)); err != nil {
		t.Errorf("the netboot directory must be in the output directory: %v", err)
	}
}
