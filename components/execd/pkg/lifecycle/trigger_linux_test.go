//go:build linux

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

package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/runtime"
)

const initModeHookHelperEnv = "EXECD_TEST_INIT_MODE_HOOK"

// In init mode the reaper reports a child's exit without exec.Cmd.Wait, so
// os/exec's output-copying goroutines are never joined. A helper process runs
// the hook under the real reaper, under the race detector when the test binary
// is built with it, and reports what the run returned.
func TestRunHookReportedIsCompleteInInitMode(t *testing.T) {
	if os.Getenv(initModeHookHelperEnv) == "1" {
		runHookReportedUnderReaper()
	}

	helper := exec.Command(os.Args[0], "-test.run=^TestRunHookReportedIsCompleteInInitMode$")
	helper.Env = append(os.Environ(),
		initModeHookHelperEnv+"=1",
		"TMPDIR="+t.TempDir(),
		"HOME="+t.TempDir(),
	)
	out, err := helper.CombinedOutput()
	require.NoError(t, err, "init-mode helper: %s", out)
	require.NotContains(t, string(out), "DATA RACE", "init-mode helper: %s", out)

	reported := findHelperReport(t, out)
	require.True(t, reported.Executed)
	require.NotNil(t, reported.ExitCode)
	require.Equal(t, 3, *reported.ExitCode)
	require.Equal(t, "out\n", reported.Stdout)
	require.Equal(t, "err\n", reported.Stderr)
}

func findHelperReport(t *testing.T, out []byte) RunResult {
	t.Helper()
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, initModeHookHelperEnv+" ") {
			continue
		}
		var result RunResult
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, initModeHookHelperEnv+" ")), &result))
		return result
	}
	t.Fatalf("init-mode helper reported no result: %s", out)
	return RunResult{}
}

// runHookReportedUnderReaper is the helper's body: it enables the init reaper
// and never returns.
func runHookReportedUnderReaper() {
	runtime.PrepareInitMode(func(int) {})
	result := RunHookReported(context.Background(), Hook{
		Command: []string{"sh", "-c", "echo out; echo err >&2; exit 3"},
	})
	raw, err := json.Marshal(result)
	if err != nil {
		os.Exit(2)
	}
	fmt.Println(initModeHookHelperEnv, string(raw))
	os.Exit(0)
}
