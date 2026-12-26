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

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/internal/supervisor"
	"github.com/stretchr/testify/require"
)

func TestSupervisedMain_InvalidInitialPolicyFailsFastWithoutRetry(t *testing.T) {
	if os.Getenv("TEST_SUPERVISED_EGRESS_MAIN_HELPER") == "1" {
		main()
		return
	}

	volDir := t.TempDir()
	markerPath := filepath.Join(volDir, "state", "egress.failed")
	termPath := filepath.Join(volDir, "termination-log")
	require.NoError(t, supervisor.WriteFailureMarker(markerPath, "stale failure from prior generation"))

	var eventLog bytes.Buffer
	var workerOut bytes.Buffer
	spec := supervisor.Spec{
		Name: "egress",
		Cmd:  os.Args[0],
		Args: []string{"-test.run=^TestSupervisedMain_InvalidInitialPolicyFailsFastWithoutRetry$"},
		Env: append(
			os.Environ(),
			"TEST_SUPERVISED_EGRESS_MAIN_HELPER=1",
			"OTEL_SDK_DISABLED=true",
			constants.EnvEgressMode+"=dns",
			constants.EnvEgressRules+`={"defaultAction":"deny","egress":[{"action":"allow","target":"invalid..domain"}]}`,
			log.EnvTerminationLog+"="+termPath,
		),
		BackoffMin:       50 * time.Millisecond,
		BackoffMax:       200 * time.Millisecond,
		BurstMax:         10,
		BurstWindow:      5 * time.Minute,
		NoRetryExitCodes: []int{log.ExitCodeConfig},
		FailureMarker:    markerPath,
		TerminationLog:   termPath,
		EventLog:         &eventLog,
		WorkerStdout:     &workerOut,
		WorkerStderr:     &workerOut,
	}

	err := supervisor.Run(context.Background(), spec)
	var noRetry *supervisor.NoRetryExitError
	require.ErrorAs(t, err, &noRetry)
	require.Equal(t, log.ExitCodeConfig, noRetry.ExitCode)
	require.Equal(t, 1, strings.Count(eventLog.String(), `"event":"start"`), eventLog.String())
	require.Equal(t, 0, strings.Count(eventLog.String(), `"event":"backoff"`), eventLog.String())
	require.Equal(t, 1, strings.Count(eventLog.String(), `"event":"no_retry_exit"`), eventLog.String())

	markerBytes, readErr := os.ReadFile(markerPath)
	require.NoError(t, readErr)
	require.Contains(t, string(markerBytes), "failed to load initial egress policy:")
}
