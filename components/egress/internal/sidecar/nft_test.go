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

package sidecar

import (
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
)

func TestScanControlTrustBoundaryNftOptions(t *testing.T) {
	t.Setenv(constants.EnvScanConfig, "")
	for _, policyMode := range []string{"dns+nft", "forward"} {
		t.Setenv(constants.EnvEgressMode, policyMode)
		for _, mode := range []string{"off", "detect", "quarantine"} {
			t.Setenv(constants.EnvScanDetection, mode)
			trusted := mode == "quarantine" || mode == "detect" && policyMode == "forward"
			options, err := parseNftOptions(nil)
			require.NoError(t, err)
			require.Equal(t, trusted, options.ControlTraffic, "policy=%s scan=%s", policyMode, mode)
		}
	}
	t.Setenv(constants.EnvScanDetection, "quarantine")
	for _, policyMode := range []string{"dns+nft", "forward"} {
		t.Setenv(constants.EnvEgressMode, policyMode)
		for _, mode := range []string{"off", "detect", "quarantine"} {
			t.Setenv(constants.EnvScanConfig, `{"mode":"`+mode+`"}`)
			trusted := mode == "quarantine" || mode == "detect" && policyMode == "forward"
			options, err := parseNftOptions(nil)
			require.NoError(t, err)
			require.Equal(t, trusted, options.ControlTraffic, "json policy=%s scan=%s", policyMode, mode)
		}
	}
}

func TestParseNftOptionsPopulatesBlockedWebhookScopedEndpoint(t *testing.T) {
	t.Setenv(constants.EnvBlockedWebhook, "https://webhook.ops.internal:8443/hook")
	opts, err := parseNftOptions(nil)
	require.NoError(t, err)
	require.NotNil(t, opts.BlockedWebhook)
	require.Equal(t, 8443, opts.BlockedWebhook.Port)
	require.Equal(t, uint32(constants.BlockedWebhookMarkValue), opts.BlockedWebhook.Mark)

	t.Setenv(constants.EnvBlockedWebhook, "ftp://invalid.example.com")
	_, err = parseNftOptions(nil)
	require.Error(t, err, "invalid OPENSANDBOX_EGRESS_DENY_WEBHOOK must fail closed at startup")
}
