// Copyright 2025 The OpenSandbox Authors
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

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	gerrors "errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/eviction"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/recycle"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	controllerutils "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/controller"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

const (
	defaultRetryTime = 5 * time.Second
)

const (
	labelPoolName     = "sandbox.opensandbox.io/pool-name"
	labelPoolRevision = "sandbox.opensandbox.io/pool-revision"
)

const (
	defaultSyncSandboxAllocConcurrency = 256
	envSyncSandboxAllocConcurrency     = "SYNC_SANDBOX_ALLOC_CONCURRENCY"

	maxPoolCreateConcurrency = 16

	defaultRecyclePodConcurrency = 64
	envRecyclePodConcurrency     = "RECYCLE_POD_CONCURRENCY"
)

var (
	poolScaleExpectations       = expectations.NewScaleExpectations()
	syncSandboxAllocConcurrency int
	recyclePodConcurrency       int
)

func init() {
	syncSandboxAllocConcurrency = defaultSyncSandboxAllocConcurrency
	if val := os.Getenv(envSyncSandboxAllocConcurrency); val != "" {
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			syncSandboxAllocConcurrency = n
		}
	}
	recyclePodConcurrency = defaultRecyclePodConcurrency
	if val := os.Getenv(envRecyclePodConcurrency); val != "" {
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			recyclePodConcurrency = n
		}
	}
}

type PoolReconciler struct {
	client.Client
	APIReader  client.Reader
	Scheme     *runtime.Scheme
	Recorder   record.EventRecorder
	Allocator  Allocator
	RestConfig *rest.Config

	scaleOwners sync.Map // namespace/name -> Pool UID owning the scale expectations
}

// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=pools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=pools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=pools/finalizers,verbs=update
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=batchsandboxes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups=core,resources=pods/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch

func (r *PoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	log := logf.FromContext(ctx)
	start := time.Now()
	defer func() {
		log.Info("Reconcile finished", "duration", time.Since(start).String(), "requeueAfter", result.RequeueAfter.String(), "error", retErr)
	}()
	pool := &sandboxv1alpha1.Pool{}
	if err := r.Get(ctx, req.NamespacedName, pool); err != nil {
		if errors.IsNotFound(err) {
			poolUnavailable, checkErr := r.confirmPoolUnavailable(ctx, req.NamespacedName, "")
			if checkErr != nil {
				return ctrl.Result{}, checkErr
			}
			if !poolUnavailable {
				log.Info("Pool exists in API server but has not reached the cache yet", "pool", req.NamespacedName.String())
				return ctrl.Result{RequeueAfter: defaultRetryTime}, nil
			}

			// Pool resource is confirmed absent from the API server.
			controllerKey := req.NamespacedName.String()
			r.forgetPoolScale(controllerKey)
			r.Allocator.ClearPoolAllocation(ctx, req.Namespace, req.Name)
			cleanupComplete, cleanupErr := r.cleanupSandboxesForUnavailablePool(ctx, req.Namespace, req.Name, "")
			if cleanupErr != nil {
				return ctrl.Result{}, cleanupErr
			}
			if !cleanupComplete {
				return ctrl.Result{RequeueAfter: defaultRetryTime}, nil
			}
			log.Info("Pool resource not found, cleaned up scale expectations", "pool", controllerKey)
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get Pool")
		return ctrl.Result{}, err
	}
	if !pool.DeletionTimestamp.IsZero() {
		poolUnavailable, checkErr := r.confirmPoolUnavailable(ctx, req.NamespacedName, pool.UID)
		if checkErr != nil {
			return ctrl.Result{}, checkErr
		}
		if !poolUnavailable {
			log.Info("Pool was recreated or is no longer terminating", "pool", req.NamespacedName.String())
			return ctrl.Result{RequeueAfter: defaultRetryTime}, nil
		}

		controllerKey := controllerutils.GetControllerKey(pool)
		r.forgetPoolScale(controllerKey)
		r.Allocator.ClearPoolAllocation(ctx, req.Namespace, req.Name)
		cleanupComplete, cleanupErr := r.cleanupSandboxesForUnavailablePool(ctx, req.Namespace, req.Name, pool.UID)
		if cleanupErr != nil {
			return ctrl.Result{}, cleanupErr
		}
		if !cleanupComplete {
			return ctrl.Result{RequeueAfter: defaultRetryTime}, nil
		}
		log.Info("Pool resource is being deleted, cleaned up scale expectations", "pool", controllerKey)
		return ctrl.Result{}, nil
	}

	controllerKey := controllerutils.GetControllerKey(pool)
	// The workqueue serializes reconciles for a key, but can coalesce deletion
	// and recreation so the old UID's pending creates are never observed.
	if owner, seen := r.scaleOwners.Swap(controllerKey, pool.UID); seen && owner != pool.UID {
		poolScaleExpectations.DeleteExpectations(controllerKey)
	}

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, &client.ListOptions{
		Namespace:     pool.Namespace,
		FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
	}); err != nil {
		log.Error(err, "Failed to list pods")
		return reconcile.Result{}, err
	}
	podNames := make(map[string]struct{}, len(podList.Items))
	pods := make([]*corev1.Pod, 0, len(podList.Items))
	for i := range podList.Items {
		pod := podList.Items[i]
		podNames[pod.Name] = struct{}{}
		poolScaleExpectations.ObserveScale(controllerKey, expectations.Create, pod.Name)
		if pod.DeletionTimestamp.IsZero() {
			pods = append(pods, &pod)
		}
	}
	observeDeletedPods(controllerKey, podNames)

	batchSandboxList := &sandboxv1alpha1.BatchSandboxList{}
	if err := r.List(ctx, batchSandboxList, &client.ListOptions{
		Namespace:     pool.Namespace,
		FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForPoolRef: pool.Name}),
	}); err != nil {
		log.Error(err, "Failed to list batch sandboxes")
		return reconcile.Result{}, err
	}
	batchSandboxes := make([]*sandboxv1alpha1.BatchSandbox, 0, len(batchSandboxList.Items))
	for i := range batchSandboxList.Items {
		batchSandbox := batchSandboxList.Items[i]
		if !usesPoolAllocation(&batchSandbox) {
			continue
		}
		batchSandboxes = append(batchSandboxes, &batchSandbox)
	}
	log.Info("Pool reconcile", "pool", pool.Name, "pods", len(pods), "batchSandboxes", len(batchSandboxes))
	return r.reconcilePool(ctx, pool, batchSandboxes, pods, int32(len(podList.Items)))
}

// Reapplying an auto-assignment manifest can restore its matching template.
// The allocation finalizer still binds the sandbox to the Pool until handback.
func usesPoolAllocation(sandbox *sandboxv1alpha1.BatchSandbox) bool {
	return sandbox.Spec.PoolRef != "" && (sandbox.Spec.Template == nil ||
		controllerutil.ContainsFinalizer(sandbox, finalizerPoolAllocation))
}

func (r *PoolReconciler) forgetPoolScale(controllerKey string) {
	r.scaleOwners.Delete(controllerKey)
	poolScaleExpectations.DeleteExpectations(controllerKey)
}

func observeDeletedPods(controllerKey string, existingPodNames map[string]struct{}) {
	for name := range poolScaleExpectations.GetExpectations(controllerKey)[expectations.Delete] {
		if _, exists := existingPodNames[name]; !exists {
			poolScaleExpectations.ObserveScale(controllerKey, expectations.Delete, name)
		}
	}
}

// confirmPoolUnavailable reads directly from the API server so a stale informer
// cache cannot make an active or recreated Pool look absent. An empty expectedUID
// only confirms API-level absence; a non-empty UID also accepts that same Pool
// while it remains terminating.
func (r *PoolReconciler) confirmPoolUnavailable(ctx context.Context, poolKey client.ObjectKey, expectedUID types.UID) (bool, error) {
	if r.APIReader == nil {
		return false, fmt.Errorf("uncached API reader is not configured")
	}

	latestPool := &sandboxv1alpha1.Pool{}
	if err := r.APIReader.Get(ctx, poolKey, latestPool); err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("failed to verify pool %s from API server: %w", poolKey.String(), err)
	}
	if expectedUID == "" {
		return false, nil
	}
	return latestPool.UID == expectedUID && !latestPool.DeletionTimestamp.IsZero(), nil
}

// cleanupSandboxesForUnavailablePool removes Pool-owned finalizers once pending
// Pods are gone. An active sandbox can request capacity again only after its
// source Pool is absent and its old allocation has been cleared.
func (r *PoolReconciler) cleanupSandboxesForUnavailablePool(ctx context.Context, namespace, poolName string, expectedPoolUID types.UID) (bool, error) {
	log := logf.FromContext(ctx)
	batchSandboxList := &sandboxv1alpha1.BatchSandboxList{}
	if err := r.List(ctx, batchSandboxList, &client.ListOptions{
		Namespace:     namespace,
		FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForPoolRef: poolName}),
	}); err != nil {
		return false, fmt.Errorf("failed to list batch sandboxes for unavailable pool %s/%s: %w", namespace, poolName, err)
	}

	complete := true
	var errs []error
	for i := range batchSandboxList.Items {
		sandbox := &batchSandboxList.Items[i]
		if !needsUnavailablePoolCleanup(sandbox, expectedPoolUID) {
			continue
		}
		poolUnavailable, done, err := r.clearSandboxAllocationIfPoolUnavailable(
			ctx,
			client.ObjectKeyFromObject(sandbox),
			client.ObjectKey{Namespace: namespace, Name: poolName},
			expectedPoolUID,
		)
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			log.Error(err, "Failed to remove stale pool allocation finalizer", "pool", poolName, "sandbox", sandbox.Name)
			errs = append(errs, err)
			continue
		}
		if !poolUnavailable {
			log.Info("Stopped finalizer cleanup because Pool is available", "pool", poolName)
			return false, gerrors.Join(errs...)
		}
		if done {
			log.Info("Removed stale pool allocation finalizer", "pool", poolName, "sandbox", sandbox.Name)
		} else {
			complete = false
		}
	}
	return complete, gerrors.Join(errs...)
}

func needsUnavailablePoolCleanup(sandbox *sandboxv1alpha1.BatchSandbox, expectedPoolUID types.UID) bool {
	if !controllerutil.ContainsFinalizer(sandbox, finalizerPoolAllocation) {
		return false
	}
	if !sandbox.DeletionTimestamp.IsZero() {
		return true
	}
	// Task bindings survive handback even when the runtime phase is Pending.
	// Failed sandboxes can recover only with their original Pod UIDs.
	return expectedPoolUID == "" && sandbox.Spec.PoolRef != "" && sandbox.Spec.TaskTemplate == nil &&
		(sandbox.Spec.Pause == nil || !*sandbox.Spec.Pause) &&
		sandbox.Status.Phase != sandboxv1alpha1.BatchSandboxPhasePausing &&
		sandbox.Status.Phase != sandboxv1alpha1.BatchSandboxPhasePaused &&
		sandbox.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseResuming &&
		sandbox.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseCompleted &&
		sandbox.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseFailed &&
		sandbox.Annotations[annoAllocStatusKey] != ""
}

func (r *PoolReconciler) clearSandboxAllocationIfPoolUnavailable(
	ctx context.Context,
	sandboxKey client.ObjectKey,
	poolKey client.ObjectKey,
	expectedPoolUID types.UID,
) (poolUnavailable bool, done bool, retErr error) {
	if r.APIReader == nil {
		return false, false, fmt.Errorf("uncached API reader is not configured")
	}

	poolUnavailable = true
	retErr = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		done = false
		latestSandbox := &sandboxv1alpha1.BatchSandbox{}
		if err := r.APIReader.Get(ctx, sandboxKey, latestSandbox); err != nil {
			return err
		}
		if utils.EffectivePoolRef(latestSandbox) != poolKey.Name ||
			!needsUnavailablePoolCleanup(latestSandbox, expectedPoolUID) {
			done = true
			return nil
		}

		var err error
		poolUnavailable, err = r.confirmPoolUnavailable(ctx, poolKey, expectedPoolUID)
		if err != nil || !poolUnavailable {
			return err
		}

		pending, err := r.pendingPoolPods(ctx, latestSandbox)
		if err != nil {
			return err
		}
		for _, podName := range pending {
			pod := &corev1.Pod{}
			err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: sandboxKey.Namespace, Name: podName}, pod)
			if errors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("failed to verify allocated pod %s/%s: %w", sandboxKey.Namespace, podName, err)
			}
			return nil
		}

		base := latestSandbox.DeepCopy()
		controllerutil.RemoveFinalizer(latestSandbox, finalizerPoolAllocation)
		if latestSandbox.DeletionTimestamp.IsZero() {
			poolUnavailable, err = r.confirmPoolUnavailable(ctx, poolKey, expectedPoolUID)
			if err != nil || !poolUnavailable {
				return err
			}
			delete(latestSandbox.Annotations, annoAllocStatusKey)
			delete(latestSandbox.Annotations, annoAllocReleaseKey)
			delete(latestSandbox.Annotations, annoAllocReleasedKey)
			delete(latestSandbox.Annotations, annotationSandboxEndpoints)
		}
		if err := r.Patch(ctx, latestSandbox, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		done = true
		return nil
	})
	return poolUnavailable, done, retErr
}

// reconcilePool contains the main reconciliation logic
func (r *PoolReconciler) reconcilePool(ctx context.Context, pool *sandboxv1alpha1.Pool, batchSandboxes []*sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod, totalPodCnt int32) (ctrl.Result, error) {
	var result ctrl.Result
	var writesStarted bool

	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		// 1. Get latest Pool CR
		latestPool := &sandboxv1alpha1.Pool{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(pool), latestPool); err != nil {
			return err
		}

		// The Pod list was selected using the original UID before this retry.
		if latestPool.UID != pool.UID {
			result = ctrl.Result{RequeueAfter: defaultRetryTime}
			return nil
		}

		// 2. Handle pod eviction
		schedulePods, evictionErr := r.handleEviction(ctx, latestPool, pods)
		if schedulePods == nil {
			return evictionErr
		}
		if len(schedulePods) != len(pods) {
			writesStarted = true
		}

		// 3. Schedule sandbox (compute + persist + sync)
		spec := &allocSpec{Pool: latestPool, Sandboxes: batchSandboxes, Pods: schedulePods}
		action, err := r.computeSchedule(ctx, spec)
		if err != nil {
			// Conflict retries reuse the Pod and sandbox lists. Once eviction
			// or allocation starts, those inputs may describe a partial write.
			if !writesStarted && !errors.IsConflict(err) {
				if statusErr := r.refreshCapacityOnScheduleFailure(ctx, spec); statusErr != nil {
					logf.FromContext(ctx).Error(statusErr, "Failed to refresh pool capacity after scheduling failed")
				}
			}
			// Only the scheduling error should drive retries and backoff.
			return err
		}
		writesStarted = true
		schedResult, err := r.applySchedule(ctx, spec, action)
		if err != nil {
			return err
		}
		// Recheck deferred or in-progress recycling even if a finalizer,
		// container restart, retryInterval transition, or pod deletion emits no watch event.
		if (schedResult.SupplyCnt > 0 || schedResult.RecyclePending) &&
			(result.RequeueAfter == 0 || result.RequeueAfter > defaultRetryTime) {
			result.RequeueAfter = defaultRetryTime
		}

		// Best-effort compatibility migration for allocations written before PoolRef
		// was included in the alloc-status annotation. Do not let a patch failure
		// interrupt scheduling, releasing, or scaling.
		for _, sandbox := range batchSandboxes {
			if err := r.backfillLegacyPoolAllocation(ctx, latestPool, sandbox, schedulePods, schedResult.LatestAllocation); err != nil {
				logf.FromContext(ctx).Error(err, "Failed to backfill legacy pool allocation", "pool", latestPool.Name, "sandbox", sandbox.Name)
				if result.RequeueAfter == 0 || result.RequeueAfter > defaultRetryTime {
					result.RequeueAfter = defaultRetryTime
				}
			}
		}

		// 4. Handle pool upgrade
		updateResult, err := r.updatePool(ctx, latestPool, schedulePods, schedResult.IdlePods)
		if err != nil {
			return err
		}

		// 5. Handle pool scale
		toDeletePods := append(updateResult.ToDeletePods, schedResult.ToDelete...)
		// Scheduling identifies idle pods from schedulePods before the rolling update.
		// Its complement counts only allocations with a pod in that same population.
		allocatedCnt := int32(len(schedulePods) - len(schedResult.IdlePods))
		args := &scaleArgs{
			updateRevision: updateResult.UpdateRevision,
			pods:           schedulePods,
			totalPodCnt:    totalPodCnt,
			allocatedCnt:   allocatedCnt,
			idlePods:       updateResult.IdlePods,
			toDeletePods:   toDeletePods,
			supplyCnt:      schedResult.SupplyCnt + updateResult.SupplyUpdateRevision,
		}

		scalePending, err := r.scalePool(ctx, latestPool, args)
		if err != nil {
			return err
		}
		if scalePending {
			result = ctrl.Result{RequeueAfter: defaultRetryTime}
		}

		// 6. Update pool status
		if err := r.updatePoolStatus(ctx, updateResult.UpdateRevision, latestPool, pods, schedulePods, schedResult.LatestAllocation); err != nil {
			return err
		}

		if evictionErr != nil {
			return evictionErr
		}

		return nil
	})

	return result, err
}

// backfillLegacyPoolAllocation adds PoolRef and Generation to a verified legacy
// allocation annotation. It intentionally leaves all newer or ambiguous records
// untouched.
func (r *PoolReconciler) backfillLegacyPoolAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool, sandbox *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod, latestAllocation map[string]string) error {
	if sandbox.Spec.PoolRef == "" || sandbox.Spec.PoolRef != pool.Name ||
		!sandbox.DeletionTimestamp.IsZero() ||
		!controllerutil.ContainsFinalizer(sandbox, finalizerPoolAllocation) {
		return nil
	}

	allocation, valid := parseLegacySandboxAllocation(sandbox)
	if !valid {
		return nil
	}

	releasePods, valid := validLegacyAllocationRelease(sandbox.GetAnnotations(), annoAllocReleaseKey)
	if !valid {
		return nil
	}
	releasedPods, valid := validLegacyAllocationRelease(sandbox.GetAnnotations(), annoAllocReleasedKey)
	if !valid {
		return nil
	}
	if allocationIntersects(allocation.Pods, releasePods) || allocationIntersects(allocation.Pods, releasedPods) {
		return nil
	}

	poolPods := make(map[string]struct{}, len(pods))
	for _, pod := range pods {
		if pod != nil && pod.DeletionTimestamp.IsZero() && pod.Labels[labelPoolName] == poolNameLabelValue(pool.Name, pool.UID) {
			poolPods[pod.Name] = struct{}{}
		}
	}
	for _, podName := range allocation.Pods {
		if _, ok := poolPods[podName]; !ok {
			return nil
		}
		if latestAllocation[podName] != sandbox.Name {
			return nil
		}
	}

	allocation.PoolRef = pool.Name
	allocation.Generation = sandbox.Generation
	rawAllocation, err := json.Marshal(allocation)
	if err != nil {
		return err
	}
	patchData, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"resourceVersion": sandbox.ResourceVersion,
			"annotations":     map[string]string{annoAllocStatusKey: string(rawAllocation)},
		},
	})
	if err != nil {
		return err
	}
	obj := &sandboxv1alpha1.BatchSandbox{}
	obj.Name = sandbox.Name
	obj.Namespace = sandbox.Namespace
	return r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patchData))
}

// parseLegacySandboxAllocation accepts only the historical pods-only JSON
// shape. Explicit or partial newer evidence is never rewritten by migration.
func parseLegacySandboxAllocation(sandbox *sandboxv1alpha1.BatchSandbox) (sandboxAllocation, bool) {
	raw, ok := sandbox.GetAnnotations()[annoAllocStatusKey]
	if !ok {
		return sandboxAllocation{}, false
	}
	var payload map[string]stdjson.RawMessage
	if err := json.Unmarshal([]byte(raw), &payload); err != nil || payload == nil {
		return sandboxAllocation{}, false
	}
	if _, exists := payload["poolRef"]; exists {
		return sandboxAllocation{}, false
	}
	if _, exists := payload["generation"]; exists {
		return sandboxAllocation{}, false
	}
	if len(payload) != 1 {
		return sandboxAllocation{}, false
	}
	rawPods, ok := payload["pods"]
	if !ok {
		return sandboxAllocation{}, false
	}
	var pods []string
	if err := json.Unmarshal(rawPods, &pods); err != nil || !validLegacyAllocationPods(pods) {
		return sandboxAllocation{}, false
	}
	return sandboxAllocation{Pods: pods}, true
}

func validLegacyAllocationPods(pods []string) bool {
	if len(pods) == 0 {
		return false
	}
	return validUniqueDNS1123PodNames(pods)
}

// validLegacyAllocationRelease verifies that an optional release annotation has
// an explicit, non-null pods list whose pod names are valid and unique.
func validLegacyAllocationRelease(annotations map[string]string, key string) ([]string, bool) {
	raw, ok := annotations[key]
	if !ok {
		return nil, true
	}

	var payload map[string]stdjson.RawMessage
	if err := json.Unmarshal([]byte(raw), &payload); err != nil || payload == nil {
		return nil, false
	}
	rawPods, ok := payload["pods"]
	if !ok {
		return nil, false
	}
	var pods []string
	if err := json.Unmarshal(rawPods, &pods); err != nil || pods == nil || !validUniqueDNS1123PodNames(pods) {
		return nil, false
	}
	return pods, true
}

func validUniqueDNS1123PodNames(pods []string) bool {
	seen := make(map[string]struct{}, len(pods))
	for _, podName := range pods {
		if podName == "" || len(validation.IsDNS1123Subdomain(podName)) != 0 {
			return false
		}
		if _, ok := seen[podName]; ok {
			return false
		}
		seen[podName] = struct{}{}
	}
	return true
}

func allocationIntersects(allocationPods, otherPods []string) bool {
	allocationSet := make(map[string]struct{}, len(allocationPods))
	for _, podName := range allocationPods {
		allocationSet[podName] = struct{}{}
	}
	for _, podName := range otherPods {
		if _, ok := allocationSet[podName]; ok {
			return true
		}
	}
	return false
}

func (r *PoolReconciler) calculateRevision(pool *sandboxv1alpha1.Pool) (string, error) {
	template, err := json.Marshal(pool.Spec.Template)
	if err != nil {
		return "", err
	}
	revision := sha256.Sum256(template)
	return hex.EncodeToString(revision[:8]), nil
}

func shouldReconcilePoolUpdate(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	// An informer can deliver a same-name replacement as a single update.
	// Both Pools may still be at generation one.
	return e.ObjectOld.GetUID() != e.ObjectNew.GetUID() ||
		e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
}

// A repair should wake a Pool in retry backoff without requeuing on the
// allocator's own writes. Match the allocator's typed decoding and empty values.
func allocationAnnotationRepaired[T any](before, after string) bool {
	if before == "" || before == after {
		return false
	}
	if stdjson.Unmarshal([]byte(before), new(T)) == nil {
		return false
	}
	return after == "" || stdjson.Unmarshal([]byte(after), new(T)) == nil
}

// shouldReconcilePoolForBatchSandboxUpdate filters updates that affect pool allocation.
func shouldReconcilePoolForBatchSandboxUpdate(e event.UpdateEvent) bool {
	oldObj, okOld := e.ObjectOld.(*sandboxv1alpha1.BatchSandbox)
	newObj, okNew := e.ObjectNew.(*sandboxv1alpha1.BatchSandbox)
	if !okOld || !okNew {
		return false
	}
	if newObj.Spec.PoolRef == "" {
		return false
	}
	before, after := oldObj.Annotations, newObj.Annotations
	if before[annoAllocReleaseKey] != after[annoAllocReleaseKey] ||
		allocationAnnotationRepaired[sandboxAllocation](before[annoAllocStatusKey], after[annoAllocStatusKey]) ||
		allocationAnnotationRepaired[allocationReleased](before[annoAllocReleasedKey], after[annoAllocReleasedKey]) {
		return true
	}
	if oldObj.Spec.PoolRef != newObj.Spec.PoolRef {
		return true
	}
	// A cleared allocation can change the effective Pool without changing spec.
	if oldObj.Annotations[annoAllocStatusKey] != newObj.Annotations[annoAllocStatusKey] &&
		utils.EffectivePoolRef(oldObj) != utils.EffectivePoolRef(newObj) {
		return true
	}
	if !equality.Semantic.DeepEqual(oldObj.Spec.Replicas, newObj.Spec.Replicas) {
		return true
	}
	lifecycleChanged := oldObj.Status.Phase != newObj.Status.Phase ||
		(oldObj.Spec.TaskTemplate == nil) != (newObj.Spec.TaskTemplate == nil) ||
		!equality.Semantic.DeepEqual(oldObj.Spec.Pause, newObj.Spec.Pause)
	if lifecycleChanged && !needsUnavailablePoolCleanup(oldObj, "") && needsUnavailablePoolCleanup(newObj, "") {
		return true
	}
	// Trigger reconcile when sandbox enters terminating state (DeletionTimestamp is set).
	if oldObj.DeletionTimestamp.IsZero() && !newObj.DeletionTimestamp.IsZero() {
		return true
	}
	// Task cleanup completion hands the remaining pods back to this controller.
	return !newObj.DeletionTimestamp.IsZero() &&
		controllerutil.ContainsFinalizer(oldObj, finalizerTaskCleanup) &&
		!controllerutil.ContainsFinalizer(newObj, finalizerTaskCleanup)
}

// SetupWithManager sets up the controller with the Manager.
func (r *PoolReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}

	filterBatchSandbox := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			bsb, ok := e.Object.(*sandboxv1alpha1.BatchSandbox)
			if !ok {
				return false
			}
			return bsb.Spec.PoolRef != ""
		},
		UpdateFunc: shouldReconcilePoolForBatchSandboxUpdate,
		DeleteFunc: func(e event.DeleteEvent) bool {
			bsb, ok := e.Object.(*sandboxv1alpha1.BatchSandbox)
			if !ok {
				return false
			}
			return bsb.Spec.PoolRef != ""
		},
		GenericFunc: func(e event.GenericEvent) bool {
			bsb, ok := e.Object.(*sandboxv1alpha1.BatchSandbox)
			if !ok {
				return false
			}
			return bsb.Spec.PoolRef != ""
		},
	}

	findPoolForBatchSandbox := func(ctx context.Context, obj client.Object) []reconcile.Request {
		log := logf.FromContext(ctx)
		batchSandbox, ok := obj.(*sandboxv1alpha1.BatchSandbox)
		if !ok {
			log.Error(nil, "Invalid object type, expected BatchSandbox")
			return nil
		}
		return []reconcile.Request{
			{
				NamespacedName: types.NamespacedName{
					Namespace: batchSandbox.Namespace,
					Name:      utils.EffectivePoolRef(batchSandbox),
				},
			},
		}
	}

	filterBatchSandboxDetached := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldObj, okOld := e.ObjectOld.(*sandboxv1alpha1.BatchSandbox)
			newObj, okNew := e.ObjectNew.(*sandboxv1alpha1.BatchSandbox)
			if !okOld || !okNew {
				return false
			}
			return oldObj.Spec.PoolRef != "" && newObj.Spec.PoolRef == ""
		},
	}

	enqueueOldPoolForDetachedBatchSandbox := handler.Funcs{
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldObj, ok := e.ObjectOld.(*sandboxv1alpha1.BatchSandbox)
			if !ok || oldObj.Spec.PoolRef == "" {
				return
			}
			q.Add(reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: oldObj.Namespace,
					Name:      utils.EffectivePoolRef(oldObj),
				},
			})
		},
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.Pool{}, builder.WithPredicates(predicate.Funcs{UpdateFunc: shouldReconcilePoolUpdate})).
		Owns(&corev1.Pod{}).
		Watches(
			&sandboxv1alpha1.BatchSandbox{},
			handler.EnqueueRequestsFromMapFunc(findPoolForBatchSandbox),
			builder.WithPredicates(filterBatchSandbox),
		).
		Watches(
			&sandboxv1alpha1.BatchSandbox{},
			enqueueOldPoolForDetachedBatchSandbox,
			builder.WithPredicates(filterBatchSandboxDetached),
		).
		Named("pool").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Complete(r)
}

func (r *PoolReconciler) doAllocate(ctx context.Context, pool *sandboxv1alpha1.Pool, batchSandboxes []*sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod, toAllocate map[string][]string) error {
	// 1. Compute latest allocated pods per sandbox (merge current + newly allocated).
	toSyncMap := r.getLatestAllocated(ctx, pool, batchSandboxes, toAllocate)

	// 2. Concurrently sync each sandbox's Allocated annotation (AddFinalizer is called inside SyncSandboxAllocation).
	syncStart := time.Now()
	err := r.syncSandboxConcurrently(ctx, batchSandboxes, toSyncMap, r.Allocator.SyncSandboxAllocation, "allocated")
	// Skip no-op rounds (nothing to sync) so idle reconciles don't skew the histogram.
	if len(toSyncMap) > 0 {
		recordAllocatorSyncAllocResultDuration(ctx, pool, time.Since(syncStart), err)
	}
	return err
}

// getLatestAllocated computes the latest allocated pods for each sandbox by merging current allocation with new pods to allocate.
func (r *PoolReconciler) getLatestAllocated(ctx context.Context, pool *sandboxv1alpha1.Pool, batchSandboxes []*sandboxv1alpha1.BatchSandbox, toAllocate map[string][]string) map[string][]string {
	log := logf.FromContext(ctx)
	sandboxByName := make(map[string]*sandboxv1alpha1.BatchSandbox, len(batchSandboxes))
	for _, bs := range batchSandboxes {
		sandboxByName[bs.Name] = bs
	}

	toSyncMap := make(map[string][]string, len(toAllocate))
	for sandboxName, allocPods := range toAllocate {
		if len(allocPods) == 0 {
			continue
		}
		sandbox, ok := sandboxByName[sandboxName]
		if !ok {
			log.Error(nil, "Sandbox not found for allocate", "sandbox", sandboxName)
			continue
		}
		currentAllocated, err := r.Allocator.GetSandboxAllocation(ctx, sandbox)
		if err != nil {
			log.Error(err, "Failed to get sandbox allocated", "sandbox", sandboxName)
			continue
		}
		toSyncMap[sandboxName] = append(currentAllocated, allocPods...)
	}
	return toSyncMap
}

// syncSandboxConcurrently syncs allocation or released state for each sandbox concurrently.
// Each sandbox is an independent resource, so concurrent writes are safe.
func (r *PoolReconciler) syncSandboxConcurrently(ctx context.Context, batchSandboxes []*sandboxv1alpha1.BatchSandbox, toSyncMap map[string][]string, syncFn func(context.Context, *sandboxv1alpha1.BatchSandbox, []string) error, label string) error {
	log := logf.FromContext(ctx)

	sandboxByName := make(map[string]*sandboxv1alpha1.BatchSandbox, len(batchSandboxes))
	for _, bs := range batchSandboxes {
		sandboxByName[bs.Name] = bs
	}

	errCh := make(chan error, len(toSyncMap))
	sem := make(chan struct{}, syncSandboxAllocConcurrency)
	var wg sync.WaitGroup
	for sandboxName, pods := range toSyncMap {
		sandbox, ok := sandboxByName[sandboxName]
		if !ok {
			log.Error(nil, "Sandbox not found for sync "+label, "sandbox", sandboxName)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			syncStart := time.Now()
			syncErr := syncFn(ctx, sandbox, pods)
			recordAllocatorSyncSingleAllocResultDuration(ctx, sandbox, time.Since(syncStart), syncErr)
			if syncErr != nil {
				log.Error(syncErr, "Failed to sync sandbox "+label, "sandbox", sandbox.Name)
				errCh <- syncErr
			}
		}()
	}
	wg.Wait()
	close(errCh)
	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return gerrors.Join(errs...)
}

// recycleTask identifies one (sandbox, pod) recycle unit.
type recycleTask struct {
	sandboxName string
	podName     string
}

type recycleOutcome struct {
	succeeded  map[string][]string
	toDelete   []string
	sandboxes  []*sandboxv1alpha1.BatchSandbox
	orphans    map[string]sets.Set[string]
	deferred   bool
	inProgress bool
}

func (r *PoolReconciler) doRecycle(ctx context.Context, pool *sandboxv1alpha1.Pool, pods []*corev1.Pod, toRecycle map[string][]string, completedPods sets.Set[string]) (recycleOutcome, error) {
	var outcome recycleOutcome
	if len(toRecycle) == 0 {
		return outcome, nil
	}
	if r.APIReader == nil {
		return outcome, fmt.Errorf("uncached API reader is not configured")
	}

	eligible := make(map[string][]string, len(toRecycle))
	identities := make(map[recycleTask]string, len(toRecycle))
	var errs []error
	for sandboxName, podNames := range toRecycle {
		key := client.ObjectKey{Namespace: pool.Namespace, Name: sandboxName}
		latestSandbox := &sandboxv1alpha1.BatchSandbox{}
		err := r.APIReader.Get(ctx, key, latestSandbox)
		if errors.IsNotFound(err) {
			eligible[sandboxName] = podNames
			// The sandbox is gone, so its instance identity is unknown. Leave the
			// identity empty so handlers continue any record already stored on the
			// Pod instead of treating the orphan cleanup as a new sandbox.
			for _, podName := range podNames {
				identities[recycleTask{sandboxName: sandboxName, podName: podName}] = ""
			}
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("verify sandbox %s before recycling: %w", key, err))
			continue
		}

		owned, orphans, err := partitionRecyclePodsByOwnership(pool.Name, latestSandbox, podNames)
		if err != nil {
			errs = append(errs, fmt.Errorf("read alloc-status for sandbox %s before recycling: %w", key, err))
			continue
		}

		eligiblePods := make([]string, 0, len(podNames))
		if len(orphans) > 0 {
			if outcome.orphans == nil {
				outcome.orphans = make(map[string]sets.Set[string])
			}
			outcome.orphans[sandboxName] = sets.New(orphans...)
			eligiblePods = append(eligiblePods, orphans...)
			// Orphan pods were left behind by an earlier sandbox of the same name,
			// so the live sandbox's identity does not describe their stored record.
			for _, podName := range orphans {
				identities[recycleTask{sandboxName: sandboxName, podName: podName}] = ""
			}
		}

		var allowed []string
		if len(owned) > 0 {
			allowed, err = podsAllowedForRecycle(latestSandbox, owned)
			if err != nil {
				errs = append(errs, fmt.Errorf("read alloc-release for sandbox %s before recycling: %w", key, err))
			} else {
				outcome.deferred = outcome.deferred || len(allowed) < len(owned)
				eligiblePods = append(eligiblePods, allowed...)
				liveID := recycleRecordID(latestSandbox)
				for _, podName := range allowed {
					identities[recycleTask{sandboxName: sandboxName, podName: podName}] = liveID
				}
			}
		}
		if len(eligiblePods) == 0 {
			continue
		}
		eligible[sandboxName] = eligiblePods
		if len(allowed) > 0 {
			outcome.sandboxes = append(outcome.sandboxes, latestSandbox)
		}
	}
	if len(eligible) == 0 {
		return outcome, gerrors.Join(errs...)
	}

	handler, err := recycle.NewHandler(r.Client, r.RestConfig, pool)
	if err != nil {
		return outcome, gerrors.Join(append(errs, fmt.Errorf("failed to get recycle handler for pool %s: %w", pool.Name, err))...)
	}

	results := r.runRecycleTasks(ctx, pool, pods, eligible, identities, handler, completedPods)
	outcome.succeeded, outcome.toDelete, err = collectRecycleResults(ctx, results)
	outcome.inProgress = hasInProgressRecycle(results)
	return outcome, gerrors.Join(append(errs, err)...)
}

// recycleRecordID returns the identity the sandbox uses to drive pod recycling.
// The BatchSandbox UID distinguishes a recreated sandbox that reuses the name and
// Pod of an earlier sandbox: with only the name, a restart record that already
// completed for the earlier sandbox would mark the recreated sandbox's release as
// recycled without restarting the containers again. Falls back to the name when
// the sandbox has no UID (e.g. an unsaved object) or is already gone.
func recycleRecordID(sandbox *sandboxv1alpha1.BatchSandbox) string {
	if sandbox.UID != "" {
		return string(sandbox.UID)
	}
	return sandbox.Name
}

// partitionRecyclePodsByOwnership splits queued recycle pods between entries
// owned by the live sandbox in this pool and confirmed orphans left behind by
// an earlier sandbox of the same name.
func partitionRecyclePodsByOwnership(poolName string, sandbox *sandboxv1alpha1.BatchSandbox, podNames []string) (owned, orphans []string, err error) {
	if !usesPoolAllocation(sandbox) {
		return nil, podNames, nil
	}
	alloc, err := parseSandboxAllocation(sandbox)
	if err != nil {
		return nil, nil, err
	}
	if alloc.EffectivePoolRef(sandbox.Spec.PoolRef) != poolName {
		return nil, podNames, nil
	}
	allocated := sets.New(alloc.Pods...)
	for _, podName := range podNames {
		if allocated.Has(podName) {
			owned = append(owned, podName)
		} else {
			orphans = append(orphans, podName)
		}
	}
	return owned, orphans, nil
}

func podsAllowedForRecycle(sandbox *sandboxv1alpha1.BatchSandbox, podNames []string) ([]string, error) {
	if !controllerutil.ContainsFinalizer(sandbox, finalizerTaskCleanup) {
		return podNames, nil
	}
	// During deletion the cleanup hooks can still need the task executor, even
	// when alloc-release was written before deletion began.
	if !sandbox.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	release, err := parseSandboxReleased(sandbox)
	if err != nil {
		return nil, err
	}
	explicitRelease := sets.New(release.Pods...)
	var allowed []string
	for _, podName := range podNames {
		if explicitRelease.Has(podName) {
			allowed = append(allowed, podName)
		}
	}
	return allowed, nil
}

type recycleResult struct {
	sandboxName string
	podName     string
	status      *recycle.Status
	err         error
}

// runRecycleTasks executes TryRecycle concurrently for each (sandbox, pod) pair and
// returns one result per task. identities maps each task to the sandbox instance
// recorded by handlers: the live BatchSandbox UID (or its name when it has no UID)
// for pods owned by that sandbox, and empty for orphan pods or a sandbox that is
// already gone, so handlers continue the record already stored on the Pod.
func (r *PoolReconciler) runRecycleTasks(ctx context.Context, pool *sandboxv1alpha1.Pool, pods []*corev1.Pod, toRecycle map[string][]string, identities map[recycleTask]string, handler recycle.Handler, completedPods sets.Set[string]) []recycleResult {
	podByName := make(map[string]*corev1.Pod, len(pods))
	for _, p := range pods {
		podByName[p.Name] = p
	}

	// Flatten the map into an ordered slice so goroutines can write by index.
	var tasks []recycleTask
	for sandboxName, podNames := range toRecycle {
		for _, podName := range podNames {
			tasks = append(tasks, recycleTask{sandboxName: sandboxName, podName: podName})
		}
	}

	// Results are written by index so each goroutine writes to a unique slot without synchronization.
	results := make([]recycleResult, len(tasks))
	sem := make(chan struct{}, recyclePodConcurrency)
	var wg sync.WaitGroup
	for idx, task := range tasks {
		localIdx, localTask := idx, task
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// An uncached lookup already confirmed these Pods absent or foreign.
			// Do not let an older candidate snapshot trigger recycle side effects.
			if completedPods.Has(localTask.podName) {
				results[localIdx] = recycleResult{sandboxName: localTask.sandboxName, podName: localTask.podName, status: &recycle.Status{State: recycle.StateSucceeded}}
				return
			}
			pod := podByName[localTask.podName]
			if pod == nil {
				// Scheduling excludes terminating pods. Confirm absence before
				// treating a missing entry as completed recycling.
				pod = &corev1.Pod{}
				err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: localTask.podName}, pod)
				if errors.IsNotFound(err) {
					pod = nil
				} else if err != nil {
					results[localIdx] = recycleResult{sandboxName: localTask.sandboxName, podName: localTask.podName, err: err}
					return
				} else if !metav1.IsControlledBy(pod, pool) {
					// This Pool has nothing to recycle for a foreign reservation.
					pod = nil
				}
			}
			status, err := handler.TryRecycle(ctx, pool, pod, &recycle.Spec{ID: identities[localTask]})
			results[localIdx] = recycleResult{sandboxName: localTask.sandboxName, podName: localTask.podName, status: status, err: err}
		}()
	}
	wg.Wait()
	return results
}

// collectRecycleResults aggregates per-task results into the succeed map and delete list.
func collectRecycleResults(ctx context.Context, results []recycleResult) (map[string][]string, []string, error) {
	log := logf.FromContext(ctx)
	succeedMap := make(map[string][]string)
	var toDeletePods []string
	var errs []error

	for _, res := range results {
		if res.err != nil {
			log.Error(res.err, "Failed to recycle pod", "pod", res.podName, "sandbox", res.sandboxName)
			errs = append(errs, res.err)
			continue
		}
		if res.status == nil {
			continue
		}
		if res.status.State == recycle.StateSucceeded {
			succeedMap[res.sandboxName] = append(succeedMap[res.sandboxName], res.podName)
		}
		if res.status.NeedDelete {
			toDeletePods = append(toDeletePods, res.podName)
		}
	}
	return succeedMap, toDeletePods, gerrors.Join(errs...)
}

func hasInProgressRecycle(results []recycleResult) bool {
	for _, res := range results {
		if res.err == nil && res.status != nil && res.status.State != recycle.StateSucceeded {
			return true
		}
	}
	return false
}

// doRelease runs the recycle operation for pods to be returned to the pool,
// then persists the released state to each sandbox's annotation.
func (r *PoolReconciler) doRelease(ctx context.Context, pool *sandboxv1alpha1.Pool, batchSandboxes []*sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod, toRelease map[string][]string) ([]string, bool, error) {
	log := logf.FromContext(ctx)

	completedPods := sets.New[string]()
	if len(toRelease) > 0 {
		// Allocation runs before release. A cached release request can refer to a
		// Pod already handed to another sandbox, including a deleted old owner.
		// Check the current reservation before any recycle side effects.
		allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
		if err != nil {
			return nil, false, err
		}
		ownedRelease := make(map[string][]string, len(toRelease))
		for sandboxName, podNames := range toRelease {
			for _, podName := range podNames {
				if owner, reserved := allocation[podName]; reserved {
					if owner != sandboxName {
						continue
					}
				} else {
					// Pool recreation can prune a foreign reservation before its
					// sandbox hands it back. Allow that finalizer cleanup, but
					// never recycle an unreserved Pod belonging to this Pool.
					if r.APIReader == nil {
						return nil, false, fmt.Errorf("uncached API reader is not configured")
					}
					pod := &corev1.Pod{}
					err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: podName}, pod)
					if err != nil && !errors.IsNotFound(err) {
						return nil, false, err
					}
					if err == nil && metav1.IsControlledBy(pod, pool) {
						continue
					}
					completedPods.Insert(podName)
				}
				ownedRelease[sandboxName] = append(ownedRelease[sandboxName], podName)
			}
		}
		toRelease = ownedRelease
	}

	// 1. Recycle pods.
	outcome, err := r.doRecycle(ctx, pool, pods, toRelease, completedPods)
	if err != nil {
		log.Error(err, "Some errors occurred during recycle")
		r.Recorder.Eventf(pool, corev1.EventTypeWarning, eventReasonFailedRecyclePod, "Failed to recycle some pods: %v", err)
	}

	// Emit recycle success events.
	var allRecycled []string
	for _, recycledPods := range outcome.succeeded {
		allRecycled = append(allRecycled, recycledPods...)
	}
	if len(allRecycled) > 0 {
		r.Recorder.Eventf(pool, corev1.EventTypeNormal, eventReasonPodRecycled, "Recycled %d pod(s): %v", len(allRecycled), allRecycled)
	}

	// 2. Compute latest released pods per sandbox (merge current + recycle-succeeded).
	// Also collect orphan pods that have no live sandbox in this pool.
	toSyncMap, orphanPods := r.getLatestReleased(ctx, outcome.sandboxes, outcome.succeeded, outcome.orphans)

	// 3. Concurrently sync each sandbox's Released annotation.
	syncErr := r.syncSandboxConcurrently(ctx, outcome.sandboxes, toSyncMap, r.Allocator.SyncSandboxReleased, "released")
	if syncErr != nil {
		log.Error(syncErr, "Failed to sync released")
	}

	// 4. A terminating sandbox may already have no unreleased allocations
	// (including legacy objects whose alloc-status is empty). No recycle result is
	// produced in that case, so remove only the stale finalizer. Do not call
	// SyncSandboxReleased again: historical released Pods may already belong to a
	// different sandbox in the in-memory allocation store.
	finalizeErr := r.finalizeTerminatingSandboxes(ctx, batchSandboxes)
	if finalizeErr != nil {
		log.Error(finalizeErr, "Failed to finalize terminating sandboxes")
	}

	// 5. Release in-memory allocations for orphan pods directly (no annotation to persist).
	if len(orphanPods) > 0 {
		r.Allocator.ReleasePodsAllocation(ctx, pool.Namespace, pool.Name, orphanPods)
	}

	return outcome.toDelete, outcome.deferred || outcome.inProgress, gerrors.Join(err, syncErr, finalizeErr)
}

// finalizeTerminatingSandboxes removes the Pool finalizer once every allocated
// Pod is already recorded as released. It intentionally does not persist the
// released annotation or mutate the allocation store: released Pods may have
// been reassigned to another sandbox by the time this cleanup runs.
func (r *PoolReconciler) finalizeTerminatingSandboxes(ctx context.Context, batchSandboxes []*sandboxv1alpha1.BatchSandbox) error {
	log := logf.FromContext(ctx)
	var errs []error
	for _, sandbox := range batchSandboxes {
		if sandbox.DeletionTimestamp.IsZero() ||
			!controllerutil.ContainsFinalizer(sandbox, finalizerPoolAllocation) {
			continue
		}

		pending, err := r.pendingPoolPods(ctx, sandbox)
		if err != nil {
			errs = append(errs, fmt.Errorf("get pending allocations for %s: %w", client.ObjectKeyFromObject(sandbox), err))
			continue
		}
		if len(pending) > 0 {
			continue
		}

		if err := utils.UpdateFinalizer(r.Client, sandbox, utils.RemoveFinalizerOpType, finalizerPoolAllocation); err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			err = fmt.Errorf("failed to remove pool allocation finalizer from sandbox %s: %w", sandbox.Name, err)
			log.Error(err, "Cannot finalize terminating sandbox", "sandbox", sandbox.Name)
			errs = append(errs, err)
			continue
		}
		controllerutil.RemoveFinalizer(sandbox, finalizerPoolAllocation)
		log.Info("Finalized terminating sandbox with no pending pool allocations", "sandbox", sandbox.Name)
	}
	return gerrors.Join(errs...)
}

// pendingPoolPods excludes completed recycling. Historical released pods may
// already belong to another sandbox and must not delay this finalizer.
func (r *PoolReconciler) pendingPoolPods(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error) {
	allocated, err := r.Allocator.GetSandboxAllocation(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	released, err := r.Allocator.GetSandboxReleased(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return sets.List(sets.New(allocated...).Difference(sets.New(released...))), nil
}

// getLatestReleased computes the latest released pods for each sandbox by merging current released with recycle-succeeded pods.
// It also returns pods with no live sandbox in this pool for direct release by the caller.
func (r *PoolReconciler) getLatestReleased(ctx context.Context, batchSandboxes []*sandboxv1alpha1.BatchSandbox, succeedMap map[string][]string, orphansBySandbox map[string]sets.Set[string]) (map[string][]string, []string) {
	log := logf.FromContext(ctx)
	sandboxByName := make(map[string]*sandboxv1alpha1.BatchSandbox, len(batchSandboxes))
	for _, bs := range batchSandboxes {
		sandboxByName[bs.Name] = bs
	}

	toSyncMap := make(map[string][]string, len(succeedMap))
	orphanPods := make([]string, 0)
	for sandboxName, succeedPods := range succeedMap {
		if len(succeedPods) == 0 {
			continue
		}
		sandbox, ok := sandboxByName[sandboxName]
		if !ok {
			log.Info("GC: no live sandbox in pool for recycle result, collecting orphan pods", "sandbox", sandboxName, "pods", succeedPods)
			orphanPods = append(orphanPods, succeedPods...)
			continue
		}
		confirmedOrphans := orphansBySandbox[sandboxName]
		ownedSucceeded := make([]string, 0, len(succeedPods))
		for _, podName := range succeedPods {
			if confirmedOrphans.Has(podName) {
				orphanPods = append(orphanPods, podName)
			} else {
				ownedSucceeded = append(ownedSucceeded, podName)
			}
		}
		if len(ownedSucceeded) == 0 {
			continue
		}
		currentReleased, err := r.Allocator.GetSandboxReleased(ctx, sandbox)
		if err != nil {
			log.Error(err, "Failed to get sandbox released", "sandbox", sandboxName)
			continue
		}
		toSyncMap[sandboxName] = append(currentReleased, ownedSucceeded...)
	}
	return toSyncMap, orphanPods
}

func (r *PoolReconciler) computeSchedule(ctx context.Context, spec *allocSpec) (*algorithm.AllocAction, error) {
	scheduleStart := time.Now()
	allocAction, err := r.Allocator.Schedule(ctx, spec)
	recordAllocatorScheduleDuration(ctx, spec.Pool, time.Since(scheduleStart), err)
	if err != nil {
		r.Recorder.Eventf(spec.Pool, corev1.EventTypeWarning, eventReasonAllocationFailed, "Failed to schedule sandboxes: %v", err)
		return nil, err
	}
	return allocAction, nil
}

func (r *PoolReconciler) applySchedule(ctx context.Context, spec *allocSpec, allocAction *algorithm.AllocAction) (*scheduleResult, error) {
	log := logf.FromContext(ctx)
	pool, batchSandboxes, pods := spec.Pool, spec.Sandboxes, spec.Pods
	log.Info("Allocate action", "pool", pool.Name, "toAllocate", allocAction.ToAllocate, "toRelease", allocAction.ToRelease)

	if err := r.doAllocate(ctx, pool, batchSandboxes, pods, allocAction.ToAllocate); err != nil {
		return nil, err
	}

	// Emit allocation events.
	sandboxByName := make(map[string]*sandboxv1alpha1.BatchSandbox, len(batchSandboxes))
	for _, bs := range batchSandboxes {
		sandboxByName[bs.Name] = bs
	}
	for sandboxName, allocPods := range allocAction.ToAllocate {
		if len(allocPods) == 0 {
			continue
		}
		r.Recorder.Eventf(pool, corev1.EventTypeNormal, eventReasonAllocationSucceeded,
			"Allocated %d pod(s) to sandbox %s: %v", len(allocPods), sandboxName, allocPods)
		if sbx, ok := sandboxByName[sandboxName]; ok {
			r.Recorder.Eventf(sbx, corev1.EventTypeNormal, eventReasonScheduled,
				"Successfully assigned %d pod(s) from pool %s: %v", len(allocPods), pool.Name, allocPods)
		}
	}

	toDeletePods, recyclePending, err := r.doRelease(ctx, pool, batchSandboxes, pods, allocAction.ToRelease)
	if err != nil {
		return nil, err
	}

	latestAllocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
	if err != nil {
		return nil, err
	}
	idlePods := make([]string, 0)
	unlisted := sets.KeySet(latestAllocation)
	for _, pod := range pods {
		unlisted.Delete(pod.Name)
		if _, ok := latestAllocation[pod.Name]; !ok {
			idlePods = append(idlePods, pod.Name)
		}
	}
	// A missed delete or recovery from sandbox annotations can leave old
	// reservations under the same Pool name. Confirm ownership before pruning:
	// terminating Pods of this generation can also be absent from the candidates.
	var stale []string
	for name := range unlisted {
		pod := &corev1.Pod{}
		err := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: name}, pod)
		if errors.IsNotFound(err) {
			continue // Preserve the existing handback semantics for missing Pods.
		}
		if err != nil {
			return nil, err
		}
		if !metav1.IsControlledBy(pod, pool) {
			stale = append(stale, name)
			delete(latestAllocation, name)
		}
	}
	if len(stale) > 0 {
		r.Allocator.ReleasePodsAllocation(ctx, pool.Namespace, pool.Name, stale)
	}
	result := &scheduleResult{
		LatestAllocation: latestAllocation,
		IdlePods:         idlePods,
		ToDelete:         toDeletePods,
		SupplyCnt:        allocAction.PodSupplement,
		RecyclePending:   recyclePending,
	}

	log.Info("Schedule result", "pool", pool.Name, "toDeletePods", toDeletePods, "supplyCnt", allocAction.PodSupplement)
	return result, nil
}

func (r *PoolReconciler) updatePool(ctx context.Context, pool *sandboxv1alpha1.Pool, pods []*corev1.Pod, idlePods []string) (*updateResult, error) {
	updateRevision, err := r.calculateRevision(pool)
	if err != nil {
		return nil, err
	}
	strategy := newPoolUpdateStrategy(pool)
	result := strategy.Compute(ctx, updateRevision, pods, idlePods)
	result.UpdateRevision = updateRevision

	if len(result.ToDeletePods) > 0 {
		r.Recorder.Eventf(pool, corev1.EventTypeNormal, eventReasonPodUpdated,
			"Rolling update: deleting %d pod(s) for revision %s: %v", len(result.ToDeletePods), updateRevision, result.ToDeletePods)
	}

	return result, nil
}

type scaleArgs struct {
	updateRevision string
	pods           []*corev1.Pod
	totalPodCnt    int32 // all pods including evicting ones; see scalePool for how PoolMax applies to it
	allocatedCnt   int32
	supplyCnt      int32 // to create
	idlePods       []string
	toDeletePods   []string
}

type scheduleResult struct {
	// LatestAllocation is the most recent pod-to-sandbox allocation map.
	LatestAllocation map[string]string
	// IdlePods contains pods that are not currently allocated to any sandbox.
	IdlePods []string
	// ToDelete contains pods that the recycle handler has decided to delete
	// (e.g. direct deletion or restart failure fallback).
	ToDelete []string
	// SupplyCnt is the number of additional pods the allocator needs but are not yet available.
	SupplyCnt int32
	// RecyclePending indicates that recycling is still deferred (e.g. awaiting
	// task-cleanup) or in progress (e.g. awaiting container restart, retryInterval,
	// or pod deletion) and the Pool must be requeued.
	RecyclePending bool
}

type updateResult struct {
	UpdateRevision string
	IdlePods       []string
	ToDeletePods   []string
	// Supply Pods with update revision
	SupplyUpdateRevision int32
}

func (r *PoolReconciler) scalePool(ctx context.Context, pool *sandboxv1alpha1.Pool, args *scaleArgs) (bool, error) {
	log := logf.FromContext(ctx)
	errs := make([]error, 0)
	pods := args.pods
	if satisfied, unsatisfiedDuration, dirtyPods := poolScaleExpectations.SatisfiedExpectations(controllerutils.GetControllerKey(pool)); !satisfied {
		if unsatisfiedDuration >= expectations.ExpectationTimeout {
			log.Info("Pool scale expectations timed out, clearing stale expectations",
				"unsatisfiedDuration", unsatisfiedDuration, "dirtyPods", dirtyPods)
			poolScaleExpectations.DeleteExpectations(controllerutils.GetControllerKey(pool))
		} else {
			log.Info("Pool scale is not ready, requeue", "unsatisfiedDuration", unsatisfiedDuration, "dirtyPods", dirtyPods)
			return true, nil
		}
	}
	// A pod that already finished - evicted, or run to completion - can never
	// serve a sandbox again. Counting it as schedulable hides capacity the pool
	// owes, and counting it as not ready spends the scale-up budget, so a pool
	// whose buffer died never refills (#2650). Reap the finished idle pods and
	// count only the rest. A finished pod that is still allocated keeps its
	// allocation until the sandbox hands it back, and one the update already
	// retired is replaced through its own supply, so both stay out of this loop.
	idlePods := sets.New(args.idlePods...)
	toDeletePods := args.toDeletePods
	var finishedPods []*corev1.Pod
	schedulablePods := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if isTerminalPhasePod(pod) && idlePods.Has(pod.Name) {
			finishedPods = append(finishedPods, pod)
			continue
		}
		schedulablePods = append(schedulablePods, pod)
	}

	schedulableCnt := int32(len(schedulablePods))
	totalPodCnt := args.totalPodCnt
	allocatedCnt := args.allocatedCnt
	supplyCnt := args.supplyCnt
	bufferCnt := r.countReadyIdlePods(pods, args.idlePods)

	desiredBufferCnt := desiredBufferCount(bufferCnt, pool.Spec.CapacitySpec.BufferMin, pool.Spec.CapacitySpec.BufferMax)

	desiredSchedulableCnt := max(allocatedCnt+supplyCnt+desiredBufferCnt, pool.Spec.CapacitySpec.PoolMin)
	// Enforce PoolMax: limit new pods based on total running pods (including evicting).
	// A finished pod holds no node resources and no slot, so PoolMax counts the
	// pods that can still hold one - PoolMax bounds the non-terminal pods, and the
	// scale-down below deletes every finished pod in this same pass.
	podCntForMax := totalPodCnt - int32(len(finishedPods))
	maxNewPods := max(pool.Spec.CapacitySpec.PoolMax-podCntForMax, 0)

	log.Info("Scale pool decision", "pool", pool.Name,
		"totalPodCnt", totalPodCnt, "schedulableCnt", schedulableCnt,
		"allocatedCnt", allocatedCnt, "bufferCnt", bufferCnt,
		"desiredBufferCnt", desiredBufferCnt, "supplyCnt", supplyCnt,
		"desiredSchedulableCnt", desiredSchedulableCnt, "maxNewPods", maxNewPods,
		"toDeletePods", len(toDeletePods), "idlePods", len(args.idlePods),
		"finishedPods", len(finishedPods))

	if desiredSchedulableCnt > schedulableCnt && maxNewPods > 0 {
		createCnt := min(desiredSchedulableCnt-schedulableCnt, maxNewPods)
		scaleMaxUnavailable := r.getScaleMaxUnavailable(pool, desiredSchedulableCnt)
		notReadyCnt := r.countNotReadyPods(schedulablePods)
		limitedCreateCnt := scaleMaxUnavailable - notReadyCnt
		createCnt = max(0, min(createCnt, limitedCreateCnt))
		if createCnt > 0 {
			log.Info("Scaling up pool with constraint", "pool", pool.Name,
				"createCnt", createCnt, "scaleMaxUnavailable", scaleMaxUnavailable,
				"notReadyCnt", notReadyCnt, "desiredSchedulableCnt", desiredSchedulableCnt, "limitedCreateCnt", limitedCreateCnt)
			if err := r.createPoolPods(ctx, pool, args.updateRevision, createCnt); err != nil {
				log.Error(err, "Failed to create pool pods")
				errs = append(errs, err)
			}
		}
	}

	scaleIn := int32(0)
	if desiredSchedulableCnt < schedulableCnt {
		scaleIn = schedulableCnt - desiredSchedulableCnt
	}
	// Idle pods above a lowered PoolMax are excess too: scale-up only stops
	// creating them. Pods already planned for deletion count toward it.
	planned := int32(len(plannedDeletions(podsByName(pods), toDeletePods)))
	scaleIn = max(scaleIn, schedulableCnt-planned-pool.Spec.CapacitySpec.PoolMax)
	if scaleIn > 0 || len(toDeletePods) > 0 || len(finishedPods) > 0 {
		podsToDelete := r.pickPodsToDelete(pods, args.idlePods, toDeletePods, scaleIn)
		// maxUnavailable throttles available capacity going away, and a finished pod
		// is not available, so finished pods are deleted on top of that budget.
		maxDeleteCnt := r.getScaleMaxUnavailable(pool, desiredSchedulableCnt)
		podsToDelete = withFinishedPods(limitDeleteBudget(podsToDelete, maxDeleteCnt), finishedPods)
		log.Info("Scaling down pool", "pool", pool.Name, "scaleIn", scaleIn, "toDeletePods", len(toDeletePods), "podsToDelete", len(podsToDelete))
		for _, pod := range podsToDelete {
			log.Info("Deleting pool pod", "pool", pool.Name, "pod", pod.Name)
			controllerKey := controllerutils.GetControllerKey(pool)
			poolScaleExpectations.ExpectScale(controllerKey, expectations.Delete, pod.Name)
			if err := r.Delete(ctx, pod); err != nil {
				poolScaleExpectations.ObserveScale(controllerKey, expectations.Delete, pod.Name)
				if errors.IsNotFound(err) {
					continue
				}
				log.Error(err, "Failed to delete pool pod", "pod", pod.Name)
				r.Recorder.Eventf(pool, corev1.EventTypeWarning, eventReasonFailedDelete, "Failed to delete pool pod %s: %v", pod.Name, err)
				errs = append(errs, err)
			} else {
				r.Recorder.Eventf(pool, corev1.EventTypeNormal, eventReasonSuccessfulDelete, "Deleted pool pod %s (scale-down)", pod.Name)
			}
		}
	}
	return false, gerrors.Join(errs...)
}

// refreshCapacityOnScheduleFailure only reports capacity for an already known
// revision. A failed schedule cannot acknowledge a generation or start a rollout.
func (r *PoolReconciler) refreshCapacityOnScheduleFailure(ctx context.Context, spec *allocSpec) error {
	pool := spec.Pool
	if pool.Status.Revision == "" || !pool.DeletionTimestamp.IsZero() {
		return nil
	}
	revision, err := r.calculateRevision(pool)
	if err != nil {
		return err
	}
	if revision != pool.Status.Revision {
		return nil
	}
	allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
	if err != nil {
		return err
	}
	if !consistentPoolAllocation(spec, allocation) {
		return nil
	}
	return r.updatePoolCapacity(ctx, pool, pool.Status, spec.Pods, spec.Pods, allocation)
}

// The store is keyed by Pool name and can return an empty map on a miss.
// Require agreement with outstanding sandbox reservations and current Pod
// ownership. Only completed releases make a Pod available again.
func consistentPoolAllocation(spec *allocSpec, allocation map[string]string) bool {
	// Admission uses PoolMax - Allocated. Leave freeing slots to a successful pass.
	if allocation == nil || len(allocation) < int(spec.Pool.Status.Allocated) {
		return false
	}
	listed := sets.New[string]()
	for _, pod := range spec.Pods {
		if !metav1.IsControlledBy(pod, spec.Pool) {
			return false
		}
		listed.Insert(pod.Name)
	}
	pending := 0
	for _, sandbox := range spec.Sandboxes {
		alloc, err := parseSandboxAllocation(sandbox)
		if err != nil || (alloc.PoolRef != "" && alloc.PoolRef != spec.Pool.Name) {
			return false
		}
		_, present := sandbox.Annotations[annoAllocStatusKey]
		if (present || controllerutil.ContainsFinalizer(sandbox, finalizerPoolAllocation)) && !validLegacyAllocationPods(alloc.Pods) {
			return false
		}
		released, valid := validLegacyAllocationRelease(sandbox.Annotations, annoAllocReleasedKey)
		if !valid {
			return false
		}
		completed := sets.New(released...)
		for _, name := range alloc.Pods {
			if completed.Has(name) {
				continue
			}
			if !listed.Has(name) || allocation[name] != sandbox.Name {
				return false
			}
			pending++
		}
	}
	return pending == len(allocation)
}

func (r *PoolReconciler) updatePoolStatus(ctx context.Context, updateRevision string, pool *sandboxv1alpha1.Pool, pods []*corev1.Pod, schedulePods []*corev1.Pod, podAllocation map[string]string) error {
	status := pool.Status
	status.ObservedGeneration = pool.Generation
	status.Revision = updateRevision
	return r.updatePoolCapacity(ctx, pool, status, pods, schedulePods, podAllocation)
}

func (r *PoolReconciler) updatePoolCapacity(ctx context.Context, pool *sandboxv1alpha1.Pool, status sandboxv1alpha1.PoolStatus, pods, schedulePods []*corev1.Pod, podAllocation map[string]string) error {
	availableCnt := int32(0)
	for _, pod := range schedulePods {
		if _, ok := podAllocation[pod.Name]; ok {
			continue
		}
		if isTerminalPhasePod(pod) || !utils.IsPodReady(pod) {
			continue
		}
		availableCnt++
	}
	updatedCnt := int32(0)
	totalCnt := int32(0)
	listedPods := make(map[string]struct{}, len(pods))
	for _, pod := range pods {
		listedPods[pod.Name] = struct{}{}
		allocated := false
		if _, ok := podAllocation[pod.Name]; ok {
			allocated = true
		}
		// A terminal pod can never serve a sandbox again. An idle one holds no
		// capacity at all, so it must not inflate the reported totals; an
		// allocated one is still owed to its sandbox until handback, so it
		// stays counted and the exported allocated/total utilization pair
		// keeps covering one pod population.
		if isTerminalPhasePod(pod) && !allocated {
			continue
		}
		if pod.Labels[labelPoolRevision] == status.Revision {
			updatedCnt++
		}
		totalCnt++
	}
	// The reconcile loop drops pods with a DeletionTimestamp before they reach
	// this function, but the allocator keeps a terminating pod's reservation
	// until handback, so Status.Allocated still counts it. Account each
	// allocation entry without a listed pod in Total as well: until the
	// reservation is released that unit is real, and this keeps
	// Total >= Allocated so the rebalance scorer's Allocated/Total ratio
	// cannot exceed 1 through the graceful-termination window. A terminating
	// pod is on its way out, so it does not count toward Updated.
	for name := range podAllocation {
		if _, ok := listedPods[name]; !ok {
			totalCnt++
		}
	}
	status.Total = totalCnt
	status.Allocated = int32(len(podAllocation))
	status.Available = availableCnt
	status.Updated = updatedCnt
	if equality.Semantic.DeepEqual(pool.Status, status) {
		return nil
	}
	pool.Status = status
	log := logf.FromContext(ctx)
	log.Info("Update pool status", "ObservedGeneration", pool.Status.ObservedGeneration, "Total", pool.Status.Total,
		"Allocated", pool.Status.Allocated, "Available", pool.Status.Available, "Revision", pool.Status.Revision, "Updated", pool.Status.Updated)
	if err := r.Status().Update(ctx, pool); err != nil {
		return err
	}
	return nil
}

// isTerminalPhasePod reports whether the pod has reached a terminal phase
// (Failed or Succeeded) and can no longer serve a sandbox.
func isTerminalPhasePod(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}

func podsByName(pods []*corev1.Pod) map[string]*corev1.Pod {
	podMap := make(map[string]*corev1.Pod, len(pods))
	for _, pod := range pods {
		podMap[pod.Name] = pod
	}
	return podMap
}

// plannedDeletions returns the pods named in toDeletePodNames that still exist
// and are not already terminating, once each and in order.
func plannedDeletions(podMap map[string]*corev1.Pod, toDeletePodNames []string) []*corev1.Pod {
	selected := make(map[string]struct{})
	var planned []*corev1.Pod
	for _, name := range toDeletePodNames {
		pod, ok := podMap[name]
		if !ok || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if _, exists := selected[name]; exists {
			continue
		}
		planned = append(planned, pod)
		selected[name] = struct{}{}
	}
	return planned
}

func (r *PoolReconciler) pickPodsToDelete(pods []*corev1.Pod, idlePodNames []string, toDeletePodNames []string, scaleIn int32) []*corev1.Pod {
	podMap := podsByName(pods)
	podsToDelete := plannedDeletions(podMap, toDeletePodNames)
	selected := make(map[string]struct{}, len(podsToDelete))
	for _, pod := range podsToDelete {
		selected[pod.Name] = struct{}{}
	}

	var idlePods []*corev1.Pod
	for _, name := range idlePodNames {
		pod, ok := podMap[name]
		// A finished pod is deleted outside this budget, so spending scale-in on
		// it would leave the pass one live deletion short.
		if !ok || !pod.DeletionTimestamp.IsZero() || isTerminalPhasePod(pod) {
			continue
		}
		idlePods = append(idlePods, pod)
	}
	sort.Slice(idlePods, func(i, j int) bool {
		iReady := utils.IsPodReady(idlePods[i])
		jReady := utils.IsPodReady(idlePods[j])
		if iReady != jReady {
			return !iReady
		}
		if idlePods[i].CreationTimestamp.Equal(&idlePods[j].CreationTimestamp) {
			return idlePods[i].Name < idlePods[j].Name
		}
		return idlePods[i].CreationTimestamp.After(idlePods[j].CreationTimestamp.Time)
	})
	for _, pod := range idlePods {
		if scaleIn <= 0 {
			break
		}
		if _, exists := selected[pod.Name]; exists {
			continue
		}
		podsToDelete = append(podsToDelete, pod)
		selected[pod.Name] = struct{}{}
		scaleIn -= 1
	}
	return podsToDelete
}

func desiredBufferCount(readyBufferCnt, bufferMin, bufferMax int32) int32 {
	if readyBufferCnt < bufferMin {
		return bufferMin
	}
	if readyBufferCnt > bufferMax {
		return bufferMax
	}
	return readyBufferCnt
}

func (r *PoolReconciler) countReadyIdlePods(pods []*corev1.Pod, idlePodNames []string) int32 {
	idleNames := make(map[string]struct{}, len(idlePodNames))
	for _, name := range idlePodNames {
		idleNames[name] = struct{}{}
	}

	var count int32
	for _, pod := range pods {
		if _, idle := idleNames[pod.Name]; idle && utils.IsPodReady(pod) {
			count++
		}
	}
	return count
}

// getScaleMaxUnavailable returns the resolved maxUnavailable value.
// If not specified, defaults to 25% of desiredTotal.
// Minimum return value is 1 to ensure scaling progress.
func (r *PoolReconciler) getScaleMaxUnavailable(pool *sandboxv1alpha1.Pool, desiredTotal int32) int32 {
	defaultPercentage := intstr.FromString("25%")

	maxUnavailable := &defaultPercentage
	if pool.Spec.ScaleStrategy != nil && pool.Spec.ScaleStrategy.MaxUnavailable != nil {
		maxUnavailable = pool.Spec.ScaleStrategy.MaxUnavailable
	}

	result, err := intstr.GetScaledValueFromIntOrPercent(maxUnavailable, int(desiredTotal), true)
	if err != nil || result < 1 {
		result = 1
	}
	return int32(result)
}

// limitDeleteBudget drops the delete candidates a throttled pass would skip,
// counting only the pods that still serve traffic: maxUnavailable bounds the
// available capacity going away, and a finished pod holds none.
func limitDeleteBudget(pods []*corev1.Pod, maxCnt int32) []*corev1.Pod {
	kept := make([]*corev1.Pod, 0, len(pods))
	live := int32(0)
	for _, pod := range pods {
		if !isTerminalPhasePod(pod) {
			if live == maxCnt {
				continue
			}
			live++
		}
		kept = append(kept, pod)
	}
	return kept
}

// withFinishedPods appends the finished pods a pass must still reap, skipping
// the ones it already queued and the ones already terminating.
func withFinishedPods(pods []*corev1.Pod, finished []*corev1.Pod) []*corev1.Pod {
	queued := make(map[string]struct{}, len(pods))
	for _, pod := range pods {
		queued[pod.Name] = struct{}{}
	}
	merged := pods
	for _, pod := range finished {
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if _, ok := queued[pod.Name]; ok {
			continue
		}
		queued[pod.Name] = struct{}{}
		merged = append(merged, pod)
	}
	return merged
}

// countNotReadyPods returns the count of pods that are not ready.
// A pod is considered not ready if it doesn't have a Ready condition
// with status True.
func (r *PoolReconciler) countNotReadyPods(pods []*corev1.Pod) int32 {
	var count int32
	for _, pod := range pods {
		if !utils.IsPodReady(pod) {
			count++
		}
	}
	return count
}

const poolUIDLabelPrefix = "uid_"

// An underscore distinguishes UID labels from literal DNS subdomain names.
func poolNameLabelValue(name string, uid types.UID) string {
	if len(name) <= validation.LabelValueMaxLength {
		return name
	}
	return poolUIDLabelPrefix + string(uid)
}

func poolNameForPod(pod *corev1.Pod) string {
	value := pod.Labels[labelPoolName]
	if !strings.HasPrefix(value, poolUIDLabelPrefix) {
		return value
	}
	owner := metav1.GetControllerOfNoCopy(pod)
	poolKind := sandboxv1alpha1.SchemeBuilder.GroupVersion.WithKind("Pool")
	if owner == nil || owner.Kind != poolKind.Kind || owner.APIVersion != poolKind.GroupVersion().String() ||
		owner.Name == "" || owner.UID == "" || value != poolNameLabelValue(owner.Name, owner.UID) {
		return ""
	}
	return owner.Name
}

// createPoolPods increases concurrency only after a successful batch, so an
// admission failure stops subsequent batches without abandoning in-flight creates.
func (r *PoolReconciler) createPoolPods(ctx context.Context, pool *sandboxv1alpha1.Pool, updateRevision string, count int32) error {
	for remaining, batchSize := count, int32(1); remaining > 0; batchSize = min(batchSize*2, maxPoolCreateConcurrency) {
		if err := ctx.Err(); err != nil {
			return err
		}
		batchSize = min(batchSize, remaining)
		if batchSize == 1 {
			if err := r.createPoolPod(ctx, pool, updateRevision); err != nil {
				return err
			}
			remaining--
			continue
		}
		errs := make([]error, batchSize)
		var wg sync.WaitGroup
		for i := range batchSize {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := ctx.Err(); err != nil {
					errs[i] = err
					return
				}
				errs[i] = r.createPoolPod(ctx, pool, updateRevision)
			}()
		}
		wg.Wait()
		if err := gerrors.Join(errs...); err != nil {
			return err
		}
		remaining -= batchSize
	}
	return nil
}

func (r *PoolReconciler) createPoolPod(ctx context.Context, pool *sandboxv1alpha1.Pool, updateRevision string) error {
	log := logf.FromContext(ctx)
	pod, err := utils.GetPodFromTemplate(pool.Spec.Template, pool, metav1.NewControllerRef(pool, sandboxv1alpha1.SchemeBuilder.GroupVersion.WithKind("Pool")))
	if err != nil {
		return err
	}
	pod.Namespace = pool.Namespace
	pod.Name = ""
	pod.Labels[labelPoolName] = poolNameLabelValue(pool.Name, pool.UID)
	pod.Labels[labelPoolRevision] = updateRevision
	if err := ctrl.SetControllerReference(pool, pod, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, pod); err != nil {
		r.Recorder.Eventf(pool, corev1.EventTypeWarning, eventReasonFailedCreate, "Failed to create pool pod: %v", err)
		return err
	}
	poolScaleExpectations.ExpectScale(controllerutils.GetControllerKey(pool), expectations.Create, pod.Name)
	log.Info("Created pool pod", "pool", pool.Name, "pod", pod.Name, "revision", updateRevision)
	r.Recorder.Eventf(pool, corev1.EventTypeNormal, eventReasonSuccessfulCreate, "Created pool pod: %v", pod.Name)
	return nil
}

// handleEviction fetches the current allocation, evicts idle pods marked for eviction,
// and returns the schedulable pods (excluding evicting idle pods) along with any eviction error.
// Eviction errors are non-fatal: they are returned to trigger a requeue but do not block the current reconcile.
func (r *PoolReconciler) handleEviction(ctx context.Context, pool *sandboxv1alpha1.Pool, pods []*corev1.Pod) ([]*corev1.Pod, error) {
	log := logf.FromContext(ctx)

	podAllocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
	if err != nil {
		log.Error(err, "Failed to get pool allocation")
		return nil, err
	}

	handler := eviction.NewEvictionHandler(ctx, r.Client, pool)

	var evictionErrs []error
	filtered := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if !handler.NeedsEviction(pod) {
			filtered = append(filtered, pod)
			continue
		}

		if sandboxName, allocated := podAllocation[pod.Name]; allocated {
			log.V(1).Info("Skipping eviction for allocated pod", "pod", pod.Name, "sandbox", sandboxName)
			filtered = append(filtered, pod)
			continue
		}

		// Idle pod marked for eviction: evict and exclude from scheduling
		log.Info("Evicting idle pool pod", "pool", pool.Name, "pod", pod.Name)
		if err := handler.Evict(ctx, pod); err != nil {
			log.Error(err, "Failed to evict pod", "pod", pod.Name)
			evictionErrs = append(evictionErrs, fmt.Errorf("failed to evict pod %s: %w", pod.Name, err))
		} else {
			r.Recorder.Eventf(pool, corev1.EventTypeNormal, eventReasonPodEvicted, "Evicted idle pod: %s", pod.Name)
		}
	}

	return filtered, gerrors.Join(evictionErrs...)
}
