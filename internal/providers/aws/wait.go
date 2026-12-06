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
	"fmt"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/buildwait"
	"github.com/suse/elemental-deploy/internal/spec"
)

// buildPollInterval is how often a build is checked. Tests shorten it.
var buildPollInterval = 30 * time.Second

// WaitForBuild follows the build host: its log from the serial console (each build line is
// prefixed "elemental-build: "), and its result in the build bucket: the raw image, or a
// .failed log tail. A host that stopped without either failed early.
func (provider) WaitForBuild(ctx context.Context, s *spec.Spec, outputs map[string]json.RawMessage, logger log.Logger) error {
	v, err := buildwait.Outputs(outputs, "build_bucket", "raw_key", "build_instance")
	if err != nil {
		return err
	}
	bucket, key, instance := v[0], v[1], v[2]
	a, err := newAPI(ctx, s.Cloud.Region, s.Cloud.Profile)
	if err != nil {
		return err
	}
	return buildwait.Wait(ctx, logger,
		"Waiting for the image build, usually 15-30 minutes. Its log follows, from the build host's console (which lags a few minutes):",
		buildPollInterval, func(ctx context.Context) ([]string, buildwait.Result, error) {
			console, _ := a.ConsoleOutput(ctx, instance) // lags, may be empty
			lines := buildwait.PrefixedLines(console, "elemental-build: ")
			if _, found, err := a.ObjectSize(ctx, bucket, key); err != nil {
				return lines, buildwait.Running, err
			} else if found {
				return lines, buildwait.Done, nil
			}
			if _, found, _ := a.ObjectSize(ctx, bucket, key+".failed"); found {
				tail, _ := a.GetObject(ctx, bucket, key+".failed")
				return lines, buildwait.Failed, fmt.Errorf("end of its log:\n%s", strings.TrimSpace(string(tail)))
			}
			// The host powers off when the script ends: stopped without a result means it
			// failed before it could upload one.
			if state, _ := a.InstanceState(ctx, instance); state == "stopped" {
				return lines, buildwait.Failed, fmt.Errorf("the build host stopped without uploading the image; the end of its console:\n%s",
					lastLines(console, 40))
			}
			return lines, buildwait.Running, nil
		})
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(s, "\r", ""), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if len(lines) == 1 && lines[0] == "" {
		return "(no console output)"
	}
	return strings.Join(lines, "\n")
}
