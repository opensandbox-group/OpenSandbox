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

package opensandbox

import (
	"context"
	"strings"
	"testing"
)

// execd delivers a line longer than maxScanLineBytes in pieces. Joining those
// pieces must not insert a newline at the cut, while real line boundaries
// keep the existing separator.
func TestExecution_Text_OverlongCommandLineFragments(t *testing.T) {
	tests := []struct {
		name      string
		limit     int
		mode      commandOutputKind
		fragments []string
		want      string
	}{
		{
			name:      "command split at the scan cap",
			limit:     64,
			mode:      commandOutputCommand,
			fragments: []string{strings.Repeat("x", 64), "end\n"},
			want:      strings.Repeat("x", 64) + "end\n",
		},
		{
			name:      "command cut before a multi-byte rune",
			limit:     64,
			mode:      commandOutputCommand,
			fragments: []string{strings.Repeat("x", 63), "é\n"},
			want:      strings.Repeat("x", 63) + "é\n",
		},
		{
			name:      "command event before the cap is a line boundary",
			limit:     64,
			mode:      commandOutputCommand,
			fragments: []string{strings.Repeat("x", 47), "next"},
			want:      strings.Repeat("x", 47) + "\nnext",
		},
		{
			name:      "command short fragments are separate lines",
			limit:     64,
			mode:      commandOutputCommand,
			fragments: []string{"short", "next"},
			want:      "short\nnext",
		},
		{
			name:      "command split joins json string",
			limit:     8,
			mode:      commandOutputCommand,
			fragments: []string{`{"id":"a`, `b"}` + "\n"},
			want:      `{"id":"ab"}` + "\n",
		},
		{
			name:      "blank line between session lines is preserved",
			limit:     64,
			mode:      commandOutputSession,
			fragments: []string{"a", "", "b"},
			want:      "a\n\nb",
		},
		{
			name:      "legacy blank-line events stay in session streams",
			limit:     64,
			mode:      commandOutputSession,
			fragments: []string{"", "a", "", "b", ""},
			want:      "\na\n\nb\n",
		},
		{
			name:      "legacy blank-line events stay in command streams",
			limit:     64,
			mode:      commandOutputCommand,
			fragments: []string{"a", "", "b"},
			want:      "a\n\nb",
		},
		{
			name:      "command line ending at the cut keeps its separators",
			limit:     8,
			mode:      commandOutputCommand,
			fragments: []string{"12345678", "\r", "\n", "next"},
			want:      "12345678\r\nnext",
		},
		{
			name:      "command stripped lines at the cap stay separate",
			limit:     8,
			mode:      commandOutputCommand,
			fragments: []string{"1234567", "x"},
			want:      "1234567\nx",
		},
		{
			name:      "command wide rune at the cut",
			limit:     8,
			mode:      commandOutputCommand,
			fragments: []string{"12345", "😀"},
			want:      "12345😀",
		},
		{
			name:      "message containing a newline is a line boundary",
			limit:     8,
			mode:      commandOutputCommand,
			fragments: []string{"abc\ndefg", "next"},
			want:      "abc\ndefg\nnext",
		},
		{
			name:  "bash session holds back the marker tail",
			limit: 64,
			mode:  commandOutputSession,
			fragments: []string{
				strings.Repeat("x", 47),
				strings.Repeat("y", 64),
				strings.Repeat("z", 18) + "\r",
				"\n",
				"next",
			},
			want: strings.Repeat("x", 47) + strings.Repeat("y", 64) + strings.Repeat("z", 18) + "\r\nnext",
		},
		{
			name:  "bash session holds back around multi-byte runes",
			limit: 64,
			mode:  commandOutputSession,
			fragments: []string{
				strings.Repeat("x", 41),
				"💡" + strings.Repeat("y", 16) + "💡" + strings.Repeat("a", 43),
				strings.Repeat("a", 27) + "\n",
			},
			want: strings.Repeat("x", 41) + "💡" + strings.Repeat("y", 16) + "💡" + strings.Repeat("a", 70) + "\n",
		},
		{
			name:      "bash session eof after a cut",
			limit:     64,
			mode:      commandOutputSession,
			fragments: []string{strings.Repeat("x", 47), "y"},
			want:      strings.Repeat("x", 47) + "y",
		},
		{
			name:      "bash session before the hold-back range is a line boundary",
			limit:     64,
			mode:      commandOutputSession,
			fragments: []string{strings.Repeat("x", 46), "next"},
			want:      strings.Repeat("x", 46) + "\nnext",
		},
		{
			name:      "bash session short fragments are separate lines",
			limit:     64,
			mode:      commandOutputSession,
			fragments: []string{"short", "next"},
			want:      "short\nnext",
		},
		{
			name:      "default mode keeps legacy line joining",
			limit:     64,
			mode:      commandOutputDefault,
			fragments: []string{strings.Repeat("x", 64), "end\n"},
			want:      strings.Repeat("x", 64) + "\nend\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			previousLimit := maxCommandLineBytes
			maxCommandLineBytes = tc.limit
			t.Cleanup(func() { maxCommandLineBytes = previousLimit })

			exec := &Execution{commandOutput: tc.mode}
			for _, text := range tc.fragments {
				exec.Stdout = append(exec.Stdout, OutputMessage{Text: text})
			}
			require.Equal(t, tc.want, exec.Text())
		})
	}
}

func TestExecution_Text_OverlongCommandLineFromExecd(t *testing.T) {
	// Real execd scan cap: a single line printed as two stdout events.
	long := strings.Repeat("x", 16*1024*1024)
	fragments := []string{long, "end\n"}
	srv := newFragmentServer(t, "/command", "stdout", fragments)
	sb := &Sandbox{id: "command-test-sandbox", execd: NewExecdClient(srv.URL, "tok")}
	exec, err := sb.RunCommand(context.Background(), "echo", nil)
	require.NoError(t, err)
	require.Equal(t, fragments, outputTexts(exec.Stdout))
	require.Equal(t, long+"end\n", exec.Text())
}

func TestExecution_Text_SessionBlankLinesFromExecd(t *testing.T) {
	fragments := []string{"a", "", "b"}
	srv := newFragmentServer(t, "/session/sess-1/run", "stdout", fragments)
	sb := &Sandbox{id: "command-test-sandbox", execd: NewExecdClient(srv.URL, "tok")}
	exec, err := sb.RunInSession(context.Background(), "sess-1", RunInSessionRequest{Command: "echo"}, nil)
	require.NoError(t, err)
	require.Equal(t, fragments, outputTexts(exec.Stdout))
	require.Equal(t, "a\n\nb", exec.Text())
}
