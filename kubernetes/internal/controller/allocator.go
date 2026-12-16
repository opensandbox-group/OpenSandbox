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
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	algorithm "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
)

type allocationStore interface {
	GetAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool) (*poolAllocation, error)
	SetAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool, allocation *poolAllocation) error
	ClearAllocation(ctx context.Context, ns string, poolName string) error
	ReleaseAllocation(ctx context.Context, ns string, poolName string, pods []string)
	UpdateAllocation(ctx context.Context, ns string, poolName string, sandboxName string, pods []string)
	// ReleaseSandboxAllocation releases all pods allocated to the given sandbox name.
	// This is used when a BatchSandbox is deleted and its allocation needs to be cleaned up.
	ReleaseSandboxAllocation(ctx context.Context, ns string, poolName string, sandboxName string)
	Recover(ctx context.Context, c client.Client) error
}

// poolEntry represents a single pool's allocation data with its own lock for fine-grained concurrency control
type poolEntry struct {
	mu   sync.RWMutex
	data map[string]string // podName -> sandboxName
}

// inMemoryAllocationStore depends on annoAllocationSyncer to get allocation info from BatchSandbox.
type inMemoryAllocationStore struct {
	poolsMu sync.RWMutex
	pools   map[string]*poolEntry
	syncer  *annoAllocationSyncer
}

func newInMemoryAllocationStore() allocationStore {
	return &inMemoryAllocationStore{
		pools:  make(map[string]*poolEntry),
		syncer: &annoAllocationSyncer{},
	}
}

// Recover builds the allocation map from all BatchSandboxes
// This should be called once during controller initialization before reconcile starts
func (store *inMemoryAllocationStore) Recover(ctx context.Context, c client.Client) error {
	log := logf.FromContext(ctx)
	log.Info("Starting allocation recovery from BatchSandboxes")

	batchSandboxList := &sandboxv1alpha1.BatchSandboxList{}
	if err := c.List(ctx, batchSandboxList); err != nil {
		return fmt.Errorf("failed to list batch sandboxes for recovery: %w", err)
	}

	// Build new pools map first without holding the lock
	newPools := make(map[string]*poolEntry)

	for _, sbx := range batchSandboxList.Items {
		poolRef := sbx.Spec.PoolRef
		if poolRef == "" {
			continue
		}
		allocation, err := store.syncer.GetAllocation(ctx, &sbx)
		if err != nil {
			log.Error(err, "Failed to unmarshal sandbox allocation during recovery", "sandbox", sbx.Name)
			return err
		}
		key := store.poolKey(sbx.Namespace, poolRef)
		entry, exists := newPools[key]
		if !exists {
			entry = &poolEntry{
				data: make(map[string]string),
			}
			newPools[key] = entry
		}

		for _, podName := range allocation.Pods {
			entry.data[podName] = sbx.Name
		}
		// Filter pods that have already been released (alloc-released records completed recycle).
		// alloc-release (in-progress) pods must NOT be filtered: the recycle handler is still
		// processing them and they are still "in use" from the pool's perspective.
		allocReleased, err := store.syncer.GetReleased(ctx, &sbx)
		if err != nil {
			log.Error(err, "Failed to unmarshal sandbox released during recovery", "sandbox", sbx.Name)
			return err
		}
		for _, podName := range allocReleased.Pods {
			if entry.data[podName] == sbx.Name {
				delete(entry.data, podName)
			}
		}

		log.Info("Recovered sandbox allocation", "pool", poolRef, "sandbox", sbx.Name, "pods", len(allocation.Pods))
	}

	store.poolsMu.Lock()
	store.pools = newPools
	store.poolsMu.Unlock()

	log.Info("Allocation recovery completed", "totalPools", len(store.pools))
	return nil
}

func (store *inMemoryAllocationStore) ClearAllocation(ctx context.Context, ns string, poolName string) error {
	log := logf.FromContext(ctx)
	store.poolsMu.Lock()
	log.Info("Clearing pool allocation", "namespace", ns, "pool", poolName)
	delete(store.pools, store.poolKey(ns, poolName))
	store.poolsMu.Unlock()
	return nil
}

func (store *inMemoryAllocationStore) GetAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool) (*poolAllocation, error) {
	store.poolsMu.RLock()
	entry, exists := store.pools[store.poolKey(pool.Namespace, pool.Name)]
	store.poolsMu.RUnlock()

	alloc := &poolAllocation{
		PodAllocation: make(map[string]string),
	}

	if !exists {
		return alloc, nil
	}

	entry.mu.RLock()
	defer entry.mu.RUnlock()

	for podName, sandboxName := range entry.data {
		alloc.PodAllocation[podName] = sandboxName
	}

	return alloc, nil
}

func (store *inMemoryAllocationStore) SetAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool, alloc *poolAllocation) error {
	entry := store.getOrCreatePool(pool.Namespace, pool.Name)

	entry.mu.Lock()
	defer entry.mu.Unlock()

	entry.data = make(map[string]string)
	for podName, sandboxName := range alloc.PodAllocation {
		entry.data[podName] = sandboxName
	}

	return nil
}

func (store *inMemoryAllocationStore) ReleaseAllocation(ctx context.Context, ns string, poolName string, pods []string) {
	entry := store.getOrCreatePool(ns, poolName)

	entry.mu.Lock()
	defer entry.mu.Unlock()

	for _, podName := range pods {
		delete(entry.data, podName)
	}
}

func (store *inMemoryAllocationStore) UpdateAllocation(ctx context.Context, ns string, poolName string, sandboxName string, pods []string) {
	entry := store.getOrCreatePool(ns, poolName)

	entry.mu.Lock()
	defer entry.mu.Unlock()

	for podName, sbxName := range entry.data {
		if sbxName == sandboxName {
			delete(entry.data, podName)
		}
	}

	for _, podName := range pods {
		entry.data[podName] = sandboxName
	}
}

// ReleaseSandboxAllocation releases all pods allocated to the given sandbox from the in-memory store.
// This should be called when a BatchSandbox is deleted to ensure the allocation state is cleaned up.
func (store *inMemoryAllocationStore) ReleaseSandboxAllocation(ctx context.Context, ns string, poolName string, sandboxName string) {
	store.poolsMu.RLock()
	entry, exists := store.pools[store.poolKey(ns, poolName)]
	store.poolsMu.RUnlock()

	if !exists {
		return
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()

	for podName, sbxName := range entry.data {
		if sbxName == sandboxName {
			delete(entry.data, podName)
		}
	}
}

// getOrCreatePool returns the pool entry for the given pool name, creating it if necessary.
// This method uses a double-checked locking pattern to ensure thread-safe creation.
func (store *inMemoryAllocationStore) getOrCreatePool(ns string, poolName string) *poolEntry {
	store.poolsMu.RLock()
	entry, exists := store.pools[store.poolKey(ns, poolName)]
	store.poolsMu.RUnlock()

	if exists {
		return entry
	}

	store.poolsMu.Lock()
	defer store.poolsMu.Unlock()

	// Double-check after acquiring write lock
	if entry, exists := store.pools[store.poolKey(ns, poolName)]; exists {
		return entry
	}

	entry = &poolEntry{
		data: make(map[string]string),
	}
	store.pools[store.poolKey(ns, poolName)] = entry
	return entry
}

func (store *inMemoryAllocationStore) poolKey(ns, name string) string {
	return ns + "/" + name
}

type allocationSyncer interface {
	SetAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, allocation *sandboxAllocation) error
	GetAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) (*sandboxAllocation, error)
	GetRelease(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) (*allocationRelease, error)
	SetReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, released *allocationReleased) error
	GetReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) (*allocationReleased, error)
}

type annoAllocationSyncer struct {
	client    client.Client
	apiReader client.Reader
}

func newAnnoAllocationSyncer(c client.Client, apiReader client.Reader) allocationSyncer {
	return &annoAllocationSyncer{client: c, apiReader: apiReader}
}

func (syncer *annoAllocationSyncer) SetAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, allocation *sandboxAllocation) error {
	allocation.PoolRef = sandbox.Spec.PoolRef
	allocation.Generation = sandbox.Generation
	js, err := json.Marshal(allocation)
	if err != nil {
		return err
	}
	anno := sandbox.GetAnnotations()
	if anno == nil {
		anno = make(map[string]string)
	}
	anno[annoAllocStatusKey] = string(js)
	sandbox.SetAnnotations(anno)

	needAddFinalizer := !controllerutil.ContainsFinalizer(sandbox, finalizerPoolAllocation)
	if needAddFinalizer {
		sandbox.SetFinalizers(append(sandbox.GetFinalizers(), finalizerPoolAllocation))
	}

	meta := map[string]any{
		"annotations": map[string]string{
			annoAllocStatusKey: string(js),
		},
	}
	if needAddFinalizer {
		meta["finalizers"] = sandbox.GetFinalizers()
	}
	if allocation.fenceResourceVersion != "" {
		meta["resourceVersion"] = allocation.fenceResourceVersion
	}
	patchData, err := json.Marshal(map[string]any{"metadata": meta})
	if err != nil {
		return err
	}
	obj := &sandboxv1alpha1.BatchSandbox{}
	obj.Name = sandbox.Name
	obj.Namespace = sandbox.Namespace
	persistStart := time.Now()
	patchErr := syncer.client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patchData))
	recordAllocatorPersistAllocStateDuration(ctx, sandbox, time.Since(persistStart), patchErr)
	return patchErr
}

func (syncer *annoAllocationSyncer) GetAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) (*sandboxAllocation, error) {
	allocation := &sandboxAllocation{
		Pods: make([]string, 0),
	}
	anno := sandbox.GetAnnotations()
	if anno == nil {
		return allocation, nil
	}
	if raw := anno[annoAllocStatusKey]; raw != "" {
		err := json.Unmarshal([]byte(raw), allocation)
		if err != nil {
			return nil, err
		}
	}
	return allocation, nil
}

func (syncer *annoAllocationSyncer) GetRelease(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) (*allocationRelease, error) {
	release := &allocationRelease{
		Pods: make([]string, 0),
	}
	anno := sandbox.GetAnnotations()
	if anno == nil {
		return release, nil
	}
	if raw := anno[annoAllocReleaseKey]; raw != "" {
		err := json.Unmarshal([]byte(raw), release)
		if err != nil {
			return nil, err
		}
	}
	return release, nil
}

func (syncer *annoAllocationSyncer) GetReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) (*allocationReleased, error) {
	released := &allocationReleased{
		Pods: make([]string, 0),
	}
	anno := sandbox.GetAnnotations()
	if anno == nil {
		return released, nil
	}
	if raw := anno[annoAllocReleasedKey]; raw != "" {
		err := json.Unmarshal([]byte(raw), released)
		if err != nil {
			return nil, err
		}
	}
	return released, nil
}

func (syncer *annoAllocationSyncer) SetReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, released *allocationReleased) error {
	if syncer.apiReader == nil {
		return fmt.Errorf("uncached API reader is not configured")
	}
	js, err := json.Marshal(released)
	if err != nil {
		return err
	}
	// Finalizers are shared with other cleanup controllers. Recompute from the
	// latest object on every optimistic-lock retry so a stale array cannot
	// restore a finalizer another controller has already removed. Bypass the
	// informer cache so every retry can observe the conflicting API write.
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.BatchSandbox{}
		if err := syncer.apiReader.Get(ctx, client.ObjectKeyFromObject(sandbox), latest); err != nil {
			return client.IgnoreNotFound(err)
		}
		if sandbox.UID != "" && sandbox.UID != latest.UID {
			return nil // The original sandbox has already been deleted.
		}
		base := latest.DeepCopy()
		if latest.Annotations == nil {
			latest.Annotations = make(map[string]string)
		}
		latest.Annotations[annoAllocReleasedKey] = string(js)
		if !latest.DeletionTimestamp.IsZero() {
			allocation, err := syncer.GetAllocation(ctx, latest)
			if err != nil {
				return err
			}
			releasedSet := sets.New(released.Pods...)
			if releasedSet.HasAll(allocation.Pods...) {
				controllerutil.RemoveFinalizer(latest, finalizerPoolAllocation)
			}
		}
		if err := syncer.client.Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return client.IgnoreNotFound(err)
		}
		latest.DeepCopyInto(sandbox)
		return nil
	})
}

type allocSpec struct {
	// Sandboxes contains all BatchSandboxes to be scheduled in this round.
	Sandboxes []*sandboxv1alpha1.BatchSandbox
	Pool      *sandboxv1alpha1.Pool
	// Pods contains all candidate pods owned by the pool.
	Pods []*corev1.Pod
}

type Allocator interface {
	Schedule(ctx context.Context, spec *allocSpec) (*algorithm.AllocAction, error)
	GetPoolAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool) (map[string]string, error)
	ClearPoolAllocation(ctx context.Context, ns string, poolName string) error
	// ReleasePodsAllocation releases the in-memory allocation for the given pods directly,
	// without persisting to an annotation. Used for orphan pods whose sandbox no longer exists.
	ReleasePodsAllocation(ctx context.Context, ns string, poolName string, pods []string)
	SyncSandboxAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, pods []string) error
	// SyncSandboxReplacement puts newPods into the alloc-status slots of lost
	// pods, computed from and fenced on a fresh read of the sandbox, and returns
	// the replacements it persisted.
	SyncSandboxReplacement(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, lost, newPods []string) ([]podReplacement, error)
	SyncSandboxReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, pods []string) error
	GetSandboxAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error)
	GetSandboxReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error)
}

type defaultAllocator struct {
	store       allocationStore
	syncer      allocationSyncer
	client      client.Client
	apiReader   client.Reader
	algorithm   algorithm.Algorithm
	recoverOnce sync.Once
}

// NewDefaultAllocator requires an uncached reader for release/finalizer retries
// and for confirming that an allocated pod is really gone.
func NewDefaultAllocator(c client.Client, apiReader client.Reader) Allocator {
	return &defaultAllocator{
		store:     newInMemoryAllocationStore(),
		syncer:    newAnnoAllocationSyncer(c, apiReader),
		client:    c,
		apiReader: apiReader,
		algorithm: &algorithm.PackedSchedule{},
	}
}

// poolView is the pool-wide state needed to tell a lost allocated pod from one
// that is merely terminating or missing from a stale cache.
type poolView struct {
	namespace string
	// allocation is the in-memory store snapshot (pod -> sandbox).
	allocation map[string]string
	// listed holds the pool pods passed to scheduling; it excludes terminating pods.
	listed sets.Set[string]
}

func (allocator *defaultAllocator) Schedule(ctx context.Context, spec *allocSpec) (*algorithm.AllocAction, error) {
	log := logf.FromContext(ctx)
	log.Info("Schedule started", "pool", spec.Pool.Name, "totalPods", len(spec.Pods), "sandboxes", len(spec.Sandboxes))
	if err := allocator.checkRecovery(ctx); err != nil {
		return nil, err
	}

	// Fetch pool allocation once and reuse it for both stale-sandbox cleanup and available-pod filtering.
	// This avoids a double store read on every reconcile.
	podAllocation, err := allocator.GetPoolAllocation(ctx, spec.Pool)
	if err != nil {
		return nil, err
	}

	// GC + per-sandbox allocation requests: build SandboxRequests for all existing sandboxes and
	// append orphan entries for pods whose sandbox no longer exists (e.g. force-deleted).
	// Orphan entries carry PodSupplement=0 and ToRelease=orphan pods so the normal recycle path
	// handles them without any special-casing outside this function.
	// Terminating sandboxes are handled inside getSandboxRequest: they receive no new supplement and
	// task cleanup hands back pods before they can be recycled.
	listed := make(sets.Set[string], len(spec.Pods))
	for _, pod := range spec.Pods {
		listed.Insert(pod.Name)
	}
	view := &poolView{namespace: spec.Pool.Namespace, allocation: podAllocation, listed: listed}
	allRequest, err := allocator.getAllRequest(ctx, spec.Sandboxes, view)
	if err != nil {
		return nil, err
	}

	// Build available pod list using the already-fetched allocation to avoid an extra store read.
	availablePods, err := allocator.getAvailablePodsFromAlloc(ctx, podAllocation, spec.Pods)
	if err != nil {
		return nil, err
	}

	// Run the allocation algorithm.
	action := allocator.algorithm.Schedule(availablePods, allRequest)
	for _, req := range allRequest {
		if len(req.Lost) == 0 {
			continue
		}
		if action.ToReplace == nil {
			action.ToReplace = make(map[string][]string)
		}
		action.ToReplace[req.SandboxName] = req.Lost
	}

	return action, nil
}

// getAllRequest builds per-sandbox allocation requests for all existing sandboxes and appends
// orphan entries for pods in podAllocation whose sandbox is no longer in the sandboxes list
// (e.g. force-deleted). Orphan entries carry PodSupplement=0 and ToRelease set to the orphan
// pods so the normal recycle path handles them without special-casing in the caller.
func (allocator *defaultAllocator) getAllRequest(ctx context.Context, sandboxes []*sandboxv1alpha1.BatchSandbox, view *poolView) ([]*algorithm.SandboxRequest, error) {
	log := logf.FromContext(ctx)
	existingSandboxes := make(map[string]struct{}, len(sandboxes))
	allRequest := make([]*algorithm.SandboxRequest, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		existingSandboxes[sandbox.Name] = struct{}{}
		request, err := allocator.getSandboxRequest(ctx, sandbox, view)
		if err != nil {
			return nil, err
		}
		allRequest = append(allRequest, request)
	}
	orphanToRelease := make(map[string][]string)
	for podName, sandboxName := range view.allocation {
		if _, exists := existingSandboxes[sandboxName]; !exists {
			orphanToRelease[sandboxName] = append(orphanToRelease[sandboxName], podName)
		}
	}
	for sandboxName, pods := range orphanToRelease {
		log.Info("GC: queuing orphan pods for release", "sandbox", sandboxName, "pods", pods)
		allRequest = append(allRequest, &algorithm.SandboxRequest{
			SandboxName:   sandboxName,
			PodSupplement: 0,
			ToRelease:     pods,
		})
	}
	return allRequest, nil
}

// getSandboxRequest builds the sandbox's allocation request. A nil view skips
// lost-pod detection.
func (allocator *defaultAllocator) getSandboxRequest(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, view *poolView) (*algorithm.SandboxRequest, error) {
	allocated, err := allocator.GetSandboxAllocation(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	released, err := allocator.GetSandboxReleased(ctx, sandbox)
	if err != nil {
		return nil, err
	}

	deleting := !sandbox.DeletionTimestamp.IsZero()
	var release []string
	if deleting && !controllerutil.ContainsFinalizer(sandbox, finalizerTaskCleanup) {
		// No tasks remain: hand back all outstanding allocations.
		release = allocated
	} else {
		// While task cleanup owns the pods, only recycle explicit handoffs.
		// The same annotation carries normal task completion and pause releases.
		release, err = allocator.getSandboxRelease(ctx, sandbox)
		if err != nil {
			return nil, err
		}
	}
	releasedSet := sets.New(released...)
	toRelease := make([]string, 0, len(release))
	for _, pod := range release {
		if !releasedSet.Has(pod) {
			toRelease = append(toRelease, pod)
		}
	}

	var lost []string
	if view != nil && !deleting && needsPoolReplacement(sandbox) {
		handedBack := sets.New(release...).Union(releasedSet)
		lost, err = allocator.findLostPods(ctx, sandbox, allocated, handedBack, view)
		if err != nil {
			return nil, err
		}
	}

	var supplement int32
	if !deleting && sandbox.Spec.Replicas != nil {
		supplement = max(*sandbox.Spec.Replicas-int32(len(allocated)-len(lost)), 0)
	}
	return &algorithm.SandboxRequest{
		SandboxName:   sandbox.Name,
		CurAllocation: allocated,
		CurReleased:   released,
		PodSupplement: supplement,
		ToRelease:     toRelease,
		Lost:          lost,
	}, nil
}

// needsPoolReplacement mirrors when non-pooled mode recreates a missing pod.
// Task sandboxes are excluded because the task scheduler already hands a
// vanished pod back through alloc-release and must not see it re-run. Pausing
// snapshots the original pod, and Completed or terminally failed sandboxes
// must not restart their workload.
func needsPoolReplacement(sandbox *sandboxv1alpha1.BatchSandbox) bool {
	if sandbox.Spec.TaskTemplate != nil {
		return false
	}
	switch sandbox.Status.Phase {
	case sandboxv1alpha1.BatchSandboxPhasePausing,
		sandboxv1alpha1.BatchSandboxPhasePaused,
		sandboxv1alpha1.BatchSandboxPhaseCompleted:
		return false
	}
	return !hasTerminalPodFailureCondition(sandbox.Status.Conditions)
}

// findLostPods returns, in alloc-status order, the allocated pods that were
// deleted without being handed back. Requiring the in-memory store to still
// map a pod to this sandbox keeps a stale cached alloc-status from reporting a
// pod that an earlier round already replaced. Terminating pods are skipped
// because the uncached read still finds them.
func (allocator *defaultAllocator) findLostPods(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, allocated []string, handedBack sets.Set[string], view *poolView) ([]string, error) {
	var lost []string
	for _, podName := range allocated {
		if handedBack.Has(podName) || view.listed.Has(podName) || view.allocation[podName] != sandbox.Name {
			continue
		}
		if allocator.apiReader == nil {
			return nil, fmt.Errorf("uncached API reader is not configured")
		}
		err := allocator.apiReader.Get(ctx, types.NamespacedName{Namespace: view.namespace, Name: podName}, &corev1.Pod{})
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("confirm allocated pod %s of sandbox %s: %w", podName, sandbox.Name, err)
		}
		lost = append(lost, podName)
	}
	if len(lost) > 0 {
		logf.FromContext(ctx).Info("Allocated pods deleted without handback, requesting replacements",
			"sandbox", sandbox.Name, "pods", lost)
	}
	return lost, nil
}

func (allocator *defaultAllocator) GetSandboxAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error) {
	allocation, err := allocator.syncer.GetAllocation(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return allocation.Pods, nil
}

func (allocator *defaultAllocator) getSandboxRelease(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error) {
	release, err := allocator.syncer.GetRelease(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return release.Pods, nil
}

func (allocator *defaultAllocator) GetSandboxReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error) {
	released, err := allocator.syncer.GetReleased(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return released.Pods, nil
}

func (allocator *defaultAllocator) GetPoolAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool) (map[string]string, error) {
	// Eviction and the capacity metrics read the store before the first Schedule.
	if err := allocator.checkRecovery(ctx); err != nil {
		return nil, err
	}
	alloc, err := allocator.store.GetAllocation(ctx, pool)
	if err != nil {
		return nil, err
	}
	if alloc == nil {
		return map[string]string{}, nil
	}
	return alloc.PodAllocation, nil
}

func (allocator *defaultAllocator) ClearPoolAllocation(ctx context.Context, ns string, poolName string) error {
	return allocator.store.ClearAllocation(ctx, ns, poolName)
}

func (allocator *defaultAllocator) ReleasePodsAllocation(ctx context.Context, ns string, poolName string, pods []string) {
	allocator.store.ReleaseAllocation(ctx, ns, poolName, pods)
}

// SyncSandboxAllocation updates the in-memory allocation store and then persists to the sandbox annotation.
// If annotation sync fails, the in-memory store is rolled back to the previous state to maintain consistency.
func (allocator *defaultAllocator) SyncSandboxAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, pods []string) error {
	log := logf.FromContext(ctx)
	log.Info("Syncing sandbox allocation", "sandbox", sandbox.Name, "pods", pods)

	// Snapshot the current in-memory state for rollback on failure.
	oldState, err := allocator.syncer.GetAllocation(ctx, sandbox)
	if err != nil {
		return fmt.Errorf("failed to get current sandbox allocation: %w", err)
	}

	return allocator.persistAllocation(ctx, sandbox, oldState.Pods, &sandboxAllocation{Pods: pods})
}

// persistAllocation updates the in-memory store, then the annotation, and
// rolls the store back to oldPods if the write fails. alloc-status keeps
// handed-back pods as history and they may already belong to another
// sandbox, so, as in Recover, alloc-released pods never enter the store.
func (allocator *defaultAllocator) persistAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, oldPods []string, allocation *sandboxAllocation) error {
	log := logf.FromContext(ctx)
	poolRef := sandbox.Spec.PoolRef
	released, err := allocator.syncer.GetReleased(ctx, sandbox)
	if err != nil {
		return fmt.Errorf("failed to get current sandbox released: %w", err)
	}
	owned := func(pods []string) []string {
		return sets.List(sets.New(pods...).Delete(released.Pods...))
	}

	// Phase 1: update in-memory store optimistically.
	allocator.store.UpdateAllocation(ctx, sandbox.Namespace, poolRef, sandbox.Name, owned(allocation.Pods))

	// Phase 2: persist to sandbox annotation.
	if err := allocator.syncer.SetAllocation(ctx, sandbox, allocation); err != nil {
		// Rollback in-memory store to the previous state.
		log.Error(err, "Rollback sandbox allocation", "sandbox", sandbox.Name, "pods", oldPods)
		allocator.store.UpdateAllocation(ctx, sandbox.Namespace, poolRef, sandbox.Name, owned(oldPods))
		return err
	}
	return nil
}

// SyncSandboxReplacement recomputes the replacement from the latest sandbox:
// the cached copy the scheduling round read may predate an earlier round's
// replacement, and merging onto it would drop that live pod. The write is
// fenced on the fresh read and retried on conflict.
func (allocator *defaultAllocator) SyncSandboxReplacement(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, lost, newPods []string) ([]podReplacement, error) {
	if allocator.apiReader == nil {
		return nil, fmt.Errorf("uncached API reader is not configured")
	}
	var replaced []podReplacement
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.BatchSandbox{}
		if err := allocator.apiReader.Get(ctx, client.ObjectKeyFromObject(sandbox), latest); err != nil {
			return err
		}
		if sandbox.UID != "" && latest.UID != sandbox.UID {
			return fmt.Errorf("sandbox %s was recreated during replacement", sandbox.Name)
		}
		current, err := allocator.syncer.GetAllocation(ctx, latest)
		if err != nil {
			return err
		}
		var pods []string
		pods, replaced = replaceLostPods(current.Pods, lost, newPods)
		return allocator.persistAllocation(ctx, latest, current.Pods,
			&sandboxAllocation{Pods: pods, fenceResourceVersion: latest.ResourceVersion})
	})
	if err != nil {
		return nil, err
	}
	return replaced, nil
}

// replaceLostPods puts new pods into the slots of lost pods that current still
// holds, so pod indexes derived from alloc-status order stay stable. It never
// grows the list: a lost pod missing from current was already replaced, so its
// new pod is spare and stays idle (it never enters the store), and a scale-out
// in the same round is requested again next round.
func replaceLostPods(current, lost, newPods []string) ([]string, []podReplacement) {
	latest := slices.Clone(current)
	lostSet := sets.New(lost...)
	var replaced []podReplacement
	for i, name := range latest {
		if len(newPods) == 0 {
			break
		}
		if lostSet.Has(name) {
			latest[i] = newPods[0]
			replaced = append(replaced, podReplacement{index: i, lost: name, replaced: newPods[0]})
			newPods = newPods[1:]
		}
	}
	return latest, replaced
}

// SyncSandboxReleased persists the released state to the sandbox annotation and then releases from the in-memory store.
// Annotation must succeed before the pods are removed from the in-memory store to prevent pods from being
// re-allocated before the release is durably committed.
func (allocator *defaultAllocator) SyncSandboxReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, pods []string) error {
	log := logf.FromContext(ctx)
	log.Info("Syncing sandbox released", "sandbox", sandbox.Name, "pods", pods)
	poolRef := sandbox.Spec.PoolRef

	// Phase 1: persist to sandbox annotation.
	released := &allocationReleased{Pods: pods}
	if err := allocator.syncer.SetReleased(ctx, sandbox, released); err != nil {
		log.Error(err, "Failed to sync sandbox released", "sandbox", sandbox.Name, "pods", pods)
		return err
	}

	// Phase 2: release from in-memory store only after the annotation is durably committed.
	allocator.store.ReleaseAllocation(ctx, sandbox.Namespace, poolRef, pods)
	return nil
}

// checkRecovery runs the one-time state recovery. If recovery fails the process
// is terminated via os.Exit(1) because the allocator cannot operate with an
// inconsistent in-memory state. The error return is kept for interface compatibility
// but will never actually be returned.
func (allocator *defaultAllocator) checkRecovery(ctx context.Context) error {
	allocator.recoverOnce.Do(func() {
		log := logf.FromContext(ctx)
		if err := allocator.store.Recover(ctx, allocator.client); err != nil {
			log.Error(err, "Fatal: allocator state recovery failed, exiting")
			os.Exit(1)
		}
	})
	return nil
}

func (allocator *defaultAllocator) getAvailablePodsFromAlloc(_ context.Context, podAllocation map[string]string, pods []*corev1.Pod) ([]string, error) {
	availablePods := make([]string, 0)
	for _, pod := range pods {
		if _, ok := podAllocation[pod.Name]; ok {
			continue
		}
		if !utils.IsPodReady(pod) {
			continue
		}
		availablePods = append(availablePods, pod.Name)
	}
	return availablePods, nil
}
