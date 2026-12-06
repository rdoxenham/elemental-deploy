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

// Package progress shows that a long wait is alive. On a terminal: a spinner with the current
// status and the elapsed time, as elemental3 shows its downloads. Otherwise (logs, CI): a
// heartbeat line when the status has not changed for a while.
package progress

import (
	"io"
	"os"
	"sync"
	"time"

	"github.com/schollz/progressbar/v3"
	"golang.org/x/term"

	"github.com/suse/elemental/v3/pkg/log"
)

// HeartbeatInterval is how often an unchanged status is logged when there is no terminal.
var HeartbeatInterval = 2 * time.Minute

// redraw is how often the spinner moves, as often as elemental3's.
const redraw = 100 * time.Millisecond

// Terminal escape sequences that hide and show the cursor: a cursor jumping to the start of
// the line and back on every redraw is what makes a spinner flicker.
const (
	hideCursor = "\x1b[?25l"
	showCursor = "\x1b[?25h"
)

// Spinner shows a long wait's status until Stop.
type Spinner struct {
	mu       sync.Mutex
	logger   log.Logger
	w        io.Writer
	bar      *progressbar.ProgressBar // nil without a terminal
	status   string
	start    time.Time
	changed  time.Time
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// Start shows status until Stop. Logging while it runs goes through Log.
func Start(logger log.Logger, status string) *Spinner {
	return start(logger, status, os.Stderr, term.IsTerminal(int(os.Stderr.Fd())))
}

func start(logger log.Logger, status string, w io.Writer, terminal bool) *Spinner {
	now := time.Now()
	s := &Spinner{logger: logger, w: w, status: status, start: now, changed: now, stop: make(chan struct{}), done: make(chan struct{})}
	if terminal {
		_, _ = io.WriteString(w, hideCursor)
		s.bar = progressbar.NewOptions(-1,
			progressbar.OptionSetWriter(w),
			progressbar.OptionSpinnerType(14), // elemental3's spinner
			progressbar.OptionSetDescription(status),
			progressbar.OptionSetElapsedTime(true),
			progressbar.OptionSetRenderBlankState(true),
			progressbar.OptionThrottle(redraw),
			progressbar.OptionClearOnFinish(),
		)
	}
	go s.run()
	return s
}

func (s *Spinner) run() {
	defer close(s.done)
	tick := time.NewTicker(redraw)
	defer tick.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-tick.C:
			s.mu.Lock()
			if s.bar != nil {
				_ = s.bar.Add(1)
			} else if time.Since(s.changed) >= HeartbeatInterval {
				s.logger.Info("%s (still, after %s)", s.status, time.Since(s.start).Round(time.Minute))
				s.changed = time.Now()
			}
			s.mu.Unlock()
		}
	}
}

// Status replaces the status shown.
func (s *Spinner) Status(status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == s.status {
		return
	}
	s.status, s.changed = status, time.Now()
	if s.bar != nil {
		s.bar.Describe(status)
	}
}

// Log runs logf (which logs) without the spinner in the way: the line is cleared first and
// redrawn after.
func (s *Spinner) Log(logf func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bar != nil {
		_ = s.bar.Clear()
	}
	logf()
	s.changed = time.Now()
	if s.bar != nil {
		_ = s.bar.RenderBlank()
	}
}

// Stop removes the spinner. It may be called more than once.
func (s *Spinner) Stop() {
	s.stopOnce.Do(func() {
		close(s.stop)
		<-s.done
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.bar != nil {
			_ = s.bar.Clear()
			_ = s.bar.Finish()
			_, _ = io.WriteString(s.w, showCursor)
		}
	})
}

// Elapsed is the time since Start.
func (s *Spinner) Elapsed() time.Duration { return time.Since(s.start) }
