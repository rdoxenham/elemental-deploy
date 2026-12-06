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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/buildwait"
	"github.com/suse/elemental-deploy/internal/spec"
)

// buildPollInterval is how often a build is checked. Tests shorten it.
var buildPollInterval = 30 * time.Second

// WaitForBuild follows the build host through the read pre-authenticated requests of the
// image module: its log, uploaded every minute, and its result, "done <build>" or
// "failed <build>", written last. The URLs are credentials: never printed.
func (provider) WaitForBuild(ctx context.Context, _ *spec.Spec, outputs map[string]json.RawMessage, logger log.Logger) error {
	v, err := buildwait.Outputs(outputs, "result_url", "log_url", "build_id")
	if err != nil {
		return err
	}
	resultURL, logURL, id := v[0], v[1], v[2]
	printed := 0
	return buildwait.Wait(ctx, logger, "Waiting for the image build, usually 15-30 minutes. Its log follows (uploaded every minute):",
		buildPollInterval, func(ctx context.Context) ([]string, buildwait.Result, error) {
			var lines []string
			if text, found, err := get(ctx, logURL); err == nil && found {
				all := strings.Split(strings.TrimRight(text, "\n"), "\n")
				if len(all) > printed {
					lines, printed = all[printed:], len(all)
				}
			}
			result, found, err := get(ctx, resultURL)
			switch {
			case err != nil:
				return lines, buildwait.Running, err
			case !found:
				return lines, buildwait.Running, nil
			case strings.TrimSpace(result) == "done "+id:
				return lines, buildwait.Done, nil
			case strings.HasPrefix(result, "failed"):
				return lines, buildwait.Failed, errors.New("see its log above")
			}
			return lines, buildwait.Running, nil
		})
}

// get reads a pre-authenticated request's object; found is false while it does not exist.
func get(ctx context.Context, url string) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", false, err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		// Without the URL: it is a credential.
		return "", false, errors.New("reading the build's state failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("reading the build's state: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return string(data), true, err
}

// BeforeImageDestroy empties the build bucket: the build host wrote its objects through
// pre-authenticated requests, so Terraform does not know them and cannot delete the bucket
// with them in it.
func (provider) BeforeImageDestroy(ctx context.Context, s *spec.Spec, outputs map[string]json.RawMessage, logger log.Logger) error {
	v, err := buildwait.Outputs(outputs, "namespace", "bucket")
	if err != nil {
		return nil // nothing was created yet
	}
	a, err := newAPI(ctx, s.Cloud.Region, s.Cloud.Profile)
	if err != nil {
		return err
	}
	logger.Info("Emptying the build bucket %s", v[1])
	return a.EmptyBucket(ctx, v[0], v[1])
}
