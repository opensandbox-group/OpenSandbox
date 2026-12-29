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
	"os"
	"os/exec"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/stretchr/testify/require"
)

func TestScanMixedForwardMainProcess(t *testing.T) {
	if os.Getenv("OSB_SCAN_MIXED_MAIN") == "1" {
		main()
	}
}

func TestScanMixedForwardMainRejected(t *testing.T) {
	t.Setenv(constants.EnvScanConfig, "")
	for _, scanMode := range []string{"off", "detect", "quarantine"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestScanMixedForwardMainProcess$")
		cmd.Env = append(os.Environ(), "OSB_SCAN_MIXED_MAIN=1", constants.EnvEgressMode+"=dns+forward", constants.EnvScanDetection+"="+scanMode, droptelemetry.EnvMode+"=sample")
		output, err := cmd.CombinedOutput()
		require.Error(t, err, "%s", output)
		require.NotContains(t, string(output), "forward mode ready")
		if scanMode == "off" {
			require.Contains(t, string(output), "forward cannot be combined")
		}
	}
}
