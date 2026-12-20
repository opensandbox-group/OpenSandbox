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

package shared

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestPolicyUtils(t *testing.T) {
	data, err := ReadBodyWithLimit(strings.NewReader("abc"), 3)
	require.NoError(t, err)
	require.Equal(t, "abc", string(data))

	_, err = ReadBodyWithLimit(strings.NewReader("abcd"), 3)
	require.Error(t, err)

	req := httptest.NewRequest(http.MethodPost, "/policy", strings.NewReader(`  {"defaultAction":"deny"}  `))
	raw, err := ReadPolicyRequestBody(req)
	require.NoError(t, err)
	require.Equal(t, `{"defaultAction":"deny"}`, raw)

	reqNoToken := httptest.NewRequest(http.MethodGet, "/policy", nil)
	require.True(t, AuthorizeToken(reqNoToken, ""))
	require.False(t, AuthorizeToken(reqNoToken, "secret"))

	reqWrongLen := httptest.NewRequest(http.MethodGet, "/policy", nil)
	reqWrongLen.Header.Set(constants.EgressAuthTokenHeader, "short")
	require.False(t, AuthorizeToken(reqWrongLen, "secret"))

	reqWrongVal := httptest.NewRequest(http.MethodGet, "/policy", nil)
	reqWrongVal.Header.Set(constants.EgressAuthTokenHeader, "secreX")
	require.False(t, AuthorizeToken(reqWrongVal, "secret"))

	reqOK := httptest.NewRequest(http.MethodGet, "/policy", nil)
	reqOK.Header.Set(constants.EgressAuthTokenHeader, "secret")
	require.True(t, AuthorizeToken(reqOK, "secret"))

	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusCreated, map[string]string{"ok": "yes"})
	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var payload map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	require.Equal(t, "yes", payload["ok"])

	require.Equal(t, "deny_all", ModeFromPolicy(nil))
	require.Equal(t, "allow_all", ModeFromPolicy(&policy.NetworkPolicy{DefaultAction: policy.ActionAllow}))
	require.Equal(t, "deny_all", ModeFromPolicy(&policy.NetworkPolicy{DefaultAction: policy.ActionDeny}))
	require.Equal(t, "enforcing", ModeFromPolicy(&policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress:        []policy.EgressRule{{Action: policy.ActionAllow, Target: "example.com"}},
	}))

	r1 := policy.EgressRule{Action: "allow", Target: "example.com", Ports: []int{443, 80}}
	r2 := policy.EgressRule{Action: "allow", Target: "example.com", Ports: []int{80, 443}}
	r3 := policy.EgressRule{Action: "allow", Target: "example.com", PortRanges: []policy.PortRange{{Lo: 8000, Hi: 8080}}}
	require.Equal(t, FingerprintRules(nil, []policy.EgressRule{r1}), FingerprintRules(nil, []policy.EgressRule{r2}))
	require.NotEqual(t, FingerprintRules(nil, []policy.EgressRule{r1}), FingerprintRules(nil, []policy.EgressRule{r3}))
}

func TestActiveVaultSnapshotHandlerAndETag(t *testing.T) {
	// Malformed If-None-Match -> 400
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/credential-vault/_active", nil)
	req.Header.Set("If-None-Match", "unquoted-tag")
	HandleActiveVaultSnapshot(rec, req, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// Invalid characters or oversized tag -> 400
	for _, bad := range []string{`"bad tag"`, `""`, `"` + strings.Repeat("a", 129) + `"`} {
		_, err := parseActiveVaultETag(bad)
		require.Error(t, err, "expected error for %q", bad)
	}

	// Nil store with valid header -> 404
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/credential-vault/_active", nil)
	HandleActiveVaultSnapshot(rec, req, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)

	// Populated store -> 200 with ETag, then 304 on matching If-None-Match.
	store := credentialvault.NewStore(nil, func() bool { return true })
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)
	require.NoError(t, err)
	_, err = store.Create(credentialvault.CreateRequest{
		Credentials: []credentialvault.Credential{
			{Name: "tok", Source: json.RawMessage(`{"type":"inline","value":"secret-1"}`)},
		},
		Bindings: []credentialvault.Binding{
			{
				Name:  "api",
				Match: credentialvault.Match{Hosts: []string{"api.example.com"}, Methods: []string{"GET"}, Paths: []string{"/*"}},
				Auth:  credentialvault.Auth{Type: "bearer", Credential: "tok"},
			},
		},
	}, pol)
	require.NoError(t, err)

	rec = httptest.NewRecorder()
	HandleActiveVaultSnapshot(rec, httptest.NewRequest(http.MethodGet, "/credential-vault/_active", nil), store)
	require.Equal(t, http.StatusOK, rec.Code)
	etag := rec.Header().Get("ETag")
	require.NotEmpty(t, etag)

	rec304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/credential-vault/_active", nil)
	req304.Header.Set("If-None-Match", etag)
	HandleActiveVaultSnapshot(rec304, req304, store)
	require.Equal(t, http.StatusNotModified, rec304.Code)
	require.Equal(t, etag, rec304.Header().Get("ETag"))
}

func TestHostResolverHelpers(t *testing.T) {
	dir := t.TempDir()
	snap := filepath.Join(dir, "resolv.conf")
	fallback := filepath.Join(dir, "fallback.conf")
	require.Equal(t, fallback, PreferSnapshotFile(snap, fallback))
	require.Equal(t, fallback, PreferSnapshotFile(dir, fallback), "directory must not be treated as snapshot file")
	require.NoError(t, os.WriteFile(snap, []byte("nameserver 1.1.1.1\n"), 0o600))
	require.Equal(t, snap, PreferSnapshotFile(snap, fallback))

	staticAddr := netip.MustParseAddr("198.51.100.10")
	staticResolver := NewForwardHostResolver([]netip.Addr{staticAddr}, []string{"example.com"}, func(context.Context, string) ([]nftables.ResolvedIP, error) {
		t.Fatal("static resolver must not call resolveDomain")
		return nil, nil
	}, nil)
	got, err := staticResolver(context.Background(), "example.com")
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{staticAddr}, got)

	var installed []nftables.ResolvedIP
	dynResolver := NewForwardHostResolver(
		nil,
		[]string{"first.example.", "second.example."},
		func(_ context.Context, name string) ([]nftables.ResolvedIP, error) {
			if name == "first.example." {
				return []nftables.ResolvedIP{
					{Addr: netip.MustParseAddr("127.0.0.1"), TTL: time.Minute},
					{Addr: netip.MustParseAddr("0.0.0.0"), TTL: time.Minute},
				}, nil
			}
			return []nftables.ResolvedIP{
				{Addr: netip.MustParseAddr("203.0.113.5"), TTL: time.Minute},
				{Addr: netip.MustParseAddr("203.0.113.5"), TTL: time.Minute},
			}, nil
		},
		func(_ context.Context, domain string, ips []nftables.ResolvedIP) error {
			require.Equal(t, "second.example.", domain)
			installed = append(installed, ips...)
			return nil
		},
	)
	got, err = dynResolver(context.Background(), "host")
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("203.0.113.5")}, got)
	require.Len(t, installed, 1)

	errResolver := NewForwardHostResolver(
		nil,
		[]string{"a.example."},
		func(context.Context, string) ([]nftables.ResolvedIP, error) {
			return []nftables.ResolvedIP{{Addr: netip.MustParseAddr("203.0.113.9")}}, nil
		},
		func(context.Context, string, []nftables.ResolvedIP) error {
			return errors.New("nft failed")
		},
	)
	_, err = errResolver(context.Background(), "host")
	require.ErrorContains(t, err, "nft failed")
}

func TestMitmSupervisorHelpers(t *testing.T) {
	require.Nil(t, ParseScriptPaths("   "))
	require.Equal(t, []string{"/a.py", "/b.py"}, ParseScriptPaths(" /a.py , , /b.py "))

	shutdown := make(chan struct{})
	require.True(t, WaitMitmRetry(context.Background(), shutdown, time.Millisecond))

	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	require.False(t, WaitMitmRetry(ctxCancel, shutdown, time.Second))

	closedShutdown := make(chan struct{})
	close(closedShutdown)
	require.False(t, WaitMitmRetry(context.Background(), closedShutdown, time.Second))

	// WaitWatchDone handles nil and closed channels cleanly.
	WaitWatchDone(nil, time.Millisecond)
	doneCh := make(chan struct{})
	close(doneCh)
	WaitWatchDone(doneCh, time.Second)

	// RestartWithBackoff caps exponential backoff at 30s and stops when retry returns false.
	var delays []time.Duration
	attempts := 0
	RestartWithBackoff(
		context.Background(),
		shutdown,
		func(_ context.Context, _ <-chan struct{}, d time.Duration) bool {
			delays = append(delays, d)
			return len(delays) < 7
		},
		func(int) (bool, error) {
			attempts++
			return false, errors.New("boom")
		},
	)
	require.Equal(t, 7, attempts)
	require.Equal(t, []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 30 * time.Second, 30 * time.Second,
	}, delays)

	// WatchMitmLoop ignores stale generation events and dispatches the live one.
	watchCtx, watchCancel := context.WithCancel(context.Background())
	watchShutdown := make(chan struct{})
	var shutdownCount atomic.Int32
	restartCh := make(chan ExitEvent, 2)
	watchDone := make(chan struct{})
	liveCh := make(chan ExitEvent, 1)

	WatchMitmLoop(
		watchCtx,
		watchShutdown,
		func() {
			if shutdownCount.Add(1) == 1 {
				close(watchShutdown)
			}
		},
		restartCh,
		watchDone,
		func() uint64 { return 2 },
		func(ev ExitEvent) { liveCh <- ev },
	)
	restartCh <- ExitEvent{Gen: 1, Err: errors.New("stale")}
	restartCh <- ExitEvent{Gen: 2, Err: errors.New("live")}
	select {
	case ev := <-liveCh:
		require.Equal(t, uint64(2), ev.Gen)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live exit event")
	}
	watchCancel()
	WaitWatchDone(watchDone, 2*time.Second)
	require.Eventually(t, func() bool {
		return shutdownCount.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)
}
