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
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// Authentication methods of an OCI CLI profile.
const (
	// AuthAPIKey: a user OCID, an API signing key and its fingerprint (oci setup config).
	AuthAPIKey = "ApiKey"
	// AuthSecurityToken: a session token from a browser login (oci session authenticate), as
	// with SSO; it expires after an hour unless refreshed (oci session refresh).
	AuthSecurityToken = "SecurityToken"
)

// DefaultProfile is the profile the OCI CLI and Terraform use when none is named.
const DefaultProfile = "DEFAULT"

// configFile is the OCI CLI configuration: $OCI_CLI_CONFIG_FILE or ~/.oci/config.
func configFile() string {
	if f := os.Getenv("OCI_CLI_CONFIG_FILE"); f != "" {
		return f
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".oci", "config")
}

// profileValue is a key of a profile of the OCI configuration, "" when not set.
func profileValue(profile, key string) string {
	if profile == "" {
		profile = DefaultProfile
	}
	f, err := os.Open(configFile())
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && section == profile && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// expandHome expands a leading ~/ as the OCI CLI does.
func expandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

// AuthMethod is how a profile of the OCI configuration authenticates: a session token when it
// has a security_token_file, else an API key (also when the file cannot be read: Terraform
// then reports what is missing).
func AuthMethod(profile string) string {
	if profileValue(profile, "security_token_file") != "" {
		return AuthSecurityToken
	}
	return AuthAPIKey
}
