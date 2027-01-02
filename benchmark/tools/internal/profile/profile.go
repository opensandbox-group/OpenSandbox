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

package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/profiles"
)

const (
	APIVersionV1Alpha1 = "bench.opensandbox.io/v1alpha1"
	KindBenchmark      = "BenchmarkProfile"

	RuntimeFastSandboxOverlayBD = "fast-sandbox-overlaybd"
	PoolModeResourceAware       = "ResourceAware"
	PoolModeLegacySlot          = "LegacySlot"

	DefaultProfileName                          = "fast-sandbox-overlaybd-ref"
	DefaultRegistryHostPath                     = "/var/lib/opensandbox-bench/registry"
	DefaultPoolNetworkCIDR                      = "172.16.0.0/20"
	DefaultMaxSandboxesPerPod                   = 1000
	DefaultEgressScaleEnforcementTimeoutSeconds = 90
)

// SupportedRuntimes lists every runtime a BenchmarkProfile may declare; Validate rejects others.
var SupportedRuntimes = []string{RuntimeFastSandboxOverlayBD}

// BenchmarkProfile defines the full-stack environment, runtime configuration,
// and workload suite parameters for an opensandbox-bench run.
type BenchmarkProfile struct {
	APIVersion  string          `yaml:"apiVersion" json:"apiVersion"`
	Kind        string          `yaml:"kind" json:"kind"`
	Metadata    Metadata        `yaml:"metadata" json:"metadata"`
	Runtime     string          `yaml:"runtime,omitempty" json:"runtime,omitempty"`
	Environment EnvironmentSpec `yaml:"environment" json:"environment"`
	Stack       StackSpec       `yaml:"stack" json:"stack"`
	Suites      SuitesSpec      `yaml:"suites" json:"suites"`
	Extensions  map[string]any  `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

type Metadata struct {
	Name   string            `yaml:"name" json:"name"`
	Labels map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
}

type EnvironmentSpec struct {
	SystemNamespace       string       `yaml:"systemNamespace" json:"systemNamespace"`
	ResourceNamespace     string       `yaml:"resourceNamespace" json:"resourceNamespace"`
	BenchNamespace        string       `yaml:"benchNamespace" json:"benchNamespace"`
	PrepareNodes          bool         `yaml:"prepareNodes" json:"prepareNodes"`
	Runner                RunnerSpec   `yaml:"runner" json:"runner"`
	ImageRegistryMirror   string       `yaml:"imageRegistryMirror,omitempty" json:"imageRegistryMirror,omitempty"`
	Registry              RegistrySpec `yaml:"registry" json:"registry"`
	Redis                 RedisSpec    `yaml:"redis" json:"redis"`
	Tracing               TracingSpec  `yaml:"tracing" json:"tracing"`
	LeakAuditGraceSeconds *int         `yaml:"leakAuditGraceSeconds,omitempty" json:"leakAuditGraceSeconds,omitempty"`
}

type RunnerSpec struct {
	BaseImage   string `yaml:"baseImage" json:"baseImage"`
	CPULimit    string `yaml:"cpuLimit" json:"cpuLimit"`
	MemoryLimit string `yaml:"memoryLimit" json:"memoryLimit"`
}

type RegistrySpec struct {
	EphemeralInCluster bool   `yaml:"ephemeralInCluster" json:"ephemeralInCluster"`
	Image              string `yaml:"image" json:"image"`
	StorageSize        string `yaml:"storageSize" json:"storageSize"`
	StorageClass       string `yaml:"storageClass,omitempty" json:"storageClass,omitempty"`
	HostPath           string `yaml:"hostPath,omitempty" json:"hostPath,omitempty"`
}

type RedisSpec struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
}

type TracingSpec struct {
	InCluster         bool    `yaml:"inCluster" json:"inCluster"`
	Backend           string  `yaml:"backend" json:"backend"` // jaeger | tempo
	Endpoint          string  `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	EndpointGRPC      string  `yaml:"endpointGrpc,omitempty" json:"endpointGrpc,omitempty"`
	EndpointHTTP      string  `yaml:"endpointHttp,omitempty" json:"endpointHttp,omitempty"`
	Sampler           string  `yaml:"sampler" json:"sampler"`
	DefaultSamplerArg float64 `yaml:"defaultSamplerArg" json:"defaultSamplerArg"`
}

type StackSpec struct {
	ChartPath   string          `yaml:"chartPath" json:"chartPath"`
	FastSandbox FastSandboxSpec `yaml:"fastSandbox" json:"fastSandbox"`
	Template    TemplateSpec    `yaml:"template" json:"template"`
	HelmValues  map[string]any  `yaml:"helmValues,omitempty" json:"helmValues,omitempty"`
}

type FastSandboxSpec struct {
	Runtime FastSandboxRuntimeSpec `yaml:"runtime" json:"runtime"`
	Pool    FastSandboxPoolSpec    `yaml:"pool" json:"pool"`
}

type FastSandboxRuntimeSpec struct {
	OverlayBD OverlayBDRuntimeSpec `yaml:"overlaybd" json:"overlaybd"`
}

type OverlayBDRuntimeSpec struct {
	Enabled     bool `yaml:"enabled" json:"enabled"`
	CacheSizeGB int  `yaml:"cacheSizeGB" json:"cacheSizeGB"`
	PoolLow     int  `yaml:"poolLow" json:"poolLow"`
	PoolHigh    int  `yaml:"poolHigh" json:"poolHigh"`
	PoolSizeGB  int  `yaml:"poolSizeGB" json:"poolSizeGB"`
}

type ResourceQuantitiesSpec struct {
	CPU    string `yaml:"cpu,omitempty" json:"cpu,omitempty"`
	Memory string `yaml:"memory,omitempty" json:"memory,omitempty"`
}

type ContainerResourcesSpec struct {
	Requests ResourceQuantitiesSpec `yaml:"requests,omitempty" json:"requests,omitempty"`
	Limits   ResourceQuantitiesSpec `yaml:"limits,omitempty" json:"limits,omitempty"`
}

type FastSandboxPoolSpec struct {
	Mode                  string                  `yaml:"mode" json:"mode"`
	MinFastlets           int                     `yaml:"minFastlets" json:"minFastlets"`
	MaxFastlets           int                     `yaml:"maxFastlets" json:"maxFastlets"`
	MaxSandboxesPerPod    int                     `yaml:"maxSandboxesPerPod,omitempty" json:"maxSandboxesPerPod,omitempty"`
	OvercommitRatio       OvercommitRatioSpec     `yaml:"overcommitRatio" json:"overcommitRatio"`
	EgressEnabled         bool                    `yaml:"egressEnabled" json:"egressEnabled"`
	EgressResources       *ContainerResourcesSpec `yaml:"egressResources,omitempty" json:"egressResources,omitempty"`
	FastletProxyResources *ContainerResourcesSpec `yaml:"fastletProxyResources,omitempty" json:"fastletProxyResources,omitempty"`
	PodAntiAffinity       *bool                   `yaml:"podAntiAffinity,omitempty" json:"podAntiAffinity,omitempty"`
	SpillDir              string                  `yaml:"spillDir,omitempty" json:"spillDir,omitempty"`
	BlobCacheMaxBytes     int64                   `yaml:"blobCacheMaxBytes,omitempty" json:"blobCacheMaxBytes,omitempty"`
	FastletImage          string                  `yaml:"fastletImage,omitempty" json:"fastletImage,omitempty"`
	EgressImage           string                  `yaml:"egressImage,omitempty" json:"egressImage,omitempty"`
	NetworkCIDR           string                  `yaml:"networkCIDR,omitempty" json:"networkCIDR,omitempty"`
	ImagePullSecrets      []string                `yaml:"imagePullSecrets,omitempty" json:"imagePullSecrets,omitempty"`
	SoftMemoryReclaim     bool                    `yaml:"softMemoryReclaim,omitempty" json:"softMemoryReclaim,omitempty"`
	RuntimeInitEnabled    bool                    `yaml:"runtimeInitEnabled,omitempty" json:"runtimeInitEnabled,omitempty"`
}

type OvercommitRatioSpec struct {
	CPU    float64 `yaml:"cpu" json:"cpu"`
	Memory float64 `yaml:"memory" json:"memory"`
}

type TemplateSpec struct {
	BaseImage        string `yaml:"baseImage" json:"baseImage"`
	ExecdImage       string `yaml:"execdImage,omitempty" json:"execdImage,omitempty"`
	Publish          string `yaml:"publish,omitempty" json:"publish,omitempty"`
	PublishSecretRef string `yaml:"publishSecretRef,omitempty" json:"publishSecretRef,omitempty"`
	VCPUs            int    `yaml:"vcpus" json:"vcpus"`
	MemoryMiB        int    `yaml:"memoryMiB" json:"memoryMiB"`
	DiskGiB          int    `yaml:"diskGiB" json:"diskGiB"`
}

type SuitesSpec struct {
	ScheduleBurst       *ScheduleBurstSuiteSpec       `yaml:"scheduleBurst,omitempty" json:"scheduleBurst,omitempty"`
	SteadyChurn         *SteadyChurnSuiteSpec         `yaml:"steadyChurn,omitempty" json:"steadyChurn,omitempty"`
	PauseResume         *PauseResumeSuiteSpec         `yaml:"pauseResume,omitempty" json:"pauseResume,omitempty"`
	FullSnapshot        *FullSnapshotSuiteSpec        `yaml:"fullSnapshot,omitempty" json:"fullSnapshot,omitempty"`
	RootfsOnlyRestore   *RootfsOnlyRestoreSuiteSpec   `yaml:"rootfsOnlyRestore,omitempty" json:"rootfsOnlyRestore,omitempty"`
	WakeStorm           *WakeStormSuiteSpec           `yaml:"wakeStorm,omitempty" json:"wakeStorm,omitempty"`
	HighDensitySoak     *HighDensitySoakSuiteSpec     `yaml:"highDensitySoak,omitempty" json:"highDensitySoak,omitempty"`
	DensityRamp         *DensityRampSuiteSpec         `yaml:"densityRamp,omitempty" json:"densityRamp,omitempty"`
	DataplaneMicrobench *DataplaneMicrobenchSuiteSpec `yaml:"dataplaneMicrobench,omitempty" json:"dataplaneMicrobench,omitempty"`
	NoisyNeighbor       *NoisyNeighborSuiteSpec       `yaml:"noisyNeighbor,omitempty" json:"noisyNeighbor,omitempty"`
	RolloutDisruption   *RolloutDisruptionSuiteSpec   `yaml:"rolloutDisruption,omitempty" json:"rolloutDisruption,omitempty"`
	EgressScale         *EgressScaleSuiteSpec         `yaml:"egressScale,omitempty" json:"egressScale,omitempty"`
	SoftMemoryReclaim   *SoftMemoryReclaimSuiteSpec   `yaml:"softMemoryReclaim,omitempty" json:"softMemoryReclaim,omitempty"`
	MixedWorkload       *MixedWorkloadSuiteSpec       `yaml:"mixedWorkload,omitempty" json:"mixedWorkload,omitempty"`
	MixedOOMIsolation   *MixedWorkloadSuiteSpec       `yaml:"mixedOomIsolation,omitempty" json:"mixedOomIsolation,omitempty"`
	RuntimeInitOverhead *RuntimeInitOverheadSuiteSpec `yaml:"runtimeInitOverhead,omitempty" json:"runtimeInitOverhead,omitempty"`
	VolumeBenchmark     *VolumeBenchmarkSuiteSpec     `yaml:"volumeBenchmark,omitempty" json:"volumeBenchmark,omitempty"`
	VolumeFault         *VolumeFaultSuiteSpec         `yaml:"volumeFault,omitempty" json:"volumeFault,omitempty"`
	Custom              map[string]map[string]any     `yaml:"custom,omitempty" json:"custom,omitempty"`
}

// AllowedVolumeBenchmarkScenarios lists scenario names accepted by volume-benchmark.
var AllowedVolumeBenchmarkScenarios = []string{
	"lifecycle",
	"dataplane-io",
	"burst-rwo",
	"rox-fanout",
	"density-ramp",
	"mixed-soak",
}

// AllowedVolumeFaultScenarios lists scenario names accepted by volume-fault.
var AllowedVolumeFaultScenarios = []string{
	"busy-rwo-isolation",
	"fastlet-kill-recovery",
	"janitor-orphan-sweep",
}

// VolumeBenchmarkSuiteSpec configures the opt-in volume-benchmark suite covering
// shared-filesystem virtio-blk lifecycle latency, guest data-plane I/O, RWO burst,
// single-volume ROX fanout, high-density ramp, and multi-stream mixed soak.
type VolumeBenchmarkSuiteSpec struct {
	Scenarios               []string `yaml:"scenarios,omitempty" json:"scenarios,omitempty"`
	StorageClass            string   `yaml:"storageClass,omitempty" json:"storageClass,omitempty"`
	SyncStorageClass        string   `yaml:"syncStorageClass,omitempty" json:"syncStorageClass,omitempty"`
	SkipSyncStorageClass    bool     `yaml:"skipSyncStorageClass,omitempty" json:"skipSyncStorageClass,omitempty"`
	MountPath               string   `yaml:"mountPath,omitempty" json:"mountPath,omitempty"`
	VolumeStoreRoot         string   `yaml:"volumeStoreRoot,omitempty" json:"volumeStoreRoot,omitempty"`
	LifecycleSamples        int      `yaml:"lifecycleSamples,omitempty" json:"lifecycleSamples,omitempty"`
	CrossNodeSamples        int      `yaml:"crossNodeSamples,omitempty" json:"crossNodeSamples,omitempty"`
	CrossNodePayloadMiB     int      `yaml:"crossNodePayloadMiB,omitempty" json:"crossNodePayloadMiB,omitempty"`
	BurstConcurrencies      []int    `yaml:"burstConcurrencies,omitempty" json:"burstConcurrencies,omitempty"`
	ROXConcurrencies        []int    `yaml:"roxConcurrencies,omitempty" json:"roxConcurrencies,omitempty"`
	ROXVolumeSize           string   `yaml:"roxVolumeSize,omitempty" json:"roxVolumeSize,omitempty"`
	ROXSeedMiB              int      `yaml:"roxSeedMiB,omitempty" json:"roxSeedMiB,omitempty"`
	ROXReadMiB              int      `yaml:"roxReadMiB,omitempty" json:"roxReadMiB,omitempty"`
	DensitySteps            []int    `yaml:"densitySteps,omitempty" json:"densitySteps,omitempty"`
	DensityHoldSeconds      int      `yaml:"densityHoldSeconds,omitempty" json:"densityHoldSeconds,omitempty"`
	DensityBatchConcurrency int      `yaml:"densityBatchConcurrency,omitempty" json:"densityBatchConcurrency,omitempty"`
	SoakDurationSeconds     int      `yaml:"soakDurationSeconds,omitempty" json:"soakDurationSeconds,omitempty"`
	SoakStream1Workers      int      `yaml:"soakStream1Workers,omitempty" json:"soakStream1Workers,omitempty"`
	SoakStream2Workspaces   int      `yaml:"soakStream2Workspaces,omitempty" json:"soakStream2Workspaces,omitempty"`
	SoakStream3Readers      int      `yaml:"soakStream3Readers,omitempty" json:"soakStream3Readers,omitempty"`
	SoakStream4ClaimsPerSC  int      `yaml:"soakStream4ClaimsPerClass,omitempty" json:"soakStream4ClaimsPerClass,omitempty"`
	ReadinessPollMs         int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	SandboxTimeoutSeconds   int      `yaml:"sandboxTimeoutSeconds,omitempty" json:"sandboxTimeoutSeconds,omitempty"`
	MetricsPort             int      `yaml:"metricsPort,omitempty" json:"metricsPort,omitempty"`
	TraceSamplerArg         *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

// VolumeFaultSuiteSpec configures the opt-in volume-fault suite covering Kubernetes-level
// virtio-blk volume fault recovery and self-healing (busy-detached RWO isolation,
// Fastlet force-kill + controller restart recovery, and NodeJanitor periodic orphan sweep).
type VolumeFaultSuiteSpec struct {
	Scenarios                  []string `yaml:"scenarios,omitempty" json:"scenarios,omitempty"`
	StorageClass               string   `yaml:"storageClass,omitempty" json:"storageClass,omitempty"`
	MountPath                  string   `yaml:"mountPath,omitempty" json:"mountPath,omitempty"`
	VolumeStoreRoot            string   `yaml:"volumeStoreRoot,omitempty" json:"volumeStoreRoot,omitempty"`
	ControllerDeploymentName   string   `yaml:"controllerDeploymentName,omitempty" json:"controllerDeploymentName,omitempty"`
	JanitorSweepTimeoutSeconds int      `yaml:"janitorSweepTimeoutSeconds,omitempty" json:"janitorSweepTimeoutSeconds,omitempty"`
	StaleAgeMinutes            int      `yaml:"staleAgeMinutes,omitempty" json:"staleAgeMinutes,omitempty"`
	FreshAgeMinutes            int      `yaml:"freshAgeMinutes,omitempty" json:"freshAgeMinutes,omitempty"`
	ReadinessPollMs            int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	SandboxTimeoutSeconds      int      `yaml:"sandboxTimeoutSeconds,omitempty" json:"sandboxTimeoutSeconds,omitempty"`
	TraceSamplerArg            *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

// AllowedRuntimeInitChildSuites lists the child suite names supported by runtime-init-overhead.
var AllowedRuntimeInitChildSuites = []string{
	"schedule-burst",
	"steady-churn",
	"pause-resume",
	"full-snapshot",
	"rootfs-only-restore",
}

const maxRuntimeInitEnvPayloadBytes = 64 * 1024

// BuildRuntimeInitEnvs constructs deterministic synthetic environment variables for runtime-init benchmarking.
func BuildRuntimeInitEnvs(count, valBytes int) map[string]string {
	envs := make(map[string]string, count)
	val := strings.Repeat("x", max(valBytes, 1))
	for i := range count {
		if i == 0 {
			envs["RI_CHECK"] = val
		} else {
			envs[fmt.Sprintf("RI_ENV_%03d", i)] = val
		}
	}
	return envs
}

// RuntimeInitOverheadSuiteSpec configures the opt-in runtime-init-overhead A/B suite.
// It reuses existing suites (configured via their own profile sections), running each
// once without and once with extensions["bootstrap.execd.runtime-init"]="enable".
type RuntimeInitOverheadSuiteSpec struct {
	Suites          []string `yaml:"suites,omitempty" json:"suites,omitempty"`
	EnvCount        int      `yaml:"envCount,omitempty" json:"envCount,omitempty"`
	EnvValBytes     int      `yaml:"envValBytes,omitempty" json:"envValBytes,omitempty"`
	CooldownSeconds int      `yaml:"cooldownSeconds,omitempty" json:"cooldownSeconds,omitempty"`
	TraceSamplerArg *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type ScheduleBurstSuiteSpec struct {
	Concurrencies    []int    `yaml:"concurrencies" json:"concurrencies"`
	AttemptsPerLevel int      `yaml:"attemptsPerLevel" json:"attemptsPerLevel"`
	ReadinessPollMs  int      `yaml:"readinessPollMs" json:"readinessPollMs"`
	TraceSamplerArg  *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type SteadyChurnSuiteSpec struct {
	TargetRPS       float64  `yaml:"targetRps" json:"targetRps"`
	DurationSeconds int      `yaml:"durationSeconds" json:"durationSeconds"`
	ReadinessPollMs int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	TraceSamplerArg *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type PauseResumeHeavyCaseSpec struct {
	Name           string `yaml:"name,omitempty" json:"name,omitempty"`
	Mode           string `yaml:"mode,omitempty" json:"mode,omitempty"`
	DirtyUpperMiB  int    `yaml:"dirtyUpperMiB" json:"dirtyUpperMiB"`
	DirtyMemoryMiB int    `yaml:"dirtyMemoryMiB" json:"dirtyMemoryMiB"`
	Incompressible bool   `yaml:"incompressible,omitempty" json:"incompressible,omitempty"`
}

type PauseResumeConcurrentSpec struct {
	Concurrency    int  `yaml:"concurrency" json:"concurrency"`
	DirtyUpperMiB  int  `yaml:"dirtyUpperMiB" json:"dirtyUpperMiB"`
	DirtyMemoryMiB int  `yaml:"dirtyMemoryMiB" json:"dirtyMemoryMiB"`
	Incompressible bool `yaml:"incompressible,omitempty" json:"incompressible,omitempty"`
}

type PauseResumeRapidLoopSpec struct {
	Rounds                int  `yaml:"rounds" json:"rounds"`
	InitialDirtyUpperMiB  int  `yaml:"initialDirtyUpperMiB,omitempty" json:"initialDirtyUpperMiB,omitempty"`
	DeltaDirtyUpperMiB    int  `yaml:"deltaDirtyUpperMiB,omitempty" json:"deltaDirtyUpperMiB,omitempty"`
	InitialDirtyMemoryMiB int  `yaml:"initialDirtyMemoryMiB,omitempty" json:"initialDirtyMemoryMiB,omitempty"`
	DeltaDirtyMemoryMiB   int  `yaml:"deltaDirtyMemoryMiB,omitempty" json:"deltaDirtyMemoryMiB,omitempty"`
	Incompressible        bool `yaml:"incompressible,omitempty" json:"incompressible,omitempty"`
}

type PauseResumeSuiteSpec struct {
	Modes                        []string                   `yaml:"modes" json:"modes"`
	DirtyUpperMiB                []int                      `yaml:"dirtyUpperMiB" json:"dirtyUpperMiB"`
	ChainSquashRounds            int                        `yaml:"chainSquashRounds" json:"chainSquashRounds"`
	ChainSquashTemplateMemoryMiB int                        `yaml:"chainSquashTemplateMemoryMiB" json:"chainSquashTemplateMemoryMiB"`
	HeavyCases                   []PauseResumeHeavyCaseSpec `yaml:"heavyCases,omitempty" json:"heavyCases,omitempty"`
	ConcurrentPause              *PauseResumeConcurrentSpec `yaml:"concurrentPause,omitempty" json:"concurrentPause,omitempty"`
	RapidImmediateLoop           *PauseResumeRapidLoopSpec  `yaml:"rapidImmediateLoop,omitempty" json:"rapidImmediateLoop,omitempty"`
	TraceSamplerArg              *float64                   `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type FullSnapshotCaseSpec struct {
	Name           string `yaml:"name,omitempty" json:"name,omitempty"`
	DirtyUpperMiB  int    `yaml:"dirtyUpperMiB" json:"dirtyUpperMiB"`
	DirtyMemoryMiB int    `yaml:"dirtyMemoryMiB" json:"dirtyMemoryMiB"`
	Incompressible bool   `yaml:"incompressible,omitempty" json:"incompressible,omitempty"`
	CrossNode      bool   `yaml:"crossNode,omitempty" json:"crossNode,omitempty"`
}

type FullSnapshotRepeatedSpec struct {
	Rounds                int  `yaml:"rounds" json:"rounds"`
	InitialDirtyUpperMiB  int  `yaml:"initialDirtyUpperMiB,omitempty" json:"initialDirtyUpperMiB,omitempty"`
	DeltaDirtyUpperMiB    int  `yaml:"deltaDirtyUpperMiB,omitempty" json:"deltaDirtyUpperMiB,omitempty"`
	InitialDirtyMemoryMiB int  `yaml:"initialDirtyMemoryMiB,omitempty" json:"initialDirtyMemoryMiB,omitempty"`
	DeltaDirtyMemoryMiB   int  `yaml:"deltaDirtyMemoryMiB,omitempty" json:"deltaDirtyMemoryMiB,omitempty"`
	Incompressible        bool `yaml:"incompressible,omitempty" json:"incompressible,omitempty"`
	CloneLast             bool `yaml:"cloneLast,omitempty" json:"cloneLast,omitempty"`
}

type FullSnapshotSuiteSpec struct {
	Cases             []FullSnapshotCaseSpec    `yaml:"cases,omitempty" json:"cases,omitempty"`
	RepeatedSnapshots *FullSnapshotRepeatedSpec `yaml:"repeatedSnapshots,omitempty" json:"repeatedSnapshots,omitempty"`
	TraceSamplerArg   *float64                  `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type ResourceOverrideSpec struct {
	VCPUs      int      `yaml:"vcpus" json:"vcpus"`
	MemoryMiB  int      `yaml:"memoryMiB" json:"memoryMiB"`
	Entrypoint []string `yaml:"entrypoint,omitempty" json:"entrypoint,omitempty"`
}

type RootfsOnlyRestoreSuiteSpec struct {
	DirtyUpperMiB       []int                  `yaml:"dirtyUpperMiB" json:"dirtyUpperMiB"`
	FanoutConcurrencies []int                  `yaml:"fanoutConcurrencies" json:"fanoutConcurrencies"`
	CrossNode           bool                   `yaml:"crossNode" json:"crossNode"`
	EvictCacheForCold   *bool                  `yaml:"evictCacheForCold,omitempty" json:"evictCacheForCold,omitempty"`
	ResourceOverrides   []ResourceOverrideSpec `yaml:"resourceOverrides,omitempty" json:"resourceOverrides,omitempty"`
	TraceSamplerArg     *float64               `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type WakeStormSuiteSpec struct {
	FleetSize            int      `yaml:"fleetSize" json:"fleetSize"`
	IdleThresholdSeconds int      `yaml:"idleThresholdSeconds" json:"idleThresholdSeconds"`
	FanoutConcurrency    int      `yaml:"fanoutConcurrency" json:"fanoutConcurrency"`
	SingleflightBurst    int      `yaml:"singleflightBurst" json:"singleflightBurst"`
	TraceSamplerArg      *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type HighDensitySoakSuiteSpec struct {
	OversellTiers          []float64 `yaml:"oversellTiers" json:"oversellTiers"`
	DurationSecondsPerTier int       `yaml:"durationSecondsPerTier" json:"durationSecondsPerTier"`
	MeasureRecovery        bool      `yaml:"measureRecovery" json:"measureRecovery"`
	MinStateRootFreeGiB    int       `yaml:"minStateRootFreeGiB" json:"minStateRootFreeGiB"`
	SamplerIntervalSeconds int       `yaml:"samplerIntervalSeconds" json:"samplerIntervalSeconds"`
	NodeMemoryMiB          int       `yaml:"nodeMemoryMiB,omitempty" json:"nodeMemoryMiB,omitempty"`
	EgressProbeURL         string    `yaml:"egressProbeUrl,omitempty" json:"egressProbeUrl,omitempty"`
	TraceSamplerArg        *float64  `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type DensityRampSuiteSpec struct {
	Steps                  []int    `yaml:"steps" json:"steps"`
	BatchCreateConcurrency int      `yaml:"batchCreateConcurrency,omitempty" json:"batchCreateConcurrency,omitempty"`
	MaxBatchFailureRate    float64  `yaml:"maxBatchFailureRate,omitempty" json:"maxBatchFailureRate,omitempty"`
	PingSampleSize         int      `yaml:"pingSampleSize,omitempty" json:"pingSampleSize,omitempty"`
	ReadinessPollMs        int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	SandboxTimeoutSeconds  int      `yaml:"sandboxTimeoutSeconds,omitempty" json:"sandboxTimeoutSeconds,omitempty"`
	TraceSamplerArg        *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type DataplaneMicrobenchSuiteSpec struct {
	ConcurrentSandboxes   int      `yaml:"concurrentSandboxes,omitempty" json:"concurrentSandboxes,omitempty"`
	CPUSeconds            int      `yaml:"cpuSeconds,omitempty" json:"cpuSeconds,omitempty"`
	StorageFileSizeMiB    int      `yaml:"storageFileSizeMiB,omitempty" json:"storageFileSizeMiB,omitempty"`
	NetworkTargetURL      string   `yaml:"networkTargetUrl,omitempty" json:"networkTargetUrl,omitempty"`
	Iperf3Server          string   `yaml:"iperf3Server,omitempty" json:"iperf3Server,omitempty"`
	NetworkRequests       int      `yaml:"networkRequests,omitempty" json:"networkRequests,omitempty"`
	NetworkConcurrency    int      `yaml:"networkConcurrency,omitempty" json:"networkConcurrency,omitempty"`
	ReadinessPollMs       int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	SandboxTimeoutSeconds int      `yaml:"sandboxTimeoutSeconds,omitempty" json:"sandboxTimeoutSeconds,omitempty"`
	TraceSamplerArg       *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type NoisyNeighborSuiteSpec struct {
	FleetSize             int      `yaml:"fleetSize,omitempty" json:"fleetSize,omitempty"`
	AggressorRatio        float64  `yaml:"aggressorRatio,omitempty" json:"aggressorRatio,omitempty"`
	ProbeRounds           int      `yaml:"probeRounds,omitempty" json:"probeRounds,omitempty"`
	StressModes           []string `yaml:"stressModes,omitempty" json:"stressModes,omitempty"`
	StressDurationSeconds int      `yaml:"stressDurationSeconds,omitempty" json:"stressDurationSeconds,omitempty"`
	ReadinessPollMs       int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	SandboxTimeoutSeconds int      `yaml:"sandboxTimeoutSeconds,omitempty" json:"sandboxTimeoutSeconds,omitempty"`
	TraceSamplerArg       *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type RolloutDisruptionSuiteSpec struct {
	Scenarios                       []string `yaml:"scenarios,omitempty" json:"scenarios,omitempty"`
	TargetRPS                       float64  `yaml:"targetRps,omitempty" json:"targetRps,omitempty"`
	BaselineSeconds                 int      `yaml:"baselineSeconds,omitempty" json:"baselineSeconds,omitempty"`
	PostRolloutSeconds              int      `yaml:"postRolloutSeconds,omitempty" json:"postRolloutSeconds,omitempty"`
	RolloutTimeoutSeconds           int      `yaml:"rolloutTimeoutSeconds,omitempty" json:"rolloutTimeoutSeconds,omitempty"`
	ColocationHoldSeconds           int      `yaml:"colocationHoldSeconds,omitempty" json:"colocationHoldSeconds,omitempty"`
	DrainHoldSeconds                int      `yaml:"drainHoldSeconds,omitempty" json:"drainHoldSeconds,omitempty"`
	BlockedObserveSeconds           int      `yaml:"blockedObserveSeconds,omitempty" json:"blockedObserveSeconds,omitempty"`
	SurvivorCount                   int      `yaml:"survivorCount,omitempty" json:"survivorCount,omitempty"`
	SurvivorProbeIntervalMs         int      `yaml:"survivorProbeIntervalMs,omitempty" json:"survivorProbeIntervalMs,omitempty"`
	DiskIOProbeIntervalMs           int      `yaml:"diskIoProbeIntervalMs,omitempty" json:"diskIoProbeIntervalMs,omitempty"`
	DiskIOWriteKiB                  int      `yaml:"diskIoWriteKiB,omitempty" json:"diskIoWriteKiB,omitempty"`
	PauseDirtyMiB                   int      `yaml:"pauseDirtyMiB,omitempty" json:"pauseDirtyMiB,omitempty"`
	PauseDirtyMemoryMiB             int      `yaml:"pauseDirtyMemoryMiB,omitempty" json:"pauseDirtyMemoryMiB,omitempty"`
	PauseConcurrency                int      `yaml:"pauseConcurrency,omitempty" json:"pauseConcurrency,omitempty"`
	SurvivorCreateConcurrency       int      `yaml:"survivorCreateConcurrency,omitempty" json:"survivorCreateConcurrency,omitempty"`
	ControllerInflightOps           int      `yaml:"controllerInflightOps,omitempty" json:"controllerInflightOps,omitempty"`
	EgressVerify                    *bool    `yaml:"egressVerify,omitempty" json:"egressVerify,omitempty"`
	EchoServiceHost                 string   `yaml:"echoServiceHost,omitempty" json:"echoServiceHost,omitempty"`
	EchoListenPort                  int      `yaml:"echoListenPort,omitempty" json:"echoListenPort,omitempty"`
	PoolName                        string   `yaml:"poolName,omitempty" json:"poolName,omitempty"`
	DaemonSetName                   string   `yaml:"daemonSetName,omitempty" json:"daemonSetName,omitempty"`
	ControllerDeploymentName        string   `yaml:"controllerDeploymentName,omitempty" json:"controllerDeploymentName,omitempty"`
	RelaxAntiAffinityForPoolRollout *bool    `yaml:"relaxAntiAffinityForPoolRollout,omitempty" json:"relaxAntiAffinityForPoolRollout,omitempty"`
	ReadinessPollMs                 int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	TraceSamplerArg                 *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type EgressScaleSuiteSpec struct {
	Steps                     []int    `yaml:"steps,omitempty" json:"steps,omitempty"`
	BatchCreateConcurrency    int      `yaml:"batchCreateConcurrency,omitempty" json:"batchCreateConcurrency,omitempty"`
	MaxBatchFailureRate       float64  `yaml:"maxBatchFailureRate,omitempty" json:"maxBatchFailureRate,omitempty"`
	MarginalProbeCount        int      `yaml:"marginalProbeCount,omitempty" json:"marginalProbeCount,omitempty"`
	UpdateWaveConcurrency     int      `yaml:"updateWaveConcurrency,omitempty" json:"updateWaveConcurrency,omitempty"`
	EnforcementProbeCount     int      `yaml:"enforcementProbeCount,omitempty" json:"enforcementProbeCount,omitempty"`
	EnforcementPollIntervalMs int      `yaml:"enforcementPollIntervalMs,omitempty" json:"enforcementPollIntervalMs,omitempty"`
	EnforcementTimeoutSeconds int      `yaml:"enforcementTimeoutSeconds,omitempty" json:"enforcementTimeoutSeconds,omitempty"`
	EchoServiceHost           string   `yaml:"echoServiceHost,omitempty" json:"echoServiceHost,omitempty"`
	EchoListenPort            int      `yaml:"echoListenPort,omitempty" json:"echoListenPort,omitempty"`
	ReadinessPollMs           int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	SandboxTimeoutSeconds     int      `yaml:"sandboxTimeoutSeconds,omitempty" json:"sandboxTimeoutSeconds,omitempty"`
	SkipSingleNodeIsolation   bool     `yaml:"skipSingleNodeIsolation,omitempty" json:"skipSingleNodeIsolation,omitempty"`
	TraceSamplerArg           *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type SoftMemoryReclaimSuiteSpec struct {
	Modes            []string `yaml:"modes,omitempty" json:"modes,omitempty"`
	TargetBudgetMiB  int      `yaml:"targetBudgetMiB,omitempty" json:"targetBudgetMiB,omitempty"`
	FleetSize        int      `yaml:"fleetSize,omitempty" json:"fleetSize,omitempty"`
	QuietHoldSeconds int      `yaml:"quietHoldSeconds,omitempty" json:"quietHoldSeconds,omitempty"`
	FastletImage     string   `yaml:"fastletImage,omitempty" json:"fastletImage,omitempty"`
	TraceSamplerArg  *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

type MixedWorkloadSuiteSpec struct {
	Steps                   []int    `yaml:"steps,omitempty" json:"steps,omitempty"`
	DurationSecondsPerTier  int      `yaml:"durationSecondsPerTier,omitempty" json:"durationSecondsPerTier,omitempty"`
	ActiveRatio             float64  `yaml:"activeRatio,omitempty" json:"activeRatio,omitempty"`
	BurstRatio              float64  `yaml:"burstRatio,omitempty" json:"burstRatio,omitempty"`
	ActiveCPUCores          float64  `yaml:"activeCpuCores,omitempty" json:"activeCpuCores,omitempty"`
	ActiveMemoryMiB         int      `yaml:"activeMemoryMiB,omitempty" json:"activeMemoryMiB,omitempty"`
	ActiveDiskMiB           int      `yaml:"activeDiskMiB,omitempty" json:"activeDiskMiB,omitempty"`
	BurstCPUCores           float64  `yaml:"burstCpuCores,omitempty" json:"burstCpuCores,omitempty"`
	BurstMemoryMiB          int      `yaml:"burstMemoryMiB,omitempty" json:"burstMemoryMiB,omitempty"`
	BurstDiskMiB            int      `yaml:"burstDiskMiB,omitempty" json:"burstDiskMiB,omitempty"`
	BurstStressSeconds      int      `yaml:"burstStressSeconds,omitempty" json:"burstStressSeconds,omitempty"`
	BurstCooldownSeconds    int      `yaml:"burstCooldownSeconds,omitempty" json:"burstCooldownSeconds,omitempty"`
	BurstCreateConcurrency  int      `yaml:"burstCreateConcurrency,omitempty" json:"burstCreateConcurrency,omitempty"`
	BatchCreateConcurrency  int      `yaml:"batchCreateConcurrency,omitempty" json:"batchCreateConcurrency,omitempty"`
	MaxFailureRate          float64  `yaml:"maxFailureRate,omitempty" json:"maxFailureRate,omitempty"`
	ProbeSampleSize         int      `yaml:"probeSampleSize,omitempty" json:"probeSampleSize,omitempty"`
	ProbeIntervalSeconds    int      `yaml:"probeIntervalSeconds,omitempty" json:"probeIntervalSeconds,omitempty"`
	EchoServiceHost         string   `yaml:"echoServiceHost,omitempty" json:"echoServiceHost,omitempty"`
	EchoListenPort          int      `yaml:"echoListenPort,omitempty" json:"echoListenPort,omitempty"`
	DrainBetweenTiers       bool     `yaml:"drainBetweenTiers,omitempty" json:"drainBetweenTiers,omitempty"`
	MeasureRecovery         *bool    `yaml:"measureRecovery,omitempty" json:"measureRecovery,omitempty"`
	MinStateRootFreeGiB     int      `yaml:"minStateRootFreeGiB,omitempty" json:"minStateRootFreeGiB,omitempty"`
	ReadinessPollMs         int      `yaml:"readinessPollMs,omitempty" json:"readinessPollMs,omitempty"`
	SandboxTimeoutSeconds   int      `yaml:"sandboxTimeoutSeconds,omitempty" json:"sandboxTimeoutSeconds,omitempty"`
	SkipSingleNodeIsolation bool     `yaml:"skipSingleNodeIsolation,omitempty" json:"skipSingleNodeIsolation,omitempty"`
	OvercommitMemoryRatio   float64  `yaml:"overcommitMemoryRatio,omitempty" json:"overcommitMemoryRatio,omitempty"`
	TargetBudgetMiB         int      `yaml:"targetBudgetMiB,omitempty" json:"targetBudgetMiB,omitempty"`
	VerifyOOMIsolation      *bool    `yaml:"verifyOomIsolation,omitempty" json:"verifyOomIsolation,omitempty"`
	PostOOMProbeCount       int      `yaml:"postOomProbeCount,omitempty" json:"postOomProbeCount,omitempty"`
	TraceSamplerArg         *float64 `yaml:"traceSamplerArg,omitempty" json:"traceSamplerArg,omitempty"`
}

// VerifyOOMIsolationEnabled reports whether Sandbox OOM blast-radius isolation
// verification is enabled (falling back to defaultVal when verifyOomIsolation is omitted).
func (m *MixedWorkloadSuiteSpec) VerifyOOMIsolationEnabled(defaultVal bool) bool {
	if m == nil || m.VerifyOOMIsolation == nil {
		return defaultVal
	}
	return *m.VerifyOOMIsolation
}

// ApplyMixedSuiteDefaults populates mode-specific default tiers, duration, and
// OOM budget parameters on mw when fields are omitted (0 / empty / nil).
func ApplyMixedSuiteDefaults(mw *MixedWorkloadSuiteSpec, defaultOOM bool) {
	if mw == nil {
		return
	}
	if mw.VerifyOOMIsolation == nil {
		v := defaultOOM
		mw.VerifyOOMIsolation = &v
	}
	if mw.DurationSecondsPerTier == 0 {
		mw.DurationSecondsPerTier = 300
	}
	if mw.VerifyOOMIsolationEnabled(defaultOOM) {
		if len(mw.Steps) == 0 {
			mw.Steps = []int{120, 240}
		}
		if mw.OvercommitMemoryRatio == 0 {
			mw.OvercommitMemoryRatio = 32
		}
		if mw.TargetBudgetMiB == 0 {
			mw.TargetBudgetMiB = 102400
		}
		if mw.PostOOMProbeCount == 0 {
			mw.PostOOMProbeCount = 8
		}
	} else {
		if len(mw.Steps) == 0 {
			mw.Steps = []int{200, 500, 800}
		}
		if (mw.OvercommitMemoryRatio > 0 || mw.TargetBudgetMiB > 0) && mw.PostOOMProbeCount == 0 {
			mw.PostOOMProbeCount = 8
		}
	}
}

// Load reads and validates a BenchmarkProfile from a file path.
// If path is empty, it loads the embedded default reference profile.
func Load(path string) (*BenchmarkProfile, error) {
	if strings.TrimSpace(path) == "" {
		return LoadEmbedded(DefaultProfileName)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read profile %q: %w", path, err)
	}
	return Parse(data)
}

// LoadEmbedded loads a named embedded profile (without the .yaml suffix).
func LoadEmbedded(name string) (*BenchmarkProfile, error) {
	data, err := EmbeddedRaw(name)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// EmbeddedRaw returns the raw YAML bytes of an embedded reference profile.
func EmbeddedRaw(name string) ([]byte, error) {
	if name == "" {
		name = DefaultProfileName
	}
	fileName := fmt.Sprintf("%s.yaml", strings.TrimSuffix(name, ".yaml"))
	data, err := profiles.FS.ReadFile(fileName)
	if err != nil {
		return nil, fmt.Errorf("load embedded profile %q: %w", name, err)
	}
	return data, nil
}

// Parse decodes YAML bytes into a BenchmarkProfile with strict field checking,
// applies defaults, and validates invariants.
func Parse(data []byte) (*BenchmarkProfile, error) {
	var p BenchmarkProfile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse profile yaml: %w", err)
	}
	p.ApplyDefaults()
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// ApplyDefaults populates safe defaults for omitted optional fields.
func (p *BenchmarkProfile) ApplyDefaults() {
	if p.Runtime == "" {
		p.Runtime = RuntimeFastSandboxOverlayBD
	}
	if p.Runtime == RuntimeFastSandboxOverlayBD {
		pool := &p.Stack.FastSandbox.Pool
		if pool.Mode == "" {
			pool.Mode = PoolModeResourceAware
		}
		if pool.MaxSandboxesPerPod == 0 {
			pool.MaxSandboxesPerPod = DefaultMaxSandboxesPerPod
		}
		if pool.OvercommitRatio.CPU == 0 {
			pool.OvercommitRatio.CPU = 1
		}
		if pool.OvercommitRatio.Memory == 0 {
			pool.OvercommitRatio.Memory = 1
		}
		if pool.PodAntiAffinity == nil {
			v := true
			pool.PodAntiAffinity = &v
		}
		if strings.TrimSpace(pool.NetworkCIDR) == "" {
			pool.NetworkCIDR = DefaultPoolNetworkCIDR
		}
	}
	if p.Environment.SystemNamespace == "" {
		p.Environment.SystemNamespace = "opensandbox-system"
	}
	if p.Environment.ResourceNamespace == "" {
		p.Environment.ResourceNamespace = "opensandbox-dataplane"
	}
	if p.Environment.BenchNamespace == "" {
		p.Environment.BenchNamespace = "opensandbox-bench"
	}
	if p.Environment.Runner.BaseImage == "" {
		p.Environment.Runner.BaseImage = "alpine:3.20"
	}
	if p.Environment.Registry.EphemeralInCluster &&
		strings.TrimSpace(p.Environment.Registry.HostPath) == "" &&
		strings.TrimSpace(p.Environment.Registry.StorageClass) == "" {
		p.Environment.Registry.HostPath = DefaultRegistryHostPath
	}
	if p.Environment.Tracing.Backend == "" {
		p.Environment.Tracing.Backend = "jaeger"
	}
	if p.Environment.Tracing.Sampler == "" {
		p.Environment.Tracing.Sampler = "parentbased_traceidratio"
	}
	if p.Suites.ScheduleBurst != nil && p.Suites.ScheduleBurst.ReadinessPollMs == 0 {
		p.Suites.ScheduleBurst.ReadinessPollMs = 10
	}
	if p.Suites.SteadyChurn != nil && p.Suites.SteadyChurn.ReadinessPollMs == 0 {
		p.Suites.SteadyChurn.ReadinessPollMs = 10
	}
	if p.Suites.HighDensitySoak != nil && p.Suites.HighDensitySoak.SamplerIntervalSeconds == 0 {
		p.Suites.HighDensitySoak.SamplerIntervalSeconds = 2
	}
	if p.Suites.DensityRamp != nil {
		if p.Suites.DensityRamp.ReadinessPollMs == 0 {
			p.Suites.DensityRamp.ReadinessPollMs = 10
		}
		if p.Suites.DensityRamp.BatchCreateConcurrency == 0 {
			p.Suites.DensityRamp.BatchCreateConcurrency = 32
		}
		if p.Suites.DensityRamp.MaxBatchFailureRate == 0 {
			p.Suites.DensityRamp.MaxBatchFailureRate = 0.05
		}
	}
	if p.Suites.DataplaneMicrobench != nil {
		if p.Suites.DataplaneMicrobench.ConcurrentSandboxes == 0 {
			p.Suites.DataplaneMicrobench.ConcurrentSandboxes = 4
		}
		if p.Suites.DataplaneMicrobench.CPUSeconds == 0 {
			p.Suites.DataplaneMicrobench.CPUSeconds = 5
		}
		if p.Suites.DataplaneMicrobench.StorageFileSizeMiB == 0 {
			p.Suites.DataplaneMicrobench.StorageFileSizeMiB = 64
		}
		if p.Suites.DataplaneMicrobench.NetworkRequests == 0 {
			p.Suites.DataplaneMicrobench.NetworkRequests = 50
		}
		if p.Suites.DataplaneMicrobench.NetworkConcurrency == 0 {
			p.Suites.DataplaneMicrobench.NetworkConcurrency = 4
		}
		if p.Suites.DataplaneMicrobench.ReadinessPollMs == 0 {
			p.Suites.DataplaneMicrobench.ReadinessPollMs = 10
		}
	}
	if p.Suites.NoisyNeighbor != nil {
		if p.Suites.NoisyNeighbor.FleetSize == 0 {
			p.Suites.NoisyNeighbor.FleetSize = 20
		}
		if p.Suites.NoisyNeighbor.AggressorRatio == 0 {
			p.Suites.NoisyNeighbor.AggressorRatio = 0.10
		}
		if p.Suites.NoisyNeighbor.ProbeRounds == 0 {
			p.Suites.NoisyNeighbor.ProbeRounds = 20
		}
		if len(p.Suites.NoisyNeighbor.StressModes) == 0 {
			p.Suites.NoisyNeighbor.StressModes = []string{"cpu", "disk", "network"}
		}
		if p.Suites.NoisyNeighbor.StressDurationSeconds == 0 {
			p.Suites.NoisyNeighbor.StressDurationSeconds = 30
		}
		if p.Suites.NoisyNeighbor.ReadinessPollMs == 0 {
			p.Suites.NoisyNeighbor.ReadinessPollMs = 10
		}
	}
	if p.Suites.RolloutDisruption != nil {
		rd := p.Suites.RolloutDisruption
		if len(rd.Scenarios) == 0 {
			rd.Scenarios = []string{
				"controller_rollout",
				"pool_rollout_blocked",
				"pool_rollout",
				"pool_rollout_inplace",
				"multi_fastlet_colocation",
				"daemonset_rollout",
				"node_drain",
			}
		}
		if rd.TargetRPS == 0 {
			rd.TargetRPS = 2.0
		}
		if rd.BaselineSeconds == 0 {
			rd.BaselineSeconds = 10
		}
		if rd.PostRolloutSeconds == 0 {
			rd.PostRolloutSeconds = 10
		}
		if rd.RolloutTimeoutSeconds == 0 {
			rd.RolloutTimeoutSeconds = 180
		}
		if rd.ColocationHoldSeconds == 0 {
			rd.ColocationHoldSeconds = 10
		}
		if rd.DrainHoldSeconds == 0 {
			rd.DrainHoldSeconds = 10
		}
		if rd.BlockedObserveSeconds == 0 {
			rd.BlockedObserveSeconds = 45
		}
		if rd.SurvivorCount == 0 {
			rd.SurvivorCount = 6
		}
		if rd.SurvivorProbeIntervalMs == 0 {
			rd.SurvivorProbeIntervalMs = 500
		}
		if rd.DiskIOProbeIntervalMs == 0 {
			rd.DiskIOProbeIntervalMs = 200
		}
		if rd.DiskIOWriteKiB == 0 {
			rd.DiskIOWriteKiB = 4
		}
		if rd.PauseDirtyMiB == 0 {
			rd.PauseDirtyMiB = 16
		}
		if rd.PauseConcurrency == 0 {
			rd.PauseConcurrency = 2
		}
		if rd.SurvivorCreateConcurrency == 0 {
			rd.SurvivorCreateConcurrency = 8
		}
		if rd.ControllerInflightOps == 0 {
			rd.ControllerInflightOps = 4
		}
		if rd.EgressVerify == nil {
			v := true
			rd.EgressVerify = &v
		}
		if rd.EchoListenPort == 0 {
			rd.EchoListenPort = 18088
		}
		if strings.TrimSpace(rd.DaemonSetName) == "" {
			rd.DaemonSetName = "firecracker-runtime"
		}
		if strings.TrimSpace(rd.ControllerDeploymentName) == "" {
			rd.ControllerDeploymentName = "fast-sandbox-controller"
		}
		if rd.RelaxAntiAffinityForPoolRollout == nil {
			v := true
			rd.RelaxAntiAffinityForPoolRollout = &v
		}
		if rd.ReadinessPollMs == 0 {
			rd.ReadinessPollMs = 10
		}
	}
	if es := p.Suites.EgressScale; es != nil {
		if len(es.Steps) == 0 {
			es.Steps = []int{32, 128, 512, 999}
		}
		if es.BatchCreateConcurrency == 0 {
			es.BatchCreateConcurrency = 32
		}
		if es.MaxBatchFailureRate == 0 {
			es.MaxBatchFailureRate = 0.05
		}
		if es.MarginalProbeCount == 0 {
			es.MarginalProbeCount = 5
		}
		if es.EnforcementProbeCount == 0 {
			es.EnforcementProbeCount = 4
		}
		if es.EnforcementPollIntervalMs == 0 {
			es.EnforcementPollIntervalMs = 25
		}
		if es.EnforcementTimeoutSeconds == 0 {
			es.EnforcementTimeoutSeconds = DefaultEgressScaleEnforcementTimeoutSeconds
		}
		if es.EchoListenPort == 0 {
			es.EchoListenPort = 18088
		}
		if es.ReadinessPollMs == 0 {
			es.ReadinessPollMs = 10
		}
		if es.SandboxTimeoutSeconds == 0 {
			es.SandboxTimeoutSeconds = 3600
		}
	}
	if sr := p.Suites.SoftMemoryReclaim; sr != nil {
		if len(sr.Modes) == 0 {
			sr.Modes = []string{"baseline", "reclaim"}
		}
		if sr.TargetBudgetMiB == 0 {
			sr.TargetBudgetMiB = 12288
		}
		if sr.QuietHoldSeconds == 0 {
			sr.QuietHoldSeconds = 25
		}
	}
	ApplyMixedSuiteDefaults(p.Suites.MixedWorkload, false)
	ApplyMixedSuiteDefaults(p.Suites.MixedOOMIsolation, true)
}

// Validate enforces fail-fast profile invariants from OSEP-0034.
func (p *BenchmarkProfile) Validate() error {
	var errs []error

	if p.APIVersion != APIVersionV1Alpha1 {
		errs = append(errs, fmt.Errorf("unsupported apiVersion %q (expected %q)", p.APIVersion, APIVersionV1Alpha1))
	}
	if p.Kind != KindBenchmark {
		errs = append(errs, fmt.Errorf("unsupported kind %q (expected %q)", p.Kind, KindBenchmark))
	}
	if strings.TrimSpace(p.Metadata.Name) == "" {
		errs = append(errs, errors.New("metadata.name must be non-empty"))
	}
	if !slices.Contains(SupportedRuntimes, p.Runtime) {
		errs = append(errs, fmt.Errorf("unsupported runtime %q (supported: %s)", p.Runtime, strings.Join(SupportedRuntimes, ", ")))
	}

	if p.Environment.Tracing.DefaultSamplerArg < 0 || p.Environment.Tracing.DefaultSamplerArg > 1 {
		errs = append(errs, fmt.Errorf("environment.tracing.defaultSamplerArg must be in [0, 1], got %v", p.Environment.Tracing.DefaultSamplerArg))
	}
	switch p.Environment.Tracing.Backend {
	case "jaeger", "tempo":
	default:
		errs = append(errs, fmt.Errorf("environment.tracing.backend must be jaeger or tempo, got %q", p.Environment.Tracing.Backend))
	}

	if p.Runtime == RuntimeFastSandboxOverlayBD {
		obd := p.Stack.FastSandbox.Runtime.OverlayBD
		if !obd.Enabled {
			errs = append(errs, errors.New("stack.fastSandbox.runtime.overlaybd.enabled must be true for fast-sandbox-overlaybd runtime"))
		}
		if obd.PoolSizeGB <= 0 {
			errs = append(errs, fmt.Errorf("stack.fastSandbox.runtime.overlaybd.poolSizeGB must be > 0, got %d", obd.PoolSizeGB))
		}
		if obd.PoolLow < 0 || obd.PoolHigh < obd.PoolLow {
			errs = append(errs, fmt.Errorf("invalid ublk pool bounds: poolLow=%d poolHigh=%d", obd.PoolLow, obd.PoolHigh))
		}
		if p.Stack.Template.DiskGiB <= 0 {
			errs = append(errs, fmt.Errorf("stack.template.diskGiB must be > 0, got %d", p.Stack.Template.DiskGiB))
		}
		// OSEP-0034 invariant: overlaybd-ublkd warm pool devices only match when poolSizeGB == template.diskGiB.
		if obd.PoolSizeGB > 0 && p.Stack.Template.DiskGiB > 0 && obd.PoolSizeGB != p.Stack.Template.DiskGiB {
			errs = append(errs, fmt.Errorf("stack.template.diskGiB (%d) must strictly equal stack.fastSandbox.runtime.overlaybd.poolSizeGB (%d) to prevent silent ublk warm-pool fallback", p.Stack.Template.DiskGiB, obd.PoolSizeGB))
		}
		pool := p.Stack.FastSandbox.Pool
		switch pool.Mode {
		case PoolModeResourceAware, PoolModeLegacySlot:
		default:
			errs = append(errs, fmt.Errorf("stack.fastSandbox.pool.mode must be %q or %q, got %q", PoolModeResourceAware, PoolModeLegacySlot, pool.Mode))
		}
		if pool.MinFastlets <= 0 || pool.MaxFastlets < pool.MinFastlets {
			errs = append(errs, fmt.Errorf("invalid fastlet bounds: minFastlets=%d maxFastlets=%d", pool.MinFastlets, pool.MaxFastlets))
		}
		if pool.MaxSandboxesPerPod < 0 {
			errs = append(errs, fmt.Errorf("stack.fastSandbox.pool.maxSandboxesPerPod must be >= 0, got %d", pool.MaxSandboxesPerPod))
		}
		if cidr := strings.TrimSpace(pool.NetworkCIDR); cidr != "" {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				errs = append(errs, fmt.Errorf("stack.fastSandbox.pool.networkCIDR %q is invalid: %w", cidr, err))
			}
		}
		if pool.Mode == PoolModeResourceAware {
			if pool.OvercommitRatio.CPU < 1 {
				errs = append(errs, fmt.Errorf("stack.fastSandbox.pool.overcommitRatio.cpu must be >= 1, got %v", pool.OvercommitRatio.CPU))
			}
			if pool.OvercommitRatio.Memory < 1 {
				errs = append(errs, fmt.Errorf("stack.fastSandbox.pool.overcommitRatio.memory must be >= 1, got %v", pool.OvercommitRatio.Memory))
			}
		}
	}

	if p.Suites.WakeStorm != nil && !p.Environment.Redis.Enabled {
		errs = append(errs, errors.New("suites.wakeStorm requires environment.redis.enabled=true"))
	}

	validateSampler := func(name string, v *float64) {
		if v != nil && (*v < 0 || *v > 1) {
			errs = append(errs, fmt.Errorf("suites.%s.traceSamplerArg must be in [0, 1], got %v", name, *v))
		}
	}
	if p.Suites.ScheduleBurst != nil {
		validateSampler("scheduleBurst", p.Suites.ScheduleBurst.TraceSamplerArg)
	}
	if p.Suites.SteadyChurn != nil {
		validateSampler("steadyChurn", p.Suites.SteadyChurn.TraceSamplerArg)
	}
	if p.Suites.PauseResume != nil {
		validateSampler("pauseResume", p.Suites.PauseResume.TraceSamplerArg)
		for i, hc := range p.Suites.PauseResume.HeavyCases {
			if hc.DirtyUpperMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.heavyCases[%d].dirtyUpperMiB must be >= 0, got %d", i, hc.DirtyUpperMiB))
			}
			if hc.DirtyMemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.heavyCases[%d].dirtyMemoryMiB must be >= 0, got %d", i, hc.DirtyMemoryMiB))
			}
			switch hc.Mode {
			case "", "warm", "warm-settled", "immediate-resume", "cache-evicted", "cross-node":
			default:
				errs = append(errs, fmt.Errorf("suites.pauseResume.heavyCases[%d].mode must be one of warm|warm-settled|immediate-resume|cache-evicted|cross-node, got %q", i, hc.Mode))
			}
		}
		if cp := p.Suites.PauseResume.ConcurrentPause; cp != nil {
			if cp.Concurrency < 1 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.concurrentPause.concurrency must be >= 1, got %d", cp.Concurrency))
			}
			if cp.DirtyUpperMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.concurrentPause.dirtyUpperMiB must be >= 0, got %d", cp.DirtyUpperMiB))
			}
			if cp.DirtyMemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.concurrentPause.dirtyMemoryMiB must be >= 0, got %d", cp.DirtyMemoryMiB))
			}
		}
		if rl := p.Suites.PauseResume.RapidImmediateLoop; rl != nil {
			if rl.Rounds < 1 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.rapidImmediateLoop.rounds must be >= 1, got %d", rl.Rounds))
			}
			if rl.InitialDirtyUpperMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.rapidImmediateLoop.initialDirtyUpperMiB must be >= 0, got %d", rl.InitialDirtyUpperMiB))
			}
			if rl.DeltaDirtyUpperMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.rapidImmediateLoop.deltaDirtyUpperMiB must be >= 0, got %d", rl.DeltaDirtyUpperMiB))
			}
			if rl.InitialDirtyMemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.rapidImmediateLoop.initialDirtyMemoryMiB must be >= 0, got %d", rl.InitialDirtyMemoryMiB))
			}
			if rl.DeltaDirtyMemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.pauseResume.rapidImmediateLoop.deltaDirtyMemoryMiB must be >= 0, got %d", rl.DeltaDirtyMemoryMiB))
			}
		}
	}
	if p.Suites.FullSnapshot != nil {
		validateSampler("fullSnapshot", p.Suites.FullSnapshot.TraceSamplerArg)
		for i, c := range p.Suites.FullSnapshot.Cases {
			if c.DirtyUpperMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.fullSnapshot.cases[%d].dirtyUpperMiB must be >= 0, got %d", i, c.DirtyUpperMiB))
			}
			if c.DirtyMemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.fullSnapshot.cases[%d].dirtyMemoryMiB must be >= 0, got %d", i, c.DirtyMemoryMiB))
			}
		}
		if rs := p.Suites.FullSnapshot.RepeatedSnapshots; rs != nil {
			if rs.Rounds < 1 {
				errs = append(errs, fmt.Errorf("suites.fullSnapshot.repeatedSnapshots.rounds must be >= 1, got %d", rs.Rounds))
			}
			if rs.InitialDirtyUpperMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.fullSnapshot.repeatedSnapshots.initialDirtyUpperMiB must be >= 0, got %d", rs.InitialDirtyUpperMiB))
			}
			if rs.DeltaDirtyUpperMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.fullSnapshot.repeatedSnapshots.deltaDirtyUpperMiB must be >= 0, got %d", rs.DeltaDirtyUpperMiB))
			}
			if rs.InitialDirtyMemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.fullSnapshot.repeatedSnapshots.initialDirtyMemoryMiB must be >= 0, got %d", rs.InitialDirtyMemoryMiB))
			}
			if rs.DeltaDirtyMemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.fullSnapshot.repeatedSnapshots.deltaDirtyMemoryMiB must be >= 0, got %d", rs.DeltaDirtyMemoryMiB))
			}
		}
	}
	if p.Suites.RootfsOnlyRestore != nil {
		validateSampler("rootfsOnlyRestore", p.Suites.RootfsOnlyRestore.TraceSamplerArg)
		for i, ov := range p.Suites.RootfsOnlyRestore.ResourceOverrides {
			if ov.VCPUs < 0 {
				errs = append(errs, fmt.Errorf("suites.rootfsOnlyRestore.resourceOverrides[%d].vcpus must be >= 0, got %d", i, ov.VCPUs))
			}
			if ov.MemoryMiB < 0 {
				errs = append(errs, fmt.Errorf("suites.rootfsOnlyRestore.resourceOverrides[%d].memoryMiB must be >= 0, got %d", i, ov.MemoryMiB))
			}
		}
	}
	if p.Suites.WakeStorm != nil {
		validateSampler("wakeStorm", p.Suites.WakeStorm.TraceSamplerArg)
	}
	if p.Environment.LeakAuditGraceSeconds != nil && *p.Environment.LeakAuditGraceSeconds < 0 {
		errs = append(errs, fmt.Errorf("environment.leakAuditGraceSeconds must be >= 0, got %d", *p.Environment.LeakAuditGraceSeconds))
	}
	if p.Suites.HighDensitySoak != nil {
		validateSampler("highDensitySoak", p.Suites.HighDensitySoak.TraceSamplerArg)
	}
	if p.Suites.DensityRamp != nil {
		validateSampler("densityRamp", p.Suites.DensityRamp.TraceSamplerArg)
		if p.Suites.DensityRamp.BatchCreateConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.densityRamp.batchCreateConcurrency must be >= 0, got %d", p.Suites.DensityRamp.BatchCreateConcurrency))
		}
		if p.Suites.DensityRamp.MaxBatchFailureRate < 0 || p.Suites.DensityRamp.MaxBatchFailureRate > 1 {
			errs = append(errs, fmt.Errorf("suites.densityRamp.maxBatchFailureRate must be in [0, 1], got %v", p.Suites.DensityRamp.MaxBatchFailureRate))
		}
	}
	if p.Suites.DataplaneMicrobench != nil {
		validateSampler("dataplaneMicrobench", p.Suites.DataplaneMicrobench.TraceSamplerArg)
		if p.Suites.DataplaneMicrobench.ConcurrentSandboxes < 0 {
			errs = append(errs, fmt.Errorf("suites.dataplaneMicrobench.concurrentSandboxes must be >= 0, got %d", p.Suites.DataplaneMicrobench.ConcurrentSandboxes))
		}
		if p.Suites.DataplaneMicrobench.CPUSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.dataplaneMicrobench.cpuSeconds must be >= 0, got %d", p.Suites.DataplaneMicrobench.CPUSeconds))
		}
		if p.Suites.DataplaneMicrobench.StorageFileSizeMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.dataplaneMicrobench.storageFileSizeMiB must be >= 0, got %d", p.Suites.DataplaneMicrobench.StorageFileSizeMiB))
		}
	}
	if p.Suites.NoisyNeighbor != nil {
		validateSampler("noisyNeighbor", p.Suites.NoisyNeighbor.TraceSamplerArg)
		if p.Suites.NoisyNeighbor.FleetSize < 0 {
			errs = append(errs, fmt.Errorf("suites.noisyNeighbor.fleetSize must be >= 0, got %d", p.Suites.NoisyNeighbor.FleetSize))
		}
		if p.Suites.NoisyNeighbor.AggressorRatio <= 0 || p.Suites.NoisyNeighbor.AggressorRatio >= 1 {
			errs = append(errs, fmt.Errorf("suites.noisyNeighbor.aggressorRatio must be in (0, 1), got %v", p.Suites.NoisyNeighbor.AggressorRatio))
		}
		if p.Suites.NoisyNeighbor.ProbeRounds < 0 {
			errs = append(errs, fmt.Errorf("suites.noisyNeighbor.probeRounds must be >= 0, got %d", p.Suites.NoisyNeighbor.ProbeRounds))
		}
		if p.Suites.NoisyNeighbor.StressDurationSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.noisyNeighbor.stressDurationSeconds must be >= 0, got %d", p.Suites.NoisyNeighbor.StressDurationSeconds))
		}
		for _, mode := range p.Suites.NoisyNeighbor.StressModes {
			switch mode {
			case "cpu", "disk", "network":
			default:
				errs = append(errs, fmt.Errorf("suites.noisyNeighbor.stressModes contains unsupported mode %q (expected cpu, disk, or network)", mode))
			}
		}
	}
	if p.Suites.RolloutDisruption != nil {
		rd := p.Suites.RolloutDisruption
		validateSampler("rolloutDisruption", rd.TraceSamplerArg)
		if rd.TargetRPS < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.targetRps must be >= 0, got %v", rd.TargetRPS))
		}
		if rd.BaselineSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.baselineSeconds must be >= 0, got %d", rd.BaselineSeconds))
		}
		if rd.PostRolloutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.postRolloutSeconds must be >= 0, got %d", rd.PostRolloutSeconds))
		}
		if rd.RolloutTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.rolloutTimeoutSeconds must be >= 0, got %d", rd.RolloutTimeoutSeconds))
		}
		if rd.ColocationHoldSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.colocationHoldSeconds must be >= 0, got %d", rd.ColocationHoldSeconds))
		}
		if rd.DrainHoldSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.drainHoldSeconds must be >= 0, got %d", rd.DrainHoldSeconds))
		}
		if rd.BlockedObserveSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.blockedObserveSeconds must be >= 0, got %d", rd.BlockedObserveSeconds))
		} else if rd.BlockedObserveSeconds > 0 && rd.BlockedObserveSeconds <= 30 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.blockedObserveSeconds must be > 30 (exceeding poolUnschedulableWindow) when set, got %d", rd.BlockedObserveSeconds))
		}
		if rd.SurvivorCount < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.survivorCount must be >= 0, got %d", rd.SurvivorCount))
		}
		if rd.SurvivorProbeIntervalMs < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.survivorProbeIntervalMs must be >= 0, got %d", rd.SurvivorProbeIntervalMs))
		}
		if rd.DiskIOProbeIntervalMs < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.diskIoProbeIntervalMs must be >= 0, got %d", rd.DiskIOProbeIntervalMs))
		}
		if rd.DiskIOWriteKiB < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.diskIoWriteKiB must be >= 0, got %d", rd.DiskIOWriteKiB))
		}
		if rd.PauseDirtyMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.pauseDirtyMiB must be >= 0, got %d", rd.PauseDirtyMiB))
		}
		if rd.PauseDirtyMemoryMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.pauseDirtyMemoryMiB must be >= 0, got %d", rd.PauseDirtyMemoryMiB))
		}
		if rd.PauseConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.pauseConcurrency must be >= 0, got %d", rd.PauseConcurrency))
		}
		if rd.SurvivorCreateConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.survivorCreateConcurrency must be >= 0, got %d", rd.SurvivorCreateConcurrency))
		}
		if rd.ControllerInflightOps < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.controllerInflightOps must be >= 0, got %d", rd.ControllerInflightOps))
		}
		if rd.EchoListenPort < 0 || rd.EchoListenPort > 65535 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.echoListenPort must be in 0..65535, got %d", rd.EchoListenPort))
		}
		if rd.ReadinessPollMs < 0 {
			errs = append(errs, fmt.Errorf("suites.rolloutDisruption.readinessPollMs must be >= 0, got %d", rd.ReadinessPollMs))
		}
		for _, sc := range rd.Scenarios {
			switch sc {
			case "controller_rollout", "pool_rollout", "pool_rollout_blocked", "pool_rollout_inplace", "multi_fastlet_colocation", "daemonset_rollout", "node_drain":
			default:
				errs = append(errs, fmt.Errorf("suites.rolloutDisruption.scenarios contains unsupported scenario %q (expected controller_rollout, pool_rollout, pool_rollout_blocked, pool_rollout_inplace, multi_fastlet_colocation, daemonset_rollout, or node_drain)", sc))
			}
		}
	}
	if es := p.Suites.EgressScale; es != nil {
		validateSampler("egressScale", es.TraceSamplerArg)
		for i, st := range es.Steps {
			if st <= 0 {
				errs = append(errs, fmt.Errorf("suites.egressScale.steps[%d] must be > 0, got %d", i, st))
			}
		}
		if es.BatchCreateConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.batchCreateConcurrency must be >= 0, got %d", es.BatchCreateConcurrency))
		}
		if es.MaxBatchFailureRate < 0 || es.MaxBatchFailureRate > 1 {
			errs = append(errs, fmt.Errorf("suites.egressScale.maxBatchFailureRate must be in [0, 1], got %v", es.MaxBatchFailureRate))
		}
		if es.MarginalProbeCount < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.marginalProbeCount must be >= 0, got %d", es.MarginalProbeCount))
		}
		if es.UpdateWaveConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.updateWaveConcurrency must be >= 0, got %d", es.UpdateWaveConcurrency))
		}
		if es.EnforcementProbeCount < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.enforcementProbeCount must be >= 0, got %d", es.EnforcementProbeCount))
		}
		if es.EnforcementPollIntervalMs < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.enforcementPollIntervalMs must be >= 0, got %d", es.EnforcementPollIntervalMs))
		}
		if es.EnforcementTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.enforcementTimeoutSeconds must be >= 0, got %d", es.EnforcementTimeoutSeconds))
		}
		if es.EchoListenPort < 0 || es.EchoListenPort > 65535 {
			errs = append(errs, fmt.Errorf("suites.egressScale.echoListenPort must be in [0, 65535], got %d", es.EchoListenPort))
		}
		if es.ReadinessPollMs < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.readinessPollMs must be >= 0, got %d", es.ReadinessPollMs))
		}
		if es.SandboxTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.egressScale.sandboxTimeoutSeconds must be >= 0, got %d", es.SandboxTimeoutSeconds))
		}
	}
	if sr := p.Suites.SoftMemoryReclaim; sr != nil {
		validateSampler("softMemoryReclaim", sr.TraceSamplerArg)
		for _, mode := range sr.Modes {
			if mode != "baseline" && mode != "reclaim" {
				errs = append(errs, fmt.Errorf("suites.softMemoryReclaim.modes contains unsupported mode %q (expected baseline or reclaim)", mode))
			}
		}
		if sr.TargetBudgetMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.softMemoryReclaim.targetBudgetMiB must be >= 0, got %d", sr.TargetBudgetMiB))
		}
		if sr.FleetSize < 0 || (sr.FleetSize > 0 && sr.FleetSize < 4) {
			errs = append(errs, fmt.Errorf("suites.softMemoryReclaim.fleetSize must be 0 (auto) or >= 4, got %d", sr.FleetSize))
		}
		if sr.QuietHoldSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.softMemoryReclaim.quietHoldSeconds must be >= 0, got %d", sr.QuietHoldSeconds))
		}
	}
	validateMixedSpec := func(suiteField string, mw *MixedWorkloadSuiteSpec) {
		if mw == nil {
			return
		}
		validateSampler(suiteField, mw.TraceSamplerArg)
		for i, st := range mw.Steps {
			if st < 4 {
				errs = append(errs, fmt.Errorf("suites.%s.steps[%d] must be >= 4, got %d", suiteField, i, st))
			}
		}
		if mw.DurationSecondsPerTier < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.durationSecondsPerTier must be >= 0, got %d", suiteField, mw.DurationSecondsPerTier))
		}
		if mw.ActiveRatio < 0 || mw.ActiveRatio > 1 {
			errs = append(errs, fmt.Errorf("suites.%s.activeRatio must be in [0, 1], got %v", suiteField, mw.ActiveRatio))
		}
		if mw.BurstRatio < 0 || mw.BurstRatio > 1 {
			errs = append(errs, fmt.Errorf("suites.%s.burstRatio must be in [0, 1], got %v", suiteField, mw.BurstRatio))
		}
		if mw.ActiveRatio+mw.BurstRatio > 1.000001 {
			errs = append(errs, fmt.Errorf("suites.%s.activeRatio + burstRatio must be <= 1.0, got %v", suiteField, mw.ActiveRatio+mw.BurstRatio))
		} else if mw.ActiveRatio > 0 || mw.BurstRatio > 0 {
			effActive := mw.ActiveRatio
			if effActive == 0 {
				effActive = 0.50
			}
			effBurst := mw.BurstRatio
			if effBurst == 0 {
				effBurst = 0.30
			}
			if effActive+effBurst > 1.000001 {
				errs = append(errs, fmt.Errorf("suites.%s effective activeRatio (%v) + burstRatio (%v) exceeds 1.0 after applying defaults; specify both ratios explicitly", suiteField, effActive, effBurst))
			}
		}
		if mw.ActiveCPUCores < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.activeCpuCores must be >= 0, got %v", suiteField, mw.ActiveCPUCores))
		}
		if mw.ActiveMemoryMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.activeMemoryMiB must be >= 0, got %d", suiteField, mw.ActiveMemoryMiB))
		}
		if mw.ActiveDiskMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.activeDiskMiB must be >= 0, got %d", suiteField, mw.ActiveDiskMiB))
		}
		if mw.BurstCPUCores < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.burstCpuCores must be >= 0, got %v", suiteField, mw.BurstCPUCores))
		}
		if mw.BurstMemoryMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.burstMemoryMiB must be >= 0, got %d", suiteField, mw.BurstMemoryMiB))
		}
		if mw.BurstDiskMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.burstDiskMiB must be >= 0, got %d", suiteField, mw.BurstDiskMiB))
		}
		if mw.BurstStressSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.burstStressSeconds must be >= 0, got %d", suiteField, mw.BurstStressSeconds))
		}
		if mw.BurstCooldownSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.burstCooldownSeconds must be >= 0, got %d", suiteField, mw.BurstCooldownSeconds))
		}
		if mw.BurstCreateConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.burstCreateConcurrency must be >= 0, got %d", suiteField, mw.BurstCreateConcurrency))
		}
		if mw.BatchCreateConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.batchCreateConcurrency must be >= 0, got %d", suiteField, mw.BatchCreateConcurrency))
		}
		if mw.MaxFailureRate < 0 || mw.MaxFailureRate > 1 {
			errs = append(errs, fmt.Errorf("suites.%s.maxFailureRate must be in [0, 1], got %v", suiteField, mw.MaxFailureRate))
		}
		if mw.ProbeSampleSize < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.probeSampleSize must be >= 0, got %d", suiteField, mw.ProbeSampleSize))
		}
		if mw.ProbeIntervalSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.probeIntervalSeconds must be >= 0, got %d", suiteField, mw.ProbeIntervalSeconds))
		}
		if mw.EchoListenPort < 0 || mw.EchoListenPort > 65535 {
			errs = append(errs, fmt.Errorf("suites.%s.echoListenPort must be in [0, 65535], got %d", suiteField, mw.EchoListenPort))
		}
		if mw.MinStateRootFreeGiB < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.minStateRootFreeGiB must be >= 0, got %d", suiteField, mw.MinStateRootFreeGiB))
		}
		if mw.ReadinessPollMs < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.readinessPollMs must be >= 0, got %d", suiteField, mw.ReadinessPollMs))
		}
		if mw.SandboxTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.sandboxTimeoutSeconds must be >= 0, got %d", suiteField, mw.SandboxTimeoutSeconds))
		}
		if mw.OvercommitMemoryRatio < 0 || (mw.OvercommitMemoryRatio > 0 && mw.OvercommitMemoryRatio < 1.0) {
			errs = append(errs, fmt.Errorf("suites.%s.overcommitMemoryRatio must be 0 (default) or >= 1.0, got %v", suiteField, mw.OvercommitMemoryRatio))
		}
		if mw.TargetBudgetMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.targetBudgetMiB must be >= 0, got %d", suiteField, mw.TargetBudgetMiB))
		}
		if mw.PostOOMProbeCount < 0 {
			errs = append(errs, fmt.Errorf("suites.%s.postOomProbeCount must be >= 0, got %d", suiteField, mw.PostOOMProbeCount))
		}
	}
	validateMixedSpec("mixedWorkload", p.Suites.MixedWorkload)
	validateMixedSpec("mixedOomIsolation", p.Suites.MixedOOMIsolation)

	if ri := p.Suites.RuntimeInitOverhead; ri != nil {
		validateSampler("runtimeInitOverhead", ri.TraceSamplerArg)
		if ri.EnvCount < 0 {
			errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead.envCount must be >= 0, got %d", ri.EnvCount))
		}
		if ri.EnvValBytes < 0 {
			errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead.envValBytes must be >= 0, got %d", ri.EnvValBytes))
		}
		if ri.CooldownSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead.cooldownSeconds must be >= 0, got %d", ri.CooldownSeconds))
		}
		if ri.EnvCount > 0 {
			valBytes := max(ri.EnvValBytes, 1)
			// Short-circuit before allocating large maps when raw values already exceed the cap.
			if int64(ri.EnvCount)*int64(valBytes) > maxRuntimeInitEnvPayloadBytes {
				errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead env payload (%d * %d bytes) exceeds %d byte cap", ri.EnvCount, valBytes, maxRuntimeInitEnvPayloadBytes))
			} else if encoded, err := json.Marshal(map[string]any{
				"sandboxId":            "fsb-00000000-0000-0000-0000-000000000000",
				"generation":           1,
				"entrypointPolicy":     "keep",
				"preserveRuntimeState": false,
				"envs":                 BuildRuntimeInitEnvs(ri.EnvCount, ri.EnvValBytes),
			}); err != nil {
				errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead failed to serialize env payload: %w", err))
			} else {
				// Account for Python json.dumps default ", " / ": " spacing (server create_mapping.py).
				estimated := len(encoded) + 8 + 2*ri.EnvCount
				if estimated > maxRuntimeInitEnvPayloadBytes {
					errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead serialized init input (~%d bytes) exceeds %d byte cap", estimated, maxRuntimeInitEnvPayloadBytes))
				}
			}
		}
		seenSuites := make(map[string]struct{}, len(ri.Suites))
		for i, name := range ri.Suites {
			if !slices.Contains(AllowedRuntimeInitChildSuites, name) {
				errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead.suites[%d] %q is unsupported (allowed: %s)", i, name, strings.Join(AllowedRuntimeInitChildSuites, ", ")))
				continue
			}
			if _, dup := seenSuites[name]; dup {
				errs = append(errs, fmt.Errorf("suites.runtimeInitOverhead.suites[%d] %q is duplicated", i, name))
				continue
			}
			seenSuites[name] = struct{}{}
		}
	}

	if vb := p.Suites.VolumeBenchmark; vb != nil {
		validateSampler("volumeBenchmark", vb.TraceSamplerArg)
		seen := make(map[string]struct{}, len(vb.Scenarios))
		for i, sc := range vb.Scenarios {
			if !slices.Contains(AllowedVolumeBenchmarkScenarios, sc) {
				errs = append(errs, fmt.Errorf("suites.volumeBenchmark.scenarios[%d] %q is unsupported (allowed: %s)", i, sc, strings.Join(AllowedVolumeBenchmarkScenarios, ", ")))
				continue
			}
			if _, dup := seen[sc]; dup {
				errs = append(errs, fmt.Errorf("suites.volumeBenchmark.scenarios[%d] %q is duplicated", i, sc))
				continue
			}
			seen[sc] = struct{}{}
		}
		if vb.LifecycleSamples < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.lifecycleSamples must be >= 0, got %d", vb.LifecycleSamples))
		}
		if vb.CrossNodeSamples < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.crossNodeSamples must be >= 0, got %d", vb.CrossNodeSamples))
		}
		if vb.CrossNodePayloadMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.crossNodePayloadMiB must be >= 0, got %d", vb.CrossNodePayloadMiB))
		}
		for i, c := range vb.BurstConcurrencies {
			if c <= 0 {
				errs = append(errs, fmt.Errorf("suites.volumeBenchmark.burstConcurrencies[%d] must be > 0, got %d", i, c))
			}
		}
		for i, c := range vb.ROXConcurrencies {
			if c <= 0 {
				errs = append(errs, fmt.Errorf("suites.volumeBenchmark.roxConcurrencies[%d] must be > 0, got %d", i, c))
			}
		}
		if vb.ROXSeedMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.roxSeedMiB must be >= 0, got %d", vb.ROXSeedMiB))
		}
		if vb.ROXReadMiB < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.roxReadMiB must be >= 0, got %d", vb.ROXReadMiB))
		}
		for i, st := range vb.DensitySteps {
			if st <= 0 {
				errs = append(errs, fmt.Errorf("suites.volumeBenchmark.densitySteps[%d] must be > 0, got %d", i, st))
			}
		}
		if vb.DensityHoldSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.densityHoldSeconds must be >= 0, got %d", vb.DensityHoldSeconds))
		}
		if vb.DensityBatchConcurrency < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.densityBatchConcurrency must be >= 0, got %d", vb.DensityBatchConcurrency))
		}
		if vb.SoakDurationSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.soakDurationSeconds must be >= 0, got %d", vb.SoakDurationSeconds))
		}
		if vb.SoakStream1Workers < 0 || vb.SoakStream2Workspaces < 0 || vb.SoakStream3Readers < 0 || vb.SoakStream4ClaimsPerSC < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark soak worker/claim counts must be >= 0"))
		}
		if vb.ReadinessPollMs < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.readinessPollMs must be >= 0, got %d", vb.ReadinessPollMs))
		}
		if vb.SandboxTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.sandboxTimeoutSeconds must be >= 0, got %d", vb.SandboxTimeoutSeconds))
		}
		if vb.MetricsPort < 0 || vb.MetricsPort > 65535 {
			errs = append(errs, fmt.Errorf("suites.volumeBenchmark.metricsPort must be in 0..65535, got %d", vb.MetricsPort))
		}
		if err := validateVolumeAbsPath("suites.volumeBenchmark.mountPath", vb.MountPath); err != nil {
			errs = append(errs, err)
		}
		if err := validateVolumeAbsPath("suites.volumeBenchmark.volumeStoreRoot", vb.VolumeStoreRoot); err != nil {
			errs = append(errs, err)
		}
		if strings.TrimSpace(vb.ROXVolumeSize) != "" {
			q, err := resource.ParseQuantity(strings.TrimSpace(vb.ROXVolumeSize))
			if err != nil {
				errs = append(errs, fmt.Errorf("suites.volumeBenchmark.roxVolumeSize %q is invalid: %w", vb.ROXVolumeSize, err))
			} else if q.Sign() <= 0 {
				errs = append(errs, fmt.Errorf("suites.volumeBenchmark.roxVolumeSize must be > 0, got %q", vb.ROXVolumeSize))
			}
		}
	}

	if vf := p.Suites.VolumeFault; vf != nil {
		validateSampler("volumeFault", vf.TraceSamplerArg)
		seen := make(map[string]struct{}, len(vf.Scenarios))
		for i, sc := range vf.Scenarios {
			if !slices.Contains(AllowedVolumeFaultScenarios, sc) {
				errs = append(errs, fmt.Errorf("suites.volumeFault.scenarios[%d] %q is unsupported (allowed: %s)", i, sc, strings.Join(AllowedVolumeFaultScenarios, ", ")))
				continue
			}
			if _, dup := seen[sc]; dup {
				errs = append(errs, fmt.Errorf("suites.volumeFault.scenarios[%d] %q is duplicated", i, sc))
				continue
			}
			seen[sc] = struct{}{}
		}
		if vf.JanitorSweepTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeFault.janitorSweepTimeoutSeconds must be >= 0, got %d", vf.JanitorSweepTimeoutSeconds))
		}
		if vf.StaleAgeMinutes < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeFault.staleAgeMinutes must be >= 0, got %d", vf.StaleAgeMinutes))
		}
		if vf.FreshAgeMinutes < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeFault.freshAgeMinutes must be >= 0, got %d", vf.FreshAgeMinutes))
		}
		if vf.StaleAgeMinutes >= 0 && vf.FreshAgeMinutes >= 0 {
			effStale := vf.StaleAgeMinutes
			if effStale == 0 {
				effStale = 25
			}
			effFresh := vf.FreshAgeMinutes
			if effFresh == 0 {
				effFresh = 2
			}
			if effFresh >= effStale {
				errs = append(errs, fmt.Errorf("suites.volumeFault.freshAgeMinutes (%d) must be < staleAgeMinutes (%d)", effFresh, effStale))
			}
		}
		if vf.ReadinessPollMs < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeFault.readinessPollMs must be >= 0, got %d", vf.ReadinessPollMs))
		}
		if vf.SandboxTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("suites.volumeFault.sandboxTimeoutSeconds must be >= 0, got %d", vf.SandboxTimeoutSeconds))
		}
		if err := validateVolumeAbsPath("suites.volumeFault.mountPath", vf.MountPath); err != nil {
			errs = append(errs, err)
		}
		if err := validateVolumeAbsPath("suites.volumeFault.volumeStoreRoot", vf.VolumeStoreRoot); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func validateVolumeAbsPath(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if !strings.HasPrefix(trimmed, "/") {
		return fmt.Errorf("%s must be an absolute path starting with '/', got %q", field, raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return fmt.Errorf("%s must not contain '..' path traversal, got %q", field, raw)
		}
	}
	if path.Clean(trimmed) == "/" {
		return fmt.Errorf("%s must not be root '/'", field)
	}
	return nil
}

// EffectiveSamplerArg returns the trace head-sampling ratio for a given suite.
func (p *BenchmarkProfile) EffectiveSamplerArg(suiteName string) float64 {
	switch suiteName {
	case "schedule-burst":
		if p.Suites.ScheduleBurst != nil && p.Suites.ScheduleBurst.TraceSamplerArg != nil {
			return *p.Suites.ScheduleBurst.TraceSamplerArg
		}
	case "steady-churn":
		if p.Suites.SteadyChurn != nil && p.Suites.SteadyChurn.TraceSamplerArg != nil {
			return *p.Suites.SteadyChurn.TraceSamplerArg
		}
	case "pause-resume":
		if p.Suites.PauseResume != nil && p.Suites.PauseResume.TraceSamplerArg != nil {
			return *p.Suites.PauseResume.TraceSamplerArg
		}
	case "full-snapshot":
		if p.Suites.FullSnapshot != nil && p.Suites.FullSnapshot.TraceSamplerArg != nil {
			return *p.Suites.FullSnapshot.TraceSamplerArg
		}
	case "rootfs-only-restore":
		if p.Suites.RootfsOnlyRestore != nil && p.Suites.RootfsOnlyRestore.TraceSamplerArg != nil {
			return *p.Suites.RootfsOnlyRestore.TraceSamplerArg
		}
	case "wake-storm":
		if p.Suites.WakeStorm != nil && p.Suites.WakeStorm.TraceSamplerArg != nil {
			return *p.Suites.WakeStorm.TraceSamplerArg
		}
	case "high-density-soak":
		if p.Suites.HighDensitySoak != nil && p.Suites.HighDensitySoak.TraceSamplerArg != nil {
			return *p.Suites.HighDensitySoak.TraceSamplerArg
		}
	case "density-ramp":
		if p.Suites.DensityRamp != nil && p.Suites.DensityRamp.TraceSamplerArg != nil {
			return *p.Suites.DensityRamp.TraceSamplerArg
		}
	case "dataplane-microbench":
		if p.Suites.DataplaneMicrobench != nil && p.Suites.DataplaneMicrobench.TraceSamplerArg != nil {
			return *p.Suites.DataplaneMicrobench.TraceSamplerArg
		}
	case "noisy-neighbor":
		if p.Suites.NoisyNeighbor != nil && p.Suites.NoisyNeighbor.TraceSamplerArg != nil {
			return *p.Suites.NoisyNeighbor.TraceSamplerArg
		}
	case "rollout-disruption":
		if p.Suites.RolloutDisruption != nil && p.Suites.RolloutDisruption.TraceSamplerArg != nil {
			return *p.Suites.RolloutDisruption.TraceSamplerArg
		}
	case "egress-scale":
		if p.Suites.EgressScale != nil && p.Suites.EgressScale.TraceSamplerArg != nil {
			return *p.Suites.EgressScale.TraceSamplerArg
		}
	case "soft-memory-reclaim":
		if p.Suites.SoftMemoryReclaim != nil && p.Suites.SoftMemoryReclaim.TraceSamplerArg != nil {
			return *p.Suites.SoftMemoryReclaim.TraceSamplerArg
		}
	case "mixed-workload":
		if p.Suites.MixedWorkload != nil && p.Suites.MixedWorkload.TraceSamplerArg != nil {
			return *p.Suites.MixedWorkload.TraceSamplerArg
		}
	case "mixed-oom-isolation":
		if p.Suites.MixedOOMIsolation != nil && p.Suites.MixedOOMIsolation.TraceSamplerArg != nil {
			return *p.Suites.MixedOOMIsolation.TraceSamplerArg
		}
	case "runtime-init-overhead":
		if p.Suites.RuntimeInitOverhead != nil && p.Suites.RuntimeInitOverhead.TraceSamplerArg != nil {
			return *p.Suites.RuntimeInitOverhead.TraceSamplerArg
		}
	case "volume-benchmark":
		if p.Suites.VolumeBenchmark != nil && p.Suites.VolumeBenchmark.TraceSamplerArg != nil {
			return *p.Suites.VolumeBenchmark.TraceSamplerArg
		}
	case "volume-fault":
		if p.Suites.VolumeFault != nil && p.Suites.VolumeFault.TraceSamplerArg != nil {
			return *p.Suites.VolumeFault.TraceSamplerArg
		}
	}
	return p.Environment.Tracing.DefaultSamplerArg
}

// TemplateDiskMatches reports whether a template's disk resource limit equals
// wantDiskGiB (comparing parsed Kubernetes quantities so equivalent forms like
// "20Gi" and "20480Mi" match). When wantDiskGiB <= 0, any disk limit matches.
func TemplateDiskMatches(diskLimit string, wantDiskGiB int) bool {
	if wantDiskGiB <= 0 {
		return true
	}
	raw := strings.TrimSpace(diskLimit)
	if raw == "" {
		return false
	}
	got, err := resource.ParseQuantity(raw)
	if err != nil {
		return false
	}
	want := resource.MustParse(fmt.Sprintf("%dGi", wantDiskGiB))
	return got.Cmp(want) == 0
}
