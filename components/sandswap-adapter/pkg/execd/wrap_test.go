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

package execd

import (
	"strings"
	"testing"
)

func TestBuildScriptPrefixesCwdAndEnvOnTheirOwnLines(t *testing.T) {
	script := buildScript(&RunCommandRequest{
		Command: "# comment first\necho $A $B",
		Cwd:     "/workspace/demo",
		Envs:    map[string]string{"A": "1"},
	}, map[string]string{"B": "two words", "A": "sandbox"})
	lines := strings.Split(script, "\n")
	want := []string{
		"cd '/workspace/demo' || exit 127",
		"export 'A=1'", // request env overrides the sandbox env
		"export 'B=two words'",
	}
	for i, line := range want {
		if lines[i] != line {
			t.Errorf("line %d = %q, want %q", i, lines[i], line)
		}
	}
	if !strings.HasSuffix(script, "# comment first\necho $A $B") {
		t.Errorf("user command must stay intact, got %q", script)
	}
}

func TestBuildScriptArgvIsQuotedPerArgument(t *testing.T) {
	script := buildScript(&RunCommandRequest{Argv: []string{"printf", "%s\n", "it's"}}, nil)
	if script != "'printf' '%s\n' 'it'\\''s'" {
		t.Errorf("got %q", script)
	}
}

func TestBuildScriptExpandsCwdReferences(t *testing.T) {
	script := buildScript(&RunCommandRequest{Command: "pwd", Cwd: "$HOME/proj ${MISSING}"}, map[string]string{"HOME": "/home/agent"})
	if !strings.HasPrefix(script, "cd '/home/agent/proj ${MISSING}' || exit 127\n") {
		t.Errorf("got %q", script)
	}
	if script := buildScript(&RunCommandRequest{Command: "pwd", Cwd: "~/x"}, nil); !strings.Contains(script, "cd '/home/agent/x'") {
		t.Errorf("~ must map to the Sandswap home, got %q", script)
	}
}

func TestBuildScriptOmitsPrefixesWhenAbsent(t *testing.T) {
	if script := buildScript(&RunCommandRequest{Command: "true"}, nil); script != "true" {
		t.Errorf("got %q", script)
	}
}

func TestRedirectScriptParksOutputAndExitStatus(t *testing.T) {
	script := redirectScript("echo hi", "cmd-abc")
	for _, want := range []string{
		"D='.opensandbox-data/commands/cmd-abc'",
		`mkdir -p "$D" || exit 125`,
		"(\n  echo hi\n) > \"$D/stdout\" 2> \"$D/stderr\"",
		"rc=$?",
		`mkdir -p "$D"`,
		`printf '%s' "$rc" > "$D/rc"`,
		"exit $rc",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("redirect script misses %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "cd ") {
		t.Error("the redirect wrapper must not change the cwd itself")
	}
}

func TestWorkspaceRel(t *testing.T) {
	cases := map[string]string{
		"/workspace":         "/",
		"/workspace/":        "/",
		"/workspace/a/b.txt": "a/b.txt",
		"/workspace/../etc":  "/etc", // cleaned first, then rejected below
		"a.txt":              "a.txt",
	}
	for input, want := range cases {
		got, err := workspaceRel(input)
		if input == "/workspace/../etc" {
			if err == nil {
				t.Errorf("%s must be rejected", input)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", input, got, err, want)
		}
	}
	for _, outside := range []string{"/etc/passwd", "/home/agent/x", "/tmp/x", ""} {
		if _, err := workspaceRel(outside); err == nil {
			t.Errorf("%q must be rejected", outside)
		}
	}
}

func TestModeConversions(t *testing.T) {
	for _, octal := range []int{0, 644, 755, 600, 4755} {
		bits, err := octalIntToBits(octal)
		if err != nil {
			t.Fatalf("%d: %v", octal, err)
		}
		if back := bitsToOctalInt(bits); back != octal {
			t.Errorf("round trip %d -> %o -> %d", octal, bits, back)
		}
	}
	// Sandswap's stat reports permission bits only, its listings full st_mode.
	if got := bitsToOctalInt(436); got != 664 {
		t.Errorf("436 = 0o664, got %d", got)
	}
	if got := bitsToOctalInt(33204); got != 664 {
		t.Errorf("33204 = S_IFREG|0o664, got %d", got)
	}
	if _, err := octalIntToBits(384); err == nil {
		t.Error("384 (0o600 sent as decimal) is not an octal-looking mode")
	}
}

func TestFileTypeNameAndTime(t *testing.T) {
	for raw, want := range map[string]string{"file": "file", "dir": "directory", "symlink": "symlink", "fifo": "other"} {
		if got := fileTypeName(raw); got != want {
			t.Errorf("%s: got %s", raw, got)
		}
	}
	if got := fileTime("2026-11-28T08:16:22Z"); got != "2026-11-28T08:16:22Z" {
		t.Errorf("rfc3339 passthrough: %s", got)
	}
	if got := fileTime(""); got != "1970-01-01T00:00:00Z" {
		t.Errorf("missing time: %s", got)
	}
}

func TestParseRange(t *testing.T) {
	cases := []struct {
		raw           string
		start, length int64
		ok            bool
	}{
		{"bytes=0-1023", 0, 100, true}, // end clamps to size-1
		{"bytes=10-19", 10, 10, true},
		{"bytes=10-", 10, 90, true},
		{"bytes=-5", 95, 5, true},
		{"bytes=200-", 0, 0, false},
		{"bytes=5-2", 0, 0, false},
		{"items=0-1", 0, 0, false},
	}
	for _, c := range cases {
		start, length, ok := parseRange(c.raw, 100)
		if ok != c.ok || start != c.start || length != c.length {
			t.Errorf("%s: got %d,%d,%v", c.raw, start, length, ok)
		}
	}
}
