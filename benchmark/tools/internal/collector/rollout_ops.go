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
	RolloutScenarioPool         = "pool_rollout"
	RolloutScenarioMultiFastlet = "multi_fastlet_colocation"
	RolloutScenarioDaemonSet    = "daemonset_rollout"

	rolloutTriggerAnnotationKey = "bench.opensandbox.io/rollout-trigger"
	rolloutTriggerEnvName       = "BENCH_ROLLOUT_TRIGGER"
	colocationTempLabelKey      = "bench.opensandbox.io/colocation-temp"
	softReclaimTempLabelKey     = "bench.opensandbox.io/soft-reclaim-temp"
	preferredBenchmarkPoolName  = "opensandbox-bench-pool"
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
	PoolName       string
	DaemonSetName  string
	NodeName       string
	Timeout        time.Duration
	ColocationHold time.Duration
	PollInterval   time.Duration
}

// RolloutTriggerResult summarizes a completed or timed-out rollout trigger operation.
type RolloutTriggerResult struct {
	Scenario         string   `json:"scenario"`
	Target           string   `json:"target"`
	TargetNode       string   `json:"target_node,omitempty"`
	DurationSeconds  float64  `json:"duration_seconds"`
	AffectedPods     []string `json:"affected_pods,omitempty"`
	RolloutCompleted bool     `json:"rollout_completed"`
	Detail           string   `json:"detail,omitempty"`
}

// TriggerRollout executes one of the three rollout disruption scenarios:
//   - pool_rollout: triggers a SandboxPool rolling upgrade via template annotation & env update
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

	switch scenario {
	case RolloutScenarioPool:
		return c.TriggerFastletPoolRollout(ctx, opts)
	case RolloutScenarioMultiFastlet:
		return c.TriggerMultiFastletColocation(ctx, opts)
	case RolloutScenarioDaemonSet:
		return c.TriggerRuntimeDaemonSetRollout(ctx, opts)
	default:
		return nil, fmt.Errorf("unsupported rollout scenario %q", scenario)
	}
}

// TriggerFastletPoolRollout updates the SandboxPool fastletTemplate to trigger a rolling
// replacement of Fastlet Pods and waits for the replacement Pods to become Ready.
func (c *ClusterOps) TriggerFastletPoolRollout(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("TriggerFastletPoolRollout requires kubernetes clientset and dynamic client")
	}

	start := time.Now()
	poolObj, gvr, err := c.resolveSandboxPool(ctx, c.cfg.ResourceNamespace, opts.PoolName)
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
	if err := c.stampSandboxPoolTemplate(ctx, gvr, ns, poolObj, token); err != nil {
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
			if rbErr := c.restoreSandboxPoolTemplate(gvr, ns, poolName, origTemplate); rbErr != nil {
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

func (c *ClusterOps) restoreSandboxPoolTemplate(gvr schema.GroupVersionResource, ns, poolName string, origTemplate map[string]any) error {
	rbCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cur, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Get(rbCtx, poolName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	updated := cur.DeepCopy()
	if err := unstructured.SetNestedMap(updated.Object, origTemplate, "spec", "fastletTemplate"); err != nil {
		return err
	}
	_, err = c.clients.DynamicClient.Resource(gvr).Namespace(ns).Update(rbCtx, updated, metav1.UpdateOptions{})
	return err
}

// TriggerMultiFastletColocation creates a temporary single-replica sibling SandboxPool pinned
// to a node already running a Fastlet Pod (with podAntiAffinity removed), waits for the
// co-located Fastlet Pod to become Ready, holds for ColocationHold, and cleanly deletes it.
func (c *ClusterOps) TriggerMultiFastletColocation(ctx context.Context, opts RolloutTriggerOptions) (*RolloutTriggerResult, error) {
	if c.clients == nil || c.clients.Clientset == nil || c.clients.DynamicClient == nil {
		return nil, fmt.Errorf("TriggerMultiFastletColocation requires kubernetes clientset and dynamic client")
	}

	start := time.Now()
	poolObj, gvr, err := c.resolveSandboxPool(ctx, c.cfg.ResourceNamespace, opts.PoolName)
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

	colocPool := buildColocationPoolObject(poolObj, colocName, ns, targetNode)
	if _, err := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Create(ctx, colocPool, metav1.CreateOptions{}); err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		return res, fmt.Errorf("create temporary co-located SandboxPool %s/%s: %w", ns, colocName, err)
	}

	cleanupAttempted := false
	cleanup := func() error {
		if cleanupAttempted {
			return nil
		}
		cleanupAttempted = true
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cleanCancel()

		if delErr := c.clients.DynamicClient.Resource(gvr).Namespace(ns).Delete(cleanCtx, colocName, metav1.DeleteOptions{}); delErr != nil && !apierrors.IsNotFound(delErr) {
			return delErr
		}
		pollErr := wait.PollUntilContextTimeout(cleanCtx, minDuration(opts.PollInterval, 500*time.Millisecond), 45*time.Second, true, func(pollCtx context.Context) (bool, error) {
			pods, lErr := c.listPoolFastletPods(pollCtx, ns, colocName)
			if lErr != nil {
				if isTransientRolloutPollError(lErr) {
					return false, nil
				}
				return false, lErr
			}
			return len(pods) == 0, nil
		})
		return pollErr
	}
	defer func() {
		_ = cleanup()
	}()

	var colocPodName string
	pollErr := wait.PollUntilContextTimeout(ctx, opts.PollInterval, opts.Timeout, true, func(pollCtx context.Context) (bool, error) {
		pods, listErr := c.listPoolFastletPods(pollCtx, ns, colocName)
		if listErr != nil {
			if isTransientRolloutPollError(listErr) {
				return false, nil
			}
			return false, listErr
		}
		for i := range pods {
			p := &pods[i]
			if p.DeletionTimestamp == nil && isPodContainersReady(p) {
				colocPodName = p.Name
				if p.Spec.NodeName != "" {
					res.TargetNode = p.Spec.NodeName
				}
				res.AffectedPods = []string{colocPodName}
				return true, nil
			}
		}
		return false, nil
	})
	if pollErr != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		diag := c.diagnosePoolRolloutStall(ns, colocName, nil)
		if errors.Is(pollErr, context.Canceled) {
			res.Detail = fmt.Sprintf("cancelled waiting for co-located fastlet pod for %s/%s on node %s (%s)", ns, colocName, targetNode, diag)
			return res, fmt.Errorf("co-located fastlet rollout cancelled (%s/%s on %s: %s): %w", ns, colocName, targetNode, diag, pollErr)
		}
		if errors.Is(pollErr, context.DeadlineExceeded) || wait.Interrupted(pollErr) {
			res.Detail = fmt.Sprintf("timed out waiting for co-located fastlet pod for %s/%s on node %s (%s)", ns, colocName, targetNode, diag)
			return res, fmt.Errorf("%w: co-located fastlet readiness timeout (%s/%s on %s: %s): %w", ErrRolloutVerification, ns, colocName, targetNode, diag, pollErr)
		}
		res.Detail = fmt.Sprintf("failed polling co-located fastlet pod for %s/%s on node %s: %v (%s)", ns, colocName, targetNode, pollErr, diag)
		return res, fmt.Errorf("poll co-located fastlet pods (%s/%s on %s): %w", ns, colocName, targetNode, pollErr)
	}

	// Hold the co-located Fastlet briefly while background traffic exercises the primary pool.
	holdTimer := time.NewTimer(opts.ColocationHold)
	select {
	case <-ctx.Done():
		holdTimer.Stop()
		res.DurationSeconds = time.Since(start).Seconds()
		return res, ctx.Err()
	case <-holdTimer.C:
	}

	if err := cleanup(); err != nil {
		res.DurationSeconds = time.Since(start).Seconds()
		res.Detail = fmt.Sprintf("co-located fastlet %s started on %s, cleanup error: %v", colocPodName, res.TargetNode, err)
		return res, fmt.Errorf("cleanup temporary co-located pool %s/%s: %w", ns, colocName, err)
	}

	res.RolloutCompleted = true
	res.DurationSeconds = time.Since(start).Seconds()
	res.Detail = fmt.Sprintf("co-located fastlet %s ran on node %s for %s and was cleaned up", colocPodName, res.TargetNode, opts.ColocationHold)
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

func (c *ClusterOps) resolveSandboxPool(ctx context.Context, ns, poolName string) (*unstructured.Unstructured, schema.GroupVersionResource, error) {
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

func (c *ClusterOps) stampSandboxPoolTemplate(ctx context.Context, gvr schema.GroupVersionResource, ns string, poolObj *unstructured.Unstructured, token string) error {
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

func buildColocationPoolObject(primary *unstructured.Unstructured, name, ns, targetNode string) *unstructured.Unstructured {
	specCopy := map[string]any{}
	if rawSpec, found, _ := unstructured.NestedMap(primary.Object, "spec"); found && rawSpec != nil {
		specCopy = runtime.DeepCopyJSON(rawSpec)
	}

	specCopy["capacity"] = map[string]any{
		"poolMin":   int64(1),
		"poolMax":   int64(1),
		"bufferMin": int64(0),
		"bufferMax": int64(0),
	}

	ft, _ := specCopy["fastletTemplate"].(map[string]any)
	if ft == nil {
		ft = map[string]any{}
	}
	ftSpec, _ := ft["spec"].(map[string]any)
	if ftSpec == nil {
		ftSpec = map[string]any{}
	}
	// Remove only podAntiAffinity so this second Fastlet can co-locate on targetNode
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
