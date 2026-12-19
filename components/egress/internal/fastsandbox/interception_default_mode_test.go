// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package fastsandbox

import (
	"fmt"
	"os"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
)

func clearFSBInterceptionEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{constants.EnvFSBInterceptionMode, constants.EnvExperimentalRevisionRuntime, constants.EnvExperimentalFSBTLSAdmission} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	for _, name := range []string{constants.EnvMitmproxyExtraPorts, constants.EnvMitmproxySslInsecure, constants.EnvUpstreamProxy} {
		t.Setenv(name, "")
	}
	t.Setenv(constants.EnvMitmproxyTransparent, "true")
	t.Setenv(constants.EnvEgressMode, "dns+nft")
}

func TestFSBDefaultStartupEnablesValidatedAdmission(t *testing.T) {
	clearFSBInterceptionEnv(t)
	old := fsbMitmproxyHome
	calls := 0
	fsbMitmproxyHome = func() (string, error) { calls++; return t.TempDir(), nil }
	t.Cleanup(func() { fsbMitmproxyHome = old })
	before := os.Environ()
	mode, err := RevisionRuntimeStartup(constants.ProfileFastSandbox)
	require.NoError(t, err)
	require.Equal(t, fastSandboxInterceptionMode{installReceiver: true, credentialBound: true}, mode)
	require.Equal(t, 1, calls, "default must validate the real startup configuration")
	require.Equal(t, before, os.Environ())
	fsbMitmproxyHome = func() (string, error) { return "", fmt.Errorf("private lookup detail") }
	_, err = RevisionRuntimeStartup(constants.ProfileFastSandbox)
	require.ErrorContains(t, err, "configuration unavailable")
	require.ErrorContains(t, err, constants.EnvFSBInterceptionMode+"=all")
	require.NotContains(t, err.Error(), "private")
}

func TestFSBDefaultRejectsDisabledLegacyGates(t *testing.T) {
	for _, key := range []string{constants.EnvExperimentalRevisionRuntime, constants.EnvExperimentalFSBTLSAdmission} {
		t.Run(key, func(t *testing.T) {
			clearFSBInterceptionEnv(t)
			t.Setenv(key, "false")
			_, err := RevisionRuntimeStartup(constants.ProfileFastSandbox)
			require.ErrorContains(t, err, key)
			require.ErrorContains(t, err, constants.EnvFSBInterceptionMode+"=all")
		})
	}
}

// Legacy control flags and child environment remain unchanged.
func TestFSBAllAndSidecarStartupDifferential(t *testing.T) {
	for _, profile := range []string{constants.ProfileFastSandbox, constants.ProfileSidecar, ""} {
		t.Run(profile, func(t *testing.T) {
			clearFSBInterceptionEnv(t)
			if profile == constants.ProfileFastSandbox {
				t.Setenv(constants.EnvFSBInterceptionMode, "all")
			}
			t.Setenv(constants.EnvMitmproxyTransparent, "false")
			t.Setenv(constants.EnvMitmproxyExtraPorts, "8443")
			t.Setenv(constants.EnvMitmproxySslInsecure, "true")
			t.Setenv(constants.EnvUpstreamProxy, "https://fixture.invalid:443")
			oldHome, oldMode := fsbMitmproxyHome, startupFSBInterceptionMode
			fsbMitmproxyHome = func() (string, error) {
				t.Fatal("legacy startup must not read credential-bound configuration")
				return "", nil
			}
			t.Cleanup(func() { fsbMitmproxyHome, startupFSBInterceptionMode = oldHome, oldMode })
			before := os.Environ()
			mode, err := RevisionRuntimeStartup(profile)
			require.NoError(t, err)
			require.Equal(t, fastSandboxInterceptionMode{explicit: profile == constants.ProfileFastSandbox}, mode)
			require.Equal(t, before, os.Environ())
			if profile == constants.ProfileFastSandbox {
				startupFSBInterceptionMode = &mode
				owner, err := newFastSandboxSubjectLaunchOwner(false, -1, -1)
				require.NoError(t, err)
				require.Nil(t, owner)
			}
		})
	}
}

func TestFSBInterceptionDisabledStartupUnchanged(t *testing.T) {
	clearFSBInterceptionEnv(t)
	t.Setenv(constants.EnvFSBInterceptionMode, "all")
	oldLookup, oldMode := fsbMitmproxyHome, startupFSBInterceptionMode
	fsbMitmproxyHome = func() (string, error) {
		t.Fatal("disabled switch must not read mitmproxy configuration")
		return "", nil
	}
	t.Cleanup(func() { fsbMitmproxyHome, startupFSBInterceptionMode = oldLookup, oldMode })
	before := os.Environ()
	mode, err := RevisionRuntimeStartup(constants.ProfileFastSandbox)
	require.NoError(t, err)
	require.Equal(t, fastSandboxInterceptionMode{explicit: true}, mode)
	startupFSBInterceptionMode = &mode
	owner, err := newFastSandboxSubjectLaunchOwner(false, -1, -1)
	require.NoError(t, err)
	require.Nil(t, owner)
	require.Equal(t, before, os.Environ(), "startup must not rewrite child environment")
}
