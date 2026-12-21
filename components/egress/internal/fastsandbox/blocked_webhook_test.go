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

package fastsandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func inOriginDNSFixture(t *testing.T) bool {
	t.Helper()
	const childEnv = "OPENSANDBOX_TEST_DNS_EXEMPT_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), childEnv+"=1", constants.EnvNameserverExempt+"=127.0.0.1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return false
	}
	return true
}

func bindNamedSubject(t *testing.T, srv *fastSandboxPolicyServer, uid, sandboxName, ip, runtimeID, attID string, polJSON string) {
	t.Helper()
	quoted, err := json.Marshal(polJSON)
	require.NoError(t, err)
	setEnv := actionhandler.Envelope{
		APIVersion:   constants.ActionsAPIVersion,
		Operation:    actionhandler.OperationSetBinding,
		InvocationID: "inv-set-" + uid,
		Sandbox:      actionhandler.SandboxRef{UID: uid, Name: sandboxName, Namespace: "ns"},
		Revision: actionhandler.Revision{
			SpecGeneration:    1,
			RuntimeInstanceID: runtimeID,
			AttachmentID:      attID,
			RouteGeneration:   1,
		},
		Attachment: &actionhandler.Attachment{Network: actionhandler.NetworkAttachment{
			IP:          netip.MustParseAddr(ip),
			Gateway:     netip.MustParseAddr(testGW),
			PrivateCIDR: netip.MustParsePrefix("10.0.0.0/8"),
			HostVeth:    "veth-" + uid,
		}},
		Binding: &actionhandler.Binding{Input: json.RawMessage(quoted)},
	}
	rawSet, err := json.Marshal(setEnv)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, doAction(t, srv, string(rawSet)).Code)

	for seq, hookName := range []string{constants.HookRuntimeReady, constants.HookDataPlaneReady} {
		hookEnv := actionhandler.Envelope{
			APIVersion:   constants.ActionsAPIVersion,
			Operation:    actionhandler.OperationLifecycleHook,
			InvocationID: fmt.Sprintf("inv-hook-%s-%d", uid, seq),
			Sandbox:      actionhandler.SandboxRef{UID: uid, Name: sandboxName, Namespace: "ns"},
			Revision:     setEnv.Revision,
			Hook:         &actionhandler.Hook{Name: hookName, Sequence: uint64(seq + 1)},
		}
		rawHook, err := json.Marshal(hookEnv)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, doAction(t, srv, string(rawHook)).Code)
	}
}

func TestFastSandboxDenyWebhookAttributesPerSubjectSandboxIDAndLoadsLogSkip(t *testing.T) {
	if !inOriginDNSFixture(t) {
		return
	}
	t.Setenv(constants.EnvSandboxID, "")

	srv, reg, _ := fastSandboxTestServer(t)

	denyPol := `{"defaultAction":"deny","egress":[]}`
	bindNamedSubject(t, srv, "uid-a", "sbx-tenant-a", "127.0.0.1", "rt-a", "att-a", denyPol)
	bindNamedSubject(t, srv, "uid-b", "sbx-tenant-b", "10.244.1.20", "rt-b", "att-b", denyPol)

	selector := newFastSandboxQueryPolicySelector(reg, srv, nil)
	qpA, reasonA := selector(netip.MustParseAddr("127.0.0.1"))
	require.Empty(t, reasonA)
	require.NotNil(t, qpA)
	require.Equal(t, "sbx-tenant-a", qpA.SandboxID)

	qpB, reasonB := selector(netip.MustParseAddr("10.244.1.20"))
	require.Empty(t, reasonB)
	require.NotNil(t, qpB)
	require.Equal(t, "sbx-tenant-b", qpB.SandboxID)
	require.Equal(t, "uid-unmapped", srv.sandboxIDForSubject(subject.FromSandboxUID("uid-unmapped")))

	type webhookDelivery struct {
		Hostname  string `json:"hostname"`
		SandboxID string `json:"sandboxId"`
		Source    string `json:"source"`
	}
	var (
		deliveriesMu sync.Mutex
		deliveries   []webhookDelivery
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		var d webhookDelivery
		_ = json.Unmarshal(body, &d)
		deliveriesMu.Lock()
		deliveries = append(deliveries, d)
		deliveriesMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhookSrv.Close()

	dir := t.TempDir()
	hostsPath := filepath.Join(dir, "hosts")
	resolvPath := filepath.Join(dir, "resolv.conf")
	logSkipPath := filepath.Join(dir, "log_skip.always")
	badLogSkipPath := filepath.Join(dir, "bad_log_skip.always")
	require.NoError(t, os.WriteFile(hostsPath, []byte(""), 0o600))
	require.NoError(t, os.WriteFile(resolvPath, []byte("nameserver 127.0.0.1\n"), 0o600))
	require.NoError(t, os.WriteFile(logSkipPath, []byte("# noisy telemetry\nquiet.allowed.example\n*.internal.example\n"), 0o600))
	require.NoError(t, os.WriteFile(badLogSkipPath, []byte("10.0.0.1\n"), 0o600))

	probeLn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	proxyListenAddr := probeLn.LocalAddr().String()
	require.NoError(t, probeLn.Close())

	proxy, err := dnsproxy.NewWithResolvPath(policy.DefaultDenyPolicy(), proxyListenAddr, nil, nil, resolvPath)
	require.NoError(t, err)
	proxy.SetQueryPolicySelector(selector)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err = configureFastSandboxDNSExtras(ctx, proxy, badLogSkipPath, "", hostsPath, resolvPath)
	require.Error(t, err)
	_, err = configureFastSandboxDNSExtras(ctx, proxy, logSkipPath, "ftp://bad.webhook", hostsPath, resolvPath)
	require.Error(t, err)

	closeExtras, err := configureFastSandboxDNSExtras(ctx, proxy, logSkipPath, webhookSrv.URL, hostsPath, resolvPath)
	require.NoError(t, err)
	defer closeExtras()

	require.NoError(t, proxy.Start(ctx))
	defer func() { _ = proxy.Shutdown() }()

	client := &dns.Client{Timeout: 2 * time.Second}
	q1 := new(dns.Msg)
	q1.SetQuestion("denied-tenant-a.example.com.", dns.TypeA)
	resp1, _, err := client.Exchange(q1, proxyListenAddr)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNameError, resp1.Rcode)

	require.Equal(t, http.StatusOK, doAction(t, srv, removeBody(t, "uid-a", "rt-a", "att-a")).Code)
	bindNamedSubject(t, srv, "uid-c", "sbx-tenant-c", "127.0.0.1", "rt-c", "att-c", denyPol)

	q2 := new(dns.Msg)
	q2.SetQuestion("denied-tenant-c.example.com.", dns.TypeA)
	resp2, _, err := client.Exchange(q2, proxyListenAddr)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNameError, resp2.Rcode)

	require.Eventually(t, func() bool {
		deliveriesMu.Lock()
		defer deliveriesMu.Unlock()
		return len(deliveries) == 2
	}, 3*time.Second, 20*time.Millisecond)

	deliveriesMu.Lock()
	got := append([]webhookDelivery(nil), deliveries...)
	deliveriesMu.Unlock()
	require.Equal(t, []webhookDelivery{
		{Hostname: "denied-tenant-a.example.com", SandboxID: "sbx-tenant-a", Source: "opensandbox-egress"},
		{Hostname: "denied-tenant-c.example.com", SandboxID: "sbx-tenant-c", Source: "opensandbox-egress"},
	}, got)
}
