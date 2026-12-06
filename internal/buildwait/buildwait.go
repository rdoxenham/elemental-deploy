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

// Package buildwait follows an image build on a build host: its log and its result, as the
// providers can read them.
package buildwait

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/progress"
)

// Timeout is the longest a build may take.
const Timeout = 90 * time.Minute

// Result of a check.
type Result int

const (
	Running Result = iota
	Done
	Failed
)

// Check reads the build's state: new log lines (in order, already printed ones are skipped by
// Wait), and its result. A Failed result's error explains why, with what the build left (e.g. the
// end of its log).
type Check func(ctx context.Context) (lines []string, result Result, err error)

// ErrRebuild ends the message of a failed build.
const ErrRebuild = "fix the cause, then run: elemental3-deploy apply --rebuild"

// Wait checks the build every interval until it is done, printing its log lines as "build:"
// under a spinner, for up to Timeout.
func Wait(ctx context.Context, logger log.Logger, intro string, interval time.Duration, check Check) error {
	logger.Info("%s", intro)
	spinner := progress.Start(logger, "build: waiting for the build host")
	defer spinner.Stop()
	seen := map[string]bool{}
	deadline := time.Now().Add(Timeout)
	for {
		lines, result, err := check(ctx)
		for _, l := range lines {
			if l = strings.TrimRight(l, " \r"); l == "" || seen[l] {
				continue
			}
			seen[l] = true
			spinner.Log(func() { logger.Info("  build: %s", l) })
			spinner.Status("build: " + shorten(l, 70))
		}
		switch {
		case err != nil && result == Failed:
			return fmt.Errorf("the image build failed: %w; %s", err, ErrRebuild)
		case err != nil:
			// A transient read error: the build goes on.
			logger.Debug("Checking the build: %v", err)
		case result == Done:
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for the image build; %s", Timeout, ErrRebuild)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// Outputs reads string outputs of a Terraform root.
func Outputs(outputs map[string]json.RawMessage, names ...string) ([]string, error) {
	values := make([]string, len(names))
	for i, name := range names {
		raw, ok := outputs[name]
		if !ok {
			return nil, fmt.Errorf("image output %s is missing", name)
		}
		if err := json.Unmarshal(raw, &values[i]); err != nil {
			return nil, fmt.Errorf("image output %s: %w", name, err)
		}
		if values[i] == "" {
			return nil, errors.New("image output " + name + " is empty")
		}
	}
	return values, nil
}

// PrefixedLines are the lines of console output that carry prefix, without it: the build's
// own lines among boot messages.
func PrefixedLines(output, prefix string) []string {
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(output, "\r", ""), "\n") {
		if rest, ok := strings.CutPrefix(l, prefix); ok {
			lines = append(lines, rest)
		}
	}
	return lines
}
