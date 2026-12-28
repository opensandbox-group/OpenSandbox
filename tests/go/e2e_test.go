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

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/require"
)

func getServerURL() string {
	if u := os.Getenv("OPENSANDBOX_URL"); u != "" {
		return u
	}
	return "http://localhost:8080"
}

func getDefaultImage() string {
	if img := os.Getenv("OPENSANDBOX_SANDBOX_DEFAULT_IMAGE"); img != "" {
		return img
	}
	return "opensandbox/code-interpreter:latest"
}

func TestE2E_FullLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := opensandbox.NewLifecycleClient(getServerURL()+"/v1", "")

	list, err := client.ListSandboxes(ctx, opensandbox.ListOptions{Page: 1, PageSize: 10})
	require.NoError(t, err)
	t.Logf("Initial sandbox count: %d", list.Pagination.TotalItems)

	sb, err := client.CreateSandbox(ctx, opensandbox.CreateSandboxRequest{
		Image: &opensandbox.ImageSpec{
			URI: getDefaultImage(),
		},
		Entrypoint: []string{"tail", "-f", "/dev/null"},
		ResourceLimits: map[string]string{
			"cpu":    "500m",
			"memory": "256Mi",
		},
		Env: map[string]string{"EXECD_API_GRACE_SHUTDOWN": "3s", "EXECD_JUPYTER_IDLE_POLL_INTERVAL": "200ms"},
		Metadata: map[string]string{
			"test": "go-e2e",
		},
	})
	require.NoError(t, err)
	t.Logf("Created sandbox: %s (state: %s)", sb.ID, sb.Status.State)

	require.NotEmpty(t, sb.ID)

	defer func() {
		t.Log("Cleaning up: deleting sandbox")
		_ = client.DeleteSandbox(context.Background(), sb.ID)
	}()

	var running *opensandbox.SandboxInfo
	for i := 0; i < 30; i++ {
		running, err = client.GetSandbox(ctx, sb.ID)
		require.NoError(t, err)
		t.Logf("  Poll %d: state=%s", i+1, running.Status.State)
		if running.Status.State == opensandbox.StateRunning {
			break
		}
		if running.Status.State == opensandbox.StateFailed || running.Status.State == opensandbox.StateTerminated {
			require.FailNow(t, fmt.Sprintf("Sandbox entered terminal state: %s (reason: %s, message: %s)",
				running.Status.State, running.Status.Reason, running.Status.Message))
		}
		time.Sleep(2 * time.Second)
	}

	require.NotNil(t, running)
	require.Equal(t, opensandbox.StateRunning, running.Status.State, "sandbox did not reach Running state within timeout")
	t.Logf("Sandbox is Running: %s", running.ID)

	endpoint, err := client.GetEndpoint(ctx, sb.ID, 44772, nil)
	require.NoError(t, err)
	t.Logf("Execd endpoint: %s", endpoint.Endpoint)

	require.NotEmpty(t, endpoint.Endpoint)

	execdURL := endpoint.Endpoint
	if !strings.HasPrefix(execdURL, "http") {
		execdURL = "http://" + execdURL
	}
	execdURL = strings.Replace(execdURL, "host.docker.internal", "localhost", 1)
	t.Logf("Normalized execd URL: %s", execdURL)

	execToken := ""
	if endpoint.Headers != nil {
		execToken = endpoint.Headers["X-EXECD-ACCESS-TOKEN"]
	}
	execClient := opensandbox.NewExecdClient(execdURL, execToken)

	// This test bypasses the SDK's high-level CreateSandbox helper (which calls
	// WaitUntilReady) and pings execd directly through the server-side proxy.
	// The state-Running flag is satisfied as soon as the container is up, but
	// execd's HTTP routes may register a few ms later and the proxy can drop
	// the very first connection it sees ("connection reset by peer"). Poll
	// until ping succeeds — real users go through CreateSandbox which already
	// handles this.
	require.Eventually(t, func() bool {
		return execClient.Ping(ctx) == nil
	}, 30*time.Second, 500*time.Millisecond, "execd ping never succeeded")
	t.Log("Execd ping: OK")

	var output strings.Builder
	err = execClient.RunCommand(ctx, opensandbox.RunCommandRequest{
		Command: "echo hello-from-go-e2e && python3 --version",
	}, func(event opensandbox.StreamEvent) error {
		t.Logf("  SSE event: type=%s data=%s", event.Event, event.Data)
		output.WriteString(event.Data)
		return nil
	})
	require.NoError(t, err)

	fileInfoMap, err := execClient.GetFileInfo(ctx, "/etc/os-release")
	require.NoError(t, err)
	for path, fi := range fileInfoMap {
		t.Logf("File info: path=%s size=%d", path, fi.Size)
	}

	metrics, err := execClient.GetMetrics(ctx)
	require.NoError(t, err)
	t.Logf("Metrics: cpu_count=%.0f mem_total=%.0fMiB", metrics.CPUCount, metrics.MemTotalMB)

	egressEndpoint, err := client.GetEndpoint(ctx, sb.ID, 18080, nil)
	if err != nil {
		t.Logf("GetEndpoint(egress): %v (skipping egress tests)", err)
	} else {
		egressURL := egressEndpoint.Endpoint
		if !strings.HasPrefix(egressURL, "http") {
			egressURL = "http://" + egressURL
		}
		egressURL = strings.Replace(egressURL, "host.docker.internal", "localhost", 1)

		egressToken := ""
		if egressEndpoint.Headers != nil {
			egressToken = egressEndpoint.Headers["OPENSANDBOX-EGRESS-AUTH"]
		}
		egressClient := opensandbox.NewEgressClient(egressURL, egressToken)

		policy, err := egressClient.GetPolicy(ctx)
		if err != nil {
			t.Logf("GetPolicy: %v (egress sidecar might not be ready)", err)
		} else {
			t.Logf("Egress policy: mode=%s defaultAction=%s rules=%d",
				policy.Mode, policy.Policy.DefaultAction, len(policy.Policy.Egress))
		}
	}

	err = client.DeleteSandbox(ctx, sb.ID)
	require.NoError(t, err)
	t.Log("Sandbox deleted successfully")

	deleted, err := client.GetSandbox(ctx, sb.ID)
	if err != nil {
		t.Logf("GetSandbox after delete: %v (expected)", err)
	} else {
		t.Logf("GetSandbox after delete: state=%s", deleted.Status.State)
	}

	fmt.Println("\n=== GO E2E TEST PASSED ===")
	fmt.Println("Lifecycle: create → poll → Running → execd ping → run command (SSE) → file info → metrics → egress → delete")
}

func TestE2E_PauseResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	config := opensandbox.ConnectionConfig{
		Domain:   strings.TrimPrefix(strings.TrimPrefix(getServerURL(), "http://"), "https://"),
		Protocol: "http",
		APIKey:   os.Getenv("OPENSANDBOX_API_KEY"),
	}

	sb, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
		Image:    getDefaultImage(),
		Env:      map[string]string{"EXECD_API_GRACE_SHUTDOWN": "3s", "EXECD_JUPYTER_IDLE_POLL_INTERVAL": "200ms"},
		Metadata: map[string]string{"test": "go-e2e-pause-resume"},
	})
	require.NoError(t, err)
	t.Logf("Created sandbox: %s", sb.ID())
	defer func() { _ = sb.Kill(context.Background()) }()

	require.True(t, sb.IsHealthy(ctx), "sandbox not healthy after creation")
	t.Log("Sandbox is healthy")

	exec, err := sb.RunCommand(ctx, "echo before-pause", nil)
	require.NoError(t, err)
	t.Logf("Pre-pause output: %s", exec.Text())

	require.NoError(t, sb.Pause(ctx))
	t.Log("Sandbox paused")

	info, err := sb.GetInfo(ctx)
	require.NoError(t, err)
	require.Equal(t, opensandbox.StatePaused, info.Status.State)
	t.Logf("Confirmed state: %s", info.Status.State)

	resumed, err := opensandbox.ResumeSandbox(ctx, config, sb.ID())
	require.NoError(t, err)
	t.Log("Sandbox resumed")

	require.True(t, resumed.IsHealthy(ctx), "sandbox not healthy after resume")

	exec2, err := resumed.RunCommand(ctx, "echo after-resume", nil)
	require.NoError(t, err)
	t.Logf("Post-resume output: %s", exec2.Text())

	require.NoError(t, resumed.Pause(ctx))
	t.Log("Sandbox paused again")

	resumed2, err := resumed.Resume(ctx)
	require.NoError(t, err)

	exec3, err := resumed2.RunCommand(ctx, "echo instance-resume", nil)
	require.NoError(t, err)
	t.Logf("Instance resume output: %s", exec3.Text())

	require.NoError(t, resumed2.Kill(ctx))
	t.Log("Sandbox killed — pause/resume e2e passed")
}

func TestE2E_ManualCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	config := opensandbox.ConnectionConfig{
		Domain:   strings.TrimPrefix(strings.TrimPrefix(getServerURL(), "http://"), "https://"),
		Protocol: "http",
		APIKey:   os.Getenv("OPENSANDBOX_API_KEY"),
	}

	sb, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
		Image:         getDefaultImage(),
		Env:           map[string]string{"EXECD_API_GRACE_SHUTDOWN": "3s", "EXECD_JUPYTER_IDLE_POLL_INTERVAL": "200ms"},
		ManualCleanup: true,
		Metadata:      map[string]string{"test": "go-e2e-manual-cleanup"},
	})
	require.NoError(t, err)
	t.Logf("Created sandbox: %s", sb.ID())
	defer func() { _ = sb.Kill(context.Background()) }()

	info, err := sb.GetInfo(ctx)
	require.NoError(t, err)

	require.Nil(t, info.ExpiresAt, "ManualCleanup sandbox must omit ExpiresAt")
	if info.ExpiresAt == nil {
		t.Log("Confirmed: ExpiresAt is nil (no auto-expiration)")
	}

	exec, err := sb.RunCommand(ctx, "echo manual-cleanup-works", nil)
	require.NoError(t, err)
	t.Logf("Output: %s", exec.Text())

	sbWithTimeout, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
		Image:    getDefaultImage(),
		Env:      map[string]string{"EXECD_API_GRACE_SHUTDOWN": "3s", "EXECD_JUPYTER_IDLE_POLL_INTERVAL": "200ms"},
		Metadata: map[string]string{"test": "go-e2e-with-timeout"},
	})
	require.NoError(t, err)
	defer func() { _ = sbWithTimeout.Kill(context.Background()) }()

	infoWithTimeout, err := sbWithTimeout.GetInfo(ctx)
	require.NoError(t, err)

	if infoWithTimeout.ExpiresAt == nil {
		t.Log("Warning: default sandbox also has nil ExpiresAt — server may not populate this field")
	} else {
		t.Logf("Default sandbox ExpiresAt: %v (confirms manual cleanup sandbox correctly omits it)", infoWithTimeout.ExpiresAt)
	}

	t.Log("Manual cleanup e2e passed")
}

func hasEgressRule(rules []opensandbox.NetworkRule, action, target string) bool {
	return slices.ContainsFunc(rules, func(r opensandbox.NetworkRule) bool {
		return r.Action == action && r.Target == target
	})
}

func hasPortScopedRule(rules []opensandbox.NetworkRule, action, target string, ports []int) bool {
	return slices.ContainsFunc(rules, func(r opensandbox.NetworkRule) bool {
		return r.Action == action && r.Target == target && slices.Equal(r.Ports, ports)
	})
}

func commandSucceeded(ctx context.Context, sb *opensandbox.Sandbox, cmd string) bool {
	exec, err := sb.RunCommand(ctx, cmd, nil)
	return err == nil && exec != nil && exec.Error == nil && (exec.ExitCode == nil || *exec.ExitCode == 0)
}

func requireEgressAllowed(t *testing.T, ctx context.Context, sb *opensandbox.Sandbox, url string) {
	t.Helper()
	cmd := fmt.Sprintf("curl -fsSI --max-time 10 %s >/dev/null", url)
	require.Eventually(t, func() bool {
		return commandSucceeded(ctx, sb, cmd)
	}, 45*time.Second, 2*time.Second, "expected %s to be allowed", url)
}

func requireEgressBlocked(t *testing.T, ctx context.Context, sb *opensandbox.Sandbox, url string) {
	t.Helper()
	cmd := fmt.Sprintf("curl -fsSI --max-time 8 %s >/dev/null", url)
	require.Eventually(t, func() bool {
		return !commandSucceeded(ctx, sb, cmd)
	}, 45*time.Second, 2*time.Second, "expected %s to be blocked", url)
}

func tcpConnectsInSandbox(ctx context.Context, sb *opensandbox.Sandbox, host string, port int) bool {
	cmd := fmt.Sprintf("timeout 5 bash -c 'echo > /dev/tcp/%s/%d' 2>/dev/null", host, port)
	return commandSucceeded(ctx, sb, cmd)
}

func createEgressSandbox(
	t *testing.T,
	ctx context.Context,
	cfg opensandbox.ConnectionConfig,
	policy *opensandbox.NetworkPolicy,
	metadata map[string]string,
) *opensandbox.Sandbox {
	t.Helper()
	sb, err := opensandbox.CreateSandbox(ctx, cfg, opensandbox.SandboxCreateOptions{
		Image:          getDefaultImage(),
		Env:            map[string]string{"EXECD_API_GRACE_SHUTDOWN": "3s", "EXECD_JUPYTER_IDLE_POLL_INTERVAL": "200ms"},
		ResourceLimits: getE2eSandboxResource(),
		NetworkPolicy:  policy,
		Metadata:       metadata,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = sb.Kill(context.Background())
		_ = sb.Close()
	})
	return sb
}

func TestE2E_NetworkPolicyCreate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	sb := createEgressSandbox(t, ctx, getConnectionConfig(t), &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress:        []opensandbox.NetworkRule{{Action: "allow", Target: "pypi.org"}},
	}, map[string]string{"test": "go-e2e-network-policy-create"})

	requireEgressBlocked(t, ctx, sb, "https://www.github.com")
	requireEgressAllowed(t, ctx, sb, "https://pypi.org")
}

func TestE2E_NetworkPolicyGetAndPatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	sb := createEgressSandbox(t, ctx, getConnectionConfig(t), &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress:        []opensandbox.NetworkRule{{Action: "allow", Target: "pypi.org"}},
	}, map[string]string{"test": "go-e2e-network-policy-patch"})

	initial, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, initial.Policy)
	require.Equal(t, "deny", initial.Policy.DefaultAction)
	require.True(t, hasEgressRule(initial.Policy.Egress, "allow", "pypi.org"))

	requireEgressBlocked(t, ctx, sb, "https://www.github.com")
	requireEgressAllowed(t, ctx, sb, "https://pypi.org")

	_, err = sb.PatchEgressRules(ctx, []opensandbox.NetworkRule{
		{Action: "allow", Target: "www.github.com"},
		{Action: "deny", Target: "pypi.org"},
	})
	require.NoError(t, err)

	patched, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, patched.Policy)
	require.True(t, hasEgressRule(patched.Policy.Egress, "allow", "www.github.com"))
	require.True(t, hasEgressRule(patched.Policy.Egress, "deny", "pypi.org"))

	requireEgressAllowed(t, ctx, sb, "https://www.github.com")
	requireEgressBlocked(t, ctx, sb, "https://pypi.org")
}

func TestE2E_NetworkPolicyPortScopedRules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cfg := getConnectionConfig(t)
	sb := createEgressSandbox(t, ctx, cfg, &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress: []opensandbox.NetworkRule{
			{Action: "allow", Target: "1.1.1.1", Ports: []int{443}},
			{Action: "allow", Target: "pypi.org"},
		},
	}, map[string]string{"test": "go-e2e-network-policy-ports"})

	initial, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, initial.Policy)
	require.True(t, hasPortScopedRule(initial.Policy.Egress, "allow", "1.1.1.1", []int{443}),
		"IP+ports rule must round-trip with its port scope")

	_, err = sb.PatchEgressRules(ctx, []opensandbox.NetworkRule{
		{Action: "deny", Ports: []int{25}},
		{Action: "allow", Ports: []int{53}},
	})
	require.NoError(t, err)

	patched, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, patched.Policy)
	require.True(t, hasPortScopedRule(patched.Policy.Egress, "deny", "", []int{25}), "port-only deny rule missing after PATCH")
	require.True(t, hasPortScopedRule(patched.Policy.Egress, "allow", "", []int{53}), "port-only allow rule missing after PATCH")
	require.True(t, hasPortScopedRule(patched.Policy.Egress, "allow", "1.1.1.1", []int{443}), "IP+ports rule must survive PATCH")
	require.True(t, hasEgressRule(patched.Policy.Egress, "allow", "pypi.org"), "domain rule must survive PATCH")

	// Domain + ports must be rejected server-side with HTTP 400.
	_, err = opensandbox.CreateSandbox(ctx, cfg, opensandbox.SandboxCreateOptions{
		Image:          getDefaultImage(),
		ResourceLimits: getE2eSandboxResource(),
		NetworkPolicy: &opensandbox.NetworkPolicy{
			DefaultAction: "deny",
			Egress:        []opensandbox.NetworkRule{{Action: "allow", Target: "example.com", Ports: []int{443}}},
		},
	})
	require.Error(t, err)
	var apiErr *opensandbox.APIError
	require.True(t, errors.As(err, &apiErr), "expected APIError for domain+ports, got %T: %v", err, err)
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)

	if strings.Contains(patched.EnforcementMode, "nft") || strings.Contains(patched.Mode, "nft") {
		require.Eventually(t, func() bool {
			return tcpConnectsInSandbox(ctx, sb, "1.1.1.1", 443)
		}, 45*time.Second, 2*time.Second, "TCP/443 to 1.1.1.1 must be allowed by IP+ports rule")
		require.Eventually(t, func() bool {
			return !tcpConnectsInSandbox(ctx, sb, "1.1.1.1", 80)
		}, 45*time.Second, 2*time.Second, "TCP/80 to 1.1.1.1 must be blocked by port scope")
	} else {
		t.Logf("mode=%s enforcementMode=%s: structural port-scoped assertions only", patched.Mode, patched.EnforcementMode)
	}
}

func TestE2E_NetworkPolicyDelete(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	sb := createEgressSandbox(t, ctx, getConnectionConfig(t), &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress: []opensandbox.NetworkRule{
			{Action: "allow", Target: "pypi.org"},
			{Action: "allow", Target: "www.github.com"},
		},
	}, map[string]string{"test": "go-e2e-network-policy-delete"})

	initial, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, initial.Policy)
	require.True(t, hasEgressRule(initial.Policy.Egress, "allow", "pypi.org"))
	require.True(t, hasEgressRule(initial.Policy.Egress, "allow", "www.github.com"))

	requireEgressAllowed(t, ctx, sb, "https://pypi.org")
	requireEgressAllowed(t, ctx, sb, "https://www.github.com")

	// Include a nonexistent target to verify DELETE idempotency.
	_, err = sb.DeleteEgressRules(ctx, []string{"www.github.com", "nonexistent.example.com"})
	require.NoError(t, err)

	deleted, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, deleted.Policy)
	require.Equal(t, "deny", deleted.Policy.DefaultAction)
	require.False(t, hasEgressRule(deleted.Policy.Egress, "allow", "www.github.com"))
	require.True(t, hasEgressRule(deleted.Policy.Egress, "allow", "pypi.org"))

	requireEgressBlocked(t, ctx, sb, "https://www.github.com")
	requireEgressAllowed(t, ctx, sb, "https://pypi.org")

	// Repeating DELETE must remain idempotent and leave remaining rules intact.
	_, err = sb.DeleteEgressRules(ctx, []string{"www.github.com"})
	require.NoError(t, err)
	unchanged, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, unchanged.Policy)
	require.Equal(t, deleted.Policy.Egress, unchanged.Policy.Egress)
}

func TestE2E_NetworkPolicyGetAndPatchWithServerProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	cfg := getConnectionConfig(t)
	cfg.UseServerProxy = true
	sb := createEgressSandbox(t, ctx, cfg, &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress:        []opensandbox.NetworkRule{{Action: "allow", Target: "pypi.org"}},
	}, map[string]string{"test": "go-e2e-network-policy-server-proxy"})

	endpoint, err := sb.GetEndpoint(ctx, opensandbox.DefaultEgressPort)
	require.NoError(t, err)
	require.Contains(t, endpoint.Endpoint, fmt.Sprintf("/sandboxes/%s/proxy/%d", sb.ID(), opensandbox.DefaultEgressPort))

	initial, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, initial.Policy)
	require.Equal(t, "deny", initial.Policy.DefaultAction)
	require.True(t, hasEgressRule(initial.Policy.Egress, "allow", "pypi.org"))

	requireEgressBlocked(t, ctx, sb, "https://www.github.com")
	requireEgressAllowed(t, ctx, sb, "https://pypi.org")

	_, err = sb.PatchEgressRules(ctx, []opensandbox.NetworkRule{
		{Action: "allow", Target: "www.github.com"},
		{Action: "deny", Target: "pypi.org"},
	})
	require.NoError(t, err)

	patched, err := sb.GetEgressPolicy(ctx)
	require.NoError(t, err)
	require.NotNil(t, patched.Policy)
	require.True(t, hasEgressRule(patched.Policy.Egress, "allow", "www.github.com"))
	require.True(t, hasEgressRule(patched.Policy.Egress, "deny", "pypi.org"))

	requireEgressAllowed(t, ctx, sb, "https://www.github.com")
	requireEgressBlocked(t, ctx, sb, "https://pypi.org")
}
