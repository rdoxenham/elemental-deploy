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

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/buildwait"
	"github.com/suse/elemental-deploy/internal/spec"
)

// buildPollInterval is how often a build is checked. Tests shorten it.
var buildPollInterval = 30 * time.Second

// WaitForBuild follows the build host through its serial console: the build's lines are
// prefixed "elemental-build: ", and it ends with ELEMENTAL_BUILD_DONE or ELEMENTAL_BUILD_FAILED
// and the build ID. A host that stopped without either failed early.
func (provider) WaitForBuild(ctx context.Context, s *spec.Spec, outputs map[string]json.RawMessage, logger log.Logger) error {
	v, err := buildwait.Outputs(outputs, "build_instance", "build_zone", "build_id")
	if err != nil {
		return err
	}
	instance, zone, id := v[0], v[1], v[2]
	zone = zone[strings.LastIndex(zone, "/")+1:]
	a, err := newAPI(ctx, s.Cloud.Project, s.Cloud.Profile)
	if err != nil {
		return err
	}
	var next int64
	var tail []string // the console's last lines, for a host that stopped
	return buildwait.Wait(ctx, logger, "Waiting for the image build on "+instance+", usually 15-30 minutes. Its log follows, from the serial console:",
		buildPollInterval, func(ctx context.Context) ([]string, buildwait.Result, error) {
			contents, n, err := a.SerialOutput(ctx, zone, instance, next)
			if err != nil {
				return nil, buildwait.Running, err
			}
			next = n
			tail = append(tail, strings.Split(strings.ReplaceAll(contents, "\r", ""), "\n")...)
			if len(tail) > 40 {
				tail = tail[len(tail)-40:]
			}
			lines := buildwait.PrefixedLines(contents, "elemental-build: ")
			switch {
			case slices.Contains(lines, "ELEMENTAL_BUILD_DONE "+id):
				return lines, buildwait.Done, nil
			case slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "ELEMENTAL_BUILD_FAILED") }):
				return lines, buildwait.Failed, errors.New("see its log above")
			}
			if status, _ := a.InstanceStatus(ctx, zone, instance); status == "TERMINATED" {
				return lines, buildwait.Failed, errors.New("the build host stopped without writing the image; the end of its console:\n" +
					strings.Join(tail, "\n"))
			}
			return lines, buildwait.Running, nil
		})
}
