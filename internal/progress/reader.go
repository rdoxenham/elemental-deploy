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
	"fmt"
	"io"
	"sync/atomic"
)

// Bytes returns a function reporting done of total bytes as the spinner's status, e.g.
// "upload: 45% (420 of 934 MiB)". Safe for concurrent use.
func (s *Spinner) Bytes(label string, total int64) func(done int64) {
	return func(done int64) {
		pct := 0
		if total > 0 {
			pct = int(done * 100 / total)
		}
		s.Status(fmt.Sprintf("%s: %d%% (%d of %d MiB)", label, pct, done>>20, total>>20))
	}
}

// CountingReader reports the bytes read through it.
type CountingReader struct {
	R      io.Reader
	Report func(done int64)
	done   atomic.Int64
}

func (c *CountingReader) Read(p []byte) (int, error) {
	n, err := c.R.Read(p)
	if n > 0 && c.Report != nil {
		c.Report(c.done.Add(int64(n)))
	}
	return n, err
}
