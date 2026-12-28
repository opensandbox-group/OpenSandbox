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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	defaultReadinessPollInterval = 10 * time.Millisecond
	defaultReadyTimeout          = 60 * time.Second
	defaultPauseTimeout          = 120 * time.Second
	defaultSandboxTTLSeconds     = 600
	defaultCleanupTimeout        = 15 * time.Second
	postResumeExecMaxAttempts    = 5
	postResumeExecRetryBackoff   = 150 * time.Millisecond
)

// CacheEvictor evicts node-side OverlayBD caches (fsb-vm blob-cache, manifest-cache,
// shared_snapfiles, and overlaybd-ublkd block cache) and re-warms /v1/pool to poolLow
// so ublk device cold-create is not conflated with storage cache misses (OSEP-0034 §3).
type CacheEvictor interface {
	EvictOverlayBDCaches(ctx context.Context, nodeName string) error
}

// NodeIsolator isolates the source node's fastlet(s) from FastPath placement so
// cross-node resume deterministically lands on a different node (OSEP-0034 §3).
type NodeIsolator interface {
	IsolateNodeFastlets(ctx context.Context, nodeName string) (restore func(context.Context) error, err error)
}

// NodeResolver resolves the Kubernetes node name where a sandbox is scheduled/running.
type NodeResolver interface {
	SandboxNode(ctx context.Context, sandboxID string) (string, error)
	// SandboxNodes returns known placements keyed by sandbox ID, even if some lookups fail.
	SandboxNodes(ctx context.Context, sandboxIDs []string) (map[string]string, error)
}

// PublishWaiter waits for a paused sandbox's background checkpoint upload (FSEP-0007
// runtime.state == "Publishing") to reach Published/Paused so destructive local actions
// such as cache eviction or source-node isolation do not violate Publishing affinity.
type PublishWaiter interface {
	WaitSandboxPublished(ctx context.Context, sandboxID string, pollInterval time.Duration) error
}

// PublishingPodObserver is an optional extension of PublishWaiter that samples Pod liveness
// right before each CR poll so callers can verify the source Fastlet Pod stays alive for the
// entire Publishing window without false positives if the Pod is deleted after Published.
type PublishingPodObserver interface {
	WaitSandboxPublishedWithObserver(
		ctx context.Context,
		sandboxID string,
		pollInterval time.Duration,
		probePodAlive func(context.Context) (alive bool, checked bool),
	) (podPreserved bool, checkedAny bool, err error)
}

// RolloutTriggerOptions configures cluster rollout disruption operations invoked by rollout-disruption.
type RolloutTriggerOptions struct {
	PoolName          string
	DaemonSetName     string
	DeploymentName    string
	NodeName          string
	Timeout           time.Duration
	ColocationHold    time.Duration
	BlockedObserve    time.Duration
	PollInterval      time.Duration
	RelaxAntiAffinity bool
	AllowPreDrain     bool
	OnBeforePatch     func()
	OnColocationReady func(ctx context.Context, poolName string) error
}

// RolloutTriggerResult summarizes a completed or timed-out cluster rollout disruption.
type RolloutTriggerResult struct {
	Scenario                    string    `json:"scenario"`
	Target                      string    `json:"target"`
	TargetNode                  string    `json:"target_node,omitempty"`
	DurationSeconds             float64   `json:"duration_seconds"`
	AffectedPods                []string  `json:"affected_pods,omitempty"`
	RolloutCompleted            bool      `json:"rollout_completed"`
	Detail                      string    `json:"detail,omitempty"`
	UpgradePhases               []string  `json:"upgrade_phases,omitempty"`
	FinalUpgradePhase           string    `json:"final_upgrade_phase,omitempty"`
	SurgeReadySeconds           float64   `json:"surge_ready_seconds,omitempty"`
	DrainCompleteSeconds        float64   `json:"drain_complete_seconds,omitempty"`
	PoolFastletPodsUnchanged    *bool     `json:"pool_fastlet_pods_unchanged,omitempty"`
	PoolRevisionUnchanged       *bool     `json:"pool_revision_unchanged,omitempty"`
	UnexpectedFastletPodChanges int       `json:"unexpected_fastlet_pod_changes,omitempty"`
	OldPodsDraining             int       `json:"old_pods_draining,omitempty"`
	BlockedLivelockDetected     bool      `json:"blocked_livelock_detected,omitempty"`
	ControllerPatchAt           time.Time `json:"controller_patch_at,omitempty"`
	ControllerTermAt            time.Time `json:"controller_term_at,omitempty"`
	ControllerReadyAt           time.Time `json:"controller_ready_at,omitempty"`
	OldFastletPods              []string  `json:"old_fastlet_pods,omitempty"`
	NewFastletPods              []string  `json:"new_fastlet_pods,omitempty"`
	DrainingOldPods             []string  `json:"draining_old_pods,omitempty"`
}

// SandboxPlacement identifies which Fastlet Pod and node currently host a Sandbox.
type SandboxPlacement struct {
	FastletPodName string
	FastletPodUID  string
	NodeName       string
}

// PoolRolloutSession coordinates a staged ResourceAware SandboxPool rollout so the
// benchmark can hold survivors on draining old Pods, run Pause/Resume migration, and
// verify old Pod cleanup before completion.
type PoolRolloutSession interface {
	Target() string
	OldFastletPods() []string
	WaitDraining(ctx context.Context, timeout time.Duration) (*RolloutTriggerResult, error)
	OldPodsAlive(ctx context.Context) (int, error)
	PodAlive(ctx context.Context, podName string) (bool, error)
	WaitPodsDeleted(ctx context.Context, podNames []string, timeout time.Duration) error
	WaitCompleted(ctx context.Context, timeout time.Duration) (*RolloutTriggerResult, error)
	Finish(rollback bool) error
}

// NodeDrainSession coordinates a real Kubernetes node maintenance cordon + drain cycle
// (cordon node -> caller migrates/pauses survivors -> graceful Fastlet Pod eviction with
// SIGTERM -> verify zero scheduling on drained node -> uncordon & wait for Fastlet restore).
type NodeDrainSession interface {
	TargetNode() string
	FastletPods() []string
	PodAlive(ctx context.Context, podName string) (bool, error)
	EvictFastletPods(ctx context.Context, timeout time.Duration) error
	Finish(ctx context.Context) error
}

// RolloutTrigger executes controlled cluster disruption scenarios (controller-only rollout,
// SandboxPool rollout / blocked observation, same-node multi-Fastlet co-location, or
// firecracker-runtime DaemonSet rolling restart).
type RolloutTrigger interface {
	TriggerRollout(ctx context.Context, scenario string, opts RolloutTriggerOptions) (*RolloutTriggerResult, error)
}

// StagedPoolRolloutTrigger is an optional extension implemented by cluster RolloutTriggers
// that support staged SandboxPool rollout observation, node drain, and sandbox Fastlet placement lookups.
type StagedPoolRolloutTrigger interface {
	PreparePoolRolloutTarget(ctx context.Context, opts RolloutTriggerOptions) (poolName string, isTemp bool, cleanup func() error, err error)
	PrepareColocationNode(ctx context.Context, poolName, nodeName string) (restore func() error, err error)
	PoolFastletPods(ctx context.Context, poolName string) ([]string, error)
	BeginPoolRollout(ctx context.Context, opts RolloutTriggerOptions) (PoolRolloutSession, error)
	BeginNodeDrain(ctx context.Context, poolName, nodeName string) (NodeDrainSession, error)
	SandboxPlacement(ctx context.Context, sandboxID string) (*SandboxPlacement, error)
}

// MetricsSnapshotter captures before/after white-box OverlayBD and Prometheus metric deltas.
type MetricsSnapshotter interface {
	BeforeSuite(ctx context.Context, suiteName string) error
	AfterSuite(ctx context.Context, suiteName string) (*report.OverlayBDMetrics, map[string]float64, error)
}

// StepTelemetrySnapshot holds a synchronized point-in-time host memory,
// Firecracker smaps_rollup PSS/RSS, daemon RSS, and CPU/Load snapshot.
// Its per-node memory maps contain only nodes with all three valid readings.
type StepTelemetrySnapshot struct {
	MemTotalMiB            float64            `json:"mem_total_mib,omitempty"`
	MemAvailableMiB        float64            `json:"mem_available_mib,omitempty"`
	CachedMiB              float64            `json:"cached_mib,omitempty"`
	BuffersMiB             float64            `json:"buffers_mib,omitempty"`
	SlabMiB                float64            `json:"slab_mib,omitempty"`
	SReclaimableMiB        float64            `json:"sreclaimable_mib,omitempty"`
	SUnreclaimMiB          float64            `json:"sunreclaim_mib,omitempty"`
	FCPIDCount             int                `json:"fc_pid_count,omitempty"`
	FCPssTotalMiB          float64            `json:"fc_pss_total_mib,omitempty"`
	FCPssAvgMiB            float64            `json:"fc_pss_avg_mib,omitempty"`
	FCRssTotalMiB          float64            `json:"fc_rss_total_mib,omitempty"`
	FCRssAvgMiB            float64            `json:"fc_rss_avg_mib,omitempty"`
	FastletRSSMiB          float64            `json:"fastlet_rss_mib,omitempty"`
	EgressRSSMiB           float64            `json:"egress_rss_mib,omitempty"`
	UblkdRSSMiB            float64            `json:"ublkd_rss_mib,omitempty"`
	ProxyRSSMiB            float64            `json:"proxy_rss_mib,omitempty"`
	CPUUtilPct             float64            `json:"cpu_util_pct,omitempty"`
	Load1m                 float64            `json:"load_1m,omitempty"`
	CPUPressureSomeAvg60   float64            `json:"cpu_psi_some_avg60,omitempty"`
	MemPressureFullAvg60   float64            `json:"mem_psi_full_avg60,omitempty"`
	PerNodeMemAvailableMiB map[string]float64 `json:"per_node_mem_available_mib,omitempty"`
	PerNodeSlabMiB         map[string]float64 `json:"per_node_slab_mib,omitempty"`
	PerNodeSUnreclaimMiB   map[string]float64 `json:"per_node_sunreclaim_mib,omitempty"`
}

// StepTelemetrySampler captures synchronous host memory and process snapshots
// (used by density-ramp baseline + per-step telemetry and high-density-soak).
type StepTelemetrySampler interface {
	Snapshot(ctx context.Context) (*StepTelemetrySnapshot, error)
}

// ScopedStepTelemetrySampler collects telemetry on targetNodes and includes
// per-node memory readings from any additional memoryNodes.
type ScopedStepTelemetrySampler interface {
	StepTelemetrySampler
	SnapshotNodes(ctx context.Context, targetNodes, memoryNodes []string) (*StepTelemetrySnapshot, error)
}

// StepTelemetrySamplerFunc adapts a function to StepTelemetrySampler.
type StepTelemetrySamplerFunc func(ctx context.Context) (*StepTelemetrySnapshot, error)

func (f StepTelemetrySamplerFunc) Snapshot(ctx context.Context) (*StepTelemetrySnapshot, error) {
	return f(ctx)
}

// FastletPodRef identifies one running Fastlet Pod hosting an egress sidecar.
type FastletPodRef struct {
	Namespace string `json:"namespace"`
	PodName   string `json:"pod_name"`
	NodeName  string `json:"node_name"`
	PodIP     string `json:"pod_ip,omitempty"`
}

// EgressContainerTelemetry mirrors cgroup/proc/nft counters sampled inside a Fastlet Pod container.
type EgressContainerTelemetry struct {
	Timestamp       time.Time `json:"timestamp"`
	CPUUsageUsec    int64     `json:"cpu_usage_usec"`
	CPUUserUsec     int64     `json:"cpu_user_usec,omitempty"`
	CPUSystemUsec   int64     `json:"cpu_system_usec,omitempty"`
	NrPeriods       int64     `json:"nr_periods,omitempty"`
	NrThrottled     int64     `json:"nr_throttled,omitempty"`
	ThrottledUsec   int64     `json:"throttled_usec,omitempty"`
	CgroupMemMiB    float64   `json:"cgroup_mem_mib,omitempty"`
	PrimaryRSSMiB   float64   `json:"primary_rss_mib,omitempty"`
	PrimaryOpenFDs  int64     `json:"primary_open_fds,omitempty"`
	PrimaryThreads  int64     `json:"primary_threads,omitempty"`
	MitmRSSMiB      float64   `json:"mitm_rss_mib,omitempty"`
	MitmOpenFDs     int64     `json:"mitm_open_fds,omitempty"`
	MitmThreads     int64     `json:"mitm_threads,omitempty"`
	MitmPIDCount    int       `json:"mitm_pid_count,omitempty"`
	Goroutines      float64   `json:"goroutines,omitempty"`
	PromCPUSeconds  float64   `json:"prom_cpu_seconds,omitempty"`
	NftFastLines    int64     `json:"nft_fast_sandbox_lines,omitempty"`
	NftMitmLines    int64     `json:"nft_mitm_lines,omitempty"`
	NftGatewayLines int64     `json:"nft_gateway_dns_lines,omitempty"`
}

// EgressPodTelemetrySnapshot holds a synchronized egress + fastlet snapshot from one Fastlet Pod.
type EgressPodTelemetrySnapshot struct {
	Timestamp time.Time                `json:"timestamp"`
	Namespace string                   `json:"namespace"`
	PodName   string                   `json:"pod_name"`
	NodeName  string                   `json:"node_name,omitempty"`
	Egress    EgressContainerTelemetry `json:"egress"`
	Fastlet   EgressContainerTelemetry `json:"fastlet"`
	Warnings  []string                 `json:"warnings,omitempty"`
}

// EgressDenyFirstTiming records one parsed OnRegistered enforcement timing entry from egress logs.
type EgressDenyFirstTiming struct {
	SubjectUID    string  `json:"subject_uid"`
	TotalMs       float64 `json:"total_ms"`
	DenyFirstMs   float64 `json:"deny_first_ms"`
	DNSRedirectMs float64 `json:"dns_redirect_ms"`
	MitmMs        float64 `json:"mitm_ms"`
}

// EgressScaleTelemetry provides white-box single-fastlet egress/fastlet telemetry and log inspection.
type EgressScaleTelemetry interface {
	ListFastletPods(ctx context.Context) ([]FastletPodRef, error)
	SnapshotPod(ctx context.Context, namespace, podName string) (*EgressPodTelemetrySnapshot, error)
	ReadDenyFirstLogs(ctx context.Context, namespace, podName string, since time.Time) ([]EgressDenyFirstTiming, error)
}

// SoftReclaimPoolConfig configures a temporary single-Fastlet ResourceAware pool.
type SoftReclaimPoolConfig struct {
	Mode                  string
	EnableSoftReclaim     bool
	TargetBudgetMiB       int
	MinSlots              int
	TemplateVCPUs         int
	TemplateMemoryMiB     int
	OvercommitMemoryRatio float64
	FastletImage          string
	TargetNode            string
}

// SoftReclaimPoolInfo describes the active temporary SandboxPool and Fastlet Pod.
type SoftReclaimPoolInfo struct {
	PoolName, Namespace, FastletPodName, NodeName, KernelVersion, FastletImage string
	BudgetMiB, SandboxMemoryMiB, MaxSlots                                      int
	// CollectPromDeltas computes Prometheus metric deltas on this temporary Fastlet Pod
	// relative to its post-ready baseline; must be called before cleanup deletes the pool.
	CollectPromDeltas func(ctx context.Context) (map[string]float64, error)
}

// SoftReclaimMetrics holds point-in-time Fastlet cgroup and L1 reclaim metrics.
type SoftReclaimMetrics struct {
	AggregateMemoryMiB, AggregateLimitMiB              float64
	BalloonInflatedMiB                                 float64
	ReclaimedBytesBalloon, ReclaimedBytesCgroup        float64
	GuestOOMEvents, HostOOMEvents, WaitDeflateTimeouts int64
	MetricsPresent, EffectiveMemory, AdmissionBlocked  bool
}

// SoftReclaimOps manages single-node isolation, temporary bounded-budget SandboxPools, and Fastlet metrics.
type SoftReclaimOps interface {
	PrepareNode(ctx context.Context) (nodeName string, restore func(context.Context) error, err error)
	CreateTempPool(ctx context.Context, cfg SoftReclaimPoolConfig) (*SoftReclaimPoolInfo, func(context.Context) error, error)
	ScrapeFastlet(ctx context.Context, namespace, podName string, includeEffectiveMem bool) (*SoftReclaimMetrics, error)
}

// NodeLiveSample exposes cached 2-second single-node host readings from LoadSampler
// without triggering synchronous per-PID smaps_rollup exec scans.
type NodeLiveSample struct {
	NodeName             string  `json:"node_name,omitempty"`
	CPUUtilPct           float64 `json:"cpu_util_pct,omitempty"`
	CPUIOWaitPct         float64 `json:"cpu_iowait_pct,omitempty"`
	Load1m               float64 `json:"load_1m,omitempty"`
	MemTotalMiB          float64 `json:"mem_total_mib,omitempty"`
	MemAvailableMiB      float64 `json:"mem_available_mib,omitempty"`
	SlabMiB              float64 `json:"slab_mib,omitempty"`
	SUnreclaimMiB        float64 `json:"sunreclaim_mib,omitempty"`
	CPUPressureSomeAvg10 float64 `json:"cpu_psi_some_avg10,omitempty"`
	CPUPressureSomeAvg60 float64 `json:"cpu_psi_some_avg60,omitempty"`
	MemPressureFullAvg10 float64 `json:"mem_psi_full_avg10,omitempty"`
	MemPressureFullAvg60 float64 `json:"mem_psi_full_avg60,omitempty"`
	IOPressureFullAvg10  float64 `json:"io_psi_full_avg10,omitempty"`
	HostOOMKills         int64   `json:"host_oom_kills,omitempty"`
	PodCgroupOOMKills    int64   `json:"pod_cgroup_oom_kills,omitempty"`
	StateRootFreeGiB     float64 `json:"stateroot_free_gib,omitempty"`
	ActiveUblkDevices    int     `json:"active_ublk_devices,omitempty"`
	FirecrackerPIDCount  int     `json:"firecracker_pid_count,omitempty"`
}

// DaemonContainerHealth captures live container readiness, restart count, and OOMKilled history.
type DaemonContainerHealth struct {
	PodName               string `json:"pod_name"`
	ContainerName         string `json:"container_name"`
	Ready                 bool   `json:"ready"`
	State                 string `json:"state"`
	RestartCount          int32  `json:"restart_count"`
	LastTerminationReason string `json:"last_termination_reason,omitempty"`
	OOMKilled             bool   `json:"oom_killed,omitempty"`
}

// OOMBlastRadiusSnapshot captures cgroup v2 OOM isolation vs. daemon/host survival on a Fastlet node.
type OOMBlastRadiusSnapshot struct {
	Timestamp                time.Time               `json:"timestamp"`
	NodeName                 string                  `json:"node_name"`
	NodeReady                bool                    `json:"node_ready"`
	NodeMemoryPressure       bool                    `json:"node_memory_pressure"`
	FastletPodName           string                  `json:"fastlet_pod_name"`
	FastletPodPhase          string                  `json:"fastlet_pod_phase"`
	FastletPodReady          bool                    `json:"fastlet_pod_ready"`
	RuntimePodName           string                  `json:"runtime_pod_name,omitempty"`
	RuntimePodReady          bool                    `json:"runtime_pod_ready"`
	Containers               []DaemonContainerHealth `json:"containers,omitempty"`
	TotalRestarts            int32                   `json:"total_restarts"`
	AnyContainerOOMKilled    bool                    `json:"any_container_oom_killed"`
	SandboxCgroupMemMiB      float64                 `json:"sandbox_cgroup_mem_mib,omitempty"`
	SandboxCgroupLimitMiB    float64                 `json:"sandbox_cgroup_limit_mib,omitempty"`
	SandboxCgroupMaxEvents   int64                   `json:"sandbox_cgroup_max_events,omitempty"`
	SandboxCgroupOOMEvents   int64                   `json:"sandbox_cgroup_oom_events"`
	SandboxCgroupOOMKills    int64                   `json:"sandbox_cgroup_oom_kills"`
	SiblingContainerOOMKills int64                   `json:"sibling_container_oom_kills"`
	PodOuterLocalOOMKills    int64                   `json:"pod_outer_local_oom_kills"`
	HostVmstatOOMKills       int64                   `json:"host_vmstat_oom_kills"`
	HostMemTotalMiB          float64                 `json:"host_mem_total_mib,omitempty"`
	HostMemAvailableMiB      float64                 `json:"host_mem_available_mib,omitempty"`
	CgroupProbeSucceeded     bool                    `json:"cgroup_probe_succeeded"`
	Warnings                 []string                `json:"warnings,omitempty"`
}

// AllHealthy reports whether the host node, Fastlet Pod (fastlet/egress/fastlet-proxy), and
// firecracker-runtime Pod (firecracker-agent/overlaybd-ublkd/janitor) are all present and Ready.
// Pre-existing container restart/OOM history in LastTerminationState is evaluated as a delta
// against a baseline snapshot via ContainerDelta.
func (s *OOMBlastRadiusSnapshot) AllHealthy() bool {
	if s == nil {
		return false
	}
	if !s.NodeReady || s.NodeMemoryPressure || !s.FastletPodReady {
		return false
	}
	if s.RuntimePodName == "" || !s.RuntimePodReady {
		return false
	}
	for _, c := range s.Containers {
		if !c.Ready || c.State != "running" {
			return false
		}
	}
	return true
}

// ContainerDelta compares container restart counts and OOMKilled states against base so
// pre-existing LastTerminationState OOM history on long-lived DaemonSet pods does not
// false-fail clean runs while any new restart, new OOM kill, or runtime Pod replacement is caught.
func (s *OOMBlastRadiusSnapshot) ContainerDelta(base *OOMBlastRadiusSnapshot) (restarts int32, newOOMKilled bool, runtimePodReplaced bool) {
	if s == nil {
		return 0, false, false
	}
	if base != nil && base.RuntimePodName != "" && s.RuntimePodName != "" && s.RuntimePodName != base.RuntimePodName {
		runtimePodReplaced = true
	}
	type ctrKey struct{ pod, ctr string }
	baseByKey := make(map[ctrKey]DaemonContainerHealth)
	if base != nil {
		for _, c := range base.Containers {
			baseByKey[ctrKey{c.PodName, c.ContainerName}] = c
		}
	}
	for _, c := range s.Containers {
		if base == nil {
			restarts += c.RestartCount
			if c.OOMKilled {
				newOOMKilled = true
			}
			continue
		}
		bc, existed := baseByKey[ctrKey{c.PodName, c.ContainerName}]
		if !existed {
			restarts += c.RestartCount
			if c.OOMKilled {
				newOOMKilled = true
			}
			continue
		}
		var delta int32
		if c.RestartCount > bc.RestartCount {
			delta = c.RestartCount - bc.RestartCount
			restarts += delta
		}
		if c.OOMKilled && (c.State == "terminated" || delta > 0 || !bc.OOMKilled) {
			newOOMKilled = true
		}
	}
	return restarts, newOOMKilled, runtimePodReplaced
}

// VolumeClaimMeta represents parsed fields from a volume claim's meta.json.
type VolumeClaimMeta struct {
	Missing       bool   `json:"missing,omitempty"`
	NeedsRecovery bool   `json:"needs_recovery"`
	RawJSON       string `json:"raw_json,omitempty"`
}

// VolumeE2fsckResult holds exit code and tail output from offline `e2fsck -fn`.
type VolumeE2fsckResult struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output,omitempty"`
}

// VolumeStoreHealth summarizes claim directories, `.deleting-*` dirs, and `.seeds` images.
type VolumeStoreHealth struct {
	ClaimCount       int      `json:"claim_count"`
	DeletingDirCount int      `json:"deleting_dir_count"`
	Seeds            []string `json:"seeds,omitempty"`
}

// DeletedFastletInfo holds pre-delete identity and pool baseline for a force-deleted Fastlet Pod.
type DeletedFastletInfo struct {
	PodName         string
	PoolName        string
	NodeName        string
	UID             string
	ExistingPodUIDs map[string]struct{}
}

// VolumeOps provides driver-agnostic cluster and volume-store inspection/fault primitives
// for opt-in virtio-blk volume suites.
type VolumeOps interface {
	VolumeReadyNodes(ctx context.Context) ([]string, error)
	SandboxUID(ctx context.Context, sandboxID string) (string, error)
	SandboxFastletPod(ctx context.Context, sandboxID string) (string, error)
	RunE2fsck(ctx context.Context, storeRoot, claim string) (*VolumeE2fsckResult, error)
	ReadClaimMeta(ctx context.Context, storeRoot, claim string) (*VolumeClaimMeta, error)
	ListClaimLeases(ctx context.Context, storeRoot, claim string) ([]string, error)
	ClaimExists(ctx context.Context, storeRoot, name string) (bool, error)
	RemoveClaimDir(ctx context.Context, storeRoot, name string) error
	StoreHealth(ctx context.Context, storeRoot string) (*VolumeStoreHealth, error)
	InjectOrphanArtifacts(ctx context.Context, storeRoot, staleClaim, freshClaim, staleDeleting, freshDeleting, fakeNode string, staleAge, freshAge time.Duration) error
	ForceDeleteFastletPod(ctx context.Context, podName string) (*DeletedFastletInfo, error)
	WaitFastletReplacementReady(ctx context.Context, killed *DeletedFastletInfo, timeout time.Duration) error
	RestartController(ctx context.Context, deploymentName string, timeout time.Duration) error
	ScrapeNodeMetrics(ctx context.Context, port int) map[string]string
}

// BenchHooks carries optional cluster-level hooks injected by the worker/integrator.
// All fields are optional; suites degrade gracefully or report when a hook is absent.
type BenchHooks struct {
	CacheEvictor            CacheEvictor
	NodeIsolator            NodeIsolator
	NodeResolver            NodeResolver
	PublishWaiter           PublishWaiter
	RolloutTrigger          RolloutTrigger
	MetricsSnapshotter      MetricsSnapshotter
	SoakLoadSampler         SoakLoadSampler
	StepTelemetrySampler    StepTelemetrySampler
	EgressScaleTelemetry    EgressScaleTelemetry
	SoftReclaimOps          SoftReclaimOps
	VolumeOps               VolumeOps
	OOMBlastRadiusInspector func(ctx context.Context, fastletNS, fastletPodName, nodeName string) (*OOMBlastRadiusSnapshot, error)
	NodeLiveSampler         func(nodeName string) (NodeLiveSample, bool)
	ActiveSandboxReporter   func(count int)
	SoakNodeMemoryMiB       int
	SoakNodeMemorySource    string
	RequireNodeMemory       bool
	WakeResumeCounter       func(ctx context.Context) (int64, error)
	WaitForPoolReplenished  func(ctx context.Context) error
	TemplateID              string
	EgressEchoHost          string
	DefaultCreateExtensions map[string]string
	DefaultCreateEnv        map[string]string
}

type benchHooksContextKey struct{}

// WithBenchHooks attaches optional BenchHooks to ctx for suites to consume without
// requiring RunContext schema changes.
func WithBenchHooks(ctx context.Context, hooks BenchHooks) context.Context {
	return context.WithValue(ctx, benchHooksContextKey{}, hooks)
}

// BenchHooksFromContext extracts BenchHooks previously attached via WithBenchHooks.
func BenchHooksFromContext(ctx context.Context) BenchHooks {
	if ctx == nil {
		return BenchHooks{}
	}
	if h, ok := ctx.Value(benchHooksContextKey{}).(BenchHooks); ok {
		return h
	}
	return BenchHooks{}
}

// SuiteOption configures optional suite dependencies (such as BenchHooks for tests or worker wiring).
type SuiteOption func(*suiteConfig)

type suiteConfig struct {
	hooks BenchHooks
}

// WithSuiteHooks supplies BenchHooks directly to a suite constructor.
func WithSuiteHooks(hooks BenchHooks) SuiteOption {
	return func(c *suiteConfig) {
		c.hooks = hooks
	}
}

func resolveHooks(ctx context.Context, cfg suiteConfig) BenchHooks {
	merged := BenchHooksFromContext(ctx)
	if cfg.hooks.CacheEvictor != nil {
		merged.CacheEvictor = cfg.hooks.CacheEvictor
	}
	if cfg.hooks.NodeIsolator != nil {
		merged.NodeIsolator = cfg.hooks.NodeIsolator
	}
	if cfg.hooks.NodeResolver != nil {
		merged.NodeResolver = cfg.hooks.NodeResolver
	}
	if cfg.hooks.PublishWaiter != nil {
		merged.PublishWaiter = cfg.hooks.PublishWaiter
	}
	if cfg.hooks.RolloutTrigger != nil {
		merged.RolloutTrigger = cfg.hooks.RolloutTrigger
	}
	if cfg.hooks.MetricsSnapshotter != nil {
		merged.MetricsSnapshotter = cfg.hooks.MetricsSnapshotter
	}
	if cfg.hooks.SoakLoadSampler != nil {
		merged.SoakLoadSampler = cfg.hooks.SoakLoadSampler
	}
	if cfg.hooks.StepTelemetrySampler != nil {
		merged.StepTelemetrySampler = cfg.hooks.StepTelemetrySampler
	}
	if cfg.hooks.EgressScaleTelemetry != nil {
		merged.EgressScaleTelemetry = cfg.hooks.EgressScaleTelemetry
	}
	if cfg.hooks.SoftReclaimOps != nil {
		merged.SoftReclaimOps = cfg.hooks.SoftReclaimOps
	}
	if cfg.hooks.VolumeOps != nil {
		merged.VolumeOps = cfg.hooks.VolumeOps
	}
	if cfg.hooks.OOMBlastRadiusInspector != nil {
		merged.OOMBlastRadiusInspector = cfg.hooks.OOMBlastRadiusInspector
	}
	if cfg.hooks.NodeLiveSampler != nil {
		merged.NodeLiveSampler = cfg.hooks.NodeLiveSampler
	}
	if cfg.hooks.ActiveSandboxReporter != nil {
		merged.ActiveSandboxReporter = cfg.hooks.ActiveSandboxReporter
	}
	if cfg.hooks.SoakNodeMemoryMiB > 0 {
		merged.SoakNodeMemoryMiB = cfg.hooks.SoakNodeMemoryMiB
	}
	if cfg.hooks.SoakNodeMemorySource != "" {
		merged.SoakNodeMemorySource = cfg.hooks.SoakNodeMemorySource
	}
	if cfg.hooks.RequireNodeMemory {
		merged.RequireNodeMemory = true
	}
	if cfg.hooks.WakeResumeCounter != nil {
		merged.WakeResumeCounter = cfg.hooks.WakeResumeCounter
	}
	if cfg.hooks.WaitForPoolReplenished != nil {
		merged.WaitForPoolReplenished = cfg.hooks.WaitForPoolReplenished
	}
	if cfg.hooks.TemplateID != "" {
		merged.TemplateID = cfg.hooks.TemplateID
	}
	if len(cfg.hooks.DefaultCreateExtensions) > 0 {
		merged.DefaultCreateExtensions = mergeStringMap(merged.DefaultCreateExtensions, cfg.hooks.DefaultCreateExtensions)
	}
	if len(cfg.hooks.DefaultCreateEnv) > 0 {
		merged.DefaultCreateEnv = mergeStringMap(merged.DefaultCreateEnv, cfg.hooks.DefaultCreateEnv)
	}
	if cfg.hooks.EgressEchoHost != "" {
		merged.EgressEchoHost = cfg.hooks.EgressEchoHost
	}
	return merged
}

// ClientOption configures a BenchClient.
type ClientOption func(*BenchClient)

// WithClientHooks attaches BenchHooks to a BenchClient.
func WithClientHooks(hooks BenchHooks) ClientOption {
	return func(c *BenchClient) {
		c.hooks = hooks
	}
}

// WithClientLogger sets the structured logger on a BenchClient.
func WithClientLogger(logger *slog.Logger) ClientOption {
	return func(c *BenchClient) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// BenchClient wraps sdks/sandbox/go lifecycle & execd clients with benchmark-grade
// timing (exact t_api_ack with Running vs Pending classification, 429/Retry-After detection,
// 10ms guest /ping polling for t_first_ping, and first-exec verification).
type BenchClient struct {
	cfg       opensandbox.ConnectionConfig
	lifecycle *opensandbox.LifecycleClient
	hooks     BenchHooks
	logger    *slog.Logger
}

// NewBenchClient constructs a BenchClient from an opensandbox.ConnectionConfig.
func NewBenchClient(cfg opensandbox.ConnectionConfig, opts ...ClientOption) *BenchClient {
	clientOpts := buildSDKClientOpts(cfg, true, cfg.Headers)
	baseURL := cfg.GetBaseURL() + "/" + opensandbox.APIVersion
	// Disable SDK endpoint cache so post-resume endpoint lookups never observe stale routes.
	lc := opensandbox.NewLifecycleClientWithCache(baseURL, cfg.GetAPIKey(), nil, clientOpts...)

	bc := &BenchClient{
		cfg:       cfg,
		lifecycle: lc,
		logger:    slog.Default(),
	}
	for _, opt := range opts {
		opt(bc)
	}
	return bc
}

// Lifecycle returns the underlying SDK LifecycleClient.
func (c *BenchClient) Lifecycle() *opensandbox.LifecycleClient {
	return c.lifecycle
}

// Hooks returns the configured BenchHooks.
func (c *BenchClient) Hooks() BenchHooks {
	return c.hooks
}

// CreateOptions configures a single benchmark sandbox creation + readiness probe.
type CreateOptions struct {
	TemplateID            string
	SnapshotID            string
	Image                 string
	TimeoutSeconds        int
	ResourceLimits        opensandbox.ResourceLimits
	Metadata              map[string]string
	Env                   map[string]string
	Extensions            map[string]string
	NetworkPolicy         *opensandbox.NetworkPolicy
	CredentialProxy       *opensandbox.CredentialProxyConfig
	Volumes               []opensandbox.Volume
	ReadinessPollInterval time.Duration
	ReadyTimeout          time.Duration
	FirstExecCommand      string
	SkipFirstExec         bool
}

// CreateResult captures detailed black-box lifecycle timings for a sandbox create.
type CreateResult struct {
	SandboxID         string
	AckState          string // "Running" or "Pending"
	APIAckMs          float64
	EndpointResolveMs float64
	FirstPingMs       float64
	FirstExecMs       float64
	ExecMs            float64
	ExecOutput        string
	Execd             *opensandbox.ExecdClient
	StatusCode        int
	Is429             bool
	RetryAfter        time.Duration
	ErrorCode         string
}

// ExecResult captures command execution output and latency.
type ExecResult struct {
	Stdout     string
	Stderr     string
	ExitCode   int
	HasExit    bool
	DurationMs float64
}

// PauseResult captures timings for an async Pause operation.
type PauseResult struct {
	APIAckMs float64
	TotalMs  float64
}

// ResumeResult captures timings for an async Resume operation.
type ResumeResult struct {
	APIAckMs    float64
	FirstPingMs float64
	Execd       *opensandbox.ExecdClient
}

const (
	// Template metadata keys shared between `opensandbox-bench env up` and `worker run`
	// so `opensandbox-bench run` reliably adopts the pre-built golden template.
	TemplateManagedByKey   = "app.kubernetes.io/managed-by"
	TemplateManagedByValue = "opensandbox-bench"
	TemplateRoleKey        = "bench.opensandbox.io/role"
	TemplateRoleGolden     = "golden"
)

// ResolveTemplateID determines the golden template ID to use for sandbox creation.
// Priority: BenchHooks.TemplateID -> profile.Extensions["templateId"] -> best Succeeded
// template from GET /v1/templates (preferring env up's golden OverlayBD template matching baseImage).
// Returns "" if none exists so callers can fall back to direct image creation.
func (c *BenchClient) ResolveTemplateID(ctx context.Context, prof *profile.BenchmarkProfile) (string, error) {
	if c.hooks.TemplateID != "" {
		return c.hooks.TemplateID, nil
	}
	if prof != nil && prof.Extensions != nil {
		if v, ok := prof.Extensions["templateId"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), nil
		}
	}

	resp, err := c.lifecycle.ListTemplates(ctx, opensandbox.ListTemplatesOptions{PageSize: 200})
	if err != nil {
		// Servers without /v1/templates or direct-image test servers may return 404/405.
		var apiErr *opensandbox.APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusMethodNotAllowed) {
			return "", nil
		}
		return "", err
	}

	wantImage := ""
	wantDiskGiB := 0
	if prof != nil {
		wantImage = prof.Stack.Template.BaseImage
		wantDiskGiB = prof.Stack.Template.DiskGiB
		if wantDiskGiB <= 0 {
			wantDiskGiB = prof.Stack.FastSandbox.Runtime.OverlayBD.PoolSizeGB
		}
	}
	return PickBestSucceededTemplate(resp.Items, wantImage, wantDiskGiB), nil
}

// PickBestSucceededTemplate selects the highest-priority Succeeded template from items.
// It prioritizes OverlayBD templates matching preferredImage (and wantDiskGiB when > 0)
// that were tagged as the golden benchmark template by `opensandbox-bench env up`, then
// any OverlayBD match, then any Succeeded OverlayBD template, and finally any Succeeded template.
func PickBestSucceededTemplate(items []opensandbox.TemplateInfo, preferredImage string, wantDiskGiB int) string {
	bestID := ""
	bestScore := 0
	for _, tpl := range items {
		if tpl.Status.Phase != opensandbox.TemplatePhaseSucceeded || strings.TrimSpace(tpl.TemplateID) == "" {
			continue
		}
		if !profile.TemplateDiskMatches(tpl.ResourceLimits["disk"], wantDiskGiB) {
			continue
		}
		score := scoreTemplateCandidate(tpl, preferredImage)
		if score > bestScore {
			bestScore = score
			bestID = tpl.TemplateID
		}
	}
	return bestID
}

// PickPendingOverlayBDTemplate returns an in-flight (Pending/Building) OverlayBD template
// matching preferredImage (and wantDiskGiB when > 0, preferring golden benchmark templates)
// so a worker can wait for an already-running `env up` build instead of creating a duplicate template.
func PickPendingOverlayBDTemplate(items []opensandbox.TemplateInfo, preferredImage string, wantDiskGiB int) string {
	bestID := ""
	bestScore := 0
	for _, tpl := range items {
		if tpl.Format != opensandbox.TemplateFormatOverlayBD || strings.TrimSpace(tpl.TemplateID) == "" {
			continue
		}
		if tpl.Status.Phase != opensandbox.TemplatePhasePending && tpl.Status.Phase != opensandbox.TemplatePhaseBuilding {
			continue
		}
		if !profile.TemplateDiskMatches(tpl.ResourceLimits["disk"], wantDiskGiB) {
			continue
		}
		if preferredImage != "" && !templateImageMatches(tpl.Image, preferredImage) && !isGoldenBenchTemplate(tpl) {
			continue
		}
		score := scoreTemplateCandidate(tpl, preferredImage)
		if score > bestScore {
			bestScore = score
			bestID = tpl.TemplateID
		}
	}
	return bestID
}

func scoreTemplateCandidate(tpl opensandbox.TemplateInfo, preferredImage string) int {
	isOverlayBD := tpl.Format == opensandbox.TemplateFormatOverlayBD
	if !isOverlayBD {
		return 1
	}
	imgMatch := preferredImage != "" && templateImageMatches(tpl.Image, preferredImage)
	golden := isGoldenBenchTemplate(tpl)
	managed := tpl.Metadata[TemplateManagedByKey] == TemplateManagedByValue

	switch {
	case imgMatch && golden:
		return 6
	case imgMatch && managed:
		return 5
	case imgMatch:
		return 4
	case golden:
		return 3
	default:
		return 2
	}
}

func isGoldenBenchTemplate(tpl opensandbox.TemplateInfo) bool {
	return tpl.Metadata[TemplateRoleKey] == TemplateRoleGolden &&
		tpl.Metadata[TemplateManagedByKey] == TemplateManagedByValue
}

func templateImageMatches(actual, preferred string) bool {
	actual = strings.TrimSpace(actual)
	preferred = strings.TrimSpace(preferred)
	if actual == "" || preferred == "" {
		return false
	}
	if actual == preferred {
		return true
	}
	// Handle mirror-prefixed image references (e.g. registry.example.com/python:3.12-bookworm vs python:3.12-bookworm).
	return strings.HasSuffix(actual, "/"+preferred)
}

// CreateSandbox executes POST /v1/sandboxes, records exact t_api_ack and Running/Pending
// ack state, polls guest /ping at ReadinessPollInterval for t_first_ping, and optionally
// runs a first-exec command for t_first_exec.
func (c *BenchClient) CreateSandbox(ctx context.Context, opts CreateOptions) (*CreateResult, error) {
	res := &CreateResult{}

	timeoutSec := opts.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = defaultSandboxTTLSeconds
	}
	pollInterval := opts.ReadinessPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultReadinessPollInterval
	}
	readyTimeout := opts.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = defaultReadyTimeout
	}

	req := opensandbox.CreateSandboxRequest{
		Timeout:         &timeoutSec,
		Env:             opts.Env,
		Metadata:        opts.Metadata,
		Extensions:      opts.Extensions,
		NetworkPolicy:   opts.NetworkPolicy,
		CredentialProxy: opts.CredentialProxy,
		Volumes:         opts.Volumes,
	}
	if opts.SnapshotID != "" {
		req.SnapshotID = opts.SnapshotID
		if len(opts.ResourceLimits) > 0 {
			req.ResourceLimits = opts.ResourceLimits
		}
		applyDefaultCreateHooks(&req, c.hooks)
	} else if opts.TemplateID != "" {
		req.TemplateID = opts.TemplateID
		applyDefaultCreateHooks(&req, c.hooks)
	} else {
		image := opts.Image
		if image == "" {
			image = "ubuntu:22.04"
		}
		req.Image = &opensandbox.ImageSpec{URI: image}
		req.Entrypoint = opensandbox.DefaultEntrypoint
		if len(opts.ResourceLimits) > 0 {
			req.ResourceLimits = opts.ResourceLimits
		} else {
			req.ResourceLimits = opensandbox.DefaultResourceLimits
		}
	}

	tStart := time.Now()
	info, err := c.lifecycle.CreateSandbox(ctx, req)
	res.APIAckMs = msSince(tStart)
	if err != nil {
		res.ErrorCode, res.StatusCode, res.Is429, res.RetryAfter = ClassifyError(err)
		return res, err
	}

	res.SandboxID = info.ID
	if info.Status.State == opensandbox.StateRunning {
		res.AckState = string(opensandbox.StateRunning)
	} else {
		res.AckState = string(opensandbox.StatePending)
	}

	execd, resolveAt, err := c.waitFirstPingTimed(ctx, info.ID, pollInterval, readyTimeout)
	if !resolveAt.IsZero() {
		res.EndpointResolveMs = float64(resolveAt.Sub(tStart).Microseconds()) / 1000.0
	}
	if err != nil {
		res.ErrorCode, res.StatusCode, res.Is429, res.RetryAfter = ClassifyError(err)
		return res, fmt.Errorf("wait first ping for sandbox %s: %w", info.ID, err)
	}
	res.FirstPingMs = msSince(tStart)
	res.Execd = execd

	if !opts.SkipFirstExec {
		cmd := opts.FirstExecCommand
		if cmd == "" {
			cmd = "echo opensandbox-bench-ok"
		}
		execRes, err := c.ExecCommand(ctx, execd, cmd)
		if err != nil {
			res.ErrorCode, res.StatusCode, res.Is429, res.RetryAfter = ClassifyError(err)
			return res, fmt.Errorf("first exec for sandbox %s: %w", info.ID, err)
		}
		res.FirstExecMs = msSince(tStart)
		res.ExecMs = execRes.DurationMs
		res.ExecOutput = execRes.Stdout
	}

	return res, nil
}

// WaitFirstPing resolves the sandbox execd endpoint and polls GET /ping every pollInterval
// until a 200 OK is observed or timeout expires.
func (c *BenchClient) WaitFirstPing(ctx context.Context, sandboxID string, pollInterval, timeout time.Duration) (*opensandbox.ExecdClient, error) {
	execd, _, err := c.waitFirstPingTimed(ctx, sandboxID, pollInterval, timeout)
	return execd, err
}

func (c *BenchClient) waitFirstPingTimed(ctx context.Context, sandboxID string, pollInterval, timeout time.Duration) (*opensandbox.ExecdClient, time.Time, error) {
	if pollInterval <= 0 {
		pollInterval = defaultReadinessPollInterval
	}
	if timeout <= 0 {
		timeout = defaultReadyTimeout
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		execd     *opensandbox.ExecdClient
		resolveAt time.Time
		lastErr   error
	)
	for {
		if err := waitCtx.Err(); err != nil {
			if lastErr != nil {
				return nil, resolveAt, fmt.Errorf("readiness timeout (%w): last error: %v", err, lastErr)
			}
			return nil, resolveAt, err
		}

		if execd == nil {
			resolved, err := c.ResolveExecd(waitCtx, sandboxID)
			if err != nil {
				lastErr = err
				if !isRetryableReadinessError(err) {
					return nil, resolveAt, err
				}
				if err := sleepWithContext(waitCtx, pollInterval); err != nil {
					return nil, resolveAt, fmt.Errorf("readiness timeout (%w): last error: %v", err, lastErr)
				}
				continue
			}
			execd = resolved
			if resolveAt.IsZero() {
				resolveAt = time.Now()
			}
		}

		if err := execd.Ping(waitCtx); err == nil {
			return execd, resolveAt, nil
		} else {
			lastErr = err
			// If the endpoint itself returned 404/410 or route error, re-resolve on next tick.
			var apiErr *opensandbox.APIError
			if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusGone) {
				execd = nil
			}
		}

		if err := sleepWithContext(waitCtx, pollInterval); err != nil {
			return nil, resolveAt, fmt.Errorf("readiness timeout (%w): last error: %v", err, lastErr)
		}
	}
}

// ResolveExecd fetches the execd endpoint for sandboxID from opensandbox-server and
// constructs a direct (or server-proxied) ExecdClient.
func (c *BenchClient) ResolveExecd(ctx context.Context, sandboxID string) (*opensandbox.ExecdClient, error) {
	useProxy := c.cfg.UseServerProxy
	ep, err := c.lifecycle.GetEndpoint(ctx, sandboxID, opensandbox.DefaultExecdPort, &useProxy)
	if err != nil {
		return nil, err
	}

	execdURL := c.cfg.RewriteEndpointURL(ep.Endpoint)
	if !strings.HasPrefix(execdURL, "http://") && !strings.HasPrefix(execdURL, "https://") {
		execdURL = c.cfg.GetProtocol() + "://" + execdURL
	}

	headers := mergeDataPlaneHeaders(c.cfg, ep.Headers)
	opts := buildSDKClientOpts(c.cfg, false, headers)
	return opensandbox.NewExecdClient(execdURL, "", opts...), nil
}

// ExecCommand executes a foreground shell command via execd and collects stdout, stderr, and exit code.
func (c *BenchClient) ExecCommand(ctx context.Context, execd *opensandbox.ExecdClient, command string) (*ExecResult, error) {
	return c.runCommand(ctx, execd, opensandbox.RunCommandRequest{Command: command})
}

// ExecCommandWithRetry runs ExecCommand up to maxAttempts times, retrying with
// backoff on transient HTTP 503 / upstream-unavailable route-settle errors.
func (c *BenchClient) ExecCommandWithRetry(
	ctx context.Context,
	execd *opensandbox.ExecdClient,
	command string,
	maxAttempts int,
	backoff time.Duration,
) (*ExecResult, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var (
		res *ExecResult
		err error
	)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		res, err = c.ExecCommand(ctx, execd, command)
		if err == nil {
			return res, nil
		}
		if attempt == maxAttempts || !isTransientExecError(err) {
			return res, err
		}
		if backoff > 0 {
			if sleepErr := sleepWithContext(ctx, backoff); sleepErr != nil {
				return res, err
			}
		}
	}
	return res, err
}

func isTransientExecError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *opensandbox.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "503") || strings.Contains(lower, "service unavailable")
}

// ExecBackground starts a background shell command via execd.
func (c *BenchClient) ExecBackground(ctx context.Context, execd *opensandbox.ExecdClient, command string) (*ExecResult, error) {
	return c.runCommand(ctx, execd, opensandbox.RunCommandRequest{Command: command, Background: true})
}

func (c *BenchClient) runCommand(ctx context.Context, execd *opensandbox.ExecdClient, req opensandbox.RunCommandRequest) (*ExecResult, error) {
	if execd == nil {
		return nil, fmt.Errorf("execd client is nil")
	}

	tStart := time.Now()
	var (
		stdoutLines []string
		stderrLines []string
		exitCode    int
		hasExit     bool
		execErrMsg  string
		completed   bool
	)

	err := execd.RunCommand(ctx, req, func(event opensandbox.StreamEvent) error {
		if event.Data == "" {
			return nil
		}
		var ev struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ExitCode *int   `json:"exit_code,omitempty"`
			Error    *struct {
				EName    string `json:"ename,omitempty"`
				EValue   string `json:"evalue,omitempty"`
				ExitCode *int   `json:"exit_code,omitempty"`
			} `json:"error,omitempty"`
			EName  string `json:"ename,omitempty"`
			EValue string `json:"evalue,omitempty"`
		}
		if json.Unmarshal([]byte(event.Data), &ev) != nil {
			stdoutLines = append(stdoutLines, event.Data)
			return nil
		}
		switch ev.Type {
		case "stdout":
			stdoutLines = append(stdoutLines, ev.Text)
		case "stderr":
			stderrLines = append(stderrLines, ev.Text)
		case "execution_complete":
			completed = true
			if ev.ExitCode != nil {
				exitCode = *ev.ExitCode
				hasExit = true
			}
		case "error":
			if ev.Error != nil {
				execErrMsg = strings.TrimSpace(ev.Error.EName + ": " + ev.Error.EValue)
				if ev.Error.ExitCode != nil {
					exitCode = *ev.Error.ExitCode
					hasExit = true
				}
			} else {
				execErrMsg = strings.TrimSpace(ev.EName + ": " + ev.EValue)
			}
		}
		return nil
	})

	res := &ExecResult{
		Stdout:     strings.Join(stdoutLines, "\n"),
		Stderr:     strings.Join(stderrLines, "\n"),
		ExitCode:   exitCode,
		HasExit:    hasExit,
		DurationMs: msSince(tStart),
	}
	if err != nil {
		return res, err
	}
	if execErrMsg != "" {
		return res, fmt.Errorf("execd command error: %s", execErrMsg)
	}
	if !req.Background && !completed && len(stdoutLines) == 0 && len(stderrLines) == 0 {
		return res, opensandbox.ErrIncompleteCommand
	}
	if hasExit && exitCode != 0 {
		return res, fmt.Errorf("command exited with code %d (stderr=%q)", exitCode, res.Stderr)
	}
	return res, nil
}

// PauseImmediate issues POST /v1/sandboxes/{id}/pause and returns as soon as the API acknowledges
// (entering RuntimePublishing on FSEP-0007 or Paused on synchronous backends) without waiting for
// background OCI upload completion.
func (c *BenchClient) PauseImmediate(ctx context.Context, sandboxID string) (*PauseResult, error) {
	tStart := time.Now()
	if err := c.lifecycle.PauseSandbox(ctx, sandboxID); err != nil {
		return &PauseResult{APIAckMs: msSince(tStart)}, err
	}
	ackMs := msSince(tStart)
	return &PauseResult{APIAckMs: ackMs, TotalMs: ackMs}, nil
}

// Pause issues POST /v1/sandboxes/{id}/pause and polls GET /v1/sandboxes/{id} until state == Paused.
func (c *BenchClient) Pause(ctx context.Context, sandboxID string, pollInterval, timeout time.Duration) (*PauseResult, error) {
	if pollInterval <= 0 {
		pollInterval = defaultReadinessPollInterval
	}
	if timeout <= 0 {
		timeout = defaultPauseTimeout
	}

	tStart := time.Now()
	if err := c.lifecycle.PauseSandbox(ctx, sandboxID); err != nil {
		return &PauseResult{APIAckMs: msSince(tStart)}, err
	}
	apiAckMs := msSince(tStart)

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		info, err := c.lifecycle.GetSandbox(waitCtx, sandboxID)
		if err != nil {
			return &PauseResult{APIAckMs: apiAckMs, TotalMs: msSince(tStart)}, err
		}
		switch info.Status.State {
		case opensandbox.StatePaused:
			return &PauseResult{APIAckMs: apiAckMs, TotalMs: msSince(tStart)}, nil
		case opensandbox.StateFailed, opensandbox.StateTerminated:
			return &PauseResult{APIAckMs: apiAckMs, TotalMs: msSince(tStart)},
				fmt.Errorf("sandbox %s entered terminal state %s while pausing (%s)", sandboxID, info.Status.State, info.Status.Reason)
		}
		if err := sleepWithContext(waitCtx, pollInterval); err != nil {
			return &PauseResult{APIAckMs: apiAckMs, TotalMs: msSince(tStart)}, fmt.Errorf("pause timeout for sandbox %s: %w", sandboxID, err)
		}
	}
}

// Resume issues POST /v1/sandboxes/{id}/resume and polls guest /ping at pollInterval
// until the restored sandbox answers 200 OK (authoritative t_first_ping).
func (c *BenchClient) Resume(ctx context.Context, sandboxID string, pollInterval, timeout time.Duration) (*ResumeResult, error) {
	if pollInterval <= 0 {
		pollInterval = defaultReadinessPollInterval
	}
	if timeout <= 0 {
		timeout = defaultReadyTimeout
	}

	tStart := time.Now()
	if err := c.lifecycle.ResumeSandbox(ctx, sandboxID); err != nil {
		return &ResumeResult{APIAckMs: msSince(tStart)}, err
	}
	apiAckMs := msSince(tStart)

	execd, err := c.WaitFirstPing(ctx, sandboxID, pollInterval, timeout)
	if err != nil {
		return &ResumeResult{APIAckMs: apiAckMs, FirstPingMs: msSince(tStart)}, err
	}
	return &ResumeResult{
		APIAckMs:    apiAckMs,
		FirstPingMs: msSince(tStart),
		Execd:       execd,
	}, nil
}

// WaitSnapshotConsumable polls GET /v1/snapshots/{id} until the snapshot is consumable for
// cloning (State == Ready, including FSEP-0007's locally consumable snapshot_runtime_publishing),
// or enters a terminal error.
func (c *BenchClient) WaitSnapshotConsumable(ctx context.Context, snapshotID string, pollInterval time.Duration) (*opensandbox.SnapshotInfo, error) {
	if pollInterval <= 0 {
		pollInterval = defaultReadinessPollInterval
	}
	for {
		info, err := c.lifecycle.GetSnapshot(ctx, snapshotID)
		if err != nil {
			return nil, err
		}
		switch info.Status.State {
		case opensandbox.SnapshotStateReady:
			return info, nil
		case opensandbox.SnapshotStateFailed:
			return info, fmt.Errorf("snapshot %s entered terminal state %s (%s)", snapshotID, info.Status.State, info.Status.Reason)
		}
		if err := sleepWithContext(ctx, pollInterval); err != nil {
			return nil, fmt.Errorf("wait snapshot %s consumable: %w", snapshotID, err)
		}
	}
}

// WaitSnapshotPublished polls GET /v1/snapshots/{id} until the snapshot is fully published
// to remote storage, or enters a terminal error.
// Note: FSEP-0007 servers (e.g. OpenSandbox PR #3439) expose locally
// consumable snapshots as State == Ready with Reason == "snapshot_runtime_publishing" while
// background OCI upload is still running; pre-FSEP-0007 servers only report State == Ready once
// upload finishes, so the reason check is a safe no-op there.
func (c *BenchClient) WaitSnapshotPublished(ctx context.Context, snapshotID string, pollInterval time.Duration) (*opensandbox.SnapshotInfo, error) {
	if pollInterval <= 0 {
		pollInterval = defaultReadinessPollInterval
	}
	for {
		info, err := c.lifecycle.GetSnapshot(ctx, snapshotID)
		if err != nil {
			return nil, err
		}
		switch info.Status.State {
		case opensandbox.SnapshotStateReady:
			if info.Status.Reason != "snapshot_runtime_publishing" {
				return info, nil
			}
		case opensandbox.SnapshotStateFailed:
			return info, fmt.Errorf("snapshot %s entered terminal state %s (%s)", snapshotID, info.Status.State, info.Status.Reason)
		}
		if err := sleepWithContext(ctx, pollInterval); err != nil {
			return nil, fmt.Errorf("wait snapshot %s published: %w", snapshotID, err)
		}
	}
}

// BestEffortDeleteSnapshot deletes a snapshot with an independent bounded timeout,
// retrying briefly on 409 (e.g. still Creating on early-exit paths) and logging failures.
func (c *BenchClient) BestEffortDeleteSnapshot(snapshotID string) {
	if snapshotID == "" {
		return
	}
	dCtx, cancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
	defer cancel()
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		lastErr = c.lifecycle.DeleteSnapshot(dCtx, snapshotID)
		if lastErr == nil {
			return
		}
		if !strings.Contains(lastErr.Error(), "409") && !strings.Contains(lastErr.Error(), "INVALID_STATE") {
			break
		}
		if err := sleepWithContext(dCtx, 500*time.Millisecond); err != nil {
			break
		}
	}
	if lastErr != nil && c.logger != nil {
		c.logger.Warn("best-effort snapshot delete failed", "snapshot_id", snapshotID, "error", lastErr)
	}
}

// Delete terminates a sandbox.
func (c *BenchClient) Delete(ctx context.Context, sandboxID string) error {
	if sandboxID == "" {
		return nil
	}
	return c.lifecycle.DeleteSandbox(ctx, sandboxID)
}

// DeleteAndWaitGone deletes a sandbox and polls GetSandbox until 404 or Terminated,
// returning elapsed milliseconds.
func (c *BenchClient) DeleteAndWaitGone(ctx context.Context, sandboxID string, timeout time.Duration) (float64, error) {
	if sandboxID == "" {
		return 0, nil
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	tStart := time.Now()
	if err := c.lifecycle.DeleteSandbox(ctx, sandboxID); err != nil {
		var apiErr *opensandbox.APIError
		if !(errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound) {
			return msSince(tStart), err
		}
		return msSince(tStart), nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		info, err := c.lifecycle.GetSandbox(waitCtx, sandboxID)
		if err != nil {
			var apiErr *opensandbox.APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
				return msSince(tStart), nil
			}
		} else if info.Status.State == opensandbox.StateTerminated {
			return msSince(tStart), nil
		}
		if err := sleepWithContext(waitCtx, 50*time.Millisecond); err != nil {
			return msSince(tStart), fmt.Errorf("wait sandbox %s gone: %w", sandboxID, err)
		}
	}
}

// WaitRunning polls GetSandbox until status.state == Running (needed before taking
// snapshots immediately after fast create while server state converges from Pending).
func (c *BenchClient) WaitRunning(ctx context.Context, sandboxID string, pollInterval, timeout time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = 50 * time.Millisecond
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		info, err := c.lifecycle.GetSandbox(waitCtx, sandboxID)
		if err == nil {
			switch info.Status.State {
			case opensandbox.StateRunning:
				return nil
			case opensandbox.StateFailed, opensandbox.StateTerminated:
				return fmt.Errorf("sandbox %s entered terminal state %s", sandboxID, info.Status.State)
			}
		}
		if err := sleepWithContext(waitCtx, pollInterval); err != nil {
			return fmt.Errorf("wait sandbox %s running: %w", sandboxID, err)
		}
	}
}

// BestEffortDelete terminates a sandbox with an independent bounded timeout so
// cleanup still runs if the caller context was canceled.
func (c *BenchClient) BestEffortDelete(sandboxID string) {
	if sandboxID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
	defer cancel()
	if err := c.lifecycle.DeleteSandbox(ctx, sandboxID); err != nil && c.logger != nil {
		c.logger.Warn("best-effort sandbox delete failed", "sandbox_id", sandboxID, "error", err)
	}
}

// GetSandboxNode returns the node where the sandbox is currently placed.
// Prefers BenchHooks.NodeResolver when available, falling back to well-known
// metadata/extension keys returned by GET /v1/sandboxes/{id}.
func (c *BenchClient) GetSandboxNode(ctx context.Context, sandboxID string) (string, error) {
	if c.hooks.NodeResolver != nil {
		node, err := c.hooks.NodeResolver.SandboxNode(ctx, sandboxID)
		if err == nil && node != "" {
			return node, nil
		}
		if err != nil {
			return "", err
		}
	}

	info, err := c.lifecycle.GetSandbox(ctx, sandboxID)
	if err != nil {
		return "", err
	}
	for _, m := range []map[string]string{info.Extensions, info.Metadata} {
		for _, key := range []string{"fast-sandbox.io/node", "nodeName", "node"} {
			if v := strings.TrimSpace(m[key]); v != "" {
				return v, nil
			}
		}
	}
	return "", nil
}

// ClassifyError maps an error into a low-cardinality benchmark error code plus HTTP metadata.
func ClassifyError(err error) (code string, statusCode int, is429 bool, retryAfter time.Duration) {
	if err == nil {
		return "", 0, false, 0
	}
	var apiErr *opensandbox.APIError
	if errors.As(err, &apiErr) {
		statusCode = apiErr.StatusCode
		retryAfter = apiErr.RetryAfter
		if apiErr.StatusCode == http.StatusTooManyRequests {
			return "http_429", statusCode, true, retryAfter
		}
		if apiErr.Response.Code != "" {
			return fmt.Sprintf("http_%d_%s", apiErr.StatusCode, sanitizeErrorCode(apiErr.Response.Code)), statusCode, false, retryAfter
		}
		return fmt.Sprintf("http_%d", apiErr.StatusCode), statusCode, false, retryAfter
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", 0, false, 0
	}
	if errors.Is(err, context.Canceled) {
		return "canceled", 0, false, 0
	}
	return "client_error", 0, false, 0
}

func sanitizeErrorCode(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "_")
	s = strings.ReplaceAll(s, "::", "_")
	return s
}

func isRetryableReadinessError(err error) bool {
	var apiErr *opensandbox.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func buildSDKClientOpts(cfg opensandbox.ConnectionConfig, includeAuthHeader bool, headers map[string]string) []opensandbox.Option {
	var opts []opensandbox.Option
	if includeAuthHeader && cfg.AuthHeader != "" {
		opts = append(opts, opensandbox.WithAuthHeader(cfg.AuthHeader))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, opensandbox.WithHTTPClient(cfg.HTTPClient))
	} else if cfg.Transport != nil {
		opts = append(opts, opensandbox.WithHTTPClient(&http.Client{
			Transport: cfg.Transport.NewTransport(),
		}))
	}
	if t := cfg.GetRequestTimeout(); t > 0 {
		opts = append(opts, opensandbox.WithTimeout(t))
	}
	if len(headers) > 0 {
		opts = append(opts, opensandbox.WithHeaders(headers))
	}
	if cfg.Retry != nil {
		opts = append(opts, opensandbox.WithRetry(*cfg.Retry))
	}
	return opts
}

func mergeDataPlaneHeaders(cfg opensandbox.ConnectionConfig, endpointHeaders map[string]string) map[string]string {
	headers := make(map[string]string, len(cfg.Headers)+len(endpointHeaders)+1)
	for k, v := range cfg.Headers {
		headers[k] = v
	}
	for k, v := range endpointHeaders {
		for existing := range headers {
			if strings.EqualFold(existing, k) {
				delete(headers, existing)
			}
		}
		headers[k] = v
	}
	if cfg.UseServerProxy {
		hasAuth := false
		for existing := range headers {
			if strings.EqualFold(existing, "OPEN-SANDBOX-API-KEY") {
				hasAuth = true
				break
			}
		}
		if !hasAuth && cfg.GetAPIKey() != "" {
			headers["OPEN-SANDBOX-API-KEY"] = cfg.GetAPIKey()
		}
	} else {
		for existing := range headers {
			if strings.EqualFold(existing, "OPEN-SANDBOX-API-KEY") {
				delete(headers, existing)
			}
		}
	}
	return headers
}

func mergeStringMap(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

func applyDefaultCreateHooks(req *opensandbox.CreateSandboxRequest, hooks BenchHooks) {
	if req == nil || (req.TemplateID == "" && req.SnapshotID == "") {
		return
	}
	if len(hooks.DefaultCreateExtensions) > 0 {
		req.Extensions = mergeStringMap(hooks.DefaultCreateExtensions, req.Extensions)
	}
	if len(hooks.DefaultCreateEnv) > 0 {
		req.Env = mergeStringMap(hooks.DefaultCreateEnv, req.Env)
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func msSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000.0
}

func newOperationSample(op, sandboxID string, latencyMs float64, ackState string, err error) OperationSample {
	s := OperationSample{
		Operation: op,
		SandboxID: sandboxID,
		TraceID:   "",
		Sampled:   false,
		LatencyMs: latencyMs,
		Status:    "ok",
		AckState:  ackState,
	}
	if err != nil {
		s.Status = "error"
		s.ErrorCode, _, _, _ = ClassifyError(err)
	}
	return s
}

func loggerFromRunContext(rc RunContext) *slog.Logger {
	if rc.Logger != nil {
		return rc.Logger
	}
	return slog.Default()
}

func templateResourceLimits(prof *profile.BenchmarkProfile) opensandbox.ResourceLimits {
	if prof == nil {
		return opensandbox.DefaultResourceLimits
	}
	limits := opensandbox.ResourceLimits{}
	if prof.Stack.Template.VCPUs > 0 {
		limits["cpu"] = fmt.Sprintf("%d", prof.Stack.Template.VCPUs)
	}
	if prof.Stack.Template.MemoryMiB > 0 {
		limits["memory"] = fmt.Sprintf("%dMi", prof.Stack.Template.MemoryMiB)
	}
	if len(limits) == 0 {
		return opensandbox.DefaultResourceLimits
	}
	return limits
}
