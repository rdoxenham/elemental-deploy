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
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/coreos/ignition/v2/config/v3_5/types"
	"github.com/vincent-petithory/dataurl"

	"github.com/suse/elemental-deploy/internal/pki"
	"github.com/suse/elemental-deploy/internal/spec"
)

// runtimeEnv is where Elemental reads a node's role at boot (see Elemental's
// docs/cloud-enablement.md).
const runtimeEnv = "/var/lib/elemental/runtime.env"

// nodeFiles returns the files a node gets in its own Ignition config, besides its hostname and
// role: the cluster's CAs on the init node, the platform's files on control-plane nodes.
type nodeFiles func(spec.Node) map[string]pki.File

// nodeIgnition returns, per hostname, the Ignition config that tells a node of a built
// image who it is: its hostname and role, and the files of extra. The rest of the
// configuration is in the image.
func nodeIgnition(nodes []spec.Node, extra nodeFiles) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, n := range nodes {
		files := map[string]pki.File{
			"/etc/hostname": {Contents: n.Hostname + "\n", Mode: 0o644},
			runtimeEnv:      {Contents: fmt.Sprintf("NODETYPE=%s\nIS_INIT_NODE=%t\n", n.Type, n.Init), Mode: 0o644},
		}
		if extra != nil {
			maps.Copy(files, extra(n))
		}
		cfg := types.Config{Ignition: types.Ignition{Version: "3.5.0"}}
		for _, path := range slices.Sorted(maps.Keys(files)) {
			source := dataurl.EncodeBytes([]byte(files[path].Contents))
			mode, overwrite := files[path].Mode, true
			cfg.Storage.Files = append(cfg.Storage.Files, types.File{
				Node:          types.Node{Path: path, Overwrite: &overwrite},
				FileEmbedded1: types.FileEmbedded1{Mode: &mode, Contents: types.Resource{Source: &source}},
			})
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			return nil, err
		}
		out[n.Hostname] = data
	}
	return out, nil
}
