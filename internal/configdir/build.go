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
	"fmt"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// BuildInstall returns the install.yaml of an image built for the cluster. The kernel
// command line must carry the platform's Ignition ID, so that nodes read their role and
// hostname from the platform at boot. The user's install.yaml is kept otherwise.
func BuildInstall(files map[string]string, platformID string, diskSizeGB int) (string, error) {
	install, err := yamlMap(files, InstallPath)
	if err != nil {
		return "", err
	}
	install["schema"] = "v0"
	if _, ok := install["bootloader"]; !ok {
		install["bootloader"] = "grub"
	}

	want := "ignition.platform.id=" + platformID
	cmdline, _ := install["kernelCmdLine"].(string)
	switch {
	case cmdline == "":
		cmdline = "console=ttyS0 " + want
	case strings.Contains(cmdline, "ignition.platform.id="):
		if !strings.Contains(" "+cmdline+" ", " "+want+" ") {
			return "", fmt.Errorf("%s: kernelCmdLine must use %s for this provider", InstallPath, want)
		}
	default:
		cmdline += " " + want
	}
	install["kernelCmdLine"] = cmdline

	raw, _ := install["raw"].(map[string]any)
	if raw == nil {
		raw = map[string]any{}
	}
	if _, ok := raw["diskSize"]; !ok {
		raw["diskSize"] = fmt.Sprintf("%dG", diskSizeGB)
	}
	install["raw"] = raw

	data, err := yaml.Marshal(install)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Bundle packs files as a gzipped tar. The same files always give the same bytes, so that
// its hash only changes with the configuration.
func Bundle(files map[string]string) ([]byte, error) {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	dirs := map[string]bool{}
	for _, p := range paths {
		// Parent directories first, for tools that do not create them.
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			dir := strings.Join(parts[:i], "/") + "/"
			if dirs[dir] {
				continue
			}
			dirs[dir] = true
			if err := tw.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755, Format: tar.FormatPAX}); err != nil {
				return nil, err
			}
		}
		data := []byte(files[p])
		if err := tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(data)), Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
