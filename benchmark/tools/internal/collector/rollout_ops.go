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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	RolloutScenarioController   = "controller_rollout"
	RolloutScenarioPool         = "pool_rollout"
	RolloutScenarioPoolBlocked  = "pool_rollout_blocked"
	RolloutScenarioPoolInPlace  = "pool_rollout_inplace"
	RolloutScenarioMultiFastlet = "multi_fastlet_colocation"
	RolloutScenarioDaemonSet    = "daemonset_rollout"
	RolloutScenarioNodeDrain    = "node_drain"

	rolloutTriggerAnnotationKey = "bench.opensandbox.io/rollout-trigger"
	rolloutTriggerEnvName       = "BENCH_ROLLOUT_TRIGGER"
	colocationTempLabelKey      = "bench.opensandbox.io/colocation-temp"
	rolloutTempLabelKey         = "bench.opensandbox.io/rollout-temp"
	softReclaimTempLabelKey     = "bench.opensandbox.io/soft-reclaim-temp"
	preferredBenchmarkPoolName  = "opensandbox-bench-pool"
	fastletDrainingAnnotation   = "fast-sandbox.io/draining"
	controllerSettleHold        = 10 * time.Second
	tempColocationMaxSandboxes  = 16
	tempRolloutMaxSandboxes     = 32
)

var (
	// ErrRolloutVerification marks rollout stalls, timeouts, and surge-pod storm aborts
	// so CLI callers can map them to exit code 2 (verification failure) rather than
	// exit code 1 (RBAC, usage, or infrastructure error).
	ErrRolloutVerification = errors.New("rollout verification failed")
	errPendingSurgeStorm   = errors.New("runaway pending surge-pod storm")
)

// RolloutTriggerOptions configures cluster rollout disruption operations.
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
	// OnBeforePatch is an optional hook invoked immediately before Deployment.Patch
	// in TriggerControllerRollout (after pre-patch K8s GET/LIST snapshots complete)
	// so callers can launch in-flight FastPath RPCs right across the SIGTERM window.
	OnBeforePatch func()
	// OnColocationReady is an optional hook invoked by TriggerMultiFastletColocation
	// once the co-located temporary Fastlet Pod(s) are Ready on the target node and
	// before cleanup begins, allowing callers to run live workloads against the pool.
	OnColocationReady func(ctx context.Context, poolName string) error
}

// RolloutTriggerResult summarizes a completed or timed-out rollout trigger operation.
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

// TriggerRollout executes one of the rollout disruption scenarios:
//   - controller_rollout: triggers a Deployment rolling update of fast-sandbox-controller
//     without modifying SandboxPool and verifies Fastlet Pods/revision remain untouched
//   - pool_rollout: triggers a SandboxPool rolling upgrade via template annotation & env update
//   - pool_rollout_blocked: triggers a SandboxPool upgrade with podAntiAffinity intact to observe
//     full-node Blocked phase / draining behavior and then cleanly rolls back
//   - multi_fastlet_colocation: temporarily deploys a sibling SandboxPool pinned to an active node
//     without podAntiAffinity to exercise shared hostPath cache/GC contention, then cleans it up
//   - daemonset_rollout: triggers a rolling restart of the firecracker-runtime DaemonSet
func (c *ClusterOps) TriggerRollout(ctx context.Context, scenario string, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 3 * time.Minute
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 1 * time.Second
	}
	if opts.ColocationHold <= 0 {
		opts.ColocationHold = 10 * time.Second
	}
	if opts.BlockedObserve <= 0 {
		opts.BlockedObserve = 45 * time.Second
	}

	switch scenario {
	case RolloutScenarioController:
		return c.TriggerControllerRollout(ctx, opts)
	case RolloutScenarioPool:
		return c.TriggerFastletPoolRollout(ctx, opts)
	case RolloutScenarioPoolInPlace:
		opts.RelaxAntiAffinity = false
		res, err := c.TriggerFastletPoolRollout(ctx, opts)
		if res != nil {
			res.Scenario = RolloutScenarioPoolInPlace
		}
		return res, err
	case RolloutScenarioPoolBlocked:
		return c.TriggerPoolRolloutBlocked(ctx, opts)
	case RolloutScenarioMultiFastlet:
		return c.TriggerMultiFastletColocation(ctx, opts)
	case RolloutScenarioDaemonSet:
		return c.TriggerRuntimeDaemonSetRollout(ctx, opts)
	case RolloutScenarioNodeDrain:
		return c.TriggerNodeDrain(ctx, opts)
	default:
		return nil, fmt.Errorf("unsupported rollout scenario %q", scenario)
	}
}

// TriggerControllerRollout patches only the fast-sandbox-controller Deployment template
// annotation (leaving SandboxPool untouched), waits for the replacement Pod to become Ready,
// holds briefly, and verifies that the SandboxPool fastletRevision and Fastlet Pod UIDs
// did not unexpectedly churn.
func (c *ClusterOps) TriggerControllerRollout(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if c.clients == nil || c.clients.Clientset == nil {
		return nil, fmt.Errorf("TriggerControllerRollout requires kubernetes clientset")
	}

	start := time.Now()
	depName := strings.TrimSpace(opts.DeploymentName)
	if depName == "" {
		depName = "fast-sandbox-controller"
	}
	sysNS := c.cfg.SystemNamespace
	if sysNS == "" {
		sysNS = DefaultSystemNamespace
	}

	res := &RolloutTriggerResult{
		Scenario: RolloutScenarioController,
		Target:   fmt.Sprintf("%s/%s", sysNS, depName),
	}

	// Snapshot target SandboxPool state before controller rollout so we can detect any
	// unexpected pool reconciliation or Fastlet Pod churn.
	var (
		hasPoolSnap   bool
		poolNS        string
		poolName      string
		poolGVR       schema.GroupVersionResource
		beforeRev     string
		beforePodUIDs map[types.UID]string
	)
	if c.clients.DynamicClient != nil {
		poolObj, gvr, pErr := c.resolveSandboxPool(ctx, opts.PoolName)
		if pErr != nil {
			res.DurationSeconds = time.Since(start).Seconds()
			return res, fmt.Errorf("snapshot SandboxPool before controller rollout: %w", pErr)
		} else if poolObj != nil {
			poolName = poolObj.GetName()
			poolNS = poolObj.GetNamespace()
			if poolNS == "" {
				poolNS = c.cfg.ResourceNamespace
			}
			poolGVR = gvr
			beforeRev = extractPoolFastletRevision(poolObj)
			pods, lErr := c.listPoolFastletPods(ctx, poolNS, poolName)
			if lErr != nil {
				res.DurationSeconds = time.Since(start).Seconds()
				return res, fmt.Errorf("list Fastlet pods for %s/%s before controller rollout: %w", poolNS, poolName, lErr)
			}
			beforePodUIDs = make(map[types.UID]string, len(pods))
			for _, p := range pods {
				beforePodUIDs[p.UID] = p.Name
				res.OldFastletPods = append(res.OldFastletPods, p.Name)
			}
			sort.Strings(res.OldFastletPods)
			hasPoolSnap = true
		}
	}

	dep, err := c.clients.Clientset.AppsV1().Deployments(sysNS).Get(ctx, depName, metav1.GetOptions{})
	if err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("get Deployment %s/%s: %w", sysNS, depName, err)
	}
	desiredReplicas := int32(1)
	if dep.Spec.Replicas != nil {
		desiredReplicas = *dep.Spec.Replicas
	}
	oldCtrlUIDs := make(map[types.UID]string)
	var selectorStr string
	if dep.Spec.Selector != nil {
		if sel, selErr := metav1.LabelSelectorAsSelector(dep.Spec.Selector); selErr == nil {
			selectorStr = sel.String()
			if podList, listErr := c.clients.Clientset.CoreV1().Pods(sysNS).List(ctx, metav1.ListOptions{LabelSelector: selectorStr}); listErr == nil {
				for _, p := range podList.Items {
					oldCtrlUIDs[p.UID] = p.Name
					res.AffectedPods = append(res.AffectedPods, p.Name)
				}
				sort.Strings(res.AffectedPods)
			}
		}
	}

	token := fmt.Sprintf("bench-%d", time.Now().UTC().UnixNano())
	patchObj := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]any{
						rolloutTriggerAnnotationKey: token,
					},
				},
			},
		},
	}
	patchBytes, err := json.Marshal(patchObj)
	if err != nil {
		return res, err
	}

	if opts.OnBeforePatch != nil {
		opts.OnBeforePatch()
	}
	res.ControllerPatchAt = time.Now()
	patched, err := c.clients.Clientset.AppsV1().Deployments(sysNS).Patch(ctx, depName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("patch Deployment %s/%s: %w", sysNS, depName, err)
	}
	targetGen := patched.Generation

	var readyDetail string
	pollErr := wait.PollUntilContextTimeout(ctx, opts.PollInterval, opts.Timeout, true, func(pollCtx context.Context) (bool, error) {
		if res.ControllerTermAt.IsZero() && selectorStr != "" && len(oldCtrlUIDs) > 0 {
			if podList, listErr := c.clients.Clientset.CoreV1().Pods(sysNS).List(pollCtx, metav1.ListOptions{LabelSelector: selectorStr}); listErr == nil {
				oldSeen := 0
				for i := range podList.Items {
					p := &podList.Items[i]
					if _, isOld := oldCtrlUIDs[p.UID]; !isOld {
						continue
					}
					oldSeen++
					if p.DeletionTimestamp != nil && !p.DeletionTimestamp.IsZero() {
						// Kubernetes sets metadata.deletionTimestamp to the termination deadline
						// (deletion start + grace period); subtract the grace period to recover
						// the actual SIGTERM / graceful-shutdown start instant.
						termStart := p.DeletionTimestamp.Time
						if p.DeletionGracePeriodSeconds != nil && *p.DeletionGracePeriodSeconds > 0 {
							termStart = termStart.Add(-time.Duration(*p.DeletionGracePeriodSeconds) * time.Second)
						} else if p.Spec.TerminationGracePeriodSeconds != nil && *p.Spec.TerminationGracePeriodSeconds > 0 {
							termStart = termStart.Add(-time.Duration(*p.Spec.TerminationGracePeriodSeconds) * time.Second)
						}
						res.ControllerTermAt = termStart
						break
					}
				}
				if res.ControllerTermAt.IsZero() && oldSeen == 0 {
					res.ControllerTermAt = time.Now()
				}
			}
		}
		cur, getErr := c.clients.Clientset.AppsV1().Deployments(sysNS).Get(pollCtx, depName, metav1.GetOptions{})
		if getErr != nil {
			if isTransientRolloutPollError(getErr) {
				return false, nil
			}
			return false, getErr
		}
		if cur == nil {
			return false, nil
		}
		st := cur.Status
		if st.ObservedGeneration < targetGen ||
			st.UpdatedReplicas < desiredReplicas ||
			st.ReadyReplicas < desiredReplicas ||
			st.UnavailableReplicas > 0 {
			return false, nil
		}
		if selectorStr != "" && len(oldCtrlUIDs) > 0 {
			podList, listErr := c.clients.Clientset.CoreV1().Pods(sysNS).List(pollCtx, metav1.ListOptions{LabelSelector: selectorStr})
			if listErr != nil {
				if isTransientRolloutPollError(listErr) {
					return false, nil
				}
				return false, listErr
			}
			newReady := 0
			for i := range podList.Items {
				p := &podList.Items[i]
				if _, isOld := oldCtrlUIDs[p.UID]; isOld {
					return false, nil
				}
				if p.DeletionTimestamp == nil && isPodContainersReady(p) {
					newReady++
				}
			}
			if int32(newReady) < desiredReplicas {
				return false, nil
			}
		}
		readyDetail = fmt.Sprintf("deployment %s/%s rolled out %d/%d ready pods (gen %d)", sysNS, depName, st.ReadyReplicas, desiredReplicas, st.ObservedGeneration)
		return true, nil
	})
	if pollErr != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		if errors.Is(pollErr, context.Canceled) {
			res.Detail = fmt.Sprintf("cancelled after %.1fs waiting for Deployment %s/%s rollout", res.DurationSeconds, sysNS, depName)
			return res, fmt.Errorf("controller rollout cancelled (%s/%s): %w", sysNS, depName, pollErr)
		}
		if errors.Is(pollErr, context.DeadlineExceeded) || wait.Interrupted(pollErr) {
			res.Detail = fmt.Sprintf("timed out after %.1fs waiting for Deployment %s/%s rollout", res.DurationSeconds, sysNS, depName)
			return res, fmt.Errorf("%w: controller rollout timeout (%s/%s): %w", ErrRolloutVerification, sysNS, depName, pollErr)
		}
		res.Detail = fmt.Sprintf("failed after %.1fs polling Deployment %s/%s rollout: %v", res.DurationSeconds, sysNS, depName, pollErr)
		return res, fmt.Errorf("poll Deployment %s/%s rollout: %w", sysNS, depName, pollErr)
	}
	res.ControllerReadyAt = time.Now()

	// Brief post-ready settle hold so any spurious SandboxPool reconcile or Fastlet
	// template hash drift has time to materialize before we verify pool stability.
	holdTimer := time.NewTimer(controllerSettleHold)
	select {
	case <-ctx.Done():
		holdTimer.Stop()
		res.DurationSeconds = time.Since(start).Seconds()
		return res, ctx.Err()
	case <-holdTimer.C:
	}

	if hasPoolSnap {
		afterPool, getErr := c.clients.DynamicClient.Resource(poolGVR).Namespace(poolNS).Get(ctx, poolName, metav1.GetOptions{})
		if getErr != nil {
			res.DurationSeconds = time.Since(start).Seconds()
			return res, fmt.Errorf("re-read SandboxPool %s/%s after controller rollout: %w", poolNS, poolName, getErr)
		}
		afterRev := extractPoolFastletRevision(afterPool)
		revUnchanged := afterRev == beforeRev
		res.PoolRevisionUnchanged = &revUnchanged

		afterPods, lErr := c.listPoolFastletPods(ctx, poolNS, poolName)
		if lErr != nil {
			res.DurationSeconds = time.Since(start).Seconds()
			return res, fmt.Errorf("list Fastlet pods for %s/%s after controller rollout: %w", poolNS, poolName, lErr)
		}
		afterPodUIDs := make(map[types.UID]string, len(afterPods))
		for _, p := range afterPods {
			afterPodUIDs[p.UID] = p.Name
			res.NewFastletPods = append(res.NewFastletPods, p.Name)
		}
		sort.Strings(res.NewFastletPods)

		diffCount := 0
		for uid := range beforePodUIDs {
			if _, ok := afterPodUIDs[uid]; !ok {
				diffCount++
			}
		}
		for uid := range afterPodUIDs {
			if _, ok := beforePodUIDs[uid]; !ok {
				diffCount++
			}
		}
		podsUnchanged := diffCount == 0
		res.PoolFastletPodsUnchanged = &podsUnchanged
		res.UnexpectedFastletPodChanges = diffCount
		readyDetail += fmt.Sprintf("; pool %s/%s fastlet_pods_unchanged=%v rev_unchanged=%v pod_diff=%d",
			poolNS, poolName, podsUnchanged, revUnchanged, diffCount)
		if !podsUnchanged || !revUnchanged {
			res.RolloutCompleted = false
			res.DurationSeconds = time.Since(start).Seconds()
			res.Detail = readyDetail
			return res, fmt.Errorf("%w: controller rollout caused unexpected Fastlet pool churn on %s/%s (pods_unchanged=%v rev_unchanged=%v pod_diff=%d)",
				ErrRolloutVerification, poolNS, poolName, podsUnchanged, revUnchanged, diffCount)
		}
	}

	res.RolloutCompleted = true
	res.DurationSeconds = time.Since(start).Seconds()
	res.Detail = readyDetail
	return res, nil
}

// TriggerPoolRolloutBlocked stamps the SandboxPool fastletTemplate WITHOUT relaxing
// podAntiAffinity, observes status.upgrade.phase and old Pod draining state for
// opts.BlockedObserve (covering the 30s poolUnschedulableWindow), flags full-node
// Blocked livelocks (Blocked with 0 old pods draining), and cleanly rolls back.
func (c *ClusterOps) TriggerPoolRolloutBlocked(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("TriggerPoolRolloutBlocked requires kubernetes clientset and dynamic client")
	}

	start := time.Now()
	poolObj, gvr, err := c.resolveSandboxPool(ctx, opts.PoolName)
	if err != nil {
		return nil, err
	}
	poolName := poolObj.GetName()
	ns := poolObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}

	res := &RolloutTriggerResult{
		Scenario: RolloutScenarioPoolBlocked,
		Target:   fmt.Sprintf("%s/%s", ns, poolName),
	}

	oldPods, err := c.listPoolFastletPods(ctx, ns, poolName)
	if err != nil {
		return res, fmt.Errorf("list fastlet pods for pool %s/%s: %w", ns, poolName, err)
	}
	oldUIDs := make(map[types.UID]string, len(oldPods))
	for _, p := range oldPods {
		oldUIDs[p.UID] = p.Name
		res.AffectedPods = append(res.AffectedPods, p.Name)
		res.OldFastletPods = append(res.OldFastletPods, p.Name)
	}
	sort.Strings(res.AffectedPods)
	sort.Strings(res.OldFastletPods)

	expectedReady := len(oldPods)
	if expectedReady == 0 {
		expectedReady = 1
	}

	origFastletRev := extractPoolFastletRevision(poolObj)
	origTemplate, hasOrigTemplate, _ := unstructured.NestedMap(poolObj.Object, "spec", "fastletTemplate")
	if hasOrigTemplate && origTemplate != nil {
		origTemplate = runtime.DeepCopyJSON(origTemplate)
	}

	token := fmt.Sprintf("bench-blocked-%d", time.Now().UTC().UnixNano())
	if err := c.stampSandboxPoolTemplate(ctx, gvr, ns, poolObj, token, false); err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("stamp SandboxPool %s/%s for blocked rollout observation: %w", ns, poolName, err)
	}

	rollback := func() string {
		var notes []string
		var restoredGen int64
		if hasOrigTemplate {
			gen, rbErr := c.restoreSandboxPoolTemplate(gvr, ns, poolName, origTemplate)
			if rbErr != nil {
				notes = append(notes, fmt.Sprintf("rollback failed: %v", rbErr))
			} else {
				restoredGen = gen
				notes = append(notes, "rolled back fastletTemplate")
			}
		}
		if cleaned := c.deletePendingSurgePods(ns, poolName, oldUIDs); cleaned > 0 {
			notes = append(notes, fmt.Sprintf("deleted %d pending surge pod(s)", cleaned))
		}
		if hasOrigTemplate {
			if convErr := c.waitPoolRollbackConverged(gvr, ns, poolName, origFastletRev, restoredGen, expectedReady, 60*time.Second); convErr != nil {
				notes = append(notes, fmt.Sprintf("rollback convergence warning: %v", convErr))
			}
		}
		return strings.Join(notes, "; ")
	}

	observeDur := opts.BlockedObserve
	if observeDur <= 0 {
		observeDur = 45 * time.Second
	} else if observeDur <= 30*time.Second {
		return nil, fmt.Errorf("TriggerPoolRolloutBlocked requires BlockedObserve > 30s (exceeding poolUnschedulableWindow), got %s", observeDur)
	}
	deadline := time.Now().Add(observeDur)

	var (
		phasesSeen      []string
		lastPhase       string
		lastOldDraining int
		completedEarly  bool
		newReadyNames   []string
	)
	recordPhase := func(ph string) {
		if ph == "" {
			return
		}
		lastPhase = ph
		if len(phasesSeen) == 0 || phasesSeen[len(phasesSeen)-1] != ph {
			phasesSeen = append(phasesSeen, ph)
		}
	}

	ticker := time.NewTicker(opts.PollInterval)
	defer ticker.Stop()
	for {
		curPool, getErr := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Get(ctx, poolName, metav1.GetOptions{})
		if getErr == nil && curPool != nil {
			recordPhase(extractPoolUpgradePhase(curPool))
		}
		curPods, listErr := c.listPoolFastletPods(ctx, ns, poolName)
		if listErr == nil {
			oldRem := 0
			oldDraining := 0
			newReady := 0
			newNames := make([]string, 0)
			for i := range curPods {
				p := &curPods[i]
				if _, isOld := oldUIDs[p.UID]; isOld {
					oldRem++
					if podIsDraining(p) {
						oldDraining++
					}
					continue
				}
				if p.DeletionTimestamp == nil && isPodContainersReady(p) {
					newReady++
					newNames = append(newNames, p.Name)
				}
			}
			lastOldDraining = oldDraining
			if oldRem == 0 && newReady >= expectedReady {
				sort.Strings(newNames)
				newReadyNames = newNames
				completedEarly = true
				break
			}
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			rbNote := rollback()
			res.UpgradePhases = phasesSeen
			res.FinalUpgradePhase = lastPhase
			res.OldPodsDraining = lastOldDraining
			res.DurationSeconds = time.Since(start).Seconds()
			res.Detail = fmt.Sprintf("cancelled observing blocked rollout (%s)", rbNote)
			return res, ctx.Err()
		case <-ticker.C:
		}
	}

	res.UpgradePhases = phasesSeen
	res.FinalUpgradePhase = lastPhase
	res.OldPodsDraining = lastOldDraining
	res.NewFastletPods = newReadyNames

	if completedEarly {
		res.RolloutCompleted = true
		res.DurationSeconds = time.Since(start).Seconds()
		res.Detail = fmt.Sprintf("rollout completed without blocking (phases=%v, new_pods=%s)", phasesSeen, strings.Join(newReadyNames, ","))
		return res, nil
	}

	if strings.EqualFold(lastPhase, "Blocked") && lastOldDraining == 0 {
		res.BlockedLivelockDetected = true
	}
	diag := c.diagnosePoolRolloutStall(ns, poolName, oldUIDs)
	rbNote := rollback()
	res.RolloutCompleted = true
	res.DurationSeconds = time.Since(start).Seconds()
	res.Detail = fmt.Sprintf("observed %.1fs: phases=%v final=%q old_draining=%d livelock=%v (%s; %s)",
		res.DurationSeconds, phasesSeen, lastPhase, lastOldDraining, res.BlockedLivelockDetected, diag, rbNote)
	return res, nil
}

// PoolRolloutHandle tracks an in-progress staged SandboxPool rollout.
type PoolRolloutHandle struct {
	ops                 *ClusterOps
	gvr                 schema.GroupVersionResource
	ns                  string
	poolName            string
	start               time.Time
	expectedReady       int
	oldUIDs             map[types.UID]string
	oldPodNames         []string
	origTemplate        map[string]any
	hasOrigTemplate     bool
	origFastletRev      string
	relaxedAntiAffinity bool
	allowPreDrain       bool
	pollInterval        time.Duration
	phasesSeen          []string
	lastPhase           string
	surgeReadySeconds   float64
	newPodNames         []string
	oldPodsDraining     int
	finished            bool
}

func (h *PoolRolloutHandle) Target() string {
	return fmt.Sprintf("%s/%s", h.ns, h.poolName)
}

func (h *PoolRolloutHandle) OldFastletPods() []string {
	return append([]string(nil), h.oldPodNames...)
}

func (h *PoolRolloutHandle) recordPhase(ph string) {
	if ph == "" {
		return
	}
	h.lastPhase = ph
	if len(h.phasesSeen) == 0 || h.phasesSeen[len(h.phasesSeen)-1] != ph {
		h.phasesSeen = append(h.phasesSeen, ph)
	}
}

// PreparePoolRolloutTarget checks whether the target SandboxPool has enough spare node
// capacity to schedule a Surge Fastlet Pod directly. On full-capacity clusters where
// existing Fastlet Pods consume most of each node's CPU/memory (e.g. 2 nodes with 2x
// 1000-slot Fastlets), it creates a lightweight temporary ResourceAware SandboxPool
// (poolMin=2, poolMax=2, maxSandboxesPerPod=16, no podAntiAffinity) so staged surge,
// draining, Pause-migration, and old-Pod GC can execute without mutating or starving the
// primary pool. Callers must invoke the returned cleanup function when finished.
func (c *ClusterOps) PreparePoolRolloutTarget(ctx context.Context, opts RolloutTriggerOptions) (poolName string, isTemp bool, cleanup func() error, err error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return "", false, nil, fmt.Errorf("PreparePoolRolloutTarget requires kubernetes clientset and dynamic client")
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 3 * time.Minute
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = time.Second
	}
	primaryObj, gvr, err := c.resolveSandboxPool(ctx, opts.PoolName)
	if err != nil {
		return "", false, nil, err
	}
	primaryName := primaryObj.GetName()
	ns := primaryObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}
	oldPods, err := c.listPoolFastletPods(ctx, ns, primaryName)
	if err != nil {
		return "", false, nil, fmt.Errorf("list fastlet pods for pool %s/%s: %w", ns, primaryName, err)
	}
	expectedReady := len(oldPods)
	if expectedReady == 0 {
		expectedReady = 1
	}

	// If the cluster has a spare Firecracker node beyond the primary pool's current pods,
	// we can roll the primary pool directly with zero temporary pool overhead.
	if c.countSchedulableFirecrackerNodes(ctx) > expectedReady {
		return primaryName, false, func() error { return nil }, nil
	}

	// On full-node clusters, check whether a primary-sized Surge Pod could fit alongside
	// an existing primary Fastlet on any Firecracker node. When maxSandboxesPerPod is
	// high (e.g. 1000 -> ~167 CPU / 682 GiB), even relaxing podAntiAffinity hits
	// Insufficient cpu/memory, so provision a lightweight temporary rollout pool instead.
	maxPerPod, _, _ := unstructured.NestedInt64(primaryObj.Object, "spec", "maxSandboxesPerPod")
	if !opts.RelaxAntiAffinity && maxPerPod <= tempRolloutMaxSandboxes {
		return primaryName, false, func() error { return nil }, nil
	}
	if maxPerPod > 0 && maxPerPod <= tempRolloutMaxSandboxes && !poolHasPodAntiAffinity(primaryObj) {
		return primaryName, false, func() error { return nil }, nil
	}

	tempName := buildTempRolloutPoolName(primaryName, time.Now().UTC().UnixNano())
	desiredReplicas := int64(2)

	// Pick a target Firecracker node and temporarily isolate its idle primary Fastlet
	// Pod so the temporary rollout pool's Pods (2 initial + 1 Surge) are neither rejected
	// by the primary pool's symmetric podAntiAffinity nor by node CPU/memory exhaustion.
	targetNode := strings.TrimSpace(opts.NodeName)
	if targetNode == "" {
		for _, p := range oldPods {
			if p.DeletionTimestamp == nil && strings.TrimSpace(p.Spec.NodeName) != "" && isPodContainersReady(&p) {
				targetNode = strings.TrimSpace(p.Spec.NodeName)
				break
			}
		}
	}
	if targetNode == "" {
		return "", false, nil, fmt.Errorf("no Ready Firecracker node found for temporary rollout pool")
	}

	if err := c.waitNodeSandboxesGone(ctx, ns, targetNode, 30*time.Second); err != nil {
		return "", false, nil, fmt.Errorf("wait sandboxes on node %q to drain before temporary rollout pool: %w", targetNode, err)
	}

	isoState, isoErr := c.IsolateFastletNode(ctx, targetNode)
	if isoErr != nil {
		if isoState != nil && (isoState.TaintAdded || len(isoState.DeletedPods) > 0) {
			rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			_ = c.RestoreFastletNode(rCtx, targetNode)
			_ = c.WaitForFastletOnNodeReady(rCtx, targetNode)
			rCancel()
		}
		return "", false, nil, fmt.Errorf("isolate node %q for temporary rollout pool: %w", targetNode, isoErr)
	}
	restoreNode := func() error {
		rCtx, rCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer rCancel()
		if err := c.RestoreFastletNode(rCtx, targetNode); err != nil {
			return err
		}
		return c.WaitForFastletOnNodeReady(rCtx, targetNode)
	}
	if err := c.waitNodeFastletsGone(ctx, ns, targetNode); err != nil {
		_ = restoreNode()
		return "", false, nil, fmt.Errorf("wait primary fastlet exit on node %q: %w", targetNode, err)
	}

	tempPool := buildTempRolloutPoolObject(primaryObj, tempName, ns, targetNode, desiredReplicas, tempRolloutMaxSandboxes)
	if _, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Create(ctx, tempPool, metav1.CreateOptions{}); err != nil {
		_ = restoreNode()
		return "", false, nil, fmt.Errorf("create temporary rollout SandboxPool %s/%s: %w", ns, tempName, err)
	}

	cleanupDone := false
	cleanupFn := func() error {
		if cleanupDone {
			return nil
		}
		cleanupDone = true
		var errs []error
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanCancel()
		// Explicitly delete any Sandboxes still attached to the temporary pool and wait
		// for async teardown before deleting the SandboxPool to prevent orphaned ublk devices.
		sbGVR := sandboxGVRForPool(gvr)
		if sbList, lErr := c.clients.DynamicClient.Resource(sbGVR).Namespace(ns).List(cleanCtx, metav1.ListOptions{}); lErr == nil && sbList != nil {
			for i := range sbList.Items {
				sb := &sbList.Items[i]
				ref, _, _ := unstructured.NestedString(sb.Object, "spec", "poolRef")
				if ref != tempName || sb.GetDeletionTimestamp() != nil {
					continue
				}
				_ = c.clients.DynamicClient.Resource(sbGVR).Namespace(ns).Delete(cleanCtx, sb.GetName(), metav1.DeleteOptions{})
			}
		}
		if waitSbxErr := c.waitPoolSandboxesGone(cleanCtx, ns, tempName, gvr); waitSbxErr != nil {
			errs = append(errs, waitSbxErr)
		}
		if delErr := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Delete(cleanCtx, tempName, metav1.DeleteOptions{}); delErr != nil && !apierrors.IsNotFound(delErr) {
			errs = append(errs, delErr)
		}
		if waitErr := wait.PollUntilContextTimeout(cleanCtx, 500*time.Millisecond, 60*time.Second, true, func(pollCtx context.Context) (bool, error) {
			pods, lErr := c.listPoolFastletPods(pollCtx, ns, tempName)
			if lErr != nil {
				if isTransientRolloutPollError(lErr) {
					return false, nil
				}
				return false, lErr
			}
			return len(pods) == 0, nil
		}); waitErr != nil {
			errs = append(errs, waitErr)
		}
		if rErr := restoreNode(); rErr != nil {
			errs = append(errs, rErr)
		}
		return errors.Join(errs...)
	}

	// Wait until all initial Fastlets of the temporary rollout pool are Ready.
	pollErr := wait.PollUntilContextTimeout(ctx, opts.PollInterval, opts.Timeout, true, func(pollCtx context.Context) (bool, error) {
		pods, lErr := c.listPoolFastletPods(pollCtx, ns, tempName)
		if lErr != nil {
			if isTransientRolloutPollError(lErr) {
				return false, nil
			}
			return false, lErr
		}
		ready := 0
		for i := range pods {
			if pods[i].DeletionTimestamp == nil && isPodContainersReady(&pods[i]) {
				ready++
			}
		}
		return int64(ready) >= desiredReplicas, nil
	})
	if pollErr != nil {
		diag := c.diagnosePoolRolloutStall(ns, tempName, nil)
		_ = cleanupFn()
		return "", false, nil, fmt.Errorf("%w: temporary rollout pool %s/%s failed to become ready (%s): %w",
			ErrRolloutVerification, ns, tempName, diag, pollErr)
	}
	return tempName, true, cleanupFn, nil
}

// BeginPoolRollout stamps the SandboxPool fastletTemplate to start a ResourceAware rollout.
// When opts.RelaxAntiAffinity is true and the cluster has no spare Firecracker node beyond
// the current Fastlet count, podAntiAffinity is temporarily removed so the Surge Pod can
// schedule and is restored cleanly in Finish.
func (c *ClusterOps) BeginPoolRollout(ctx context.Context, opts RolloutTriggerOptions) (*PoolRolloutHandle, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("BeginPoolRollout requires kubernetes clientset and dynamic client")
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = time.Second
	}
	poolObj, gvr, err := c.resolveSandboxPool(ctx, opts.PoolName)
	if err != nil {
		return nil, err
	}
	poolName := poolObj.GetName()
	ns := poolObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}

	oldPods, err := c.listPoolFastletPods(ctx, ns, poolName)
	if err != nil {
		return nil, fmt.Errorf("list fastlet pods for pool %s/%s: %w", ns, poolName, err)
	}
	oldUIDs := make(map[types.UID]string, len(oldPods))
	oldPodNames := make([]string, 0, len(oldPods))
	for _, p := range oldPods {
		oldUIDs[p.UID] = p.Name
		oldPodNames = append(oldPodNames, p.Name)
	}
	sort.Strings(oldPodNames)

	expectedReady := len(oldPods)
	if expectedReady == 0 {
		if minVal, found, _ := unstructured.NestedInt64(poolObj.Object, "spec", "capacity", "poolMin"); found && minVal > 0 {
			expectedReady = int(minVal)
		} else {
			expectedReady = 1
		}
	}

	origFastletRev := extractPoolFastletRevision(poolObj)
	origTemplate, hasOrigTemplate, _ := unstructured.NestedMap(poolObj.Object, "spec", "fastletTemplate")
	if hasOrigTemplate && origTemplate != nil {
		origTemplate = runtime.DeepCopyJSON(origTemplate)
	}

	needRelax := false
	if opts.RelaxAntiAffinity && poolHasPodAntiAffinity(poolObj) {
		fcNodes := c.countSchedulableFirecrackerNodes(ctx)
		if fcNodes <= expectedReady {
			needRelax = true
		}
	}

	token := fmt.Sprintf("bench-%d", time.Now().UTC().UnixNano())
	if err := c.stampSandboxPoolTemplate(ctx, gvr, ns, poolObj, token, needRelax); err != nil {
		return nil, fmt.Errorf("stamp SandboxPool %s/%s for rollout: %w", ns, poolName, err)
	}

	return &PoolRolloutHandle{
		ops:                 c,
		gvr:                 gvr,
		ns:                  ns,
		poolName:            poolName,
		start:               time.Now(),
		expectedReady:       expectedReady,
		oldUIDs:             oldUIDs,
		oldPodNames:         oldPodNames,
		origTemplate:        origTemplate,
		hasOrigTemplate:     hasOrigTemplate,
		origFastletRev:      origFastletRev,
		relaxedAntiAffinity: needRelax,
		allowPreDrain:       opts.AllowPreDrain,
		pollInterval:        opts.PollInterval,
	}, nil
}

// WaitDraining waits until at least one replacement Surge Pod is Ready and at least
// one remaining old Fastlet Pod is marked fast-sandbox.io/draining=true (supporting
// both maxSurge=1 sequential waves and maxSurge>=N parallel waves), or until all old
// Fastlet Pods have already exited and replacement Pods are Ready.
func (h *PoolRolloutHandle) WaitDraining(ctx context.Context, timeout time.Duration) (*RolloutTriggerResult, error) {
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	maxPendingStorm := h.expectedReady * 3
	if maxPendingStorm < 6 {
		maxPendingStorm = 6
	}

	res := &RolloutTriggerResult{
		Scenario:       RolloutScenarioPool,
		Target:         h.Target(),
		AffectedPods:   h.OldFastletPods(),
		OldFastletPods: h.OldFastletPods(),
	}

	var curDraining []string
	pollErr := wait.PollUntilContextTimeout(ctx, h.pollInterval, timeout, true, func(pollCtx context.Context) (bool, error) {
		curPool, getErr := h.ops.clients.DynamicClient.Resource(h.gvr).Namespace(h.ns).Get(pollCtx, h.poolName, metav1.GetOptions{})
		if getErr == nil && curPool != nil {
			h.recordPhase(extractPoolUpgradePhase(curPool))
		}
		curPods, listErr := h.ops.listPoolFastletPods(pollCtx, h.ns, h.poolName)
		if listErr != nil {
			if isTransientRolloutPollError(listErr) {
				return false, nil
			}
			return false, listErr
		}
		oldRem := 0
		var drainingNames []string
		newReady := 0
		newPending := 0
		var newNames []string
		for i := range curPods {
			p := &curPods[i]
			if _, isOld := h.oldUIDs[p.UID]; isOld {
				if p.DeletionTimestamp == nil {
					oldRem++
					if podIsDraining(p) {
						drainingNames = append(drainingNames, p.Name)
					}
				}
				continue
			}
			if p.DeletionTimestamp == nil && isPodContainersReady(p) {
				newReady++
				newNames = append(newNames, p.Name)
			} else if p.Status.Phase == corev1.PodPending {
				newPending++
			}
		}
		drainingReady := (newReady >= 1 && len(drainingNames) >= 1) || (h.allowPreDrain && len(drainingNames) >= 1)
		if (oldRem == 0 && newReady >= h.expectedReady) || drainingReady {
			sort.Strings(newNames)
			sort.Strings(drainingNames)
			h.newPodNames = newNames
			curDraining = drainingNames
			if len(drainingNames) > h.oldPodsDraining {
				h.oldPodsDraining = len(drainingNames)
			}
			if h.surgeReadySeconds == 0 {
				h.surgeReadySeconds = time.Since(h.start).Seconds()
			}
			return true, nil
		}
		if newPending >= maxPendingStorm && newReady == 0 {
			return false, errPendingSurgeStorm
		}
		return false, nil
	})

	res.UpgradePhases = append([]string(nil), h.phasesSeen...)
	res.FinalUpgradePhase = h.lastPhase
	res.SurgeReadySeconds = h.surgeReadySeconds
	res.NewFastletPods = append([]string(nil), h.newPodNames...)
	res.DrainingOldPods = append([]string(nil), curDraining...)
	res.OldPodsDraining = h.oldPodsDraining
	res.DurationSeconds = time.Since(h.start).Seconds()

	if pollErr == nil {
		res.RolloutCompleted = true
		res.Detail = fmt.Sprintf("surge ready in %.1fs (new_pods=%s, draining_old_pods=%s, phases=%v, relaxed_anti_affinity=%v)",
			h.surgeReadySeconds, strings.Join(h.newPodNames, ","), strings.Join(curDraining, ","), h.phasesSeen, h.relaxedAntiAffinity)
		return res, nil
	}

	diag := h.ops.diagnosePoolRolloutStall(h.ns, h.poolName, h.oldUIDs)
	res.Detail = fmt.Sprintf("wait draining failed after %.1fs (phases=%v, %s)", res.DurationSeconds, h.phasesSeen, diag)
	if errors.Is(pollErr, errPendingSurgeStorm) {
		return res, fmt.Errorf("%w: pool rollout pod storm (%s): %s", ErrRolloutVerification, h.Target(), res.Detail)
	}
	if errors.Is(pollErr, context.DeadlineExceeded) || wait.Interrupted(pollErr) {
		return res, fmt.Errorf("%w: pool rollout draining timeout (%s): %s: %w", ErrRolloutVerification, h.Target(), res.Detail, pollErr)
	}
	return res, fmt.Errorf("wait pool %s draining (%s): %w", h.Target(), res.Detail, pollErr)
}

// PodAlive reports whether a specific Fastlet Pod in the rollout pool is still present
// and not yet terminating.
func (h *PoolRolloutHandle) PodAlive(ctx context.Context, podName string) (bool, error) {
	if strings.TrimSpace(podName) == "" {
		alive, err := h.OldPodsAlive(ctx)
		return alive > 0, err
	}
	curPods, err := h.ops.listPoolFastletPods(ctx, h.ns, h.poolName)
	if err != nil {
		return false, err
	}
	for i := range curPods {
		if curPods[i].Name == podName && curPods[i].DeletionTimestamp == nil {
			return true, nil
		}
	}
	return false, nil
}

// WaitPodsDeleted waits until every named Fastlet Pod in the rollout pool has been
// deleted by the SandboxPool controller.
func (h *PoolRolloutHandle) WaitPodsDeleted(ctx context.Context, podNames []string, timeout time.Duration) error {
	if len(podNames) == 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	watched := make(map[string]struct{}, len(podNames))
	for _, n := range podNames {
		if strings.TrimSpace(n) != "" {
			watched[strings.TrimSpace(n)] = struct{}{}
		}
	}
	if len(watched) == 0 {
		return nil
	}
	return wait.PollUntilContextTimeout(ctx, h.pollInterval, timeout, true, func(pollCtx context.Context) (bool, error) {
		curPool, getErr := h.ops.clients.DynamicClient.Resource(h.gvr).Namespace(h.ns).Get(pollCtx, h.poolName, metav1.GetOptions{})
		if getErr == nil && curPool != nil {
			h.recordPhase(extractPoolUpgradePhase(curPool))
		}
		curPods, listErr := h.ops.listPoolFastletPods(pollCtx, h.ns, h.poolName)
		if listErr != nil {
			if isTransientRolloutPollError(listErr) {
				return false, nil
			}
			return false, listErr
		}
		for i := range curPods {
			if _, stillPresent := watched[curPods[i].Name]; stillPresent {
				return false, nil
			}
		}
		return true, nil
	})
}

// OldPodsAlive returns the count of pre-rollout Fastlet Pods still running (not terminating).
func (h *PoolRolloutHandle) OldPodsAlive(ctx context.Context) (int, error) {
	curPods, err := h.ops.listPoolFastletPods(ctx, h.ns, h.poolName)
	if err != nil {
		return 0, err
	}
	alive := 0
	for i := range curPods {
		p := &curPods[i]
		if _, isOld := h.oldUIDs[p.UID]; isOld && p.DeletionTimestamp == nil {
			alive++
		}
	}
	return alive, nil
}

// WaitCompleted waits until all pre-rollout Fastlet Pods are deleted and the replacement
// Fastlet Pods are Ready (with status.upgrade.phase == Completed when present).
func (h *PoolRolloutHandle) WaitCompleted(ctx context.Context, timeout time.Duration) (*RolloutTriggerResult, error) {
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	drainStart := time.Now()
	res := &RolloutTriggerResult{
		Scenario:          RolloutScenarioPool,
		Target:            h.Target(),
		AffectedPods:      h.OldFastletPods(),
		OldFastletPods:    h.OldFastletPods(),
		SurgeReadySeconds: h.surgeReadySeconds,
		OldPodsDraining:   h.oldPodsDraining,
	}

	pollErr := wait.PollUntilContextTimeout(ctx, h.pollInterval, timeout, true, func(pollCtx context.Context) (bool, error) {
		curPool, getErr := h.ops.clients.DynamicClient.Resource(h.gvr).Namespace(h.ns).Get(pollCtx, h.poolName, metav1.GetOptions{})
		if getErr == nil && curPool != nil {
			h.recordPhase(extractPoolUpgradePhase(curPool))
		}
		curPods, listErr := h.ops.listPoolFastletPods(pollCtx, h.ns, h.poolName)
		if listErr != nil {
			if isTransientRolloutPollError(listErr) {
				return false, nil
			}
			return false, listErr
		}
		oldRem := 0
		newReady := 0
		var newNames []string
		for i := range curPods {
			p := &curPods[i]
			if _, isOld := h.oldUIDs[p.UID]; isOld {
				oldRem++
				continue
			}
			if p.DeletionTimestamp == nil && isPodContainersReady(p) {
				newReady++
				newNames = append(newNames, p.Name)
			}
		}
		phaseOK := h.lastPhase == "" || strings.EqualFold(h.lastPhase, "Completed")
		if oldRem == 0 && newReady >= h.expectedReady && phaseOK {
			sort.Strings(newNames)
			h.newPodNames = newNames
			return true, nil
		}
		return false, nil
	})

	res.UpgradePhases = append([]string(nil), h.phasesSeen...)
	res.FinalUpgradePhase = h.lastPhase
	res.NewFastletPods = append([]string(nil), h.newPodNames...)
	res.DrainCompleteSeconds = time.Since(drainStart).Seconds()
	res.DurationSeconds = time.Since(h.start).Seconds()

	if pollErr == nil {
		res.RolloutCompleted = true
		res.Detail = fmt.Sprintf("replaced %d fastlet pod(s) with %d ready pod(s) (%s); surge=%.1fs drain_gc=%.1fs phases=%v",
			len(h.oldUIDs), len(h.newPodNames), strings.Join(h.newPodNames, ","),
			h.surgeReadySeconds, res.DrainCompleteSeconds, h.phasesSeen)
		return res, nil
	}

	diag := h.ops.diagnosePoolRolloutStall(h.ns, h.poolName, h.oldUIDs)
	res.Detail = fmt.Sprintf("wait completed failed after %.1fs (phases=%v, %s)", res.DurationSeconds, h.phasesSeen, diag)
	if errors.Is(pollErr, context.DeadlineExceeded) || wait.Interrupted(pollErr) {
		return res, fmt.Errorf("%w: pool rollout drain completion timeout (%s): %s: %w", ErrRolloutVerification, h.Target(), res.Detail, pollErr)
	}
	return res, fmt.Errorf("wait pool %s completion (%s): %w", h.Target(), res.Detail, pollErr)
}

// Finish cleans up a staged pool rollout. On rollback (or when podAntiAffinity was
// temporarily relaxed), it restores the original fastletTemplate and waits briefly for
// any pending surge pods or idle pods to settle.
func (h *PoolRolloutHandle) Finish(rollback bool) error {
	if h.finished {
		return nil
	}
	h.finished = true
	if !rollback && !h.relaxedAntiAffinity {
		return nil
	}
	if !h.hasOrigTemplate {
		return nil
	}
	restoredGen, err := h.ops.restoreSandboxPoolTemplate(h.gvr, h.ns, h.poolName, h.origTemplate)
	if err != nil {
		return err
	}
	if rollback {
		_ = h.ops.deletePendingSurgePods(h.ns, h.poolName, h.oldUIDs)
		return h.ops.waitPoolRollbackConverged(h.gvr, h.ns, h.poolName, h.origFastletRev, restoredGen, h.expectedReady, 30*time.Second)
	}
	// When restoring podAntiAffinity on an idle pool after a successful relaxed rollout,
	// wait up to 2m for the restored generation/revision to converge so subsequent suites
	// never observe stale Completed status or lingering draining annotations.
	return h.ops.waitPoolRollbackConverged(h.gvr, h.ns, h.poolName, h.origFastletRev, restoredGen, h.expectedReady, 2*time.Minute)
}

// ListPoolFastletPodNames resolves the SandboxPool and returns its current Fastlet Pod names.
func (c *ClusterOps) ListPoolFastletPodNames(ctx context.Context, poolName string) ([]string, error) {
	poolObj, _, err := c.resolveSandboxPool(ctx, poolName)
	if err != nil {
		return nil, err
	}
	ns := poolObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}
	pods, err := c.listPoolFastletPods(ctx, ns, poolObj.GetName())
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(pods))
	for _, p := range pods {
		names = append(names, p.Name)
	}
	sort.Strings(names)
	return names, nil
}

// NodeDrainHandle tracks an active Kubernetes node maintenance cordon + Fastlet eviction
// cycle so callers can pause/migrate survivors off the target node, evict the node's
// Fastlet Pods gracefully (SIGTERM), observe zero scheduling onto the cordoned node, and
// restore the node cleanly on Finish.
type NodeDrainHandle struct {
	ops              *ClusterOps
	ns               string
	poolName         string
	nodeName         string
	fastletPodNames  []string
	wasUnschedulable bool
	finished         bool
}

func (h *NodeDrainHandle) TargetNode() string {
	return h.nodeName
}

func (h *NodeDrainHandle) FastletPods() []string {
	return append([]string(nil), h.fastletPodNames...)
}

func (h *NodeDrainHandle) PodAlive(ctx context.Context, podName string) (bool, error) {
	if strings.TrimSpace(podName) == "" {
		return false, nil
	}
	p, err := h.ops.clients.Clientset.CoreV1().Pods(h.ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return p != nil && p.DeletionTimestamp == nil, nil
}

// EvictFastletPods issues graceful Deletes (SIGTERM, honoring Pod terminationGracePeriod)
// on all Fastlet Pods running on the cordoned node and waits until they exit cleanly.
func (h *NodeDrainHandle) EvictFastletPods(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	evictCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	podList, err := h.ops.clients.Clientset.CoreV1().Pods(h.ns).List(evictCtx, metav1.ListOptions{
		FieldSelector: "spec.nodeName=" + h.nodeName,
	})
	if err != nil {
		return fmt.Errorf("list pods on cordoned node %s: %w", h.nodeName, err)
	}
	for i := range podList.Items {
		p := &podList.Items[i]
		if !isFastletPod(p) || p.DeletionTimestamp != nil {
			continue
		}
		if delErr := h.ops.clients.Clientset.CoreV1().Pods(h.ns).Delete(evictCtx, p.Name, metav1.DeleteOptions{}); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("gracefully evict fastlet pod %s/%s on node %s: %w", h.ns, p.Name, h.nodeName, delErr)
		}
	}
	return h.ops.waitNodeFastletsGone(evictCtx, h.ns, h.nodeName)
}

// Finish uncordons the target node (restoring its prior spec.unschedulable value) and
// waits for the primary SandboxPool to restore a Ready Fastlet Pod on the node.
func (h *NodeDrainHandle) Finish(_ context.Context) error {
	if h.finished {
		return nil
	}
	h.finished = true
	rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := h.ops.setNodeUnschedulable(rCtx, h.nodeName, h.wasUnschedulable); err != nil {
		return fmt.Errorf("uncordon node %s: %w", h.nodeName, err)
	}
	if !h.wasUnschedulable {
		return h.ops.WaitForFastletOnNodeReady(rCtx, h.nodeName)
	}
	return nil
}

func (c *ClusterOps) setNodeUnschedulable(ctx context.Context, nodeName string, unschedulable bool) error {
	patchBytes, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"unschedulable": unschedulable,
		},
	})
	if err != nil {
		return err
	}
	_, err = c.clients.Clientset.CoreV1().Nodes().Patch(ctx, nodeName, types.StrategicMergePatchType, patchBytes, metav1.PatchOptions{})
	return err
}

// BeginNodeDrain cordons a Ready Firecracker node (requiring >= 2 schedulable Firecracker
// nodes so the remaining cluster can continue serving incremental creates and host resumed
// sandboxes) and returns a NodeDrainHandle. Callers must call Finish() to uncordon.
func (c *ClusterOps) BeginNodeDrain(ctx context.Context, poolName, nodeName string) (*NodeDrainHandle, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("BeginNodeDrain requires kubernetes clientset and dynamic client")
	}
	if sched := c.countSchedulableFirecrackerNodes(ctx); sched < 2 {
		return nil, fmt.Errorf("node_drain requires at least 2 Ready schedulable Firecracker nodes, found %d", sched)
	}
	poolObj, _, err := c.resolveSandboxPool(ctx, poolName)
	if err != nil {
		return nil, err
	}
	ns := poolObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}
	resolvedPool := poolObj.GetName()
	pods, err := c.listPoolFastletPods(ctx, ns, resolvedPool)
	if err != nil {
		return nil, fmt.Errorf("list fastlet pods for pool %s/%s: %w", ns, resolvedPool, err)
	}
	targetNode := strings.TrimSpace(nodeName)
	if targetNode == "" {
		for _, p := range pods {
			if p.DeletionTimestamp == nil && isPodContainersReady(&p) && strings.TrimSpace(p.Spec.NodeName) != "" {
				targetNode = strings.TrimSpace(p.Spec.NodeName)
				break
			}
		}
	}
	if targetNode == "" {
		return nil, fmt.Errorf("no Ready Firecracker node with an active Fastlet Pod found for pool %s/%s", ns, resolvedPool)
	}
	nodeObj, err := c.clients.Clientset.CoreV1().Nodes().Get(ctx, targetNode, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get target node %s: %w", targetNode, err)
	}
	wasUnschedulable := nodeObj.Spec.Unschedulable

	var nodeFastlets []string
	for _, p := range pods {
		if p.DeletionTimestamp == nil && strings.TrimSpace(p.Spec.NodeName) == targetNode {
			nodeFastlets = append(nodeFastlets, p.Name)
		}
	}
	sort.Strings(nodeFastlets)

	if err := c.setNodeUnschedulable(ctx, targetNode, true); err != nil {
		return nil, fmt.Errorf("cordon node %s: %w", targetNode, err)
	}
	return &NodeDrainHandle{
		ops:              c,
		ns:               ns,
		poolName:         resolvedPool,
		nodeName:         targetNode,
		fastletPodNames:  nodeFastlets,
		wasUnschedulable: wasUnschedulable,
	}, nil
}

// TriggerNodeDrain executes an atomic node maintenance cordon -> graceful Fastlet eviction
// -> hold -> uncordon -> Fastlet restore cycle for standalone `worker rollout node-drain`.
func (c *ClusterOps) TriggerNodeDrain(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	start := time.Now()
	if opts.Timeout <= 0 {
		opts.Timeout = 3 * time.Minute
	}
	if opts.ColocationHold <= 0 {
		opts.ColocationHold = 10 * time.Second
	}
	handle, err := c.BeginNodeDrain(ctx, opts.PoolName, opts.NodeName)
	if err != nil {
		return &RolloutTriggerResult{
			Scenario:        RolloutScenarioNodeDrain,
			Target:          opts.NodeName,
			DurationSeconds: time.Since(start).Seconds(),
		}, err
	}
	res := &RolloutTriggerResult{
		Scenario:       RolloutScenarioNodeDrain,
		Target:         fmt.Sprintf("%s/%s", handle.ns, handle.poolName),
		TargetNode:     handle.TargetNode(),
		AffectedPods:   handle.FastletPods(),
		OldFastletPods: handle.FastletPods(),
	}
	defer func() {
		_ = handle.Finish(context.Background())
	}()

	if err := handle.EvictFastletPods(ctx, opts.Timeout); err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		res.Detail = fmt.Sprintf("evict fastlets on cordoned node %s failed: %v", handle.TargetNode(), err)
		return res, fmt.Errorf("%w: %s", ErrRolloutVerification, res.Detail)
	}
	timer := time.NewTimer(opts.ColocationHold)
	select {
	case <-ctx.Done():
		timer.Stop()
		res.DurationSeconds = time.Since(start).Seconds()
		return res, ctx.Err()
	case <-timer.C:
	}
	if err := handle.Finish(ctx); err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		res.Detail = fmt.Sprintf("uncordon/restore node %s failed: %v", handle.TargetNode(), err)
		return res, fmt.Errorf("%w: %s", ErrRolloutVerification, res.Detail)
	}
	res.RolloutCompleted = true
	res.DurationSeconds = time.Since(start).Seconds()
	res.Detail = fmt.Sprintf("cordoned node %s, gracefully evicted %d fastlet pod(s), held %s, uncordoned and restored Ready fastlet",
		handle.TargetNode(), len(res.OldFastletPods), opts.ColocationHold)
	return res, nil
}

// ResolveSandboxPlacement reads the Sandbox CR to find its current Fastlet Pod name, UID,
// and scheduled node.
func (c *ClusterOps) ResolveSandboxPlacement(ctx context.Context, sandboxID string) (podName, podUID, nodeName string, err error) {
	if c.clients == nil || c.clients.DynamicClient == nil {
		return "", "", "", fmt.Errorf("dynamic client unavailable")
	}
	ns := c.cfg.ResourceNamespace
	if ns == "" {
		ns = DefaultResourceNamespace
	}
	for _, gvr := range []schema.GroupVersionResource{SandboxGVRV1Alpha2, SandboxGVRV1Alpha1} {
		u, getErr := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Get(ctx, sandboxID, metav1.GetOptions{})
		if getErr != nil {
			continue
		}
		for _, path := range [][]string{
			{"status", "placement", "fastletName"},
			{"status", "assignment", "fastletPod"},
			{"status", "assignment", "fastletName"},
			{"status", "fastletName"},
		} {
			if v, ok, _ := unstructured.NestedString(u.Object, path...); ok && strings.TrimSpace(v) != "" {
				podName = strings.TrimSpace(v)
				break
			}
		}
		for _, path := range [][]string{
			{"status", "placement", "fastletPodUID"},
			{"status", "assignment", "fastletPodUID"},
		} {
			if v, ok, _ := unstructured.NestedString(u.Object, path...); ok && strings.TrimSpace(v) != "" {
				podUID = strings.TrimSpace(v)
				break
			}
		}
		for _, path := range [][]string{
			{"status", "nodeName"},
			{"status", "assignment", "nodeName"},
			{"status", "assignedNode"},
		} {
			if v, ok, _ := unstructured.NestedString(u.Object, path...); ok && strings.TrimSpace(v) != "" {
				nodeName = strings.TrimSpace(v)
				break
			}
		}
		if nodeName == "" && podName != "" && c.clients.Clientset != nil {
			if pod, pErr := c.clients.Clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{}); pErr == nil && pod != nil {
				nodeName = strings.TrimSpace(pod.Spec.NodeName)
				if podUID == "" {
					podUID = string(pod.UID)
				}
			}
		}
		return podName, podUID, nodeName, nil
	}
	return "", "", "", fmt.Errorf("sandbox CR %s/%s not found", ns, sandboxID)
}

// TriggerFastletPoolRollout updates the SandboxPool fastletTemplate to trigger a rolling
// replacement of Fastlet Pods and waits for the replacement Pods to become Ready.
func (c *ClusterOps) TriggerFastletPoolRollout(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("TriggerFastletPoolRollout requires kubernetes clientset and dynamic client")
	}

	start := time.Now()
	poolObj, gvr, err := c.resolveSandboxPool(ctx, opts.PoolName)
	if err != nil {
		return nil, err
	}
	poolName := poolObj.GetName()
	ns := poolObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}

	res := &RolloutTriggerResult{
		Scenario: RolloutScenarioPool,
		Target:   fmt.Sprintf("%s/%s", ns, poolName),
	}

	oldPods, err := c.listPoolFastletPods(ctx, ns, poolName)
	if err != nil {
		return res, fmt.Errorf("list fastlet pods for pool %s/%s: %w", ns, poolName, err)
	}
	oldUIDs := make(map[types.UID]string, len(oldPods))
	for _, p := range oldPods {
		oldUIDs[p.UID] = p.Name
		res.AffectedPods = append(res.AffectedPods, p.Name)
	}
	sort.Strings(res.AffectedPods)

	expectedReady := len(oldPods)
	if expectedReady == 0 {
		if minVal, found, _ := unstructured.NestedInt64(poolObj.Object, "spec", "capacity", "poolMin"); found && minVal > 0 {
			expectedReady = int(minVal)
		} else {
			expectedReady = 1
		}
	}

	token := fmt.Sprintf("bench-%d", time.Now().UTC().UnixNano())
	origTemplate, hasOrigTemplate, _ := unstructured.NestedMap(poolObj.Object, "spec", "fastletTemplate")
	if hasOrigTemplate && origTemplate != nil {
		origTemplate = runtime.DeepCopyJSON(origTemplate)
	}
	if err := c.stampSandboxPoolTemplate(ctx, gvr, ns, poolObj, token, opts.RelaxAntiAffinity); err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("stamp SandboxPool %s/%s for rollout: %w", ns, poolName, err)
	}

	maxPendingStorm := expectedReady * 3
	if maxPendingStorm < 6 {
		maxPendingStorm = 6
	}

	rollbackAndDiagnose := func(prefix string) string {
		diag := c.diagnosePoolRolloutStall(ns, poolName, oldUIDs)
		if hasOrigTemplate {
			if _, rbErr := c.restoreSandboxPoolTemplate(gvr, ns, poolName, origTemplate); rbErr != nil {
				diag += fmt.Sprintf("; rollback failed: %v", rbErr)
			} else {
				diag += "; rolled back fastletTemplate"
			}
		}
		if cleaned := c.deletePendingSurgePods(ns, poolName, oldUIDs); cleaned > 0 {
			diag += fmt.Sprintf("; deleted %d pending surge pod(s)", cleaned)
		}
		return fmt.Sprintf("%s (%s)", prefix, diag)
	}

	var readyNewNames []string
	var readyNewCount int
	pollErr := wait.PollUntilContextTimeout(ctx, opts.PollInterval, opts.Timeout, true, func(pollCtx context.Context) (bool, error) {
		curPods, listErr := c.listPoolFastletPods(pollCtx, ns, poolName)
		if listErr != nil {
			if isTransientRolloutPollError(listErr) {
				return false, nil
			}
			return false, listErr
		}
		oldRemaining := 0
		newReady := 0
		newPending := 0
		var newNames []string
		for i := range curPods {
			p := &curPods[i]
			if _, isOld := oldUIDs[p.UID]; isOld {
				oldRemaining++
				continue
			}
			if p.DeletionTimestamp == nil && isPodContainersReady(p) {
				newReady++
				newNames = append(newNames, p.Name)
			} else if p.Status.Phase == corev1.PodPending {
				newPending++
			}
		}
		if oldRemaining == 0 && newReady >= expectedReady {
			sort.Strings(newNames)
			readyNewNames = newNames
			readyNewCount = newReady
			return true, nil
		}
		// Circuit-breaker: abort early if the pool controller enters a runaway pending surge-pod loop.
		if newPending >= maxPendingStorm && newReady == 0 {
			return false, errPendingSurgeStorm
		}
		return false, nil
	})
	if pollErr == nil {
		res.RolloutCompleted = true
		res.DurationSeconds = time.Since(start).Seconds()
		res.Detail = fmt.Sprintf("replaced %d fastlet pod(s) with %d ready pod(s): %s", len(oldUIDs), readyNewCount, strings.Join(readyNewNames, ","))
		return res, nil
	}

	res.DurationSeconds = time.Since(start).Seconds()
	if errors.Is(pollErr, errPendingSurgeStorm) {
		res.Detail = rollbackAndDiagnose(fmt.Sprintf("aborted pool %s/%s rollout after %.1fs due to runaway pending surge-pod storm", ns, poolName, res.DurationSeconds))
		return res, fmt.Errorf("%w: pool rollout pod storm (%s/%s): %s", ErrRolloutVerification, ns, poolName, res.Detail)
	}
	if errors.Is(pollErr, context.Canceled) {
		res.Detail = rollbackAndDiagnose(fmt.Sprintf("cancelled after %.1fs waiting for pool %s/%s rollout", res.DurationSeconds, ns, poolName))
		return res, fmt.Errorf("pool rollout cancelled (%s/%s: %s): %w", ns, poolName, res.Detail, pollErr)
	}
	if errors.Is(pollErr, context.DeadlineExceeded) || wait.Interrupted(pollErr) {
		res.Detail = rollbackAndDiagnose(fmt.Sprintf("timed out after %.1fs waiting for pool %s/%s rollout", res.DurationSeconds, ns, poolName))
		return res, fmt.Errorf("%w: pool rollout timeout (%s/%s: %s): %w", ErrRolloutVerification, ns, poolName, res.Detail, pollErr)
	}
	res.Detail = rollbackAndDiagnose(fmt.Sprintf("failed after %.1fs polling pool %s/%s rollout: %v", res.DurationSeconds, ns, poolName, pollErr))
	return res, fmt.Errorf("poll pool %s/%s rollout (%s): %w", ns, poolName, res.Detail, pollErr)
}

func (c *ClusterOps) deletePendingSurgePods(ns, poolName string, oldUIDs map[types.UID]string) int {
	delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pods, err := c.listPoolFastletPods(delCtx, ns, poolName)
	if err != nil {
		return 0
	}
	deleted := 0
	for i := range pods {
		p := &pods[i]
		if _, isOld := oldUIDs[p.UID]; isOld {
			continue
		}
		if p.Status.Phase == corev1.PodPending {
			if err := c.clients.Clientset.CoreV1().Pods(ns).Delete(delCtx, p.Name, metav1.DeleteOptions{}); err == nil {
				deleted++
			}
		}
	}
	return deleted
}

func (c *ClusterOps) diagnosePoolRolloutStall(ns, poolName string, oldUIDs map[types.UID]string) string {
	diagCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pods, err := c.listPoolFastletPods(diagCtx, ns, poolName)
	if err != nil {
		return fmt.Sprintf("list pods failed: %v", err)
	}
	var oldRemaining, newPending, newReady int
	var unschedReason string
	for i := range pods {
		p := &pods[i]
		if _, isOld := oldUIDs[p.UID]; isOld {
			oldRemaining++
			continue
		}
		if isPodContainersReady(p) {
			newReady++
			continue
		}
		if p.Status.Phase == corev1.PodPending {
			newPending++
			for _, cond := range p.Status.Conditions {
				if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse && unschedReason == "" {
					unschedReason = strings.TrimSpace(cond.Reason + ": " + cond.Message)
				}
			}
		}
	}
	msg := fmt.Sprintf("old_remaining=%d, new_ready=%d, new_pending=%d", oldRemaining, newReady, newPending)
	if unschedReason != "" {
		msg += fmt.Sprintf(", unschedulable=(%s)", unschedReason)
	}
	return msg
}

func (c *ClusterOps) restoreSandboxPoolTemplate(gvr schema.GroupVersionResource, ns, poolName string, origTemplate map[string]any) (int64, error) {
	rbCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cur, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Get(rbCtx, poolName, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	updated := cur.DeepCopy()
	if err := unstructured.SetNestedMap(updated.Object, origTemplate, "spec", "fastletTemplate"); err != nil {
		return 0, err
	}
	res, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Update(rbCtx, updated, metav1.UpdateOptions{})
	if err != nil {
		return 0, err
	}
	if res != nil {
		return res.GetGeneration(), nil
	}
	return 0, nil
}

// waitPoolRollbackConverged polls until the SandboxPool observes the restored template
// generation/fastletRevision, exits any in-progress upgrade phase, clears draining
// annotations on its Fastlet Pods, and reaches expectedReady Ready Pods.
func (c *ClusterOps) waitPoolRollbackConverged(
	gvr schema.GroupVersionResource,
	ns, poolName, origFastletRev string,
	restoredGen int64,
	expectedReady int,
	timeout time.Duration,
) error {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return wait.PollUntilContextTimeout(waitCtx, time.Second, timeout, true, func(pollCtx context.Context) (bool, error) {
		curPool, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Get(pollCtx, poolName, metav1.GetOptions{})
		if err != nil || curPool == nil {
			return false, nil
		}
		if restoredGen > 0 {
			if curPool.GetGeneration() < restoredGen {
				return false, nil
			}
			if obsGen, ok, _ := unstructured.NestedInt64(curPool.Object, "status", "observedGeneration"); ok && obsGen > 0 && obsGen < restoredGen {
				return false, nil
			}
		}
		if origFastletRev != "" {
			if curRev := extractPoolFastletRevision(curPool); curRev != "" && curRev != origFastletRev {
				return false, nil
			}
		}
		ph := extractPoolUpgradePhase(curPool)
		if ph != "" && !strings.EqualFold(ph, "Completed") {
			return false, nil
		}
		pods, lErr := c.listPoolFastletPods(pollCtx, ns, poolName)
		if lErr != nil {
			return false, nil
		}
		ready := 0
		for i := range pods {
			if podIsDraining(&pods[i]) {
				return false, nil
			}
			if pods[i].DeletionTimestamp == nil && isPodContainersReady(&pods[i]) {
				ready++
			}
		}
		return ready >= expectedReady && len(pods) == expectedReady, nil
	})
}

// PrepareColocationNode pre-isolates targetNode before multi_fastlet_colocation churn
// starts when the primary SandboxPool enforces symmetric podAntiAffinity, ensuring
// previously deleted survivors on targetNode finish exiting and no in-flight churn
// sandboxes are disrupted by primary Fastlet Pod deletion.
func (c *ClusterOps) PrepareColocationNode(ctx context.Context, poolName, nodeName string) (func() error, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return func() error { return nil }, nil
	}
	targetNode := strings.TrimSpace(nodeName)
	if targetNode == "" {
		return func() error { return nil }, nil
	}
	poolObj, _, err := c.resolveSandboxPool(ctx, poolName)
	if err != nil {
		return nil, err
	}
	if !poolHasPodAntiAffinity(poolObj) {
		return func() error { return nil }, nil
	}
	ns := poolObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}
	if err := c.waitNodeSandboxesGone(ctx, ns, targetNode, 30*time.Second); err != nil {
		return nil, fmt.Errorf("wait sandboxes on node %q to drain before multi-fastlet co-location: %w", targetNode, err)
	}

	isoState, isoErr := c.IsolateFastletNode(ctx, targetNode)
	if isoErr != nil {
		if isoState != nil && (isoState.TaintAdded || len(isoState.DeletedPods) > 0) {
			rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			_ = c.RestoreFastletNode(rCtx, targetNode)
			_ = c.WaitForFastletOnNodeReady(rCtx, targetNode)
			rCancel()
		}
		return nil, fmt.Errorf("isolate node %q before multi-fastlet co-location: %w", targetNode, isoErr)
	}
	restore := func() error {
		rCtx, rCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer rCancel()
		if rErr := c.RestoreFastletNode(rCtx, targetNode); rErr != nil {
			return rErr
		}
		return c.WaitForFastletOnNodeReady(rCtx, targetNode)
	}
	if err := c.waitNodeFastletsGone(ctx, ns, targetNode); err != nil {
		_ = restore()
		return nil, fmt.Errorf("wait primary fastlet exit on node %q: %w", targetNode, err)
	}
	return restore, nil
}

// TriggerMultiFastletColocation creates a temporary single-replica sibling SandboxPool pinned
// to a node already running a Fastlet Pod (with podAntiAffinity removed), waits for the
// co-located Fastlet Pod to become Ready, holds for ColocationHold, and cleanly deletes it.
func (c *ClusterOps) TriggerMultiFastletColocation(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("TriggerMultiFastletColocation requires kubernetes clientset and dynamic client")
	}

	start := time.Now()
	poolObj, gvr, err := c.resolveSandboxPool(ctx, opts.PoolName)
	if err != nil {
		return nil, err
	}
	poolName := poolObj.GetName()
	ns := poolObj.GetNamespace()
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}

	targetNode := strings.TrimSpace(opts.NodeName)
	if targetNode == "" {
		primaryPods, err := c.listPoolFastletPods(ctx, ns, poolName)
		if err != nil {
			return nil, fmt.Errorf("list fastlet pods for pool %s/%s: %w", ns, poolName, err)
		}
		for _, p := range primaryPods {
			if p.DeletionTimestamp == nil && strings.TrimSpace(p.Spec.NodeName) != "" && isPodContainersReady(&p) {
				targetNode = p.Spec.NodeName
				break
			}
		}
		if targetNode == "" {
			for _, p := range primaryPods {
				if p.DeletionTimestamp == nil && strings.TrimSpace(p.Spec.NodeName) != "" {
					targetNode = p.Spec.NodeName
					break
				}
			}
		}
		if targetNode == "" {
			return nil, fmt.Errorf("no scheduled fastlet pod found for pool %s/%s to co-locate against", ns, poolName)
		}
	}

	colocName := buildColocationPoolName(poolName, time.Now().UTC().UnixNano())
	res := &RolloutTriggerResult{
		Scenario:   RolloutScenarioMultiFastlet,
		Target:     fmt.Sprintf("%s/%s", ns, colocName),
		TargetNode: targetNode,
	}

	// If the primary pool enforces symmetric podAntiAffinity (e.g. matching app=sandbox-fastlet),
	// Kubernetes rejects any second Fastlet Pod on targetNode while the primary Fastlet is present.
	// Isolate targetNode's idle primary Fastlet Pod (unless already isolated by PrepareColocationNode)
	// and run two co-located sibling Fastlet Pods on targetNode simultaneously so shared hostPath
	// cache/GC co-location is still genuinely tested.
	isolatedBySelf := false
	tolerateIsolation := false
	desiredColocPods := int64(1)
	if poolHasPodAntiAffinity(poolObj) {
		tolerateIsolation = true
		desiredColocPods = 2
		if !c.isNodeIsolated(ctx, targetNode) {
			if err := c.waitNodeSandboxesGone(ctx, ns, targetNode, 30*time.Second); err != nil {
				res.DurationSeconds = time.Since(start).Seconds()
				return res, fmt.Errorf("wait sandboxes on node %q to drain before multi-fastlet co-location: %w", targetNode, err)
			}
			isoState, isoErr := c.IsolateFastletNode(ctx, targetNode)
			if isoErr != nil {
				if isoState != nil && (isoState.TaintAdded || len(isoState.DeletedPods) > 0) {
					rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Minute)
					_ = c.RestoreFastletNode(rCtx, targetNode)
					_ = c.WaitForFastletOnNodeReady(rCtx, targetNode)
					rCancel()
				}
				res.DurationSeconds = time.Since(start).Seconds()
				return res, fmt.Errorf("isolate node %q for multi-fastlet co-location: %w", targetNode, isoErr)
			}
			isolatedBySelf = true
		}
		if err := c.waitNodeFastletsGone(ctx, ns, targetNode); err != nil {
			if isolatedBySelf {
				rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Minute)
				_ = c.RestoreFastletNode(rCtx, targetNode)
				_ = c.WaitForFastletOnNodeReady(rCtx, targetNode)
				rCancel()
			}
			res.DurationSeconds = time.Since(start).Seconds()
			return res, fmt.Errorf("wait primary fastlet exit on node %q: %w", targetNode, err)
		}
	}

	colocPool := buildColocationPoolObjectWithOptions(poolObj, colocName, ns, targetNode, desiredColocPods, tolerateIsolation)
	if _, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Create(ctx, colocPool, metav1.CreateOptions{}); err != nil {
		if isolatedBySelf {
			rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			_ = c.RestoreFastletNode(rCtx, targetNode)
			_ = c.WaitForFastletOnNodeReady(rCtx, targetNode)
			rCancel()
		}
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("create temporary co-located SandboxPool %s/%s: %w", ns, colocName, err)
	}

	cleanupAttempted := false
	cleanup := func() error {
		if cleanupAttempted {
			return nil
		}
		cleanupAttempted = true
		var errs []error
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cleanCancel()

		if wErr := c.waitPoolSandboxesGone(cleanCtx, ns, colocName, gvr); wErr != nil {
			errs = append(errs, wErr)
		}
		if delErr := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Delete(cleanCtx, colocName, metav1.DeleteOptions{}); delErr != nil && !apierrors.IsNotFound(delErr) {
			errs = append(errs, delErr)
		}
		if pollErr := wait.PollUntilContextTimeout(cleanCtx, minDuration(opts.PollInterval, 500*time.Millisecond), 60*time.Second, true, func(pollCtx context.Context) (bool, error) {
			pods, lErr := c.listPoolFastletPods(pollCtx, ns, colocName)
			if lErr != nil {
				if isTransientRolloutPollError(lErr) {
					return false, nil
				}
				return false, lErr
			}
			return len(pods) == 0, nil
		}); pollErr != nil {
			errs = append(errs, pollErr)
		}
		if isolatedBySelf {
			rCtx, rCancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer rCancel()
			if rErr := c.RestoreFastletNode(rCtx, targetNode); rErr != nil {
				errs = append(errs, rErr)
			} else if wErr := c.WaitForFastletOnNodeReady(rCtx, targetNode); wErr != nil {
				errs = append(errs, wErr)
			}
		}
		return errors.Join(errs...)
	}
	defer func() {
		_ = cleanup()
	}()

	var colocPodNames []string
	pollErr := wait.PollUntilContextTimeout(ctx, opts.PollInterval, opts.Timeout, true, func(pollCtx context.Context) (bool, error) {
		pods, listErr := c.listPoolFastletPods(pollCtx, ns, colocName)
		if listErr != nil {
			if isTransientRolloutPollError(listErr) {
				return false, nil
			}
			return false, listErr
		}
		readyNames := make([]string, 0, len(pods))
		for i := range pods {
			p := &pods[i]
			if p.DeletionTimestamp == nil && isPodContainersReady(p) {
				readyNames = append(readyNames, p.Name)
				if p.Spec.NodeName != "" {
					res.TargetNode = p.Spec.NodeName
				}
			}
		}
		if int64(len(readyNames)) >= desiredColocPods {
			sort.Strings(readyNames)
			colocPodNames = readyNames
			res.AffectedPods = readyNames
			return true, nil
		}
		return false, nil
	})
	if pollErr != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		diag := c.diagnosePoolRolloutStall(ns, colocName, nil)
		if errors.Is(pollErr, context.Canceled) {
			res.Detail = fmt.Sprintf("cancelled waiting for co-located fastlet pod(s) for %s/%s on node %s (%s)", ns, colocName, targetNode, diag)
			return res, fmt.Errorf("co-located fastlet rollout cancelled (%s/%s on %s: %s): %w", ns, colocName, targetNode, diag, pollErr)
		}
		if errors.Is(pollErr, context.DeadlineExceeded) || wait.Interrupted(pollErr) {
			res.Detail = fmt.Sprintf("timed out waiting for co-located fastlet pod(s) for %s/%s on node %s (%s)", ns, colocName, targetNode, diag)
			return res, fmt.Errorf("%w: co-located fastlet readiness timeout (%s/%s on %s: %s): %w", ErrRolloutVerification, ns, colocName, targetNode, diag, pollErr)
		}
		res.Detail = fmt.Sprintf("failed polling co-located fastlet pod(s) for %s/%s on node %s: %v (%s)", ns, colocName, targetNode, pollErr, diag)
		return res, fmt.Errorf("poll co-located fastlet pods (%s/%s on %s): %w", ns, colocName, targetNode, pollErr)
	}

	// Hold the co-located Fastlet(s) while exercising live workloads directly on the
	// co-located pool (when OnColocationReady is supplied) or sleeping for ColocationHold.
	var workloadErr error
	if opts.OnColocationReady != nil {
		workloadErr = opts.OnColocationReady(ctx, colocName)
	} else {
		holdTimer := time.NewTimer(opts.ColocationHold)
		select {
		case <-ctx.Done():
			holdTimer.Stop()
			res.DurationSeconds = time.Since(start).Seconds()
			return res, ctx.Err()
		case <-holdTimer.C:
		}
	}

	if err := cleanup(); err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		if workloadErr != nil {
			res.Detail = fmt.Sprintf("co-located fastlet(s) %s workload error: %v; cleanup error: %v", strings.Join(colocPodNames, ","), workloadErr, err)
			return res, errors.Join(workloadErr, fmt.Errorf("cleanup temporary co-located pool %s/%s: %w", ns, colocName, err))
		}
		res.Detail = fmt.Sprintf("co-located fastlet(s) %s started on %s, cleanup error: %v", strings.Join(colocPodNames, ","), res.TargetNode, err)
		return res, fmt.Errorf("cleanup temporary co-located pool %s/%s: %w", ns, colocName, err)
	}
	if workloadErr != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		res.Detail = fmt.Sprintf("co-located fastlet(s) %s workload on %s failed: %v", strings.Join(colocPodNames, ","), res.TargetNode, workloadErr)
		return res, workloadErr
	}

	res.RolloutCompleted = true
	res.DurationSeconds = time.Since(start).Seconds()
	res.Detail = fmt.Sprintf("co-located %d fastlet pod(s) (%s) ran on node %s for %s and was cleaned up", len(colocPodNames), strings.Join(colocPodNames, ","), res.TargetNode, opts.ColocationHold)
	return res, nil
}

// TriggerRuntimeDaemonSetRollout patches the firecracker-runtime DaemonSet template annotation
// to trigger a Kubernetes RollingUpdate and waits until all DaemonSet pods are updated and Ready.
func (c *ClusterOps) TriggerRuntimeDaemonSetRollout(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if c.clients == nil || c.clients.Clientset == nil {
		return nil, fmt.Errorf("TriggerRuntimeDaemonSetRollout requires kubernetes clientset")
	}

	start := time.Now()
	dsName := strings.TrimSpace(opts.DaemonSetName)
	if dsName == "" {
		dsName = "firecracker-runtime"
	}
	ns := c.cfg.SystemNamespace
	if ns == "" {
		ns = DefaultSystemNamespace
	}

	res := &RolloutTriggerResult{
		Scenario: RolloutScenarioDaemonSet,
		Target:   fmt.Sprintf("%s/%s", ns, dsName),
	}

	ds, err := c.clients.Clientset.AppsV1().DaemonSets(ns).Get(ctx, dsName, metav1.GetOptions{})
	if err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("get DaemonSet %s/%s: %w", ns, dsName, err)
	}
	if ds.Spec.Selector != nil {
		if sel, selErr := metav1.LabelSelectorAsSelector(ds.Spec.Selector); selErr == nil {
			if podList, listErr := c.clients.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: sel.String()}); listErr == nil {
				for _, p := range podList.Items {
					res.AffectedPods = append(res.AffectedPods, p.Name)
				}
				sort.Strings(res.AffectedPods)
			}
		}
	}

	token := fmt.Sprintf("bench-%d", time.Now().UTC().UnixNano())
	patchObj := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]any{
						rolloutTriggerAnnotationKey: token,
					},
				},
			},
		},
	}
	patchBytes, err := json.Marshal(patchObj)
	if err != nil {
		return res, err
	}

	patched, err := c.clients.Clientset.AppsV1().DaemonSets(ns).Patch(ctx, dsName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("patch DaemonSet %s/%s: %w", ns, dsName, err)
	}
	targetGen := patched.Generation

	var readyDetail string
	pollErr := wait.PollUntilContextTimeout(ctx, opts.PollInterval, opts.Timeout, true, func(pollCtx context.Context) (bool, error) {
		cur, getErr := c.clients.Clientset.AppsV1().DaemonSets(ns).Get(pollCtx, dsName, metav1.GetOptions{})
		if getErr != nil {
			if isTransientRolloutPollError(getErr) {
				return false, nil
			}
			return false, getErr
		}
		if cur == nil {
			return false, nil
		}
		st := cur.Status
		if st.ObservedGeneration >= targetGen &&
			st.DesiredNumberScheduled > 0 &&
			st.UpdatedNumberScheduled == st.DesiredNumberScheduled &&
			st.NumberReady == st.DesiredNumberScheduled &&
			st.NumberUnavailable == 0 {
			readyDetail = fmt.Sprintf("daemonset %s/%s rolled out %d/%d ready pods (gen %d)", ns, dsName, st.NumberReady, st.DesiredNumberScheduled, st.ObservedGeneration)
			return true, nil
		}
		return false, nil
	})
	if pollErr != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		if errors.Is(pollErr, context.Canceled) {
			res.Detail = fmt.Sprintf("cancelled after %.1fs waiting for DaemonSet %s/%s rollout", res.DurationSeconds, ns, dsName)
			return res, fmt.Errorf("daemonset rollout cancelled (%s/%s): %w", ns, dsName, pollErr)
		}
		if errors.Is(pollErr, context.DeadlineExceeded) || wait.Interrupted(pollErr) {
			res.Detail = fmt.Sprintf("timed out after %.1fs waiting for DaemonSet %s/%s rollout", res.DurationSeconds, ns, dsName)
			return res, fmt.Errorf("%w: daemonset rollout timeout (%s/%s): %w", ErrRolloutVerification, ns, dsName, pollErr)
		}
		res.Detail = fmt.Sprintf("failed after %.1fs polling DaemonSet %s/%s rollout: %v", res.DurationSeconds, ns, dsName, pollErr)
		return res, fmt.Errorf("poll DaemonSet %s/%s rollout: %w", ns, dsName, pollErr)
	}
	res.RolloutCompleted = true
	res.DurationSeconds = time.Since(start).Seconds()
	res.Detail = readyDetail
	return res, nil
}

func (c *ClusterOps) resolveSandboxPool(ctx context.Context, poolName string) (*unstructured.Unstructured, schema.GroupVersionResource, error) {
	ns := c.cfg.ResourceNamespace
	if ns == "" {
		ns = DefaultResourceNamespace
	}
	poolName = strings.TrimSpace(poolName)

	gvrs := []schema.GroupVersionResource{SandboxPoolGVRV1Alpha2, SandboxPoolGVRV1Alpha1}
	var lastErr error
	for _, gvr := range gvrs {
		if poolName != "" {
			obj, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Get(ctx, poolName, metav1.GetOptions{})
			if err == nil {
				return obj, gvr, nil
			}
			lastErr = err
			continue
		}
		list, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
		if err == nil && len(list.Items) > 0 {
			var firstNonTemp *unstructured.Unstructured
			for i := range list.Items {
				if list.Items[i].GetLabels()[colocationTempLabelKey] == "true" ||
					list.Items[i].GetLabels()[rolloutTempLabelKey] == "true" ||
					list.Items[i].GetLabels()[softReclaimTempLabelKey] == "true" {
					continue
				}
				if list.Items[i].GetName() == preferredBenchmarkPoolName {
					return list.Items[i].DeepCopy(), gvr, nil
				}
				if firstNonTemp == nil {
					firstNonTemp = list.Items[i].DeepCopy()
				}
			}
			if firstNonTemp != nil {
				return firstNonTemp, gvr, nil
			}
			return list.Items[0].DeepCopy(), gvr, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, schema.GroupVersionResource{}, fmt.Errorf("resolve SandboxPool %q in %s: %w", poolName, ns, lastErr)
	}
	return nil, schema.GroupVersionResource{}, fmt.Errorf("no SandboxPool found in namespace %s", ns)
}

func (c *ClusterOps) listPoolFastletPods(ctx context.Context, ns, poolName string) ([]corev1.Pod, error) {
	podList, err := c.clients.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var matched []corev1.Pod
	for i := range podList.Items {
		p := &podList.Items[i]
		if !isFastletPod(p) {
			continue
		}
		if poolName != "" && !podBelongsToPool(p, poolName) {
			continue
		}
		matched = append(matched, *p)
	}
	return matched, nil
}

func podBelongsToPool(pod *corev1.Pod, poolName string) bool {
	if pod == nil || poolName == "" {
		return false
	}
	for _, k := range []string{"sandbox-pool", "fast-sandbox.io/pool", "sandbox.fast.io/pool", "pool"} {
		if pod.Labels[k] == poolName {
			return true
		}
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "SandboxPool" && owner.Name == poolName {
			return true
		}
	}
	return strings.HasPrefix(pod.Name, poolName+"-")
}

func (c *ClusterOps) stampSandboxPoolTemplate(ctx context.Context, gvr schema.GroupVersionResource, ns string, poolObj *unstructured.Unstructured, token string, relaxAntiAffinity bool) error {
	updated := poolObj.DeepCopy()

	// Stamp fastletTemplate.metadata.annotations.
	annots, _, _ := unstructured.NestedStringMap(updated.Object, "spec", "fastletTemplate", "metadata", "annotations")
	if annots == nil {
		annots = make(map[string]string)
	}
	annots[rolloutTriggerAnnotationKey] = token
	if err := unstructured.SetNestedStringMap(updated.Object, annots, "spec", "fastletTemplate", "metadata", "annotations"); err != nil {
		return err
	}

	if relaxAntiAffinity {
		if ftSpec, found, _ := unstructured.NestedMap(updated.Object, "spec", "fastletTemplate", "spec"); found && ftSpec != nil {
			if aff, ok := ftSpec["affinity"].(map[string]any); ok {
				delete(aff, "podAntiAffinity")
				if len(aff) == 0 {
					delete(ftSpec, "affinity")
				} else {
					ftSpec["affinity"] = aff
				}
				if err := unstructured.SetNestedMap(updated.Object, ftSpec, "spec", "fastletTemplate", "spec"); err != nil {
					return err
				}
			}
		}
	}

	// Also stamp an env var on the primary fastlet container so controllers hashing only spec.containers detect the rollout.
	containers, found, err := unstructured.NestedSlice(updated.Object, "spec", "fastletTemplate", "spec", "containers")
	if err == nil && found && len(containers) > 0 {
		if first, ok := containers[0].(map[string]any); ok {
			envSlice, _, _ := unstructured.NestedSlice(first, "env")
			replaced := false
			for i, item := range envSlice {
				if m, ok := item.(map[string]any); ok && m["name"] == rolloutTriggerEnvName {
					m["value"] = token
					envSlice[i] = m
					replaced = true
					break
				}
			}
			if !replaced {
				envSlice = append(envSlice, map[string]any{
					"name":  rolloutTriggerEnvName,
					"value": token,
				})
			}
			first["env"] = envSlice
			containers[0] = first
			if err := unstructured.SetNestedSlice(updated.Object, containers, "spec", "fastletTemplate", "spec", "containers"); err != nil {
				return err
			}
		}
	}

	_, err = c.clients.DynamicClient.Resource(gvr).Namespace(ns).Update(ctx, updated, metav1.UpdateOptions{})
	return err
}

func extractPoolUpgradePhase(poolObj *unstructured.Unstructured) string {
	if poolObj == nil {
		return ""
	}
	ph, ok, _ := unstructured.NestedString(poolObj.Object, "status", "upgrade", "phase")
	if !ok {
		return ""
	}
	return strings.TrimSpace(ph)
}

func extractPoolFastletRevision(poolObj *unstructured.Unstructured) string {
	if poolObj == nil {
		return ""
	}
	rev, ok, _ := unstructured.NestedString(poolObj.Object, "status", "fastletRevision")
	if !ok {
		return ""
	}
	return strings.TrimSpace(rev)
}

func podIsDraining(pod *corev1.Pod) bool {
	if pod == nil || pod.Annotations == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(pod.Annotations[fastletDrainingAnnotation]), "true")
}

func poolHasPodAntiAffinity(poolObj *unstructured.Unstructured) bool {
	if poolObj == nil {
		return false
	}
	_, found, _ := unstructured.NestedMap(poolObj.Object, "spec", "fastletTemplate", "spec", "affinity", "podAntiAffinity")
	return found
}

func (c *ClusterOps) countSchedulableFirecrackerNodes(ctx context.Context) int {
	if c.clients == nil || c.clients.Clientset == nil {
		return 0
	}
	nodes, err := c.clients.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: "fast-sandbox.io/firecracker-node=true",
	})
	if err != nil {
		return 0
	}
	count := 0
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Spec.Unschedulable {
			continue
		}
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				count++
				break
			}
		}
	}
	return count
}

func (c *ClusterOps) isNodeIsolated(ctx context.Context, nodeName string) bool {
	if c.clients == nil || c.clients.Clientset == nil || strings.TrimSpace(nodeName) == "" {
		return false
	}
	node, err := c.clients.Clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil || node == nil {
		return false
	}
	for _, t := range node.Spec.Taints {
		if t.Key == IsolationTaintKey && t.Effect == corev1.TaintEffectNoSchedule {
			return true
		}
	}
	return false
}

func (c *ClusterOps) waitNodeSandboxesGone(ctx context.Context, ns, nodeName string, timeout time.Duration) error {
	if c.clients == nil || c.clients.DynamicClient == nil || strings.TrimSpace(nodeName) == "" {
		return nil
	}
	if ns == "" {
		ns = c.cfg.ResourceNamespace
	}
	if ns == "" {
		ns = DefaultResourceNamespace
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, timeout, true, func(pollCtx context.Context) (bool, error) {
		nodePods := make(map[string]struct{})
		if c.clients.Clientset != nil {
			if podList, pErr := c.clients.Clientset.CoreV1().Pods(ns).List(pollCtx, metav1.ListOptions{
				FieldSelector: "spec.nodeName=" + nodeName,
			}); pErr == nil {
				for i := range podList.Items {
					if isFastletPod(&podList.Items[i]) {
						nodePods[podList.Items[i].Name] = struct{}{}
					}
				}
			}
		}
		list, err := c.clients.DynamicClient.Resource(SandboxGVRV1Alpha2).Namespace(ns).List(pollCtx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) {
			list, err = c.clients.DynamicClient.Resource(SandboxGVRV1Alpha1).Namespace(ns).List(pollCtx, metav1.ListOptions{})
		}
		if err != nil {
			if isTransientRolloutPollError(err) {
				return false, nil
			}
			return false, err
		}
		for i := range list.Items {
			u := &list.Items[i]
			for _, path := range [][]string{
				{"status", "nodeName"},
				{"status", "assignment", "nodeName"},
				{"status", "assignedNode"},
			} {
				if v, ok, _ := unstructured.NestedString(u.Object, path...); ok && strings.TrimSpace(v) == nodeName {
					return false, nil
				}
			}
			for _, path := range [][]string{
				{"status", "placement", "fastletName"},
				{"status", "assignment", "fastletPod"},
				{"status", "assignment", "fastletName"},
				{"status", "fastletName"},
			} {
				if v, ok, _ := unstructured.NestedString(u.Object, path...); ok {
					if _, onNode := nodePods[strings.TrimSpace(v)]; onNode {
						return false, nil
					}
				}
			}
		}
		return true, nil
	})
}

func buildColocationPoolName(basePool string, suffix int64) string {
	shortSuffix := fmt.Sprintf("%x", suffix&0xfffff)
	prefix := strings.TrimSuffix(basePool, "-")
	maxPrefix := 52 - len("-coloc-") - len(shortSuffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimSuffix(prefix[:maxPrefix], "-")
	}
	if prefix == "" {
		prefix = "bench-pool"
	}
	return fmt.Sprintf("%s-coloc-%s", prefix, shortSuffix)
}

func addIsolationToleration(ftSpec map[string]any) {
	tols, _ := ftSpec["tolerations"].([]any)
	tols = append(tols, map[string]any{
		"key":      IsolationTaintKey,
		"operator": "Equal",
		"value":    IsolationTaintValue,
		"effect":   string(corev1.TaintEffectNoSchedule),
	})
	ftSpec["tolerations"] = tols
}

func buildColocationPoolObject(primary *unstructured.Unstructured, name, ns, targetNode string) *unstructured.Unstructured {
	return buildColocationPoolObjectWithOptions(primary, name, ns, targetNode, 1, false)
}

func buildColocationPoolObjectWithOptions(primary *unstructured.Unstructured, name, ns, targetNode string, replicas int64, tolerateIsolation bool) *unstructured.Unstructured {
	if replicas <= 0 {
		replicas = 1
	}
	specCopy := map[string]any{}
	if rawSpec, found, _ := unstructured.NestedMap(primary.Object, "spec"); found && rawSpec != nil {
		specCopy = runtime.DeepCopyJSON(rawSpec)
	}

	specCopy["capacity"] = map[string]any{
		"poolMin":   replicas,
		"poolMax":   replicas,
		"bufferMin": int64(0),
		"bufferMax": int64(0),
	}
	// Cap maxSandboxesPerPod on the co-located sibling pool so its ResourceAware CPU/memory
	// Pod requests fit alongside a full-capacity primary Fastlet on the same node.
	if curMax, found, _ := unstructured.NestedInt64(primary.Object, "spec", "maxSandboxesPerPod"); !found || curMax > tempColocationMaxSandboxes {
		specCopy["maxSandboxesPerPod"] = int64(tempColocationMaxSandboxes)
	}

	ft, _ := specCopy["fastletTemplate"].(map[string]any)
	if ft == nil {
		ft = map[string]any{}
	}
	ftSpec, _ := ft["spec"].(map[string]any)
	if ftSpec == nil {
		ftSpec = map[string]any{}
	}
	// Remove only podAntiAffinity so co-located Fastlets can schedule on targetNode
	// while preserving any nodeAffinity or podAffinity placement rules.
	if aff, ok := ftSpec["affinity"].(map[string]any); ok {
		delete(aff, "podAntiAffinity")
		if len(aff) == 0 {
			delete(ftSpec, "affinity")
		} else {
			ftSpec["affinity"] = aff
		}
	}
	nodeSel := map[string]any{
		"kubernetes.io/hostname": targetNode,
	}
	if existingSel, ok := ftSpec["nodeSelector"].(map[string]any); ok {
		for k, v := range existingSel {
			nodeSel[k] = v
		}
		nodeSel["kubernetes.io/hostname"] = targetNode
	}
	ftSpec["nodeSelector"] = nodeSel
	if tolerateIsolation {
		addIsolationToleration(ftSpec)
	}
	ft["spec"] = ftSpec
	specCopy["fastletTemplate"] = ft

	apiVersion := primary.GetAPIVersion()
	if apiVersion == "" {
		apiVersion = "sandbox.fast.io/v1alpha2"
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       "SandboxPool",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
				"labels": map[string]any{
					colocationTempLabelKey: "true",
				},
			},
			"spec": specCopy,
		},
	}
}

func buildTempRolloutPoolName(basePool string, suffix int64) string {
	shortSuffix := fmt.Sprintf("%x", suffix&0xfffff)
	prefix := strings.TrimSuffix(basePool, "-")
	maxPrefix := 52 - len("-rollout-") - len(shortSuffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimSuffix(prefix[:maxPrefix], "-")
	}
	if prefix == "" {
		prefix = "bench-pool"
	}
	return fmt.Sprintf("%s-rollout-%s", prefix, shortSuffix)
}

func buildTempRolloutPoolObject(primary *unstructured.Unstructured, name, ns, targetNode string, replicas, maxPerPod int64) *unstructured.Unstructured {
	specCopy := map[string]any{}
	if rawSpec, found, _ := unstructured.NestedMap(primary.Object, "spec"); found && rawSpec != nil {
		specCopy = runtime.DeepCopyJSON(rawSpec)
	}
	specCopy["capacity"] = map[string]any{
		"poolMin":   replicas,
		"poolMax":   replicas,
		"bufferMin": int64(0),
		"bufferMax": int64(0),
	}
	specCopy["maxSandboxesPerPod"] = maxPerPod

	ft, _ := specCopy["fastletTemplate"].(map[string]any)
	if ft == nil {
		ft = map[string]any{}
	}
	ftSpec, _ := ft["spec"].(map[string]any)
	if ftSpec == nil {
		ftSpec = map[string]any{}
	}
	if aff, ok := ftSpec["affinity"].(map[string]any); ok {
		delete(aff, "podAntiAffinity")
		if len(aff) == 0 {
			delete(ftSpec, "affinity")
		} else {
			ftSpec["affinity"] = aff
		}
	}
	nodeSel := map[string]any{
		"kubernetes.io/hostname": targetNode,
	}
	if existingSel, ok := ftSpec["nodeSelector"].(map[string]any); ok {
		for k, v := range existingSel {
			nodeSel[k] = v
		}
		nodeSel["kubernetes.io/hostname"] = targetNode
	}
	ftSpec["nodeSelector"] = nodeSel
	addIsolationToleration(ftSpec)
	ft["spec"] = ftSpec
	specCopy["fastletTemplate"] = ft

	apiVersion := primary.GetAPIVersion()
	if apiVersion == "" {
		apiVersion = "sandbox.fast.io/v1alpha2"
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       "SandboxPool",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
				"labels": map[string]any{
					rolloutTempLabelKey: "true",
				},
			},
			"spec": specCopy,
		},
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if a < b {
		return a
	}
	return b
}

// isTransientRolloutPollError reports whether err is a transient transport or
// Kubernetes API server error that should be retried during rollout polling,
// while allowing permanent errors (401/403/404/400/422) and context termination
// to fail fast.
func isTransientRolloutPollError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if apierrors.IsForbidden(err) ||
		apierrors.IsUnauthorized(err) ||
		apierrors.IsInvalid(err) ||
		apierrors.IsBadRequest(err) ||
		apierrors.IsMethodNotSupported(err) ||
		apierrors.IsNotFound(err) {
		return false
	}
	if apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsInternalError(err) {
		return true
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, substr := range []string{
		"connection reset by peer",
		"broken pipe",
		"unexpected eof",
		"http2: client connection lost",
		"http2: server sent goaway",
		"client.timeout exceeded",
		"i/o timeout",
		"tls handshake timeout",
		"connection refused",
		"use of closed network connection",
		"server closed idle connection",
		"stream error:",
		"no such host",
		"temporary failure in name resolution",
	} {
		if strings.Contains(lower, substr) {
			return true
		}
	}
	trimmed := strings.TrimSpace(lower)
	return trimmed == "eof" || strings.HasSuffix(trimmed, ": eof") || strings.HasSuffix(trimmed, " eof")
}
