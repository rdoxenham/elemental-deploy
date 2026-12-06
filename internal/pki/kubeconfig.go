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

package pki

import (
	"encoding/base64"

	"go.yaml.in/yaml/v3"
)

// AdminUser and AdminGroup identify the kubeconfig's client certificate: system:masters is
// cluster-admin.
const (
	AdminUser  = "elemental-deploy-admin"
	AdminGroup = "system:masters"
)

// AdminKubeconfig returns a kubeconfig for cluster that reaches the Kubernetes API at server
// (https://host:port) as cluster-admin.
func (p *PKI) AdminKubeconfig(cluster, server string) ([]byte, error) {
	cert, key, err := p.ClientCertificate(AdminUser, AdminGroup)
	if err != nil {
		return nil, err
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	cfg := map[string]any{
		"apiVersion": "v1",
		"kind":       "Config",
		"clusters": []any{map[string]any{
			"name": cluster,
			"cluster": map[string]any{
				"server":                     server,
				"certificate-authority-data": b64(p.ServerCA()),
			},
		}},
		"users": []any{map[string]any{
			"name": AdminUser + "@" + cluster,
			"user": map[string]any{
				"client-certificate-data": b64(cert),
				"client-key-data":         b64(key),
			},
		}},
		"contexts": []any{map[string]any{
			"name":    cluster,
			"context": map[string]any{"cluster": cluster, "user": AdminUser + "@" + cluster},
		}},
		"current-context": cluster,
	}
	return yaml.Marshal(cfg)
}
