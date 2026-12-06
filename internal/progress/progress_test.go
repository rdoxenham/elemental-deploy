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

package progress

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/suse/elemental/v3/pkg/log"
)

func TestHeartbeatWithoutTerminal(t *testing.T) {
	old := HeartbeatInterval
	HeartbeatInterval = 150 * time.Millisecond
	defer func() { HeartbeatInterval = old }()

	var buf bytes.Buffer
	var out bytes.Buffer
	s := start(log.New(log.WithBuffer(&buf)), "import: active 19%", &out, false)
	time.Sleep(400 * time.Millisecond)
	s.Stop()
	if !strings.Contains(buf.String(), "import: active 19% (still, after") {
		t.Errorf("expected a heartbeat for an unchanged status:\n%s", buf.String())
	}
	if out.Len() != 0 {
		t.Error("no spinner without a terminal")
	}
}

func TestSpinnerOnTerminal(t *testing.T) {
	var logs, out bytes.Buffer
	s := start(log.New(log.WithBuffer(&logs)), "waiting for rancher", &out, true)
	time.Sleep(3 * redraw)
	s.Status("waiting for lab-worker-01")
	s.Log(func() { s.logger.Info("Nodes ready: 1/2") })
	time.Sleep(3 * redraw)
	s.Stop()
	s.Stop() // a second Stop is harmless
	if !strings.Contains(out.String(), "waiting for rancher") || !strings.Contains(out.String(), "waiting for lab-worker-01") {
		t.Errorf("the spinner must show the status:\n%q", out.String())
	}
	if !strings.HasPrefix(out.String(), hideCursor) || !strings.HasSuffix(out.String(), showCursor) {
		t.Error("the cursor must be hidden while the spinner shows, and shown again after")
	}
	if strings.Contains(logs.String(), "(still, after") {
		t.Error("no heartbeat lines on a terminal: the spinner shows it")
	}
	if !strings.Contains(logs.String(), "Nodes ready: 1/2") {
		t.Error("logging through the spinner must reach the log")
	}
}
