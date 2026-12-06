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

package metal3

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/spec"
)

// DefaultBMCCredentials is the BMC credentials file used unless cloud.metal3.bmcCredentials
// names one.
const DefaultBMCCredentials = "~/.config/elemental-deploy/bmc.yaml"

// Environment variables with BMC credentials, used when the file has none for a BMC (e.g. CI).
const (
	envBMCUsername = "ELEMENTAL_DEPLOY_BMC_USERNAME"
	envBMCPassword = "ELEMENTAL_DEPLOY_BMC_PASSWORD"
)

// credential is a BMC's username and password.
type credential struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// credentials are the BMC credentials of the hosts to enrol: a default, and per BMC (by the
// address's host, e.g. 10.0.0.101, or the whole address).
type credentials struct {
	credential `yaml:",inline"`
	BMCs       map[string]credential `yaml:"bmcs"`
	path       string
}

func expandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

// loadCredentials reads the BMC credentials file of deploy.yaml. A missing default file is not an
// error (the environment variables may be set).
func loadCredentials(s *spec.Spec) (*credentials, error) {
	path := DefaultBMCCredentials
	named := s.Cloud.Metal3 != nil && s.Cloud.Metal3.BMCCredentials != ""
	if named {
		path = s.Cloud.Metal3.BMCCredentials
	}
	c := &credentials{path: path}
	data, err := os.ReadFile(expandHome(path))
	if errors.Is(err, fs.ErrNotExist) && !named {
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("BMC credentials: %w", err)
	}
	if err := yaml.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("BMC credentials %s: %w", path, err)
	}
	return c, nil
}

// For returns the credentials of a BMC: the file's for its host or address, else the file's
// default, else the environment's.
func (c *credentials) For(bmc string) (credential, error) {
	host := bmc
	if u, err := url.Parse(bmc); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	for _, key := range []string{bmc, host} {
		if cred, ok := c.BMCs[key]; ok && cred.Username != "" {
			return cred, nil
		}
	}
	if c.Username != "" {
		return c.credential, nil
	}
	if u, p := os.Getenv(envBMCUsername), os.Getenv(envBMCPassword); u != "" {
		return credential{Username: u, Password: p}, nil
	}
	return credential{}, fmt.Errorf("no BMC credentials for %s: add them to %s (username, password; per BMC under bmcs: <address>:), "+
		"or set %s and %s", host, c.path, envBMCUsername, envBMCPassword)
}
