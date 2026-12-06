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

package providers

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"

	"github.com/coreos/ignition/v2/config/v3_5/types"
)

// CompressedConfig wraps an Ignition config into a small one whose ignition.config.replace
// source is the config, gzipped, as a data URL. Ignition does not unzip user data on most
// clouds (aws, gcp, oraclecloud), but it unzips config sources on all of them: compressing
// the whole config is much smaller than compressing each file. The result is JSON.
func CompressedConfig(ignition []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(ignition); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	source := "data:;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	compression := "gzip"
	return json.Marshal(types.Config{Ignition: types.Ignition{
		Version: types.MaxVersion.String(),
		Config: types.IgnitionConfig{Replace: types.Resource{
			Source:      &source,
			Compression: &compression,
		}},
	}})
}
