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

package collector

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
)

const softReclaimEnvFlag = "FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM"

// SoftReclaimPoolSpec configures a temporary single-Fastlet ResourceAware pool for A/B testing.
type SoftReclaimPoolSpec struct {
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

// SoftReclaimPoolHandle identifies the temporary SandboxPool and its Ready Fastlet Pod.
type SoftReclaimPoolHandle struct {
	PoolName         string
	Namespace        string
	FastletPodName   string
	NodeName         string
	KernelVersion    string
	FastletImage     string
	GVR              schema.GroupVersionResource
	BudgetMiB        int
	SandboxMemoryMiB int
	MaxSlots         int
}

// SoftReclaimMetrics holds point-in-time cgroup and L1 reclaim metrics for one Fastlet Pod.
type SoftReclaimMetrics struct {
	AggregateMemoryMiB    float64
	AggregateLimitMiB     float64
	BalloonInflatedMiB    float64
	ReclaimedBytesBalloon float64
	ReclaimedBytesCgroup  float64
	GuestOOMEvents        int64
	HostOOMEvents         int64
	WaitDeflateTimeouts   int64
	MetricsPresent        bool
	EffectiveMemory       bool
	AdmissionBlocked      bool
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

// OOMBlastRadiusSnapshot inspects sandbox-subtree cgroup OOM kills versus sibling Fastlet/Egress/Proxy
// containers, node-level firecracker-runtime containers, and host /proc/vmstat + /proc/meminfo health.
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

// PrepareSoftReclaimNode selects the confirmed-idle Ready Firecracker node with the most
// unallocated CPU, isolates it once for the entire A/B run (evicting its idle primary Fastlet Pod
// without mutating the base SandboxPool), and returns a restore callback that removes the taint
// and waits for the primary Fastlet Pod to recover.
func (c *ClusterOps) PrepareSoftReclaimNode(ctx context.Context, scraper *PrometheusScraper) (string, func(context.Context) error, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return "", nil, fmt.Errorf("PrepareSoftReclaimNode requires kubernetes clientset and dynamic client")
	}
	basePool, poolGVR, err := c.resolveSandboxPool(ctx, "")
	if err != nil {
		return "", nil, err
	}
	ns := basePool.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
		if ns == "" {
			ns = DefaultResourceNamespace
		}
	}
	pods, lErr := c.listPoolFastletPods(ctx, ns, basePool.GetName())
	if lErr != nil {
		return "", nil, lErr
	}
	seen := make(map[string]struct{}, len(pods))
	candidates := make([]string, 0, len(pods))
	for _, p := range pods {
		if p.DeletionTimestamp == nil && p.Spec.NodeName != "" && isPodContainersReady(&p) {
			if _, ok := seen[p.Spec.NodeName]; !ok {
				seen[p.Spec.NodeName] = struct{}{}
				candidates = append(candidates, p.Spec.NodeName)
			}
		}
	}
	if len(candidates) == 0 {
		return "", nil, fmt.Errorf("no Ready Fastlet node found to schedule temporary soft-memory-reclaim pool")
	}
	idleCandidates, busyReasons, idleErr := c.filterIdleFastletNodes(ctx, ns, basePool.GetName(), poolGVR, candidates, scraper)
	if idleErr != nil {
		return "", nil, fmt.Errorf("confirm idle Fastlet node before isolation: %w", idleErr)
	}
	if len(idleCandidates) == 0 {
		return "", nil, fmt.Errorf("refusing to isolate any Fastlet node: no confirmed-idle candidate found (%s)", strings.Join(busyReasons, "; "))
	}
	targetNode := selectBestFastletNode(ctx, c.clients, idleCandidates)
	if targetNode == "" {
		return "", nil, fmt.Errorf("no idle Ready Fastlet node found to schedule temporary soft-memory-reclaim pool")
	}

	isoState, isoErr := c.IsolateFastletNode(ctx, targetNode)
	if isoErr != nil {
		if isoState != nil && (isoState.TaintAdded || len(isoState.DeletedPods) > 0) {
			rCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			var rErr error
			if isoState.TaintAdded {
				rErr = c.RestoreFastletNode(rCtx, targetNode)
			}
			if rErr == nil && len(isoState.DeletedPods) > 0 {
				_ = c.WaitForFastletOnNodeReady(rCtx, targetNode)
			}
			cancel()
		}
		return "", nil, fmt.Errorf("isolate target node %q for soft-memory-reclaim: %w", targetNode, isoErr)
	}
	isolated := isoState != nil && (isoState.TaintAdded || len(isoState.DeletedPods) > 0)
	restore := func(_ context.Context) error {
		if !isolated {
			return nil
		}
		rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := c.RestoreFastletNode(rCtx, targetNode); err != nil {
			return err
		}
		return c.WaitForFastletOnNodeReady(rCtx, targetNode)
	}
	if err := c.waitNodeFastletsGone(ctx, ns, targetNode); err != nil {
		_ = restore(context.Background())
		return "", nil, fmt.Errorf("wait primary fastlet exit on node %q: %w", targetNode, err)
	}
	return targetNode, restore, nil
}

// CreateTempSoftReclaimPool clones the base SandboxPool into a bounded-budget single-Fastlet
// ResourceAware pool (reusing buildColocationPoolObject), waits for Ready, and returns its handle.
func (c *ClusterOps) CreateTempSoftReclaimPool(ctx context.Context, spec SoftReclaimPoolSpec) (*SoftReclaimPoolHandle, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("CreateTempSoftReclaimPool requires kubernetes clientset and dynamic client")
	}
	basePool, gvr, err := c.resolveSandboxPool(ctx, "")
	if err != nil {
		return nil, err
	}
	ns := basePool.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
		if ns == "" {
			ns = DefaultResourceNamespace
		}
	}

	targetNode := strings.TrimSpace(spec.TargetNode)
	if targetNode == "" {
		return nil, fmt.Errorf("CreateTempSoftReclaimPool requires TargetNode (call PrepareSoftReclaimNode first)")
	}

	cpuStr, sandboxMemMiB, cpuOvercommit, overcommitMem, maxSlots, budgetMiB := resolveTempPoolResources(basePool, spec)
	tag := "reclaim"
	if spec.Mode == "baseline" {
		tag = "base"
	} else if spec.Mode == "oom-isolation" || spec.Mode == "oom" {
		tag = "oom"
	}
	tempName := fmt.Sprintf("bench-l1-%s-%x", tag, time.Now().UTC().UnixNano()&0xfffff)

	tempPool, effectiveImage := buildSoftReclaimPoolObject(basePool, tempName, ns, targetNode, spec, cpuStr, sandboxMemMiB, cpuOvercommit, overcommitMem, maxSlots)
	handle := &SoftReclaimPoolHandle{
		PoolName: tempName, Namespace: ns, NodeName: targetNode, FastletImage: effectiveImage,
		GVR: gvr, BudgetMiB: budgetMiB, SandboxMemoryMiB: sandboxMemMiB, MaxSlots: maxSlots,
	}
	if _, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Create(ctx, tempPool, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("create temp SandboxPool %s/%s: %w", ns, tempName, err)
	}
	pollErr := wait.PollUntilContextTimeout(ctx, time.Second, 3*time.Minute, true, func(pollCtx context.Context) (bool, error) {
		pods, lErr := c.listPoolFastletPods(pollCtx, ns, tempName)
		if lErr != nil {
			if isTransientRolloutPollError(lErr) {
				return false, nil
			}
			return false, lErr
		}
		for i := range pods {
			if pods[i].DeletionTimestamp == nil && isPodContainersReady(&pods[i]) {
				handle.FastletPodName = pods[i].Name
				if pods[i].Spec.NodeName != "" {
					handle.NodeName = pods[i].Spec.NodeName
				}
				return true, nil
			}
		}
		return false, nil
	})
	if pollErr != nil {
		diag := c.diagnosePoolRolloutStall(ns, tempName, nil)
		_ = c.DeleteTempSoftReclaimPool(context.Background(), handle)
		return nil, fmt.Errorf("wait temp pool %s/%s ready (%s): %w", ns, tempName, diag, pollErr)
	}
	if node, nErr := c.clients.Clientset.CoreV1().Nodes().Get(ctx, handle.NodeName, metav1.GetOptions{}); nErr == nil && node != nil {
		handle.KernelVersion = strings.TrimSpace(node.Status.NodeInfo.KernelVersion)
	}
	return handle, nil
}

// DeleteTempSoftReclaimPool waits for all Sandboxes on the temporary pool to finish async
// teardown (preventing orphaned ublk devices), deletes the SandboxPool, and waits for its
// Fastlet Pod to exit.
func (c *ClusterOps) DeleteTempSoftReclaimPool(_ context.Context, handle *SoftReclaimPoolHandle) error {
	if handle == nil || handle.PoolName == "" || c.clients == nil || c.clients.DynamicClient == nil {
		return nil
	}
	cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var firstErr error
	if err := c.waitPoolSandboxesGone(cleanCtx, handle.Namespace, handle.PoolName, handle.GVR); err != nil {
		firstErr = err
	}
	if err := c.clients.DynamicClient.Resource(handle.GVR).Namespace(handle.Namespace).Delete(cleanCtx, handle.PoolName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		if firstErr == nil {
			firstErr = err
		}
		return firstErr
	}
	if err := wait.PollUntilContextTimeout(cleanCtx, 500*time.Millisecond, 60*time.Second, true, func(pollCtx context.Context) (bool, error) {
		pods, lErr := c.listPoolFastletPods(pollCtx, handle.Namespace, handle.PoolName)
		if lErr != nil {
			if isTransientRolloutPollError(lErr) {
				return false, nil
			}
			return false, lErr
		}
		return len(pods) == 0, nil
	}); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// filterIdleFastletNodes verifies fail-closed that candidate nodes have no live Sandbox CRs
// attached to any Fastlet Pod on the node and (when scraper is available) zero active Fastlet
// admission slots before IsolateFastletNode evicts pods on that node.
func (c *ClusterOps) filterIdleFastletNodes(ctx context.Context, ns, basePoolName string, poolGVR schema.GroupVersionResource, candidates []string, scraper *PrometheusScraper) ([]string, []string, error) {
	allPods, err := c.clients.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("list pods in %s: %w", ns, err)
	}
	candidateSet := make(map[string]struct{}, len(candidates))
	for _, n := range candidates {
		candidateSet[n] = struct{}{}
	}
	nodeFastlets := make(map[string][]corev1.Pod, len(candidates))
	podToNode := make(map[string]string)
	uidToNode := make(map[string]string)
	for i := range allPods.Items {
		p := allPods.Items[i]
		if !isFastletPod(&p) || p.Spec.NodeName == "" {
			continue
		}
		if _, ok := candidateSet[p.Spec.NodeName]; !ok {
			continue
		}
		nodeFastlets[p.Spec.NodeName] = append(nodeFastlets[p.Spec.NodeName], p)
		podToNode[p.Name] = p.Spec.NodeName
		if p.UID != "" {
			uidToNode[string(p.UID)] = p.Spec.NodeName
		}
	}

	sbGVR := sandboxGVRForPool(poolGVR)
	sbList, sbErr := c.clients.DynamicClient.Resource(sbGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if sbErr != nil && apierrors.IsNotFound(sbErr) && sbGVR != SandboxGVRV1Alpha1 {
		sbList, sbErr = c.clients.DynamicClient.Resource(SandboxGVRV1Alpha1).Namespace(ns).List(ctx, metav1.ListOptions{})
	}
	if sbErr != nil {
		return nil, nil, fmt.Errorf("list Sandbox CRs in %s: %w", ns, sbErr)
	}

	busyByNode := make(map[string]string, len(candidates))
	markBusy := func(node, reason string) {
		if _, exists := busyByNode[node]; !exists {
			busyByNode[node] = reason
		}
	}
	for i := range sbList.Items {
		sb := &sbList.Items[i]
		state, _, _ := unstructured.NestedString(sb.Object, "status", "runtime", "state")
		if sb.GetDeletionTimestamp() == nil {
			switch state {
			case "Paused", "Stopped", "Failed":
				continue
			}
		}
		fastletName, _, _ := unstructured.NestedString(sb.Object, "status", "placement", "fastletName")
		fastletUID, _, _ := unstructured.NestedString(sb.Object, "status", "placement", "fastletPodUID")
		if fastletName == "" {
			fastletName, _, _ = unstructured.NestedString(sb.Object, "status", "assignedPod")
		}
		if node, ok := podToNode[fastletName]; ok {
			markBusy(node, fmt.Sprintf("node %s hosts active sandbox %s", node, sb.GetName()))
			continue
		}
		if node, ok := uidToNode[fastletUID]; ok {
			markBusy(node, fmt.Sprintf("node %s hosts active sandbox %s", node, sb.GetName()))
			continue
		}
		// Unplaced active Sandbox targeting the base pool (or default pool) could land on any candidate node.
		if fastletName == "" && fastletUID == "" {
			poolRef, _, _ := unstructured.NestedString(sb.Object, "spec", "poolRef")
			if poolRef == "" || poolRef == basePoolName {
				for _, node := range candidates {
					markBusy(node, fmt.Sprintf("unplaced active sandbox %s on pool %q", sb.GetName(), poolRef))
				}
			}
		}
	}

	var idle, reasons []string
	for _, node := range candidates {
		if reason, busy := busyByNode[node]; busy {
			reasons = append(reasons, reason)
			continue
		}
		if scraper != nil {
			nodeBusy := false
			for i := range nodeFastlets[node] {
				pod := &nodeFastlets[node][i]
				if pod.DeletionTimestamp != nil {
					reasons = append(reasons, fmt.Sprintf("node %s has terminating fastlet %s", node, pod.Name))
					nodeBusy = true
					break
				}
				var tgt ScrapeTarget
				for _, t := range resolvePodScrapeTargets(pod) {
					if t.Component == ComponentFSBFastlet {
						tgt = t
						break
					}
				}
				if tgt.URL == "" {
					reasons = append(reasons, fmt.Sprintf("node %s fastlet %s has no metrics target", node, pod.Name))
					nodeBusy = true
					break
				}
				sCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				ms, mErr := scraper.ScrapeTarget(sCtx, tgt)
				cancel()
				if mErr != nil || ms == nil {
					reasons = append(reasons, fmt.Sprintf("node %s fastlet %s metrics unreachable: %v", node, pod.Name, mErr))
					nodeBusy = true
					break
				}
				byState := ms.SumByLabel("fast_sandbox_fastlet_admission_slots", "state")
				active := max(byState["used"], byState["running"]+byState["creating"]+byState["deleting"])
				if active > 0 {
					reasons = append(reasons, fmt.Sprintf("node %s fastlet %s has %.0f active admission slot(s)", node, pod.Name, active))
					nodeBusy = true
					break
				}
			}
			if nodeBusy {
				continue
			}
		}
		idle = append(idle, node)
	}
	return idle, reasons, nil
}

func sandboxGVRForPool(poolGVR schema.GroupVersionResource) schema.GroupVersionResource {
	group, version := poolGVR.Group, poolGVR.Version
	if group == "" {
		group = "sandbox.fast.io"
	}
	if version == "" {
		version = "v1alpha2"
	}
	return schema.GroupVersionResource{Group: group, Version: version, Resource: "sandboxes"}
}

func (c *ClusterOps) waitPoolSandboxesGone(ctx context.Context, ns, poolName string, poolGVR schema.GroupVersionResource) error {
	sbGVR := sandboxGVRForPool(poolGVR)
	return wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, true, func(pollCtx context.Context) (bool, error) {
		list, err := c.clients.DynamicClient.Resource(sbGVR).Namespace(ns).List(pollCtx, metav1.ListOptions{})
		if err != nil {
			if isTransientRolloutPollError(err) {
				return false, nil
			}
			return false, err
		}
		for i := range list.Items {
			ref, _, _ := unstructured.NestedString(list.Items[i].Object, "spec", "poolRef")
			if ref == poolName {
				return false, nil
			}
		}
		return true, nil
	})
}

func (c *ClusterOps) waitNodeFastletsGone(ctx context.Context, ns, nodeName string) error {
	return wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, true, func(pollCtx context.Context) (bool, error) {
		podList, err := c.clients.Clientset.CoreV1().Pods(ns).List(pollCtx, metav1.ListOptions{
			FieldSelector: "spec.nodeName=" + nodeName,
		})
		if err != nil {
			if isTransientRolloutPollError(err) {
				return false, nil
			}
			return false, err
		}
		for i := range podList.Items {
			if isFastletPod(&podList.Items[i]) {
				return false, nil
			}
		}
		return true, nil
	})
}

func resolveFastletTarget(ctx context.Context, clients *Clients, namespace, podName string) (ScrapeTarget, *corev1.Pod, error) {
	pod, err := clients.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return ScrapeTarget{}, nil, err
	}
	for _, tgt := range resolvePodScrapeTargets(pod) {
		if tgt.Component == ComponentFSBFastlet {
			return tgt, pod, nil
		}
	}
	return ScrapeTarget{}, nil, fmt.Errorf("no fastlet metrics target found on pod %s/%s", namespace, podName)
}

// ScrapeFastletPromSnapshot scrapes one Fastlet Pod's /metrics endpoint into a PromSnapshot
// so callers can compute ComputeDeltas before the temporary SandboxPool is deleted.
func ScrapeFastletPromSnapshot(ctx context.Context, clients *Clients, scraper *PrometheusScraper, namespace, podName string) (*PromSnapshot, error) {
	tgt, _, err := resolveFastletTarget(ctx, clients, namespace, podName)
	if err != nil {
		return nil, err
	}
	return scraper.ScrapeTargets(ctx, []ScrapeTarget{tgt}), nil
}

// ScrapeFastletSoftReclaimMetrics scrapes one Fastlet Pod's /metrics endpoint and, when
// includeEffectiveMem is true, reads effective runtime-cgroup memory (matching Fastlet's
// withoutReclaimableFileCache basis) if the Prometheus gauge is not yet exported.
func ScrapeFastletSoftReclaimMetrics(ctx context.Context, clients *Clients, scraper *PrometheusScraper, namespace, podName string, includeEffectiveMem bool) (*SoftReclaimMetrics, error) {
	tgt, pod, err := resolveFastletTarget(ctx, clients, namespace, podName)
	if err != nil {
		return nil, err
	}
	ms, err := scraper.ScrapeTarget(ctx, tgt)
	if err != nil {
		return nil, err
	}
	const mib = 1024.0 * 1024.0
	agg := map[string]string{"sandbox_uid": ""}
	aggMemBytes := ms.Sum("fast_sandbox_runtime_cgroup_memory_bytes", agg)
	effectiveMem := false
	if len(ms.Samples["fast_sandbox_runtime_cgroup_effective_memory_bytes"]) > 0 {
		aggMemBytes = ms.Sum("fast_sandbox_runtime_cgroup_effective_memory_bytes", agg)
		effectiveMem = true
	} else if includeEffectiveMem && clients != nil && clients.Execer != nil && pod != nil {
		if effBytes, ok := readFastletEffectiveMemoryBytes(ctx, clients, pod); ok {
			aggMemBytes = float64(effBytes)
			effectiveMem = true
		}
	}
	// Use aggregate cgroup oom_kills_total consistently across baseline and reclaim cohorts
	// (leaf OOMs propagate to aggregate memory.events; summing soft_memory_reclaim_oom_events_total would double-count).
	hostOOM := ms.Sum("fast_sandbox_runtime_cgroup_oom_kills_total", agg)
	return &SoftReclaimMetrics{
		AggregateMemoryMiB:    aggMemBytes / mib,
		AggregateLimitMiB:     ms.Sum("fast_sandbox_runtime_cgroup_memory_limit_bytes", agg) / mib,
		BalloonInflatedMiB:    ms.Sum("fast_sandbox_soft_memory_reclaim_balloon_inflated_mib", nil),
		ReclaimedBytesBalloon: ms.Sum("fast_sandbox_soft_memory_reclaimed_bytes_total", map[string]string{"method": "balloon"}),
		ReclaimedBytesCgroup:  ms.Sum("fast_sandbox_soft_memory_reclaimed_bytes_total", map[string]string{"method": "cgroup_reclaim"}),
		GuestOOMEvents:        int64(math.Round(ms.Sum("fast_sandbox_soft_memory_reclaim_oom_events_total", map[string]string{"scope": "guest"}))),
		HostOOMEvents:         int64(math.Round(hostOOM)),
		WaitDeflateTimeouts:   int64(math.Round(ms.Sum("fast_sandbox_soft_memory_reclaim_balloon_api_duration_seconds_count", map[string]string{"operation": "wait_deflate", "result": "timeout"}))),
		MetricsPresent:        len(ms.Samples["fast_sandbox_soft_memory_reclaim_balloon_inflated_mib"]) > 0 || len(ms.Samples["fast_sandbox_soft_memory_reclaim_sandboxes"]) > 0,
		EffectiveMemory:       effectiveMem,
		AdmissionBlocked:      ms.Sum("fast_sandbox_fastlet_resource_admission_state", map[string]string{"state": "BLOCKED"}) > 0,
	}, nil
}

// readFastletEffectiveMemoryBytes reads the Fastlet Pod's shared runtime cgroup
// (memory.current + memory.stat) and applies the exact withoutReclaimableFileCache formula
// used by fast-sandbox's resourceadmission and memoryreclaim observers.
func readFastletEffectiveMemoryBytes(ctx context.Context, clients *Clients, pod *corev1.Pod) (uint64, bool) {
	uid := string(pod.UID)
	uidUS := strings.ReplaceAll(uid, "-", "_")
	script := fmt.Sprintf(`POD_UID=%q; POD_UID_US=%q; CG=""
if [ -d /host/sys/fs/cgroup ]; then
  for d in $(find /host/sys/fs/cgroup -maxdepth 5 -type d \( -name "*${POD_UID}*" -o -name "*${POD_UID_US}*" \) 2>/dev/null); do
    if [ -f "$d/fast-sandbox/memory.current" ]; then CG="$d/fast-sandbox"; break; fi
  done
fi
[ -n "$CG" ] || exit 1
printf 'current ' && cat "$CG/memory.current"
grep -E '^(file|file_mapped|shmem|file_dirty|file_writeback) ' "$CG/memory.stat" 2>/dev/null || true`, uid, uidUS)
	container := pickRuntimeContainer(pod, "fastlet", "fsb-fastlet")
	stdout, _, err := execCommand(ctx, clients.Execer, pod.Namespace, pod.Name, container, []string{"/bin/sh", "-c", script}, 4*time.Second)
	if err != nil {
		return 0, false
	}
	vals := make(map[string]uint64, 6)
	for _, line := range strings.Split(stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			if v, pErr := strconv.ParseUint(fields[1], 10, 64); pErr == nil {
				vals[fields[0]] = v
			}
		}
	}
	current, ok := vals["current"]
	if !ok {
		return 0, false
	}
	pinned := vals["file_mapped"] + vals["shmem"] + vals["file_dirty"] + vals["file_writeback"]
	if vals["file"] <= pinned {
		return current, true
	}
	reclaimable := vals["file"] - pinned
	if reclaimable >= current {
		return 0, true
	}
	return current - reclaimable, true
}

func selectBestFastletNode(ctx context.Context, clients *Clients, candidates []string) string {
	if len(candidates) == 0 {
		return ""
	}
	if len(candidates) == 1 || clients == nil || clients.Clientset == nil {
		return candidates[0]
	}
	pods, err := clients.Clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: "status.phase!=Succeeded,status.phase!=Failed",
	})
	if err != nil {
		return candidates[0]
	}
	reqByNode := make(map[string]int64, len(candidates))
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName == "" {
			continue
		}
		var sumCPU, maxInitCPU int64
		for _, ctr := range p.Spec.Containers {
			sumCPU += ctr.Resources.Requests.Cpu().MilliValue()
		}
		for _, ctr := range p.Spec.InitContainers {
			if m := ctr.Resources.Requests.Cpu().MilliValue(); m > maxInitCPU {
				maxInitCPU = m
			}
		}
		reqByNode[p.Spec.NodeName] += max(sumCPU, maxInitCPU)
	}
	bestNode, bestFree := candidates[0], int64(math.MinInt64)
	for _, nodeName := range candidates {
		node, nErr := clients.Clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if nErr != nil || node == nil {
			continue
		}
		if free := node.Status.Allocatable.Cpu().MilliValue() - reqByNode[nodeName]; free > bestFree {
			bestFree, bestNode = free, nodeName
		}
	}
	return bestNode
}

func resolveTempPoolResources(primary *unstructured.Unstructured, spec SoftReclaimPoolSpec) (cpuStr string, memMiB int, cpuOvercommit string, overcommitMem float64, maxSlots, budgetMiB int) {
	cpuStr = strconv.Itoa(max(1, spec.TemplateVCPUs))
	if existing, found, _ := unstructured.NestedString(primary.Object, "spec", "sandboxResources", "cpu"); found && strings.TrimSpace(existing) != "" {
		cpuStr = strings.TrimSpace(existing)
	}
	memMiB = max(256, spec.TemplateMemoryMiB)
	if existing, found, _ := unstructured.NestedString(primary.Object, "spec", "sandboxResources", "memory"); found && strings.TrimSpace(existing) != "" {
		if q, err := resource.ParseQuantity(strings.TrimSpace(existing)); err == nil && q.Value() > 0 {
			memMiB = max(256, int(math.Round(float64(q.Value())/(1024*1024))))
		}
	}
	cpuOvercommit = "12"
	if existing, found, _ := unstructured.NestedString(primary.Object, "spec", "sandboxResources", "overcommitRatio", "cpu"); found && strings.TrimSpace(existing) != "" {
		cpuOvercommit = strings.TrimSpace(existing)
	}
	overcommitMem = spec.OvercommitMemoryRatio
	if overcommitMem <= 0 {
		overcommitMem = 4.0
	}
	reqMiB := max(1, int(math.Ceil(float64(memMiB)/overcommitMem)))
	targetBudget := spec.TargetBudgetMiB
	if targetBudget <= 0 {
		targetBudget = 12288
	}
	maxSlots = max(max(6, spec.MinSlots), int(math.Ceil(float64(targetBudget)/float64(reqMiB))))
	if maxSlots > 1000 && spec.MinSlots <= 1000 {
		maxSlots = 1000
		reqMiB = max(1, int(math.Ceil(float64(targetBudget)/float64(maxSlots))))
		if reqMiB > memMiB {
			reqMiB = memMiB
		}
		overcommitMem = math.Max(1.0, float64(memMiB)/float64(reqMiB))
	}
	return cpuStr, memMiB, cpuOvercommit, overcommitMem, maxSlots, maxSlots * reqMiB
}

func summarizeContainerStatuses(podName string, statuses []corev1.ContainerStatus) ([]DaemonContainerHealth, int32, bool) {
	out := make([]DaemonContainerHealth, 0, len(statuses))
	var totalRestarts int32
	anyOOM := false
	for _, cs := range statuses {
		state := "unknown"
		reason := ""
		oomKilled := false
		switch {
		case cs.State.Running != nil:
			state = "running"
		case cs.State.Waiting != nil:
			state = "waiting"
			reason = cs.State.Waiting.Reason
		case cs.State.Terminated != nil:
			state = "terminated"
			reason = cs.State.Terminated.Reason
			if cs.State.Terminated.Reason == "OOMKilled" || cs.State.Terminated.ExitCode == 137 {
				oomKilled = true
			}
		}
		if cs.LastTerminationState.Terminated != nil {
			if reason == "" {
				reason = cs.LastTerminationState.Terminated.Reason
			}
			if cs.LastTerminationState.Terminated.Reason == "OOMKilled" || cs.LastTerminationState.Terminated.ExitCode == 137 {
				oomKilled = true
			}
		}
		totalRestarts += cs.RestartCount
		if oomKilled {
			anyOOM = true
		}
		out = append(out, DaemonContainerHealth{
			PodName:               podName,
			ContainerName:         cs.Name,
			Ready:                 cs.Ready,
			State:                 state,
			RestartCount:          cs.RestartCount,
			LastTerminationReason: reason,
			OOMKilled:             oomKilled,
		})
	}
	return out, totalRestarts, anyOOM
}

// InspectOOMBlastRadius captures container statuses on the Fastlet Pod and node firecracker-runtime Pod,
// Node Ready/MemoryPressure conditions, and direct cgroup v2 memory.events + host /proc/vmstat readings.
func (c *ClusterOps) InspectOOMBlastRadius(ctx context.Context, fastletNS, fastletPodName, nodeName string) (*OOMBlastRadiusSnapshot, error) {
	if c.clients == nil || c.clients.Clientset == nil {
		return nil, fmt.Errorf("InspectOOMBlastRadius requires kubernetes clientset")
	}
	if fastletNS == "" {
		fastletNS = c.cfg.ResourceNamespace
		if fastletNS == "" {
			fastletNS = DefaultResourceNamespace
		}
	}
	snap := &OOMBlastRadiusSnapshot{
		Timestamp:      time.Now().UTC(),
		NodeName:       nodeName,
		FastletPodName: fastletPodName,
	}

	pod, err := c.clients.Clientset.CoreV1().Pods(fastletNS).Get(ctx, fastletPodName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get fastlet pod %s/%s: %w", fastletNS, fastletPodName, err)
	}
	if snap.NodeName == "" {
		snap.NodeName = pod.Spec.NodeName
	}
	snap.FastletPodPhase = string(pod.Status.Phase)
	snap.FastletPodReady = pod.DeletionTimestamp == nil && isPodContainersReady(pod)
	flCtrs, flRestarts, flOOM := summarizeContainerStatuses(pod.Name, pod.Status.ContainerStatuses)
	snap.Containers = append(snap.Containers, flCtrs...)
	snap.TotalRestarts += flRestarts
	if flOOM {
		snap.AnyContainerOOMKilled = true
	}

	if snap.NodeName != "" {
		if node, nErr := c.clients.Clientset.CoreV1().Nodes().Get(ctx, snap.NodeName, metav1.GetOptions{}); nErr == nil && node != nil {
			for _, cond := range node.Status.Conditions {
				switch cond.Type {
				case corev1.NodeReady:
					snap.NodeReady = cond.Status == corev1.ConditionTrue
				case corev1.NodeMemoryPressure:
					snap.NodeMemoryPressure = cond.Status == corev1.ConditionTrue
				}
			}
		} else if nErr != nil {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("get node %s: %v", snap.NodeName, nErr))
		}

		if rtPods, rtErr := listFirecrackerRuntimePods(ctx, c.clients.Clientset, c.cfg.SystemNamespace, c.cfg.ResourceNamespace); rtErr == nil {
			for i := range rtPods {
				if rtPods[i].Spec.NodeName == snap.NodeName {
					snap.RuntimePodName = rtPods[i].Name
					snap.RuntimePodReady = rtPods[i].DeletionTimestamp == nil && isPodContainersReady(&rtPods[i])
					rtCtrs, rtRestarts, rtOOM := summarizeContainerStatuses(rtPods[i].Name, rtPods[i].Status.ContainerStatuses)
					snap.Containers = append(snap.Containers, rtCtrs...)
					snap.TotalRestarts += rtRestarts
					if rtOOM {
						snap.AnyContainerOOMKilled = true
					}
					break
				}
			}
			if snap.RuntimePodName == "" {
				snap.Warnings = append(snap.Warnings, fmt.Sprintf("no running firecracker-runtime pod found on node %s", snap.NodeName))
			}
		} else {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("list firecracker-runtime pods: %v", rtErr))
		}
	}

	if c.clients.Execer != nil {
		uid := string(pod.UID)
		uidUS := strings.ReplaceAll(uid, "-", "_")
		script := fmt.Sprintf(`POD_UID=%q; POD_UID_US=%q; POD_DIR=""
if [ -d /host/sys/fs/cgroup ]; then
  for d in $(find /host/sys/fs/cgroup -maxdepth 5 -type d \( -name "*${POD_UID}*" -o -name "*${POD_UID_US}*" \) 2>/dev/null); do
    if [ -d "$d/fast-sandbox" ]; then POD_DIR="$d"; break; fi
  done
fi
if [ -n "$POD_DIR" ]; then
  CG="$POD_DIR/fast-sandbox"
  echo "cg_found=1"
  echo "cg_cur=$(cat "$CG/memory.current" 2>/dev/null || echo 0)"
  MAXV=$(cat "$CG/memory.max" 2>/dev/null || echo 0)
  [ "$MAXV" = "max" ] && MAXV=0
  echo "cg_max=$MAXV"
  echo "cg_max_ev=$(awk '$1=="max"{print $2}' "$CG/memory.events" 2>/dev/null || echo 0)"
  echo "cg_oom=$(awk '$1=="oom"{print $2}' "$CG/memory.events" 2>/dev/null || echo 0)"
  echo "cg_oom_kill=$(awk '$1=="oom_kill"{print $2}' "$CG/memory.events" 2>/dev/null || echo 0)"
  echo "pod_local_oom=$(awk '$1=="oom"{print $2}' "$POD_DIR/memory.events.local" 2>/dev/null || echo 0)"
  echo "pod_local_oom_kill=$(awk '$1=="oom_kill"{print $2}' "$POD_DIR/memory.events.local" 2>/dev/null || echo 0)"
  SIB=0
  for sub in "$POD_DIR"/*; do
    [ -d "$sub" ] || continue
    [ "$(basename "$sub")" = "fast-sandbox" ] && continue
    if [ -r "$sub/memory.events" ]; then
      v=$(awk '$1=="oom_kill"{print $2}' "$sub/memory.events" 2>/dev/null || echo 0)
      SIB=$((SIB + ${v:-0}))
    fi
  done
  echo "sib_oom_kill=$SIB"
fi
VMSTAT=/proc/vmstat; [ -r /host/proc/vmstat ] && VMSTAT=/host/proc/vmstat
MEMINFO=/proc/meminfo; [ -r /host/proc/meminfo ] && MEMINFO=/host/proc/meminfo
echo "host_oom_kill=$(awk '$1=="oom_kill"{print $2}' "$VMSTAT" 2>/dev/null || echo 0)"
echo "mem_total_kb=$(awk '$1=="MemTotal:"{print $2}' "$MEMINFO" 2>/dev/null || echo 0)"
echo "mem_avail_kb=$(awk '$1=="MemAvailable:"{print $2}' "$MEMINFO" 2>/dev/null || echo 0)"`, uid, uidUS)
		container := pickRuntimeContainer(pod, "fastlet", "fsb-fastlet")
		stdout, stderr, execErr := execCommand(ctx, c.clients.Execer, pod.Namespace, pod.Name, container, []string{"/bin/sh", "-c", script}, 6*time.Second)
		if execErr != nil {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("cgroup blast-radius probe on %s/%s: %v (%s)", pod.Namespace, pod.Name, execErr, strings.TrimSpace(stderr)))
		} else {
			const mib = 1024.0 * 1024.0
			kv := parseKeyValues(stdout)
			snap.CgroupProbeSucceeded = kv["cg_found"] == 1
			if v, ok := kv["cg_cur"]; ok && v > 0 {
				snap.SandboxCgroupMemMiB = float64(v) / mib
			}
			if v, ok := kv["cg_max"]; ok && v > 0 {
				snap.SandboxCgroupLimitMiB = float64(v) / mib
			}
			snap.SandboxCgroupMaxEvents = kv["cg_max_ev"]
			snap.SandboxCgroupOOMEvents = kv["cg_oom"]
			snap.SandboxCgroupOOMKills = kv["cg_oom_kill"]
			snap.SiblingContainerOOMKills = kv["sib_oom_kill"]
			snap.PodOuterLocalOOMKills = max(kv["pod_local_oom"], kv["pod_local_oom_kill"])
			snap.HostVmstatOOMKills = kv["host_oom_kill"]
			if v, ok := kv["mem_total_kb"]; ok && v > 0 {
				snap.HostMemTotalMiB = float64(v) / 1024.0
			}
			if v, ok := kv["mem_avail_kb"]; ok && v > 0 {
				snap.HostMemAvailableMiB = float64(v) / 1024.0
			}
		}
	}
	return snap, nil
}

func buildSoftReclaimPoolObject(primary *unstructured.Unstructured, name, ns, targetNode string, spec SoftReclaimPoolSpec, cpuStr string, sandboxMemMiB int, cpuOvercommit string, overcommitMem float64, maxSlots int) (*unstructured.Unstructured, string) {
	obj := buildColocationPoolObject(primary, name, ns, targetNode)
	obj.SetLabels(map[string]string{softReclaimTempLabelKey: "true"})

	specMap, _ := obj.Object["spec"].(map[string]any)
	specMap["maxSandboxesPerPod"] = int64(maxSlots)
	tolerations, _, _ := unstructured.NestedSlice(specMap, "fastletTemplate", "spec", "tolerations")
	tolerations = append(tolerations, map[string]any{
		"key":      IsolationTaintKey,
		"operator": "Equal",
		"value":    IsolationTaintValue,
		"effect":   "NoSchedule",
	})
	_ = unstructured.SetNestedSlice(specMap, tolerations, "fastletTemplate", "spec", "tolerations")
	pids := int64(256)
	if existing, found, _ := unstructured.NestedInt64(specMap, "sandboxResources", "pids"); found && existing > 0 {
		pids = existing
	}
	specMap["sandboxResources"] = map[string]any{
		"mode": "ResourceAware", "cpu": cpuStr,
		"memory": fmt.Sprintf("%dMi", sandboxMemMiB), "pids": pids,
		"overcommitRatio": map[string]any{"cpu": cpuOvercommit, "memory": strconv.FormatFloat(overcommitMem, 'f', -1, 64)},
	}
	effectiveImage := ""
	if containers, found, _ := unstructured.NestedSlice(specMap, "fastletTemplate", "spec", "containers"); found && len(containers) > 0 {
		targetIdx := -1
		for i, raw := range containers {
			if cMap, ok := raw.(map[string]any); ok && cMap["name"] == "fastlet" {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 {
			targetIdx = 0
		}
		if cMap, ok := containers[targetIdx].(map[string]any); ok {
			// Let fast-sandbox-controller compute bounded Fastlet resources from the temp pool's
			// maxSandboxesPerPod and sandboxResources rather than inheriting primary-pool overrides.
			delete(cMap, "resources")
			if img := strings.TrimSpace(spec.FastletImage); img != "" {
				cMap["image"] = img
			}
			effectiveImage, _ = cMap["image"].(string)
			envSlice, _ := cMap["env"].([]any)
			filtered := make([]any, 0, len(envSlice)+1)
			for _, item := range envSlice {
				if m, ok := item.(map[string]any); ok {
					if envName, _ := m["name"].(string); envName == softReclaimEnvFlag ||
						strings.HasPrefix(envName, "FAST_SANDBOX_SOFT_RECLAIM_") ||
						envName == "FAST_SANDBOX_MEMORY_LOW_WATERMARK" ||
						envName == "FAST_SANDBOX_MEMORY_HIGH_WATERMARK" {
						continue
					}
				}
				filtered = append(filtered, item)
			}
			cMap["env"] = append(filtered, map[string]any{"name": softReclaimEnvFlag, "value": strconv.FormatBool(spec.EnableSoftReclaim)})
			containers[targetIdx] = cMap
			_ = unstructured.SetNestedSlice(specMap, containers, "fastletTemplate", "spec", "containers")
		}
	}
	return obj, effectiveImage
}
