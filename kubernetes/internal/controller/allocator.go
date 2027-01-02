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
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	algorithm "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

type allocationStore interface {
	GetAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool) (*poolAllocation, error)
	SetAllocation(ctx context.Context, pool *sandboxv1alpha1.Pool, allocation *poolAllocation) error
	ClearAllocation(ctx context.Context, ns string, poolName string) error
	ReleaseAllocation(ctx context.Context, ns string, poolName string, sandboxName string, pods []string)
	UpdateAllocation(ctx context.Context, ns string, poolName string, sandboxName string, pods []string)
	// ReleaseSandboxAllocation releases all pods allocated to the given sandbox name.
	// This is used when a BatchSandbox is deleted and its allocation needs to be cleaned up.
	ReleaseSandboxAllocation(ctx context.Context, ns string, poolName string, sandboxName string)
	RecoverPool(ctx context.Context, c client.Client, ns string, poolName string) error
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

// RecoverPool builds the allocation map for one namespace/Pool from its BatchSandboxes.
// The snapshot is published only after every matching sandbox has been decoded, so a
// malformed record keeps that Pool unavailable without disturbing healthy Pools or
// replacing its last complete allocation with an empty one.
func (store *inMemoryAllocationStore) RecoverPool(ctx context.Context, c client.Client, ns, poolName string) error {
	log := logf.FromContext(ctx)

	// Scope the list to the requested namespace/Pool via the manager's poolRef
	// field index so recovering each Pool does not scan every BatchSandbox in
	// the cluster while holding the allocator-wide recovery lock.
	batchSandboxList := &sandboxv1alpha1.BatchSandboxList{}
	if err := c.List(ctx, batchSandboxList,
		client.InNamespace(ns),
		client.MatchingFields{fieldindex.IndexNameForPoolRef: poolName},
	); err != nil {
		return fmt.Errorf("failed to list batch sandboxes for recovery: %w", err)
	}

	// Build the complete snapshot before publishing it to the store.
	data := make(map[string]string)
	for i := range batchSandboxList.Items {
		sbx := &batchSandboxList.Items[i]
		if sbx.Namespace != ns || sbx.Spec.PoolRef != poolName {
			continue
		}
		allocation, err := store.syncer.GetAllocation(ctx, sbx)
		if err != nil {
			return fmt.Errorf("failed to unmarshal sandbox allocation %s/%s during recovery: %w", sbx.Namespace, sbx.Name, err)
		}
		allocReleased, err := store.syncer.GetReleased(ctx, sbx)
		if err != nil {
			return fmt.Errorf("failed to unmarshal sandbox released %s/%s during recovery: %w", sbx.Namespace, sbx.Name, err)
		}
		// Skip completed releases before assigning pods so a previous owner
		// cannot overwrite a recovered reservation. Keep in-progress alloc-release pods reserved.
		releasedSet := sets.New(allocReleased.Pods...)
		for _, podName := range allocation.Pods {
			if !releasedSet.Has(podName) {
				data[podName] = sbx.Name
			}
		}
	}

	entry := store.getOrCreatePool(ns, poolName)
	entry.mu.Lock()
	entry.data = data
	entry.mu.Unlock()

	log.Info("Allocation recovery completed", "pool", store.poolKey(ns, poolName), "pods", len(data))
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

// ReleaseAllocation removes only reservations still owned by sandboxName. An empty
// sandboxName is reserved for pool-level cleanup of orphan or foreign pods.
func (store *inMemoryAllocationStore) ReleaseAllocation(ctx context.Context, ns string, poolName string, sandboxName string, pods []string) {
	entry := store.getOrCreatePool(ns, poolName)

	entry.mu.Lock()
	defer entry.mu.Unlock()

	for _, podName := range pods {
		if sandboxName == "" || entry.data[podName] == sandboxName {
			delete(entry.data, podName)
		}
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
	SyncSandboxReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, pods []string) error
	GetSandboxAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error)
	GetSandboxReleased(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox) ([]string, error)
}

type defaultAllocator struct {
	store          allocationStore
	syncer         allocationSyncer
	client         client.Client
	algorithm      algorithm.Algorithm
	recoveryMu     sync.Mutex
	recoveredPools map[string]bool
}

// NewDefaultAllocator requires an uncached reader for release/finalizer retries.
func NewDefaultAllocator(c client.Client, apiReader client.Reader) Allocator {
	return &defaultAllocator{
		store:          newInMemoryAllocationStore(),
		syncer:         newAnnoAllocationSyncer(c, apiReader),
		client:         c,
		algorithm:      &algorithm.PackedSchedule{},
		recoveredPools: make(map[string]bool),
	}
}

func (allocator *defaultAllocator) Schedule(ctx context.Context, spec *allocSpec) (*algorithm.AllocAction, error) {
	log := logf.FromContext(ctx)
	log.Info("Schedule started", "pool", spec.Pool.Name, "totalPods", len(spec.Pods), "sandboxes", len(spec.Sandboxes))
	if err := allocator.checkRecovery(ctx, spec.Pool); err != nil {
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
	allRequest, err := allocator.getAllRequest(ctx, spec.Sandboxes, podAllocation)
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

	return action, nil
}

// getAllRequest builds per-sandbox allocation requests for all existing sandboxes and appends
// orphan entries for pods in podAllocation whose sandbox is no longer in the sandboxes list
// (e.g. force-deleted). Orphan entries carry PodSupplement=0 and ToRelease set to the orphan
// pods so the normal recycle path handles them without special-casing in the caller.
func (allocator *defaultAllocator) getAllRequest(ctx context.Context, sandboxes []*sandboxv1alpha1.BatchSandbox, podAllocation map[string]string) ([]*algorithm.SandboxRequest, error) {
	log := logf.FromContext(ctx)
	existingSandboxes := make(map[string]struct{}, len(sandboxes))
	allRequest := make([]*algorithm.SandboxRequest, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		existingSandboxes[sandbox.Name] = struct{}{}
		request, err := allocator.getSandboxRequest(ctx, sandbox, podAllocation)
		if err != nil {
			return nil, err
		}
		allRequest = append(allRequest, request)
	}
	orphanToRelease := make(map[string][]string)
	for podName, sandboxName := range podAllocation {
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

func (allocator *defaultAllocator) getSandboxRequest(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, podAllocation map[string]string) (*algorithm.SandboxRequest, error) {
	allocated, err := allocator.GetSandboxAllocation(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	released, err := allocator.GetSandboxReleased(ctx, sandbox)
	if err != nil {
		return nil, err
	}

	request := &algorithm.SandboxRequest{
		SandboxName:   sandbox.Name,
		CurAllocation: allocated,
		CurReleased:   released,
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
	}

	releasedSet := sets.New(released...)
	if err != nil {
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &syntaxErr) && !errors.As(err, &typeErr) {
			return nil, err
		}
		// Skip both allocation and release for this sandbox only if the
		// store still excludes its outstanding Pods from the free list.
		for _, pod := range allocated {
			if !releasedSet.Has(pod) && podAllocation[pod] != sandbox.Name {
				return nil, fmt.Errorf("cannot verify reservation for pod %s of sandbox %s: %w", pod, sandbox.Name, err)
			}
		}
		logf.FromContext(ctx).Error(err, "Skipping sandbox with malformed alloc-release", "sandbox", client.ObjectKeyFromObject(sandbox))
		return request, nil
	}

	request.ToRelease = make([]string, 0, len(release))
	for _, pod := range release {
		if !releasedSet.Has(pod) {
			request.ToRelease = append(request.ToRelease, pod)
		}
	}

	if !deleting && sandbox.Spec.Replicas != nil {
		request.PodSupplement = max(*sandbox.Spec.Replicas-int32(len(allocated)), 0)
	}
	return request, nil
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
	if err := allocator.checkRecovery(ctx, pool); err != nil {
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
	if err := allocator.store.ClearAllocation(ctx, ns, poolName); err != nil {
		return err
	}
	allocator.recoveryMu.Lock()
	delete(allocator.recoveredPools, ns+"/"+poolName)
	allocator.recoveryMu.Unlock()
	return nil
}

func (allocator *defaultAllocator) ReleasePodsAllocation(ctx context.Context, ns string, poolName string, pods []string) {
	allocator.store.ReleaseAllocation(ctx, ns, poolName, "", pods)
}

// SyncSandboxAllocation updates the in-memory allocation store and then persists to the sandbox annotation.
// If annotation sync fails, the in-memory store is rolled back to the previous state to maintain consistency.
func (allocator *defaultAllocator) SyncSandboxAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, pods []string) error {
	log := logf.FromContext(ctx)
	log.Info("Syncing sandbox allocation", "sandbox", sandbox.Name, "pods", pods)
	poolRef := sandbox.Spec.PoolRef

	// Snapshot the current in-memory state for rollback on failure.
	oldState, err := allocator.syncer.GetAllocation(ctx, sandbox)
	if err != nil {
		return fmt.Errorf("failed to get current sandbox allocation: %w", err)
	}

	// Phase 1: update in-memory store optimistically.
	allocator.store.UpdateAllocation(ctx, sandbox.Namespace, poolRef, sandbox.Name, pods)

	// Phase 2: persist to sandbox annotation.
	allocation := &sandboxAllocation{Pods: pods}
	if err := allocator.syncer.SetAllocation(ctx, sandbox, allocation); err != nil {
		// Rollback in-memory store to the previous state.
		log.Error(err, "Rollback sandbox allocation", "sandbox", sandbox.Name, "pods", oldState.Pods)
		allocator.store.UpdateAllocation(ctx, sandbox.Namespace, poolRef, sandbox.Name, oldState.Pods)
		return err
	}
	return nil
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
	allocator.store.ReleaseAllocation(ctx, sandbox.Namespace, poolRef, sandbox.Name, pods)
	return nil
}

// checkRecovery recovers a Pool's allocation state on first use. Recovery is scoped
// per Pool: a malformed record leaves only that Pool unavailable and returns a
// retryable error, while healthy Pools keep operating. The caller's reconcile error
// drives the retry backoff for the affected Pool.
func (allocator *defaultAllocator) checkRecovery(ctx context.Context, pool *sandboxv1alpha1.Pool) error {
	if pool == nil {
		return nil
	}
	key := pool.Namespace + "/" + pool.Name
	allocator.recoveryMu.Lock()
	defer allocator.recoveryMu.Unlock()
	if allocator.recoveredPools == nil {
		allocator.recoveredPools = make(map[string]bool)
	}
	if allocator.recoveredPools[key] {
		return nil
	}
	log := logf.FromContext(ctx)
	if err := allocator.store.RecoverPool(ctx, allocator.client, pool.Namespace, pool.Name); err != nil {
		log.Error(err, "Allocator state recovery failed for pool", "pool", key)
		return fmt.Errorf("recover allocator state for pool %s: %w", key, err)
	}
	allocator.recoveredPools[key] = true
	log.Info("Allocator state recovered", "pool", key)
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
