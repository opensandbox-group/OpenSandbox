//go:build linux

package checkpointagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// This opt-in preflight only reads real CRI inventory, runtime assets and CPU.
// It performs no import, checkpoint, Pod or runtime lifecycle call.
func TestNodeRuntimePreflightLive(t *testing.T) {
	if os.Getenv("OSB_TEST_NODE_RUNTIME_PREFLIGHT") != "1" {
		t.Skip("set OSB_TEST_NODE_RUNTIME_PREFLIGHT=1 for the read-only node preflight")
	}
	class := os.Getenv("OSB_TEST_NODE_RUNTIME_CLASS")
	evidence := os.Getenv("OSB_TEST_NODE_RUNTIME_EVIDENCE_DIR")
	require.NotEmpty(t, class)
	require.True(t, filepath.IsAbs(evidence), "an absolute task-owned evidence directory is required")
	require.NoError(t, os.MkdirAll(evidence, 0o700))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	w := &WarmAgent{Checkpoint: &Agent{ContainerdSocket: os.Getenv("OSB_TEST_CONTAINERD_SOCKET"), ContainerdNamespace: "k8s.io"}, BOM: NodeRestoreManifestInputProvider{
		Architecture:    os.Getenv("RESTORE_ARCHITECTURE"),
		FirecrackerPath: os.Getenv("FIRECRACKER_BIN"), JailerPath: os.Getenv("JAILER_BIN"),
		KernelPath: os.Getenv("GUEST_KERNEL_PATH"), RootfsPath: os.Getenv("GUEST_ROOTFS_PATH"),
		ShimPath: os.Getenv("KATA_SHIM_PATH"), AgentPath: os.Getenv("KATA_AGENT_PATH"),
	}}
	started := time.Now().UTC()
	measured, err := w.measureRuntime(ctx, class)
	failure := ""
	if err != nil {
		failure = err.Error()
	}
	output := struct {
		StartedAt    time.Time              `json:"startedAt"`
		WallSeconds  float64                `json:"wallSeconds"`
		RuntimeClass string                 `json:"runtimeClass"`
		ReadOnly     bool                   `json:"readOnly"`
		Measurement  WarmRuntimeMeasurement `json:"measurement"`
		Error        string                 `json:"error,omitempty"`
	}{started, time.Since(started).Seconds(), class, true, measured, failure}
	raw, marshalErr := json.MarshalIndent(output, "", "  ")
	require.NoError(t, marshalErr)
	require.NoError(t, os.WriteFile(filepath.Join(evidence, "runtime-preflight.json"), raw, 0o600))
	require.NoError(t, err)
	cpu, err := os.ReadFile("/proc/cpuinfo")
	require.NoError(t, err)
	hash, err := cpuFingerprint(cpu)
	require.NoError(t, err)
	require.Equal(t, hash, measured.Fingerprint.CPUFeatureSet)
	require.NoError(t, validateRuntimeFingerprint(measured.Fingerprint, class))
}
