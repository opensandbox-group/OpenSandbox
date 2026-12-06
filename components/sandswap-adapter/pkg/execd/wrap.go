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
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// commandDataDir is where file-redirected commands park their output inside
// the (only) directory the Sandswap file API can reach. Removed once the
// adapter has collected the output.
const commandDataDir = ".opensandbox-data/commands"

var envRefPattern = regexp.MustCompile(`\$(\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*))`)

// shellQuote wraps s in single quotes for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildScript renders the request as shell text run from the chroot with the
// session cwd/env prefixes on their own lines so they never merge into the
// user's first line (heredocs, comments, function definitions stay intact).
func buildScript(req *RunCommandRequest, sandboxEnv map[string]string) string {
	var sb strings.Builder
	if cwd := expandCwd(req.Cwd, req.Envs, sandboxEnv); cwd != "" {
		sb.WriteString("cd " + shellQuote(cwd) + " || exit 127\n")
	}
	env := mergeEnv(sandboxEnv, req.Envs)
	for _, key := range sortedKeys(env) {
		sb.WriteString("export " + shellQuote(key+"="+env[key]) + "\n")
	}
	if req.Command != "" {
		sb.WriteString(req.Command)
		return sb.String()
	}
	for _, arg := range req.Argv {
		sb.WriteString(shellQuote(arg) + " ")
	}
	return strings.TrimRight(sb.String(), " ")
}

// redirectScript wraps the user script so stdout, stderr and the exit status
// land in files the adapter can poll; the whole thing stays one exec.
func redirectScript(userScript, commandID string) string {
	dir := commandDataDir + "/" + commandID
	return "D=" + shellQuote(dir) + "\n" +
		"mkdir -p \"$D\" || exit 125\n" +
		"(\n" + indent(userScript) + "\n" +
		") > \"$D/stdout\" 2> \"$D/stderr\"\n" +
		"rc=$?\n" +
		// The user command may have removed the parking directory itself;
		// the exit status must still land where the adapter polls for it.
		"mkdir -p \"$D\"\n" +
		"printf '%s' \"$rc\" > \"$D/rc\"\n" +
		"exit $rc\n"
}

func indent(script string) string {
	lines := strings.Split(strings.TrimRight(script, "\n"), "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = "  " + line
		}
	}
	return strings.Join(lines, "\n")
}

// expandCwd resolves $NAME/${NAME} against the command env then the sandbox
// env, and a leading ~ to the Sandswap home. Unknown references are left for
// the shell to resolve.
func expandCwd(cwd string, envs, sandboxEnv map[string]string) string {
	if cwd == "" {
		return ""
	}
	expanded := envRefPattern.ReplaceAllStringFunc(cwd, func(ref string) string {
		name := envRefPattern.FindStringSubmatch(ref)
		key := name[2]
		if key == "" {
			key = name[3]
		}
		if value, ok := envs[key]; ok {
			return value
		}
		if value, ok := sandboxEnv[key]; ok {
			return value
		}
		return ref
	})
	if expanded == "~" || strings.HasPrefix(expanded, "~/") {
		expanded = "/home/agent" + strings.TrimPrefix(expanded, "~")
	}
	return expanded
}

func mergeEnv(sandboxEnv, envs map[string]string) map[string]string {
	merged := make(map[string]string, len(sandboxEnv)+len(envs))
	for key, value := range sandboxEnv {
		merged[key] = value
	}
	for key, value := range envs {
		merged[key] = value
	}
	return merged
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func intPtr(v int) *int { return &v }

func fmtCommandTimeout(timeout interface{ String() string }) string {
	return fmt.Sprintf("command timed out after %s: signal: killed", timeout)
}
