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

//go:build !windows

package runtime

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"unicode/utf8"
)

// scanOutputLines calls onLine for each line read from r, without the line
// terminator, as bufio.ScanLines does. A line longer than maxScanLineBytes is
// passed in pieces with complete=false for all but the last piece; pieces
// never split a UTF-8 sequence. Scanning stops when onLine returns false or at
// EOF, and any read error other than io.EOF is returned.
func scanOutputLines(r io.Reader, onLine func(text string, complete bool) bool) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	// line accumulates a line that does not fit in the reader's buffer.
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		switch {
		case err == nil:
			if len(line) > 0 {
				line = append(line, chunk...)
				chunk, line = line, line[:0]
			}
			if !sendLine(dropLineEnd(chunk), onLine) {
				return nil
			}
		case errors.Is(err, bufio.ErrBufferFull):
			line = append(line, chunk...)
			// Cut only once more than a piece is buffered: the bytes after the
			// cut are then already read, so the last piece is never empty and a
			// CR before the cut is known not to start a CRLF terminator.
			if len(line) <= maxScanLineBytes {
				continue
			}
			cut := lastRuneBoundary(line[:maxScanLineBytes])
			if !onLine(string(line[:cut]), false) {
				return nil
			}
			line = line[:copy(line, line[cut:])]
		default:
			line = append(line, chunk...)
			if len(line) > 0 {
				sendLine(dropLineEnd(line), onLine)
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// sendLine passes the rest of a line, without its terminator, to onLine. The
// last read can take a line past maxScanLineBytes, so it may still need a cut.
// It reports whether to keep scanning.
func sendLine(line []byte, onLine func(text string, complete bool) bool) bool {
	for len(line) > maxScanLineBytes {
		cut := lastRuneBoundary(line[:maxScanLineBytes])
		if !onLine(string(line[:cut]), false) {
			return false
		}
		line = line[cut:]
	}
	return onLine(string(line), true)
}

// dropLineEnd strips a trailing "\n", "\r\n" or, at EOF, "\r".
func dropLineEnd(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r"))
}

// holdBackMarkerPrefix splits an unfinished piece of a long line into the
// part that can be sent now and a tail that may be the start of a marker
// continuing in the next piece. The cut never lands inside a UTF-8 sequence.
func holdBackMarkerPrefix(piece, marker string) (send, held string) {
	cut := max(len(piece)-len(marker)+1, 0)
	for cut > 0 && cut < len(piece) && !utf8.RuneStart(piece[cut]) {
		cut--
	}
	return piece[:cut], piece[cut:]
}
