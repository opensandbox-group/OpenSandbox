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

package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// addJSONFlag registers the --json flag that makes a command print its result as JSON
// on stdout instead of human-oriented text. Logs always go to stderr.
func addJSONFlag(cmd *cobra.Command) *bool {
	var asJSON bool
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON on stdout")
	return &asJSON
}

// countingWriter forwards writes and counts the bytes that reached stdout, so
// ExecuteContext can tell "printed a document" from "failed silently".
type countingWriter struct {
	w       io.Writer
	written int
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.written += n
	return n, err
}

// writeJSON encodes v as indented JSON followed by a newline. encoding/json sorts map
// keys, so the same input always produces the same bytes.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode JSON output: %w", err)
	}
	return nil
}

// writeJSONLine encodes v as one compact JSON object per line so callers can emit a
// sequence of results on stdout (JSON Lines) and still parse them line by line.
func writeJSONLine(w io.Writer, v any) error {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		return fmt.Errorf("encode JSON line: %w", err)
	}
	return nil
}
