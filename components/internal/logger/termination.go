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

package logger

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultTerminationLogPath is Kubernetes's default container terminationMessagePath.
	DefaultTerminationLogPath = "/dev/termination-log"

	// MaxTerminationLogBytes is Kubernetes's 4096-byte container termination message limit.
	MaxTerminationLogBytes = 4096

	terminationTruncationSuffix = "..."
)

// FormatMessage formats template and args using the same rules as zap's SugaredLogger
// so literal percent signs are preserved when no format arguments are supplied.
func FormatMessage(template string, args ...any) string {
	if len(args) == 0 {
		return template
	}
	if template != "" {
		return fmt.Sprintf(template, args...)
	}
	if len(args) == 1 {
		if str, ok := args[0].(string); ok {
			return str
		}
	}
	return fmt.Sprint(args...)
}

// TruncateTerminationMessage trims trailing line breaks and caps msg to at most
// MaxTerminationLogBytes on a UTF-8 rune boundary.
func TruncateTerminationMessage(msg string) string {
	msg = strings.TrimRight(msg, "\r\n")
	if len(msg) <= MaxTerminationLogBytes {
		return msg
	}
	limit := MaxTerminationLogBytes - len(terminationTruncationSuffix)
	for i := 0; i < utf8.UTFMax-1 && limit > 0 && !utf8.RuneStart(msg[limit]); i++ {
		limit--
	}
	prefix := msg[:limit]
	if !utf8.ValidString(prefix) {
		prefix = strings.ToValidUTF8(prefix, "")
	}
	return prefix + terminationTruncationSuffix
}

// WriteTerminationLog best-effort writes msg (truncated to <= 4096 bytes) to path.
// It opens path in place with O_TRUNC so single-file bind mounts (such as Kubernetes
// /dev/termination-log) work without rename errors and retries never accumulate bytes.
func WriteTerminationLog(path, msg string) {
	if path == "" {
		return
	}
	content := TruncateTerminationMessage(msg)
	if strings.TrimSpace(content) == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(content)
	_ = f.Close()
}

// ReadTerminationLog best-effort reads and trims an existing termination message.
func ReadTerminationLog(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxTerminationLogBytes*2))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// ClearTerminationLog best-effort truncates an existing termination log file to zero
// bytes without creating it when missing.
func ClearTerminationLog(path string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return
	}
	_ = f.Close()
}
