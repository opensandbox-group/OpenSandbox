// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package runtime

import (
	"bytes"
	"io"
	"unicode/utf8"
)

// maxScanLineBytes bounds the size of one piece of an output line. A longer
// line is delivered in pieces instead of failing the read, so the pipe keeps
// draining and the markers that follow are still seen.
const maxScanLineBytes = 16 * 1024 * 1024

// maxBackgroundLogReadBytes caps how much of a background command's log or
// an isolated run's log a single polling read loads into memory. Clients
// page through the rest with the cursor returned by the same response.
const maxBackgroundLogReadBytes = 16 << 20 // 16 MiB

// The file may grow or shrink after Stat, so remaining is only a preallocation
// hint. LimitReader enforces the page cap regardless of the hint.
func readBackgroundLogPage(r io.Reader, remaining int64) ([]byte, error) {
	limited := io.LimitReader(r, maxBackgroundLogReadBytes)
	var data []byte
	var err error
	if remaining < maxBackgroundLogReadBytes {
		data, err = io.ReadAll(limited)
	} else {
		// Only preallocate full pages. A partial page may grow after Stat
		// and force ReadFrom to double the buffer. MinRead covers its EOF probe.
		buf := bytes.NewBuffer(make([]byte, 0, maxBackgroundLogReadBytes+bytes.MinRead))
		_, err = buf.ReadFrom(limited)
		// Even a short read retains the full buffer until the caller releases the slice.
		data = buf.Bytes()
	}
	if err != nil {
		return nil, err
	}
	// Only our page boundary can be moved. Leave an incomplete rune at
	// the cap for the next poll, but return a short read at EOF as-is.
	if len(data) == maxBackgroundLogReadBytes {
		data = data[:lastRuneBoundary(data)]
	}
	return data, nil
}

// lastRuneBoundary returns the largest n such that b[:n] does not end inside
// a UTF-8 sequence.
func lastRuneBoundary(b []byte) int {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if utf8.FullRune(b[i:]) {
				return len(b)
			}
			return i
		}
	}
	return len(b)
}
