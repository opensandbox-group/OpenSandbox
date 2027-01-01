// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package mitmproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
)

// The subject child reads the static passthrough policy only from its handoff:
// main.go rejects an operator-set value for fast-sandbox, and the child env
// builder strips inheritance. parse_handoff treats a missing value as an error,
// so admission must ship the policy explicitly or the child fatals at load().
func TestSubjectAdmissionStaticPassthroughHandoff(t *testing.T) {
	cfg := subjectLaunchHandoff()
	require.NoError(t, json.Unmarshal([]byte(`{"TLSAdmission":true,"TLSCapacity":32,"ProcessTLSCapacity":131072,"DrainTimeoutSeconds":30}`), &cfg))
	child, err := WithSubjectRevision(Config{}, cfg)
	require.NoError(t, err)
	env := buildMitmdumpChildEnv([]string{constants.EnvMitmproxyPassthroughHosts + `=["stale.example"]`}, "/home", child)
	require.Contains(t, env, constants.EnvMitmproxyPassthroughHosts+"=[]")
	require.NotContains(t, env, constants.EnvMitmproxyPassthroughHosts+`=["stale.example"]`)

	disabled, err := WithSubjectRevision(Config{}, subjectLaunchHandoff())
	require.NoError(t, err)
	off := buildMitmdumpChildEnv(nil, "/home", disabled)
	for _, value := range off {
		require.False(t, strings.HasPrefix(value, constants.EnvMitmproxyPassthroughHosts+"="),
			"the disabled path must not introduce a static passthrough reader")
	}
}

func TestSubjectAdmissionHandoff(t *testing.T) {
	cfg := subjectLaunchHandoff()
	// JSON allows these behavior tests to run against the unmodified baseline.
	require.NoError(t, json.Unmarshal([]byte(`{"TLSAdmission":true,"TLSCapacity":32,"ProcessTLSCapacity":131072,"DrainTimeoutSeconds":30}`), &cfg))
	child, err := WithSubjectRevision(Config{}, cfg)
	require.NoError(t, err)
	env := buildMitmdumpChildEnv(nil, "/home", child)
	for _, field := range []string{"TLS_ADMISSION=true", "TLS_CAPACITY=32", "PROCESS_TLS_CAPACITY=131072", "DRAIN_TIMEOUT_SECONDS=30"} {
		require.Contains(t, env, subjectRevisionEnvPrefix+field)
	}
	for _, seconds := range []int{1, 300} {
		bounded := cfg
		bounded.DrainTimeoutSeconds = seconds
		child, err := WithSubjectRevision(Config{}, bounded)
		require.NoError(t, err)
		require.Contains(t, buildMitmdumpChildEnv(nil, "/home", child), subjectRevisionEnvPrefix+"DRAIN_TIMEOUT_SECONDS="+strconv.Itoa(seconds))
	}
	for _, data := range []string{`{"TLSCapacity":0}`, `{"TLSCapacity":1048577}`, `{"ProcessTLSCapacity":0}`,
		`{"DrainTimeoutSeconds":0}`, `{"DrainTimeoutSeconds":301}`, `{"DrainTimeoutSeconds":-1}`} {
		bad := cfg
		require.NoError(t, json.Unmarshal([]byte(data), &bad))
		_, err = WithSubjectRevision(Config{}, bad)
		require.Error(t, err)
	}
}

func TestSubjectAdmissionBudgetEventRedaction(t *testing.T) {
	for _, suffix := range []string{"secret-subject 1 32", "subject -1 32", "process 33 32", "process 1 1048577", "process 1 0", "subject 1 32 secret", "subject\t1 32"} {
		_, ok := credentialProxyMessage("credential proxy: tls-budget-v1 " + suffix)
		require.False(t, ok, "invalid budget framing must not reach logs or metric labels")
	}
	_, ok := credentialProxyMessage("credential proxy: tls-budget-v1 process 0 131072")
	require.True(t, ok)
}

func TestSubjectAdmissionHTTP1OnlyAndDisabledExactArgs(t *testing.T) {
	for _, name := range []string{constants.EnvMitmproxyUpstreamTrustDir, constants.EnvMitmproxyUpstreamExtraCA, constants.EnvMitmproxySslInsecure, constants.EnvUpstreamProxy} {
		t.Setenv(name, "")
	}
	off, err := WithSubjectRevision(Config{ListenPort: 18080}, subjectLaunchHandoff())
	require.NoError(t, err)
	expected := []string{"--mode", "transparent@127.0.0.1:18080", "--listen-port", "18080", "--set", "flow_detail=0", "-s", systemScriptPath, "-s", SubjectRevisionScriptPath}
	require.Equal(t, expected, buildMitmdumpArgs(off))
	expectedEnv := []string{"PATH=/bin", "KEEP=value", "HOME=/home", "PYTHONUNBUFFERED=1",
		subjectRevisionEnvPrefix + "MODE=subject-v2", subjectRevisionEnvPrefix + "SOCKET=/private/receiver.sock",
		subjectRevisionEnvPrefix + "TOKEN=" + strings.Repeat("a", 32), subjectRevisionEnvPrefix + "CONTROL_GENERATION=control",
		subjectRevisionEnvPrefix + "MAX_SUBJECTS=4096", subjectRevisionEnvPrefix + "MAX_SNAPSHOT_BYTES=8388608",
		subjectRevisionEnvPrefix + "RETAINED_PAYLOAD_BUDGET=68719476736"}
	require.Equal(t, expectedEnv, buildMitmdumpChildEnv([]string{"PATH=/bin", "KEEP=value"}, "/home", off))
	// An admission-only drain value never leaks into the installation-only child.
	drainOnly := subjectLaunchHandoff()
	drainOnly.DrainTimeoutSeconds = 7
	offWithDrain, err := WithSubjectRevision(Config{ListenPort: 18080}, drainOnly)
	require.NoError(t, err)
	require.Equal(t, expected, buildMitmdumpArgs(offWithDrain))
	require.Equal(t, expectedEnv, buildMitmdumpChildEnv([]string{"PATH=/bin", "KEEP=value", revisionIPCDrainTimeoutSecondsEnv + "=9"}, "/home", offWithDrain))
	on := *off.SubjectRevisionIPC
	on.TLSAdmission, on.TLSCapacity, on.ProcessTLSCapacity, on.DrainTimeoutSeconds = true, 32, 131072, 30
	enabled := off
	enabled.SubjectRevisionIPC = &on
	require.Contains(t, buildMitmdumpArgs(enabled), "http2=false")
	require.Equal(t, expected, buildMitmdumpArgs(off))
	require.Equal(t, expectedEnv, buildMitmdumpChildEnv([]string{"PATH=/bin", "KEEP=value"}, "/home", off))
	require.NotContains(t, buildMitmdumpArgs(Config{ListenPort: 18080}), "http2=false")
}

func TestSubjectConnectionSampleFraming(t *testing.T) {
	for _, suffix := range []string{"v2 0 0", "v1 0 1 host", "v1 -1 2", "v1 1048576 1", "v1 user 1"} {
		_, ok := credentialProxyMessage("credential proxy: tls-connections-" + suffix)
		require.False(t, ok)
	}
	active, draining, ok := tlsConnectionsEvent("credential proxy: tls-connections-v1 4 2")
	require.True(t, ok)
	require.EqualValues(t, 4, active)
	require.EqualValues(t, 2, draining)
}

func TestUnbufferedSubjectOutput(t *testing.T) {
	inherited := []string{"PYTHONUNBUFFERED=", "PYTHONUNBUFFERED=0"}
	subject := subjectLaunchHandoff()
	cfg := Config{SubjectRevisionIPC: &subject}
	for _, candidate := range []Config{{}, cfg, func() Config {
		c := cfg
		s := *c.SubjectRevisionIPC
		s.TLSAdmission = true
		c.SubjectRevisionIPC = &s
		return c
	}()} {
		env := buildMitmdumpChildEnv(inherited, "/home", candidate)
		require.Contains(t, env, "PYTHONUNBUFFERED=1")
		for _, entry := range inherited {
			require.NotContains(t, env, entry)
		}
	}
}

func TestSubjectConnectionSampleLivePipe(t *testing.T) {
	bin, err := exec.LookPath("mitmdump")
	if err != nil {
		t.Skip("mitmdump required for live child gauge")
	}
	dir, err := os.MkdirTemp("", "gauge-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	addon, err := filepath.Abs("../../../mitmscripts/subject_runtime.py")
	require.NoError(t, err)
	subject := subjectLaunchHandoff()
	subject.SocketPath = filepath.Join(dir, "s")
	subject.TLSAdmission, subject.TLSCapacity, subject.ProcessTLSCapacity, subject.DrainTimeoutSeconds = true, 32, 32, 1
	cfg, err := WithSubjectRevision(Config{}, subject)
	require.NoError(t, err)
	t.Setenv("PYTHONUNBUFFERED", "")
	t.Setenv("PYTHONPATH", filepath.Dir(addon))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--listen-host", "127.0.0.1", "--listen-port", "0",
		"--set", "confdir="+dir, "--set", "connection_strategy=lazy", "--set", "http2=false", "-s", addon)
	cmd.Env = buildMitmdumpChildEnv(os.Environ(), dir, cfg)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { cancel(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		msg, ok := credentialProxyMessage(strings.TrimRight(lines.Text(), " \t\r"))
		if ok && msg == "credential proxy: tls-connections-v1 0 0" {
			require.NoError(t, ctx.Err())
			return
		}
	}
	t.Fatalf("no live connection sample on stdout (scan=%v, deadline=%v)", lines.Err(), ctx.Err())
}
