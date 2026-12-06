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

package mitmproxy

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitmpassthrough"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/stretchr/testify/require"
)

func TestBuildMitmdumpArgsModeSpecs(t *testing.T) {
	v6 := true
	args := buildMitmdumpArgs(Config{ListenPort: 18081, ListenV6: &v6})
	require.Contains(t, args, "transparent@127.0.0.1:18081")
	require.Contains(t, args, "transparent@::1:18081")
	v6 = false
	args = buildMitmdumpArgs(Config{ListenPort: 18081, ListenV6: &v6})
	require.Contains(t, args, "transparent@127.0.0.1:18081")
	require.NotContains(t, args, "transparent@::1:18081")
}

func TestBuildMitmdumpArgsNoUserScripts(t *testing.T) {
	args := buildMitmdumpArgs(Config{ListenPort: 18081})
	require.Contains(t, args, "--mode")
	require.Contains(t, args, "transparent@127.0.0.1:18081")
	require.Contains(t, args, "--listen-port")
	require.Contains(t, args, "18081")
	require.Contains(t, args, "--set")
	require.Contains(t, args, "flow_detail=0")
	require.Contains(t, args, "-s")
	require.Contains(t, args, systemScriptPath)
	require.NotContains(t, args, "--listen-host", "sidecar: the baked-in config.yaml loopback bind stays")
	// Only one -s (system addon)
	count := 0
	for _, a := range args {
		if a == "-s" {
			count++
		}
	}
	require.Equal(t, 1, count)
}

func TestBuildMitmdumpArgsFastSandboxListenHost(t *testing.T) {
	args := buildMitmdumpArgs(Config{ListenPort: 18081, ListenHost: "0.0.0.0"})
	require.Contains(t, args, "--listen-host")
	require.Contains(t, args, "0.0.0.0")
}

func TestBuildMitmdumpArgsSingleUserScript(t *testing.T) {
	args := buildMitmdumpArgs(Config{
		ListenPort:  18081,
		ScriptPaths: []string{"/scripts/auth.py"},
	})
	count := 0
	for _, a := range args {
		if a == "-s" {
			count++
		}
	}
	require.Equal(t, 2, count)
	require.Equal(t, "/scripts/auth.py", args[len(args)-1])
}

func TestBuildMitmdumpArgsMultipleUserScripts(t *testing.T) {
	args := buildMitmdumpArgs(Config{
		ListenPort:  18081,
		ScriptPaths: []string{"/scripts/auth.py", "/scripts/logging.py"},
	})
	count := 0
	for _, a := range args {
		if a == "-s" {
			count++
		}
	}
	require.Equal(t, 3, count)
	// Order: system, auth, logging
	scripts := []string{}
	for i, a := range args {
		if a == "-s" {
			scripts = append(scripts, args[i+1])
		}
	}
	require.Equal(t, []string{systemScriptPath, "/scripts/auth.py", "/scripts/logging.py"}, scripts)
}

func TestBuildMitmdumpArgsSkipsEmptyScriptPaths(t *testing.T) {
	args := buildMitmdumpArgs(Config{
		ListenPort:  18081,
		ScriptPaths: []string{"  ", "/scripts/auth.py", "", "  /scripts/logging.py  "},
	})
	scripts := []string{}
	for i, a := range args {
		if a == "-s" {
			scripts = append(scripts, args[i+1])
		}
	}
	require.Equal(t, []string{systemScriptPath, "/scripts/auth.py", "/scripts/logging.py"}, scripts)
}

func TestBuildMitmdumpArgsUpstreamProxyScriptOrdered(t *testing.T) {
	t.Setenv("OPENSANDBOX_EGRESS_UPSTREAM_PROXY", "https://proxy.example.com:8443")
	args := buildMitmdumpArgs(Config{
		ListenPort:  18081,
		ScriptPaths: []string{"/scripts/auth.py"},
	})
	scripts := []string{}
	for i, a := range args {
		if a == "-s" {
			scripts = append(scripts, args[i+1])
		}
	}
	require.Equal(t, []string{systemScriptPath, upstreamProxyScriptPath, "/scripts/auth.py"}, scripts)
}

func TestBuildMitmdumpArgsNoUpstreamProxyKeepsOrder(t *testing.T) {
	args := buildMitmdumpArgs(Config{
		ListenPort:  18081,
		ScriptPaths: []string{"/scripts/auth.py"},
	})
	scripts := []string{}
	for i, a := range args {
		if a == "-s" {
			scripts = append(scripts, args[i+1])
		}
	}
	require.Equal(t, []string{systemScriptPath, "/scripts/auth.py"}, scripts)
	require.NotContains(t, args, upstreamProxyScriptPath)
}

func TestBuildMitmdumpArgsMeshCompatDoHBlockScript(t *testing.T) {
	// Under mesh compat the nft DoH-443 drop rules cannot see the original
	// destination of mitm upstream dials (the mesh rewrites them first), so
	// the blocklist addon must be loaded right after the system addon.
	t.Setenv("OPENSANDBOX_EGRESS_MESH_COMPAT", "true")
	t.Setenv("OPENSANDBOX_EGRESS_BLOCK_DOH_443", "true")
	args := buildMitmdumpArgs(Config{
		ListenPort:  18081,
		ScriptPaths: []string{"/scripts/auth.py"},
	})
	scripts := []string{}
	for i, a := range args {
		if a == "-s" {
			scripts = append(scripts, args[i+1])
		}
	}
	require.Equal(t, []string{systemScriptPath, policyVerdictScriptPath, dohBlockScriptPath, "/scripts/auth.py"}, scripts)
}

func TestBuildMitmdumpArgsNoDoHBlockScriptWithoutBothSwitches(t *testing.T) {
	// Without mesh compat the nft rules enforce the DoH blocklist themselves;
	// without the DoH switch there is nothing to enforce.
	t.Setenv("OPENSANDBOX_EGRESS_BLOCK_DOH_443", "true")
	require.NotContains(t, buildMitmdumpArgs(Config{ListenPort: 18081}), dohBlockScriptPath)
	t.Setenv("OPENSANDBOX_EGRESS_BLOCK_DOH_443", "")
	t.Setenv("OPENSANDBOX_EGRESS_MESH_COMPAT", "true")
	require.NotContains(t, buildMitmdumpArgs(Config{ListenPort: 18081}), dohBlockScriptPath)
}

func TestBuildMitmdumpArgsMeshCompatPolicyVerdictScript(t *testing.T) {
	// Under mesh compat the mesh rewrites mitm upstream dials before the nft
	// filter chain runs, and the unconditional mesh accept precedes the policy
	// deny/default-deny rules — the policy verdict addon re-enforces the
	// egress policy at the dial, so it must load right after the system addon
	// whenever mesh compat is on (no other switch required).
	t.Setenv("OPENSANDBOX_EGRESS_MESH_COMPAT", "true")
	args := buildMitmdumpArgs(Config{
		ListenPort:  18081,
		ScriptPaths: []string{"/scripts/auth.py"},
	})
	scripts := []string{}
	for i, a := range args {
		if a == "-s" {
			scripts = append(scripts, args[i+1])
		}
	}
	require.Equal(t, []string{systemScriptPath, policyVerdictScriptPath, "/scripts/auth.py"}, scripts)
}

func TestBuildMitmdumpArgsNoPolicyVerdictScriptWithoutMeshCompat(t *testing.T) {
	// Without mesh compat the nft egress chain sees the original destination
	// of every mitm upstream dial and enforces the policy itself.
	require.NotContains(t, buildMitmdumpArgs(Config{ListenPort: 18081}), policyVerdictScriptPath)
	t.Setenv("OPENSANDBOX_EGRESS_BLOCK_DOH_443", "true")
	require.NotContains(t, buildMitmdumpArgs(Config{ListenPort: 18081}), policyVerdictScriptPath)
}

func TestLaunchRejectsInvalidUpstreamProxy(t *testing.T) {
	t.Setenv("OPENSANDBOX_EGRESS_UPSTREAM_PROXY", "not-a-url")
	_, err := Launch(Config{ListenPort: 18081})
	require.Error(t, err)
	require.Contains(t, err.Error(), "OPENSANDBOX_EGRESS_UPSTREAM_PROXY")
}

func TestLaunchRejectsUpstreamAuthWithoutProxy(t *testing.T) {
	t.Setenv("OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH", "Basic dXNlcjpwYXNz")
	_, err := Launch(Config{ListenPort: 18081})
	require.Error(t, err)
	require.Contains(t, err.Error(), "OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH")
}

func TestBuildMitmdumpEnvSetsMitmproxyHome(t *testing.T) {
	env := buildMitmdumpEnv(
		[]string{
			"PATH=/usr/bin",
		},
		"/home/mitmproxy",
		nil,
	)

	require.Contains(t, env, "PATH=/usr/bin")
	require.Contains(t, env, "HOME=/home/mitmproxy")
}

func TestBuildMitmdumpEnvHandsOffRevisionIPC(t *testing.T) {
	cfg := &RevisionIPCConfig{
		SocketPath:        "/run/opensandbox/revision/receiver.sock",
		SessionToken:      "0123456789abcdef0123456789abcdef",
		ControlGeneration: "control-a",
		SubjectGeneration: "subject-a",
		MaxSnapshotBytes:  4096,
	}
	require.NoError(t, validateRevisionIPCConfig(cfg))
	env := buildMitmdumpEnv(
		[]string{
			"PATH=/usr/bin",
			revisionIPCTokenEnv + "=stale-secret",
			revisionIPCSocketEnv + "=/tmp/stale.sock",
		},
		"/home/mitmproxy",
		cfg,
	)
	require.Contains(t, env, revisionIPCSocketEnv+"="+cfg.SocketPath)
	require.Contains(t, env, revisionIPCTokenEnv+"="+cfg.SessionToken)
	require.Contains(t, env, revisionIPCControlGenerationEnv+"="+cfg.ControlGeneration)
	require.Contains(t, env, revisionIPCSubjectGenerationEnv+"="+cfg.SubjectGeneration)
	require.Contains(t, env, revisionIPCMaxSnapshotBytesEnv+"=4096")
	require.NotContains(t, env, revisionIPCTokenEnv+"=stale-secret")
	require.NotContains(t, env, revisionIPCSocketEnv+"=/tmp/stale.sock")
}

func TestBuildMitmdumpEnvScrubsDisabledRevisionIPC(t *testing.T) {
	env := buildMitmdumpEnv(
		[]string{
			"PATH=/usr/bin",
			revisionIPCTokenEnv + "=stale-secret",
			revisionIPCSocketEnv + "=/tmp/stale.sock",
		},
		"/home/mitmproxy",
		nil,
	)
	for _, name := range revisionIPCEnvNames {
		for _, value := range env {
			require.NotRegexp(t, "^"+name+"=", value)
		}
	}
}

func TestRevisionIPCConfigRejectsInvalidValuesWithoutSecrets(t *testing.T) {
	valid := RevisionIPCConfig{
		SocketPath:        "/run/opensandbox/revision/receiver.sock",
		SessionToken:      "0123456789abcdef0123456789abcdef",
		ControlGeneration: "control-a",
		SubjectGeneration: "subject-a",
		MaxSnapshotBytes:  4096,
	}
	cases := []RevisionIPCConfig{
		{},
		func() RevisionIPCConfig { candidate := valid; candidate.SocketPath = "relative.sock"; return candidate }(),
		func() RevisionIPCConfig {
			candidate := valid
			candidate.SocketPath = "/run/opensandbox/\x00.sock"
			return candidate
		}(),
		func() RevisionIPCConfig { candidate := valid; candidate.SessionToken = "secret"; return candidate }(),
		func() RevisionIPCConfig { candidate := valid; candidate.ControlGeneration = ""; return candidate }(),
		func() RevisionIPCConfig {
			candidate := valid
			candidate.ControlGeneration = "control\x00a"
			return candidate
		}(),
		func() RevisionIPCConfig { candidate := valid; candidate.SubjectGeneration = ""; return candidate }(),
		func() RevisionIPCConfig { candidate := valid; candidate.MaxSnapshotBytes = 0; return candidate }(),
	}
	for _, candidate := range cases {
		err := validateRevisionIPCConfig(&candidate)
		require.Error(t, err)
		require.Equal(t, "mitmproxy: invalid revision IPC configuration", err.Error())
		if candidate.SessionToken != "" {
			require.NotContains(t, err.Error(), candidate.SessionToken)
		}
	}
}

func TestCredentialProxyMessageStripsMitmTimestamp(t *testing.T) {
	msg, ok := credentialProxyMessage("[12:34:56.789] credential proxy: rejected request after path substitution: /etc")
	require.True(t, ok)
	require.Equal(t, "credential proxy: rejected request after path substitution: /etc", msg)
}

func TestCredentialProxyMessageWithoutTimestamp(t *testing.T) {
	msg, ok := credentialProxyMessage("credential proxy: applied binding=prod")
	require.True(t, ok)
	require.Equal(t, "credential proxy: applied binding=prod", msg)
}

func TestCredentialProxyMessageAcceptsSanitizedFatalRevisionError(t *testing.T) {
	for _, line := range []string{
		"mitmdump: credential proxy: invalid revision runtime configuration",
		"/usr/local/bin/mitmdump: credential proxy: invalid revision runtime configuration",
	} {
		msg, ok := credentialProxyMessage(line)
		require.True(t, ok)
		require.Equal(t, "credential proxy: invalid revision runtime configuration", msg)
	}
	_, ok := credentialProxyMessage("mitmdump: credential proxy: untrusted detail")
	require.False(t, ok)
}

func TestCredentialProxyMessageRejectsNonProxyLines(t *testing.T) {
	_, ok := credentialProxyMessage("172.17.0.1:50210: GET https://example.com/credential proxy: x")
	require.False(t, ok)
	_, ok = credentialProxyMessage("[12:34:56.789] 10.0.0.2:50322: GET https://example.com/")
	require.False(t, ok)
	_, ok = credentialProxyMessage("")
	require.False(t, ok)
}

func TestForwardMitmdumpOutputKeepsSafeUpstreamTLSFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.log")
	previous := log.Logger
	log.Logger = slogger.MustNew(slogger.Config{Level: "warn", OutputPaths: []string{path}})
	t.Cleanup(func() { log.Logger = previous })

	const event = `{"level":"warn","component":"egress","event":"upstream_tls_failure","reason":"self_signed","connection_id":"97de1c95-1bd9-49bc-bc0f-ec8f9cb3acbd"}`
	forwardMitmdumpOutput(io.NopCloser(strings.NewReader(
		"[12:34:56.789] Server TLS handshake failed. raw-peer-detail\n" +
			"[12:34:56.790] credential proxy: upstream-tls-failure " + event + "\n",
	)))
	require.NoError(t, log.Logger.Sync())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var entry struct {
		Level string `json:"level"`
		Msg   string `json:"msg"`
	}
	require.NoError(t, json.Unmarshal(data, &entry))
	require.Equal(t, "warn", entry.Level)
	require.Equal(t, "[mitmproxy] credential proxy: upstream-tls-failure "+event, entry.Msg)
}

func TestForwardMitmdumpOutputRoutesInfoAndWarnLevels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.log")
	previous := log.Logger
	log.Logger = slogger.MustNew(slogger.Config{Level: "info", OutputPaths: []string{path}})
	t.Cleanup(func() { log.Logger = previous })

	forwardMitmdumpOutput(io.NopCloser(strings.NewReader(
		"[12:34:56.001] 10.0.0.2:12345: GET https://example.com/\n" +
			"[12:34:56.002] credential proxy: applied binding=app-cred,ait-exchange revision=2 host=api.example.com method=GET headers=Private-Token,X-Workload-Id exchange=1 subject=s-uid1 client_ip=10.0.0.2\n" +
			"[12:34:56.003] credential proxy: applied body substitutions binding=body-sub host=api.example.com method=POST subject=s-uid1 client_ip=10.0.0.2\n" +
			"[12:34:56.004] credential proxy: substitution miss binding=sub-b revision=2 host=api.example.com method=GET subject=s-uid1 client_ip=10.0.0.2\n" +
			"[12:34:56.005] credential proxy: subject request reason=binding_processed\n" +
			"[12:34:56.006] credential proxy: ambiguous binding match for GET api.example.com/v1 subject=s-uid1 client_ip=10.0.0.2\n" +
			"[12:34:56.007] credential proxy: exchange resolve failed binding=ait-exchange reason=http_504 subject=s-uid1 client_ip=10.0.0.2\n",
	)))
	require.NoError(t, log.Logger.Sync())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 6)

	type logEntry struct {
		Level string `json:"level"`
		Msg   string `json:"msg"`
	}
	wantLevels := []string{"info", "info", "info", "info", "warn", "warn"}
	for i, line := range lines {
		var entry logEntry
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		require.Equal(t, wantLevels[i], entry.Level, "line %d: %s", i, entry.Msg)
		if i != 3 {
			require.Contains(t, entry.Msg, "subject=s-uid1 client_ip=10.0.0.2")
		} else {
			require.Equal(t, "[mitmproxy] credential proxy: subject request reason=binding_processed", entry.Msg)
		}
	}
}

func TestAddonLogMessageRecognizesAddonLines(t *testing.T) {
	msg, ok := addonLogMessage("[12:34:56.789] mesh-compat policy verdict: refused upstream dial to 203.0.113.9:443 (domain rule for blocked.example.com)")
	require.True(t, ok)
	require.Equal(t, "mesh-compat policy verdict: refused upstream dial to 203.0.113.9:443 (domain rule for blocked.example.com)", msg)

	msg, ok = addonLogMessage("mesh-compat policy verdict: verdict request to the policy API failed; refusing dials (fail closed): connection refused")
	require.True(t, ok)
	require.Contains(t, msg, "fail closed")

	// The DoH-443 blocking addon (mitmscripts/doh_block.py) refused-dial lines
	// are recognized too.
	msg, ok = addonLogMessage("[12:34:56.789] mesh-compat DoH-443 block: refused upstream dial to 203.0.113.9:443")
	require.True(t, ok)
	require.Equal(t, "mesh-compat DoH-443 block: refused upstream dial to 203.0.113.9:443", msg)

	_, ok = addonLogMessage("[12:34:56.789] 10.0.0.2:50322: GET https://example.com/")
	require.False(t, ok)
	_, ok = addonLogMessage("172.17.0.1:50210: GET https://example.com/mesh-compat policy verdict: x")
	require.False(t, ok)
	// The addon's startup info line carries a different prefix and stays
	// filtered: only enforcement output is relayed.
	_, ok = addonLogMessage("[12:34:56.789] mesh-compat DoH-443 strict blocking enabled: every mitm upstream dial to tcp/443 is refused (no blocklist provided)")
	require.False(t, ok)
}

func TestForwardMitmdumpOutputForwardsAddonLinesAtWarn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.log")
	previous := log.Logger
	log.Logger = slogger.MustNew(slogger.Config{Level: "warn", OutputPaths: []string{path}})
	t.Cleanup(func() { log.Logger = previous })

	forwardMitmdumpOutput(io.NopCloser(strings.NewReader(
		"[12:34:56.001] 10.0.0.2:12345: GET https://example.com/\n" +
			"[12:34:56.002] mesh-compat policy verdict: refused upstream dial to 203.0.113.9:443 (defaultAction (no matching rule))\n" +
			"[12:34:56.003] mesh-compat DoH-443 block: refused upstream dial to 203.0.113.9:443\n",
	)))
	require.NoError(t, log.Logger.Sync())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 2, "flow logs stay filtered; the addon denials must be the only forwarded lines")
	wantMsgs := []string{
		"[mitmproxy] mesh-compat policy verdict: refused upstream dial to 203.0.113.9:443 (defaultAction (no matching rule))",
		"[mitmproxy] mesh-compat DoH-443 block: refused upstream dial to 203.0.113.9:443",
	}
	for i, line := range lines {
		var entry struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		require.Equal(t, "warn", entry.Level)
		require.Equal(t, wantMsgs[i], entry.Msg)
	}
}

func TestBuildMitmdumpArgsTrustDirAndExtraCABothSet(t *testing.T) {
	t.Setenv("OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_TRUST_DIR", "/etc/ssl/upstream")
	t.Setenv("OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA", "/etc/ssl/certs/opensandbox-upstream-extra-ca.pem")
	args := buildMitmdumpArgs(Config{ListenPort: 18081})
	joined := strings.Join(args, "\x00")
	require.Contains(t, joined, "--set\x00ssl_verify_upstream_trusted_confdir=/etc/ssl/upstream")
	require.Contains(t, joined, "--set\x00ssl_verify_upstream_trusted_ca=/etc/ssl/certs/opensandbox-upstream-extra-ca.pem")
}

func TestBuildMitmdumpArgsExtraCAWhitespaceOnlyOmitted(t *testing.T) {
	t.Setenv("OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA", "   ")
	args := buildMitmdumpArgs(Config{ListenPort: 18081})
	for _, a := range args {
		require.NotContains(t, a, "ssl_verify_upstream_trusted_ca")
	}
}

func TestBuildMitmdumpEnvHandsOffLiveAdmissionBundle(t *testing.T) {
	cfg := &RevisionIPCConfig{
		SocketPath:          "/run/opensandbox/revision/receiver.sock",
		SessionToken:        "0123456789abcdef0123456789abcdef",
		ControlGeneration:   "control-a",
		SubjectGeneration:   "subject-a",
		MaxSnapshotBytes:    4096,
		LiveAdmission:       true,
		TLSCapacity:         64,
		RequestCapacity:     256,
		DrainTimeoutSeconds: 5,
	}
	require.NoError(t, validateRevisionIPCConfig(cfg))
	env := buildMitmdumpEnv(
		[]string{
			"PATH=/usr/bin",
			revisionIPCTLSCapacityEnv + "=1",
			revisionIPCDrainTimeoutSecondsEnv + "=999",
		},
		"/home/mitmproxy",
		cfg,
	)
	require.Contains(t, env, revisionIPCTLSCapacityEnv+"=64")
	require.Contains(t, env, revisionIPCRequestCapacityEnv+"=256")
	require.Contains(t, env, revisionIPCDrainTimeoutSecondsEnv+"=5")
	require.NotContains(t, env, revisionIPCDrainTimeoutSecondsEnv+"=999")
}

func TestRevisionIPCConfigRejectsInvalidLiveAdmission(t *testing.T) {
	base := RevisionIPCConfig{
		SocketPath:        "/run/opensandbox/revision/receiver.sock",
		SessionToken:      "0123456789abcdef0123456789abcdef",
		ControlGeneration: "control-a",
		SubjectGeneration: "subject-a",
		MaxSnapshotBytes:  4096,
	}
	cases := []RevisionIPCConfig{}
	for _, mutate := range []func(*RevisionIPCConfig){
		func(c *RevisionIPCConfig) { c.LiveAdmission, c.TLSCapacity = true, 0 },
		func(c *RevisionIPCConfig) { c.LiveAdmission, c.RequestCapacity = true, -1 },
		func(c *RevisionIPCConfig) { c.LiveAdmission, c.DrainTimeoutSeconds = true, 0 },
		func(c *RevisionIPCConfig) { c.LiveAdmission, c.DrainTimeoutSeconds = true, 301 },
	} {
		candidate := base
		mutate(&candidate)
		cases = append(cases, candidate)
	}
	for _, candidate := range cases {
		require.Error(t, validateRevisionIPCConfig(&candidate))
	}
	// A disabled bundle never carries budgets: validation stays clean without them.
	require.NoError(t, validateRevisionIPCConfig(&base))
}

func TestRevisionIPCConfigRejectsSslInsecureOnlyForLiveAdmission(t *testing.T) {
	base := RevisionIPCConfig{
		SocketPath:          "/run/opensandbox/revision/receiver.sock",
		SessionToken:        "0123456789abcdef0123456789abcdef",
		ControlGeneration:   "control-a",
		SubjectGeneration:   "subject-a",
		MaxSnapshotBytes:    4096,
		LiveAdmission:       true,
		TLSCapacity:         64,
		RequestCapacity:     256,
		DrainTimeoutSeconds: 30,
	}
	for _, truthy := range []string{"1", "true", "TRUE", "on", "yes"} {
		t.Run("insecure-"+truthy, func(t *testing.T) {
			t.Setenv(constants.EnvMitmproxySslInsecure, truthy)
			require.Error(t, validateRevisionIPCConfig(&base))
		})
	}
	for _, safe := range []string{"", "0", "false", "off", "bogus"} {
		t.Run("safe-"+safe, func(t *testing.T) {
			t.Setenv(constants.EnvMitmproxySslInsecure, safe)
			require.NoError(t, validateRevisionIPCConfig(&base))
		})
	}
	// The installation-only receiver keeps the legacy escape hatch.
	t.Setenv(constants.EnvMitmproxySslInsecure, "true")
	legacy := base
	legacy.LiveAdmission = false
	require.NoError(t, validateRevisionIPCConfig(&legacy))
	require.NoError(t, validateRevisionIPCConfig(nil))
}

func TestStaticPassthroughControlledHandoff(t *testing.T) {
	name := constants.EnvMitmproxyPassthroughHosts
	base := []string{name + `=["inherited.example"]`, name + `=["duplicate.example"]`, "KEEP=yes"}
	for _, cfg := range []*RevisionIPCConfig{nil, {}, {LiveAdmission: true}} {
		env := buildMitmdumpEnv(base, "/tmp", cfg)
		count := 0
		for _, entry := range env {
			if strings.HasPrefix(entry, name+"=") {
				count++
				require.Equal(t, name+"=[]", entry)
			}
		}
		if cfg != nil && cfg.LiveAdmission {
			require.Equal(t, 1, count)
		} else {
			require.Zero(t, count)
		}
		require.Contains(t, env, "KEEP=yes")
	}
}

func TestStaticPassthroughNonemptyHandoffAndChainedProxy(t *testing.T) {
	frozen, err := mitmpassthrough.Parse(`["B.example.com","a.example.com"]`, true)
	require.NoError(t, err)
	cfg := RevisionIPCConfig{SocketPath: "/tmp/receiver.sock", SessionToken: strings.Repeat("a", 32), ControlGeneration: "control", SubjectGeneration: "subject", MaxSnapshotBytes: 4096, LiveAdmission: true, TLSCapacity: 64, RequestCapacity: 256, DrainTimeoutSeconds: 30, StaticPassthrough: frozen}
	name := constants.EnvMitmproxyPassthroughHosts
	for i := 0; i < 2; i++ {
		env := buildMitmdumpEnv([]string{name + "=bad", name + "=bad-again"}, "/tmp", &cfg)
		count := 0
		for _, value := range env {
			if strings.HasPrefix(value, name+"=") {
				count++
				require.Equal(t, name+`=["a.example.com","b.example.com"]`, value)
			}
		}
		require.Equal(t, 1, count)
	}
	t.Setenv(constants.EnvUpstreamProxy, "http://proxy.example:3128")
	t.Setenv(constants.EnvMitmproxySslInsecure, "")
	require.Error(t, validateRevisionIPCConfig(&cfg))
	cfg.StaticPassthrough = mitmpassthrough.Config{}
	require.NoError(t, validateRevisionIPCConfig(&cfg))
}
