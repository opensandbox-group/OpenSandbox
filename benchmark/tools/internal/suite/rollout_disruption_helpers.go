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

package suite

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	rolloutPauseMemPIDPath   = "/dev/shm/bench-pause-mem.pid"
	rolloutPauseMemReadyPath = "/dev/shm/bench-pause-mem.ready"
)

// RolloutEgressContinuityResult summarizes in-guest Egress NetworkPolicy (allow + deny
// zero-escape) and Credential Vault Bearer header injection checks for a rollout phase.
type RolloutEgressContinuityResult struct {
	Enabled       bool `json:"enabled"`
	AllowTotal    int  `json:"allow_total"`
	AllowOK       int  `json:"allow_ok"`
	VaultTotal    int  `json:"vault_total"`
	VaultOK       int  `json:"vault_ok"`
	DenyTotal     int  `json:"deny_total"`
	DenyBlocked   int  `json:"deny_blocked"`
	PolicyEscapes int  `json:"policy_escapes"`
}

// RolloutInflightOpResult records one dedicated pre-SIGTERM FastPath RPC launched
// across the fast-sandbox-controller termination boundary.
type RolloutInflightOpResult struct {
	Kind         string  `json:"kind"` // create | pause | snapshot
	SandboxID    string  `json:"sandbox_id,omitempty"`
	SnapshotID   string  `json:"snapshot_id,omitempty"`
	LatencyMs    float64 `json:"latency_ms"`
	OK           bool    `json:"ok"`
	AsyncHandoff *bool   `json:"async_handoff,omitempty"`
	ErrorCode    string  `json:"error_code,omitempty"`
	ErrorDetail  string  `json:"error_detail,omitempty"`
}

// RolloutControllerInflightResult captures dedicated pre-SIGTERM in-flight FastPath RPC
// preservation alongside clean downtime rejection metrics during controller_rollout.
type RolloutControllerInflightResult struct {
	Attempted             int                       `json:"attempted"`
	Succeeded             int                       `json:"succeeded"`
	Aborted               int                       `json:"aborted"`
	AsyncHandoffAttempted int                       `json:"async_handoff_attempted"`
	AsyncHandoffSucceeded int                       `json:"async_handoff_succeeded"`
	DowntimeRejects       int                       `json:"downtime_rejects"`
	DowntimeRejectMs      report.LatencyDist        `json:"downtime_reject_ms"`
	Ops                   []RolloutInflightOpResult `json:"ops,omitempty"`
}

// detectLocalIPv4 returns the Runner Pod's own non-loopback IPv4 address so egress deny
// checks can probe a real reachable host:port outside the NetworkPolicy allowlist.
func detectLocalIPv4() string {
	for _, envKey := range []string{"POD_IP", "MY_POD_IP", "HOST_IP"} {
		if ip := net.ParseIP(strings.TrimSpace(os.Getenv(envKey))); ip != nil {
			if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() {
				return v4.String()
			}
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aErr := iface.Addrs()
		if aErr != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() {
				return v4.String()
			}
		}
	}
	return ""
}

// buildRolloutSurvivorNetworkPolicy builds a fail-closed default-deny NetworkPolicy
// permitting only echoHost so any policy drop immediately surfaces on deny probes.
func buildRolloutSurvivorNetworkPolicy(echoHost string) *opensandbox.NetworkPolicy {
	return &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress: []opensandbox.NetworkRule{
			{
				Action: "allow",
				Target: echoHost,
			},
		},
	}
}

// setupSurvivorCredentialVault configures an HTTPS Bearer Credential Vault binding for
// echoHost on sandboxID (matching egress's security invariant that live credentials are
// bound to HTTPS origins, never cleartext HTTP).
func setupSurvivorCredentialVault(ctx context.Context, lc *opensandbox.LifecycleClient, sandboxID, echoHost, secret string) error {
	req := opensandbox.CredentialVaultCreateRequest{
		Credentials: []opensandbox.Credential{
			{
				Name: "rollout-vault-token",
				Source: opensandbox.CredentialSource{
					Type:  opensandbox.CredentialSourceInline,
					Value: secret,
				},
			},
		},
		Bindings: []opensandbox.CredentialBinding{
			{
				Name: "rollout-echo",
				Match: opensandbox.CredentialMatch{
					Schemes: []opensandbox.CredentialScheme{opensandbox.CredentialSchemeHTTPS},
					Hosts:   []string{echoHost},
					Paths:   []string{"/*"},
				},
				Auth: opensandbox.CredentialAuth{
					Type:       opensandbox.CredentialAuthBearer,
					Credential: "rollout-vault-token",
				},
			},
		},
	}
	_, err := lc.CreateCredentialVault(ctx, sandboxID, req)
	return err
}

// verifySurvivorCredentialVault verifies end-to-end Credential Vault continuity through
// opensandbox-server -> fast-sandbox-controller -> fastlet-proxy -> egress sidecar:
//  1. GET /egress/vault confirms both credential and binding survived rollout / Resume
//  2. PATCH /egress/vault rotates the secret and confirms the live egress sidecar
//     accepts mutations and advances the vault revision monotonically.
func verifySurvivorCredentialVault(ctx context.Context, lc *opensandbox.LifecycleClient, sandboxID, rotatedSecret string) error {
	st, err := lc.GetCredentialVault(ctx, sandboxID)
	if err != nil {
		return fmt.Errorf("get credential vault: %w", err)
	}
	if st == nil {
		return fmt.Errorf("get credential vault returned nil state")
	}
	hasCred := false
	for _, c := range st.Credentials {
		if c.Name == "rollout-vault-token" {
			hasCred = true
			break
		}
	}
	hasBinding := false
	for _, b := range st.Bindings {
		if b.Name == "rollout-echo" {
			hasBinding = true
			break
		}
	}
	if !hasCred || !hasBinding {
		return fmt.Errorf("credential vault state incomplete (cred=%v binding=%v rev=%d)", hasCred, hasBinding, st.Revision)
	}
	patched, err := lc.PatchCredentialVault(ctx, sandboxID, opensandbox.CredentialVaultPatchRequest{
		Credentials: &opensandbox.CredentialMutationSet{
			Replace: []opensandbox.Credential{
				{
					Name: "rollout-vault-token",
					Source: opensandbox.CredentialSource{
						Type:  opensandbox.CredentialSourceInline,
						Value: rotatedSecret,
					},
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("patch credential vault rotation: %w", err)
	}
	if patched == nil || patched.Revision <= st.Revision {
		gotRev := -1
		if patched != nil {
			gotRev = patched.Revision
		}
		return fmt.Errorf("credential vault revision did not advance on rotation (before=%d after=%d)", st.Revision, gotRev)
	}
	return nil
}

// buildInVMPauseMemCommand launches a background guest Python process that allocates
// dirtyMiB of incompressible anonymous pages and records its PID + token in /dev/shm so
// post-Resume checks can verify live guest memory survived Pause -> Publish -> Resume.
func buildInVMPauseMemCommand(dirtyMiB int, token string) string {
	py := fmt.Sprintf(`import os, time
pidp, readyp, mib, tok = %q, %q, %d, %q
chunk_sz = 4 * 1024 * 1024
n_chunks = max(1, (mib + 3) // 4)
chunks = [os.urandom(chunk_sz) for _ in range(n_chunks)]
marker = tok.encode("utf-8")
with open(pidp, "w") as f:
    f.write(str(os.getpid()))
with open(readyp, "w") as f:
    f.write(tok)
while True:
    _ = len(chunks) + len(marker)
    time.sleep(1.0)
`, rolloutPauseMemPIDPath, rolloutPauseMemReadyPath, dirtyMiB, token)
	return fmt.Sprintf("python3 -c %s >/dev/null 2>&1", shellSingleQuote(py))
}

// buildInVMEgressVaultProbeCommand runs a single fast in-guest check verifying:
//  1. ALLOW: http://<echoHost>/echo returns HTTP 200
//  2. VAULT: echoed JSON "authorization" header matches expectedAuth
//  3. DENY (when denyURL != ""): http://<runnerPodIP>:<port>/echo is blocked (never 200)
func buildInVMEgressVaultProbeCommand(allowURL, denyURL, expectedAuth string) string {
	py := fmt.Sprintf(`import json, urllib.request
allow_url, deny_url, want_auth = %q, %q, %q
allow_ok = "FAIL"
vault_ok = "FAIL"
allow_err = ""
try:
    req = urllib.request.Request(allow_url, headers={"Connection": "close"})
    with urllib.request.urlopen(req, timeout=3.0) as r:
        body = r.read(4096).decode("utf-8", errors="replace")
        if r.status == 200:
            allow_ok = "OK"
            try:
                data = json.loads(body)
                got_auth = str(data.get("authorization", ""))
                if want_auth == "" or got_auth == want_auth:
                    vault_ok = "OK"
                else:
                    allow_err = "auth_mismatch:" + got_auth[:40]
            except Exception as e:
                allow_err = "json:" + str(e)[:40]
        else:
            allow_err = "status:" + str(r.status)
except Exception as e:
    allow_err = (type(e).__name__ + ":" + str(e).replace("\n", " "))[:80]
deny_res = "SKIP"
if deny_url:
    try:
        dreq = urllib.request.Request(deny_url, headers={"Connection": "close"})
        with urllib.request.urlopen(dreq, timeout=1.5) as dr:
            if dr.status == 200:
                deny_res = "ESCAPED"
            else:
                deny_res = "BLOCKED"
    except Exception:
        deny_res = "BLOCKED"
print(f"ALLOW={allow_ok}")
print(f"VAULT={vault_ok}")
print(f"DENY={deny_res}")
if allow_err:
    print(f"ERR={allow_err}")
`, allowURL, denyURL, expectedAuth)
	return fmt.Sprintf("python3 -c %s", shellSingleQuote(py))
}

type egressVaultProbeOutcome struct {
	AllowOK     bool
	VaultOK     bool
	DenyChecked bool
	DenyBlocked bool
	Escaped     bool
	ErrDetail   string
}

func parseEgressVaultProbeOutput(stdout string) egressVaultProbeOutcome {
	var out egressVaultProbeOutcome
	for _, raw := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "ALLOW="):
			out.AllowOK = strings.TrimPrefix(line, "ALLOW=") == "OK"
		case strings.HasPrefix(line, "VAULT="):
			out.VaultOK = strings.TrimPrefix(line, "VAULT=") == "OK"
		case strings.HasPrefix(line, "DENY="):
			val := strings.TrimPrefix(line, "DENY=")
			if val != "SKIP" && val != "" {
				out.DenyChecked = true
				out.DenyBlocked = val == "BLOCKED"
				out.Escaped = val == "ESCAPED"
			}
		case strings.HasPrefix(line, "ERR="):
			out.ErrDetail = strings.TrimPrefix(line, "ERR=")
		}
	}
	return out
}
