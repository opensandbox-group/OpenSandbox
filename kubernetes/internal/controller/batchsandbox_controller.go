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
	"encoding/json"
	gerrors "errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	poolassign "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/poolassign"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/strategy"
	taskscheduler "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/scheduler"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	controllerutils "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/controller"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/requeueduration"
)

var (
	batchSandboxScaleExpectations = expectations.NewScaleExpectations()
	durationStore                 = requeueduration.DurationStore{}
)

const (
	batchSandboxFirstPodIndex = 0
	poolAllocationRetryTime   = 5 * time.Second
	poolAutoAssignRef         = "*"
	allocatedPoolPodIndex     = "allocatedPoolPod"
	// Metadata-only Pod label changes must not advance BatchSandbox spec.generation:
	// the pause/resume controller uses that generation to detect new intent.
	annoPodLabelOverrides = "sandbox.opensandbox.io/pod-label-overrides"
)

const poolCapacityExhaustedReason = poolassign.FailureCodeCapacityExhausted

type taskScheduleResult struct {
	Running, Failed, Succeed, Unknown, Pending int32
	LastErrorMessage                           string
}

type BatchSandboxReconciler struct {
	client.Client
	APIReader           client.Reader
	Scheme              *runtime.Scheme
	Recorder            record.EventRecorder
	ProfileStore        *poolassign.ProfileStore
	taskSchedulers      sync.Map
	StatusRVExpectation expectations.ResourceVersionExpectation
	// ResumePullSecret is the K8s Secret name for pulling snapshot images during resume.
	ResumePullSecret string
	// FeatureConfig provides feature configuration loaded from the controller
	// ConfigMap. Nil uses built-in defaults.
	FeatureConfig *FeatureConfig
	// podRecoveryNow overrides the clock used by pod recovery; tests only.
	podRecoveryNow func() time.Time
	// stateOwners maps namespace/name to the UID whose name-keyed in-memory
	// state (scale expectations, pod recovery budget, task scheduler) is held.
	stateOwners sync.Map
}

// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=batchsandboxes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=batchsandboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=batchsandboxes/finalizers,verbs=update

func (r *BatchSandboxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	log := logf.FromContext(ctx)
	start := time.Now()
	var aggErrors []error
	defer func() {
		_ = durationStore.Pop(req.String())
		log.Info("Reconcile finished", "duration", time.Since(start).String(), "requeueAfter", result.RequeueAfter.String(), "error", retErr)
	}()
	batchSbx := &sandboxv1alpha1.BatchSandbox{}
	// Workqueue key serialization makes removal safe after the previous reconcile's state writes.
	if err := r.Get(ctx, client.ObjectKey{
		Namespace: req.Namespace,
		Name:      req.Name,
	}, batchSbx); err != nil {
		if errors.IsNotFound(err) {
			r.forgetBatchSandbox(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	// The informer may report a delete and a same-name recreation as one
	// update, so a replacement can show up without a NotFound in between.
	if owner, seen := r.stateOwners.Load(req.String()); seen && owner != batchSbx.UID {
		r.forgetBatchSandbox(req.NamespacedName)
	}
	r.stateOwners.Store(req.String(), batchSbx.UID)
	r.StatusRVExpectation.DeleteOthers(req.NamespacedName, batchSbx.UID)
	if batchSbx.DeletionTimestamp != nil {
		return r.reconcileDeletion(ctx, batchSbx)
	}
	if expireAt := batchSbx.Spec.ExpireTime; expireAt != nil {
		now := time.Now()
		if expireAt.Time.Before(now) {
			log.Info("batch sandbox expired, delete", "expireAt", expireAt)
			// The cached copy may predate a renewal that is already persisted.
			// Delete only the exact version judged expired so a newer object
			// always gets a fresh decision.
			err := r.Delete(ctx, batchSbx,
				client.Preconditions{UID: &batchSbx.UID, ResourceVersion: &batchSbx.ResourceVersion},
				client.PropagationPolicy(batchSandboxDeletionPolicy(batchSbx)))
			if errors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, client.IgnoreNotFound(err)
		} else {
			durationStore.Push(types.NamespacedName{Namespace: batchSbx.Namespace, Name: batchSbx.Name}.String(), expireAt.Time.Sub(now))
		}
	}

	taskStrategy := strategy.NewTaskSchedulingStrategy(batchSbx)

	poolStrategy := strategy.NewPoolStrategy(batchSbx)

	if profileName := poolStrategy.AssignProfile(); profileName != "" {
		updated, err := r.assignPool(ctx, batchSbx, profileName)
		if err != nil {
			var noEligiblePoolErr *poolassign.NoEligiblePoolError
			if gerrors.As(err, &noEligiblePoolErr) && noEligiblePoolErr.CapacityExhausted() {
				if statusErr := r.setPoolAllocationPending(
					ctx,
					batchSbx,
					true,
					"All otherwise eligible Pools are at capacity",
				); statusErr != nil {
					return ctrl.Result{}, fmt.Errorf("failed to publish pool capacity status: %w", statusErr)
				}
				return ctrl.Result{RequeueAfter: poolAllocationRetryTime}, nil
			}
			if statusErr := r.setPoolAllocationPending(ctx, batchSbx, false, ""); statusErr != nil {
				return ctrl.Result{}, gerrors.Join(
					fmt.Errorf("failed to auto-assign pool: %w", err),
					fmt.Errorf("failed to clear pool capacity status: %w", statusErr),
				)
			}
			return ctrl.Result{}, fmt.Errorf("failed to auto-assign pool: %w", err)
		}
		if updated {
			if err := r.setPoolAllocationPending(ctx, batchSbx, false, ""); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to clear pool capacity status: %w", err)
			}
			return ctrl.Result{}, nil
		}
	}

	if taskStrategy.NeedTaskScheduling() && !controllerutil.ContainsFinalizer(batchSbx, finalizerTaskCleanup) {
		err := utils.UpdateFinalizer(r.Client, batchSbx, utils.AddFinalizerOpType, finalizerTaskCleanup)
		return ctrl.Result{}, err
	}

	// Pause/Resume dispatch: handles pause/resume intent before normal scaling.
	if result, handled, err := r.dispatchPauseResume(ctx, batchSbx); handled {
		return result, err
	}

	// dispatchPauseResume may patch BatchSandbox spec/state (for example resume detaches a pooled
	// sandbox from its pool). Recompute strategies from the latest object before listing pods so
	// normal reconciliation does not keep using a stale pre-dispatch view.
	taskStrategy = strategy.NewTaskSchedulingStrategy(batchSbx)

	pods, err := r.listPods(ctx, poolStrategy, batchSbx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list pods %w", err)
	}
	podIndex, err := calPodIndex(poolStrategy, batchSbx, pods)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cal pod index %w", err)
	}
	slices.SortStableFunc(pods, utils.MultiPodSorter([]func(a, b *corev1.Pod) int{
		utils.WithPodIndexSorter(podIndex),
		utils.PodNameSorter,
	}).Sort)
	// Normal mode owns pod lifecycle except while a sandbox is fully paused. In Paused, the
	// snapshot-backed runtime is quiesced and pods must stay absent until resume rewrites the
	// template images and transitions back through Resuming. Completed sandboxes skip scaling
	// too: a finished workload must not re-run, so a removed pod stays removed until expireTime.
	if !poolStrategy.IsPooledMode() &&
		batchSbx.Status.Phase != sandboxv1alpha1.BatchSandboxPhasePaused &&
		batchSbx.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseCompleted &&
		!hasTerminalPodFailureCondition(batchSbx.Status.Conditions) {
		// Bounded replacement of stuck provisioning pods; scale recreates them.
		r.recoverStuckPods(ctx, batchSbx, pods)
		err := r.scaleBatchSandbox(ctx, batchSbx, batchSbx.Spec.Template, pods)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to scale batch sandbox %w", err)
		}
	}

	runtimeView := buildRuntimeView(batchSbx, pods)
	poolAllocationPending, err := r.applyFixedPoolCapacityCondition(ctx, batchSbx, runtimeView.status)
	if err != nil {
		aggErrors = append(aggErrors, err)
	}
	if poolAllocationPending {
		durationStore.Push(req.String(), poolAllocationRetryTime)
		log.Info("Sandbox is waiting for Pool capacity", "pool", batchSbx.Spec.PoolRef)
	}
	// Ensure PauseObservedGeneration is up-to-date so the status patch ACKs the
	// current generation without requiring a dedicated API call.
	// Skip during Resuming: a newer generation may carry a queued pause request
	// that must remain unacknowledged until resume completes and handlePause runs.
	if batchSbx.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseResuming &&
		runtimeView.status.PauseObservedGeneration < batchSbx.Generation {
		runtimeView.status.PauseObservedGeneration = batchSbx.Generation
	}

	// Completed is terminal like Paused: the runtime is gone, so task scheduling
	// must stop and stale scheduler state must be cleared instead of re-polling
	// (and possibly dispatching new work to an exited executor) until expireTime.
	skipTaskScheduling := batchSbx.Status.Phase == sandboxv1alpha1.BatchSandboxPhasePaused ||
		batchSbx.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseCompleted
	if skipTaskScheduling {
		r.deleteTaskScheduler(ctx, batchSbx)
	}

	if taskStrategy.NeedTaskScheduling() && !skipTaskScheduling {
		ts, err := r.reconcileTasks(ctx, batchSbx, pods)
		if err != nil {
			aggErrors = append(aggErrors, err)
		} else if ts != nil {
			runtimeView.status.TaskRunning = ts.Running
			runtimeView.status.TaskFailed = ts.Failed
			runtimeView.status.TaskSucceed = ts.Succeed
			runtimeView.status.TaskUnknown = ts.Unknown
			runtimeView.status.TaskPending = ts.Pending
			if ts.LastErrorMessage != "" {
				runtimeView.status.TaskLastErrorMessage = ts.LastErrorMessage
			}
		}
	}

	requeue, persistErrors := r.persistRuntimeView(ctx, batchSbx, runtimeView)
	aggErrors = append(aggErrors, persistErrors...)

	requeueAfter := durationStore.Pop(req.String())
	if requeue > 0 && (requeueAfter == 0 || requeue < requeueAfter) {
		requeueAfter = requeue
	}
	return reconcile.Result{RequeueAfter: requeueAfter}, gerrors.Join(aggErrors...)
}

func (r *BatchSandboxReconciler) setPoolAllocationPending(
	ctx context.Context,
	batchSbx *sandboxv1alpha1.BatchSandbox,
	pending bool,
	message string,
) error {
	var updated *sandboxv1alpha1.BatchSandbox
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.BatchSandbox{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(batchSbx), latest); err != nil {
			return err
		}
		newStatus := latest.Status.DeepCopy()
		conditionStatus := sandboxv1alpha1.ConditionFalse
		reason := ""
		if pending {
			conditionStatus = sandboxv1alpha1.ConditionTrue
			reason = poolCapacityExhaustedReason
		}
		setConditionInStatus(
			newStatus,
			sandboxv1alpha1.BatchSandboxConditionPoolAllocationPending,
			conditionStatus,
			reason,
			message,
		)
		if equality.Semantic.DeepEqual(*newStatus, latest.Status) {
			return nil
		}
		latest.Status = *newStatus
		if err := r.Status().Update(ctx, latest); err != nil {
			return err
		}
		updated = latest
		return nil
	})
	if err != nil {
		return err
	}
	if updated != nil {
		r.StatusRVExpectation.Expect(updated)
	}
	return nil
}

func (r *BatchSandboxReconciler) applyFixedPoolCapacityCondition(
	ctx context.Context,
	batchSbx *sandboxv1alpha1.BatchSandbox,
	status *sandboxv1alpha1.BatchSandboxStatus,
) (bool, error) {
	if status.Phase != "" && status.Phase != sandboxv1alpha1.BatchSandboxPhasePending {
		setConditionInStatus(
			status,
			sandboxv1alpha1.BatchSandboxConditionPoolAllocationPending,
			sandboxv1alpha1.ConditionFalse,
			"",
			"",
		)
		return false, nil
	}
	if batchSbx.Spec.PoolRef == "" || batchSbx.Spec.PoolRef == poolAutoAssignRef {
		setConditionInStatus(
			status,
			sandboxv1alpha1.BatchSandboxConditionPoolAllocationPending,
			sandboxv1alpha1.ConditionFalse,
			"",
			"",
		)
		return false, nil
	}

	desired := int32(1)
	if batchSbx.Spec.Replicas != nil {
		desired = *batchSbx.Spec.Replicas
	}
	remaining := desired - status.Allocated
	if remaining <= 0 {
		setConditionInStatus(
			status,
			sandboxv1alpha1.BatchSandboxConditionPoolAllocationPending,
			sandboxv1alpha1.ConditionFalse,
			"",
			"",
		)
		return false, nil
	}

	pool := &sandboxv1alpha1.Pool{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: batchSbx.Namespace, Name: batchSbx.Spec.PoolRef}, pool); err != nil {
		if errors.IsNotFound(err) {
			setConditionInStatus(
				status,
				sandboxv1alpha1.BatchSandboxConditionPoolAllocationPending,
				sandboxv1alpha1.ConditionFalse,
				"",
				"",
			)
			return false, nil
		}
		return false, fmt.Errorf("failed to inspect pool %s/%s capacity: %w", batchSbx.Namespace, batchSbx.Spec.PoolRef, err)
	}

	available := max(pool.Spec.CapacitySpec.PoolMax-pool.Status.Allocated, 0)
	exhausted := available < remaining
	conditionStatus := sandboxv1alpha1.ConditionFalse
	reason := ""
	message := ""
	if exhausted {
		conditionStatus = sandboxv1alpha1.ConditionTrue
		reason = poolCapacityExhaustedReason
		message = fmt.Sprintf(
			"Pool %s has insufficient capacity for %d remaining replica(s): poolMax=%d, allocated=%d",
			pool.Name,
			remaining,
			pool.Spec.CapacitySpec.PoolMax,
			pool.Status.Allocated,
		)
	}
	setConditionInStatus(
		status,
		sandboxv1alpha1.BatchSandboxConditionPoolAllocationPending,
		conditionStatus,
		reason,
		message,
	)
	return exhausted, nil
}

func calPodIndex(poolStrategy strategy.PoolStrategy, batchSbx *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod) (map[string]int, error) {
	podIndex := map[string]int{}
	if poolStrategy.IsPooledMode() {
		// cal index from pool alloc result while using pooling
		alloc, err := parseSandboxAllocation(batchSbx)
		if err != nil {
			return nil, err
		}
		for i := range alloc.Pods {
			podIndex[alloc.Pods[i]] = i
		}
	} else {
		for i := range pods {
			po := pods[i]
			idx, err := parseIndex(po)
			if err != nil {
				return nil, fmt.Errorf("batchsandbox: failed to parse %s/%s index %w", po.Namespace, po.Name, err)
			}
			podIndex[po.Name] = idx
		}
	}
	return podIndex, nil
}

func (r *BatchSandboxReconciler) reconcileTasks(
	ctx context.Context,
	batchSbx *sandboxv1alpha1.BatchSandbox,
	pods []*corev1.Pod,
) (*taskScheduleResult, error) {
	sch, err := r.getTaskScheduler(ctx, batchSbx, pods)
	if err != nil {
		return nil, err
	}
	// Task state has no watch; active sandboxes periodically poll the executor.
	durationStore.Push(client.ObjectKeyFromObject(batchSbx).String(), 3*time.Second)
	return r.scheduleTasks(ctx, sch, batchSbx)
}

func (r *BatchSandboxReconciler) listPods(ctx context.Context, poolStrategy strategy.PoolStrategy, batchSbx *sandboxv1alpha1.BatchSandbox) ([]*corev1.Pod, error) {
	reader := client.Reader(r.Client)
	if batchSbx.DeletionTimestamp != nil {
		if r.APIReader == nil {
			return nil, fmt.Errorf("uncached API reader is not configured")
		}
		reader = r.APIReader
	}
	var ret []*corev1.Pod
	if poolStrategy.IsPooledMode() {
		var (
			allocSet    = make(sets.Set[string])
			releasedSet = make(sets.Set[string])
		)
		alloc, err := parseSandboxAllocation(batchSbx)
		if err != nil {
			return nil, err
		}
		allocSet.Insert(alloc.Pods...)

		released, err := parseSandboxReleased(batchSbx)
		if err != nil {
			return nil, err
		}
		releasedSet.Insert(released.Pods...)

		activePods := allocSet.Difference(releasedSet)
		for name := range activePods {
			pod := &corev1.Pod{}
			// TODO maybe performance is problem
			if err := reader.Get(ctx, types.NamespacedName{Namespace: batchSbx.Namespace, Name: name}, pod); err != nil {
				if errors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			ret = append(ret, pod)
		}
	} else {
		podList := &corev1.PodList{}
		options := &client.ListOptions{
			Namespace:     batchSbx.Namespace,
			FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(batchSbx.UID)}),
		}
		if batchSbx.DeletionTimestamp != nil {
			// API reads cannot use the cache's owner index. Narrow by the label
			// assigned at pod creation, then verify ownership below.
			options.FieldSelector = nil
			options.LabelSelector = labels.SelectorFromSet(labels.Set{labelBatchSandboxNameKey: batchSbx.Name})
		}
		if err := reader.List(ctx, podList, options); err != nil {
			return nil, err
		}
		for i := range podList.Items {
			if slices.Contains(fieldindex.OwnerIndexFunc(&podList.Items[i]), string(batchSbx.UID)) {
				ret = append(ret, &podList.Items[i])
			}
		}
	}
	return ret, nil
}

func (r *BatchSandboxReconciler) getTaskScheduler(ctx context.Context, batchSbx *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod) (taskscheduler.TaskScheduler, error) {
	log := logf.FromContext(ctx)
	var tSch taskscheduler.TaskScheduler
	key := types.NamespacedName{Namespace: batchSbx.Namespace, Name: batchSbx.Name}.String()
	val, ok := r.taskSchedulers.Load(key)
	// The reconciler guarantees that it will not concurrently reconcile the same BatchSandbox.
	if !ok {
		policy := sandboxv1alpha1.TaskResourcePolicyRetain
		if batchSbx.Spec.TaskResourcePolicyWhenCompleted != nil {
			policy = *batchSbx.Spec.TaskResourcePolicyWhenCompleted
		}
		taskStrategy := strategy.NewTaskSchedulingStrategy(batchSbx)
		taskSpecs, err := taskStrategy.GenerateTaskSpecs()
		if err != nil {
			return nil, err
		}
		sc, err := taskscheduler.NewTaskScheduler(key, taskSpecs, pods, policy, log)
		if err != nil {
			return nil, fmt.Errorf("new task scheduler err %w", err)
		}
		log.Info("successfully created task scheduler")
		tSch = sc
		r.taskSchedulers.Store(key, sc)
	} else {
		tSch, ok = (val.(taskscheduler.TaskScheduler))
		if !ok {
			return nil, gerrors.New("invalid scheduler type stored")
		}
		// Update the pods list for this scheduler
		tSch.UpdatePods(pods)
		// Handle scale-out: register task specs for any replicas added since the
		// scheduler was first created. Already-tracked task names are skipped.
		taskStrategy := strategy.NewTaskSchedulingStrategy(batchSbx)
		taskSpecs, err := taskStrategy.GenerateTaskSpecs()
		if err != nil {
			return nil, fmt.Errorf("failed to generate task specs for scale-out: %w", err)
		}
		if err := tSch.AddTasks(taskSpecs); err != nil {
			return nil, fmt.Errorf("failed to add tasks on scale-out: %w", err)
		}
	}
	return tSch, nil
}

// forgetBatchSandbox drops the in-memory state kept for a BatchSandbox that no
// longer exists. Apart from status expectations it is keyed by namespace/name,
// so a later BatchSandbox with the same name would otherwise inherit it.
func (r *BatchSandboxReconciler) forgetBatchSandbox(key types.NamespacedName) {
	r.StatusRVExpectation.DeleteOthers(key, "")
	r.stateOwners.Delete(key.String())
	batchSandboxScaleExpectations.DeleteExpectations(key.String())
	podRecoveryBudgets.delete(key.String())
	r.taskSchedulers.Delete(key.String())
}

func (r *BatchSandboxReconciler) deleteTaskScheduler(ctx context.Context, batchSbx *sandboxv1alpha1.BatchSandbox) {
	key := types.NamespacedName{Namespace: batchSbx.Namespace, Name: batchSbx.Name}.String()
	if _, ok := r.taskSchedulers.LoadAndDelete(key); ok {
		log := logf.FromContext(ctx)
		log.Info("delete task scheduler")
	}
}

func (r *BatchSandboxReconciler) scheduleTasks(ctx context.Context, tSch taskscheduler.TaskScheduler, batchSbx *sandboxv1alpha1.BatchSandbox) (*taskScheduleResult, error) {
	log := logf.FromContext(ctx)
	if err := tSch.Schedule(); err != nil {
		return nil, err
	}
	tasks := tSch.ListTask()
	toReleasedPods := []string{}
	var (
		running, failed, succeed, unknown int32
		pending                           int32
		lastErrorMessage                  string
	)
	for i := range len(tasks) {
		task := tasks[i]
		if task.GetPodName() == "" {
			pending++
		} else {
			state := task.GetState()
			if task.IsResourceReleased() {
				toReleasedPods = append(toReleasedPods, task.GetPodName())
			}
			switch state {
			case taskscheduler.RunningTaskState:
				running++
			case taskscheduler.SucceedTaskState:
				succeed++
			case taskscheduler.FailedTaskState:
				failed++
				// Capture the most recent error message to surface in status.
				if msg := task.GetTerminatedMessage(); msg != "" {
					lastErrorMessage = msg
				}
			case taskscheduler.UnknownTaskState:
				unknown++
			}
		}
	}
	if len(toReleasedPods) > 0 {
		log.Info("try to release Pods", "count", len(toReleasedPods))
		if err := r.releasePods(ctx, batchSbx, toReleasedPods); err != nil {
			return nil, err
		}
		log.Info("successfully released Pods", "count", len(toReleasedPods))
	}
	return &taskScheduleResult{
		Running:          running,
		Failed:           failed,
		Succeed:          succeed,
		Unknown:          unknown,
		Pending:          pending,
		LastErrorMessage: lastErrorMessage,
	}, nil
}

func (r *BatchSandboxReconciler) getTasksCleanupUnfinished(batchSbx *sandboxv1alpha1.BatchSandbox, tSch taskscheduler.TaskScheduler) []taskscheduler.Task {
	var notReleased []taskscheduler.Task
	for _, task := range tSch.ListTask() {
		if !task.IsResourceReleased() {
			notReleased = append(notReleased, task)
		}
	}
	return notReleased
}

// releasePods adds toReleasePods to the release annotation. The patch carries
// batchSbx's resourceVersion and, once it succeeds, batchSbx takes the patched
// metadata, so the status patch later in this reconcile, which is guarded by
// the same resourceVersion, neither conflicts with this write nor overwrites a
// concurrent one.
func (r *BatchSandboxReconciler) releasePods(ctx context.Context, batchSbx *sandboxv1alpha1.BatchSandbox, toReleasePods []string) error {
	released, err := parseSandboxReleased(batchSbx)
	if err != nil {
		return err
	}
	releasedSet := sets.New(released.Pods...)
	newlyReleased := sets.List(sets.New(toReleasePods...).Difference(releasedSet))
	if len(newlyReleased) == 0 {
		return nil
	}
	releasedSet.Insert(newlyReleased...)
	newRelease := allocationRelease{
		Pods: sets.List(releasedSet),
	}
	raw, err := json.Marshal(newRelease)
	if err != nil {
		return fmt.Errorf("Failed to marshal released pod names: %v", err)
	}
	body := utils.DumpJSON(struct {
		MetaData metav1.ObjectMeta `json:"metadata"`
	}{
		MetaData: metav1.ObjectMeta{
			ResourceVersion: batchSbx.ResourceVersion,
			Annotations: map[string]string{
				annoAllocReleaseKey: string(raw),
			},
		},
	})
	b := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: batchSbx.Namespace,
			Name:      batchSbx.Name,
		},
	}
	if err := r.Client.Patch(ctx, b, client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
		r.Recorder.Eventf(batchSbx, corev1.EventTypeWarning, eventReasonFailedRelease, "Failed to release pods: %v", err)
		return err
	}
	batchSbx.ObjectMeta = b.ObjectMeta
	r.Recorder.Eventf(batchSbx, corev1.EventTypeNormal, eventReasonPodReleased, "Released %d pod(s) back to pool: %v", len(newlyReleased), newlyReleased)
	return nil
}

// Normal Mode
// applyPodLabelOverrides overlays runtime-selected metadata labels on newly
// created dedicated Pods. Null entries delete an original template label.
// This is independent of spec.template, so metadata patches cannot replay
// pause/resume intent by advancing the BatchSandbox generation.
func applyPodLabelOverrides(batchSandbox *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod) error {
	raw := batchSandbox.Annotations[annoPodLabelOverrides]
	if raw == "" {
		return nil
	}
	var overrides map[string]*string
	if err := json.Unmarshal([]byte(raw), &overrides); err != nil {
		return fmt.Errorf("invalid Pod label overrides on BatchSandbox %s: %w", batchSandbox.Name, err)
	}
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	for key, value := range overrides {
		if value == nil {
			delete(pod.Labels, key)
		} else {
			pod.Labels[key] = *value
		}
	}
	return nil
}

func (r *BatchSandboxReconciler) scaleBatchSandbox(ctx context.Context, batchSandbox *sandboxv1alpha1.BatchSandbox, podTemplateSpec *corev1.PodTemplateSpec, pods []*corev1.Pod) error {
	log := logf.FromContext(ctx)
	controllerKey := controllerutils.GetControllerKey(batchSandbox)
	indexedPodMap := map[int]*corev1.Pod{}
	listedPodNames := sets.New[string]()
	for i := range pods {
		pod := pods[i]
		batchSandboxScaleExpectations.ObserveScale(controllerKey, expectations.Create, pod.Name)
		idx, err := parseIndex(pod)
		if err != nil {
			return fmt.Errorf("failed to parse idx Pod %s, err %w", pod.Name, err)
		}
		indexedPodMap[idx] = pod
		listedPodNames.Insert(pod.Name)
	}
	// A Pod removed by an earlier scale-down can vanish before any reconcile
	// lists it again, so satisfy pending Delete expectations for Pods missing
	// from the list instead of waiting for the timeout (as the Pool controller
	// observes deleted Pods).
	for name := range batchSandboxScaleExpectations.GetExpectations(controllerKey)[expectations.Delete] {
		if !listedPodNames.Has(name) {
			batchSandboxScaleExpectations.ObserveScale(controllerKey, expectations.Delete, name)
		}
	}
	if satisfied, unsatisfiedDuration, dirtyPods := batchSandboxScaleExpectations.SatisfiedExpectations(controllerKey); !satisfied {
		// A Pod deleted before any reconcile listed it is never observed, and
		// the timed requeue below stops once the timeout has passed, so drop
		// a timed-out expectation instead of blocking every later scale (as
		// the Pool controller does).
		if unsatisfiedDuration >= expectations.ExpectationTimeout {
			log.Info("scale expectations timed out, clearing stale expectations", "unsatisfiedDuration", unsatisfiedDuration, "dirtyPods", dirtyPods)
			batchSandboxScaleExpectations.DeleteExpectations(controllerutils.GetControllerKey(batchSandbox))
		} else {
			log.Info("scale expectation is not satisfied", "unsatisfiedDuration", unsatisfiedDuration, "dirtyPods", dirtyPods)
			durationStore.Push(types.NamespacedName{Namespace: batchSandbox.Namespace, Name: batchSandbox.Name}.String(), expectations.ExpectationTimeout-unsatisfiedDuration)
			return nil
		}
	}
	replicas := int(*batchSandbox.Spec.Replicas)

	// Scale down: indexes >= replicas are no longer wanted. Delete their Pods
	// from the highest index first so callers observe indices disappear in
	// descending order and every remaining index keeps its Pod. The endpoints
	// annotation is recomputed from the surviving Pods on the next reconcile.
	// Tasks bound to removed Pods are released by the scheduler's missing-Pod
	// handling, the same as any other Pod replacement; re-planning task handoff
	// for scaled-down indices is a separate lifecycle decision.
	excessIndexes := make([]int, 0, len(indexedPodMap))
	for idx := range indexedPodMap {
		if idx >= replicas {
			excessIndexes = append(excessIndexes, idx)
		}
	}
	slices.Sort(excessIndexes)
	if len(excessIndexes) > 0 {
		log.Info("try to delete Pods for scale down", "count", len(excessIndexes), "indexes", excessIndexes)
	}
	for i := len(excessIndexes) - 1; i >= 0; i-- {
		idx := excessIndexes[i]
		pod := indexedPodMap[idx]
		if pod.DeletionTimestamp != nil {
			// Already terminating on its own; re-issuing the delete would only race it.
			continue
		}
		batchSandboxScaleExpectations.ExpectScale(controllerKey, expectations.Delete, pod.Name)
		if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil {
			batchSandboxScaleExpectations.ObserveScale(controllerKey, expectations.Delete, pod.Name)
			if errors.IsNotFound(err) {
				continue
			}
			r.Recorder.Eventf(batchSandbox, corev1.EventTypeWarning, eventReasonFailedDelete, "failed to delete pod: %v, pod: %v", err, utils.DumpJSON(pod))
			return err
		}
		log.Info("successfully deleted Pod for scale down", "pod", pod.Name, "index", idx)
		r.Recorder.Eventf(batchSandbox, corev1.EventTypeNormal, eventReasonSuccessfulDelete, "succeed to delete pod %s (scale down)", pod.Name)
	}

	// TODO consider supply Pods if Pods is deleted unexpectedly
	var needCreateIndex []int
	for i := 0; i < replicas; i++ {
		_, ok := indexedPodMap[i]
		if !ok {
			needCreateIndex = append(needCreateIndex, i)
		}
	}
	if len(needCreateIndex) > 0 {
		log.Info("try to create Pods", "count", len(needCreateIndex), "indexes", needCreateIndex)
	}
	for _, idx := range needCreateIndex {
		pod, err := utils.GetPodFromTemplate(podTemplateSpec, batchSandbox, metav1.NewControllerRef(batchSandbox, sandboxv1alpha1.SchemeBuilder.GroupVersion.WithKind("BatchSandbox")))
		if err != nil {
			return err
		}
		// Apply shard patch if available for this index
		if len(batchSandbox.Spec.ShardPatches) > 0 && idx < len(batchSandbox.Spec.ShardPatches) {
			podBytes, err := json.Marshal(pod)
			if err != nil {
				return fmt.Errorf("failed to marshal pod: %w", err)
			}
			patch := batchSandbox.Spec.ShardPatches[idx]
			modifiedPodBytes, err := strategicpatch.StrategicMergePatch(podBytes, patch.Raw, &corev1.Pod{})
			if err != nil {
				return fmt.Errorf("failed to apply shard patch for index %d: %w", idx, err)
			}
			// Decode into a new Pod. Decoding over the template Pod would keep
			// every field the patch removed.
			patchedPod := &corev1.Pod{}
			if err := json.Unmarshal(modifiedPodBytes, patchedPod); err != nil {
				return fmt.Errorf("failed to unmarshal patched pod for index %d: %w", idx, err)
			}
			pod = patchedPod
		}
		if err := applyPodLabelOverrides(batchSandbox, pod); err != nil {
			return err
		}
		if err := ctrl.SetControllerReference(pod, batchSandbox, r.Scheme); err != nil {
			return err
		}
		// A Pod decoded from a shard patch has no label map when the result
		// carries no labels.
		if pod.Labels == nil {
			pod.Labels = make(map[string]string)
		}
		pod.Labels[labelBatchSandboxPodIndexKey] = strconv.Itoa(idx)
		pod.Labels[labelBatchSandboxNameKey] = batchSandbox.Name
		pod.Namespace = batchSandbox.Namespace
		pod.Name = batchSandboxPodName(batchSandbox, idx)
		batchSandboxScaleExpectations.ExpectScale(controllerKey, expectations.Create, pod.Name)
		if err := r.Create(ctx, pod); err != nil {
			batchSandboxScaleExpectations.ObserveScale(controllerKey, expectations.Create, pod.Name)
			r.Recorder.Eventf(batchSandbox, corev1.EventTypeWarning, eventReasonFailedCreate, "failed to create pod: %v, pod: %v", err, utils.DumpJSON(pod))
			return err
		}
		r.Recorder.Eventf(batchSandbox, corev1.EventTypeNormal, eventReasonSuccessfulCreate, "succeed to create pod %s", pod.Name)
	}
	return nil
}

func batchSandboxPodName(bs *sandboxv1alpha1.BatchSandbox, index int) string {
	if bs.Spec.PodNamePrefix == "" {
		return fmt.Sprintf("%s-%d", bs.Name, index)
	}
	sum := sha256.Sum256([]byte(bs.UID))
	return fmt.Sprintf("%s-%x-%d", bs.Spec.PodNamePrefix, sum[:8], index)
}

func parseIndex(pod *corev1.Pod) (int, error) {
	if v := pod.Labels[labelBatchSandboxPodIndexKey]; v != "" {
		return strconv.Atoi(v)
	}
	idx := strings.LastIndex(pod.Name, "-")
	if idx == -1 {
		return -1, gerrors.New("batchsandbox: Invalid pod Name")
	}
	return strconv.Atoi(pod.Name[idx+1:])
}

// assignPool selects a Pool for the BatchSandbox using the assign package and writes
// the result back to spec.poolRef. Returns (true, nil) when the update was applied,
// which triggers a new reconcile with the concrete poolRef.
func (r *BatchSandboxReconciler) assignPool(ctx context.Context, batchSbx *sandboxv1alpha1.BatchSandbox, profileName string) (bool, error) {
	log := logf.FromContext(ctx)

	poolList := &sandboxv1alpha1.PoolList{}
	if err := r.List(ctx, poolList, client.InNamespace(batchSbx.Namespace)); err != nil {
		return false, fmt.Errorf("failed to list pools: %w", err)
	}

	pools := make([]*sandboxv1alpha1.Pool, 0, len(poolList.Items))
	for i := range poolList.Items {
		pools = append(pools, &poolList.Items[i])
	}

	profile := r.ProfileStore.GetProfile(profileName)
	assigner := poolassign.NewDefaultAssigner(profile)

	poolName, err := assigner.AssignPool(ctx, batchSbx, pools)
	if err != nil {
		r.Recorder.Eventf(batchSbx, corev1.EventTypeWarning, eventReasonFailedPoolAssign, "Failed to assign pool: %v", err)
		return false, err
	}

	oldSbx := batchSbx.DeepCopy()
	batchSbx.Spec.PoolRef = poolName
	// The template only feeds the assignment predicates (image, nodeSelector,
	// resources). A pooled sandbox runs on Pool pods, and PoolReconciler only
	// allocates sandboxes without a template, so drop it once a Pool is chosen.
	batchSbx.Spec.Template = nil
	patch := client.MergeFrom(oldSbx)
	if err := r.Patch(ctx, batchSbx, patch); err != nil {
		return false, fmt.Errorf("failed to patch poolRef: %w", err)
	}

	log.Info("auto-assigned pool", "pool", poolName)
	r.Recorder.Eventf(batchSbx, corev1.EventTypeNormal, eventReasonPoolAssigned, "Assigned to pool %s", poolName)
	return true, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *BatchSandboxReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	r.APIReader = mgr.GetAPIReader()
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &sandboxv1alpha1.BatchSandbox{}, allocatedPoolPodIndex, allocatedPoolPodKeys); err != nil {
		return fmt.Errorf("index BatchSandboxes by allocated pool Pod: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.BatchSandbox{}).
		Named("batchsandbox").
		Owns(&corev1.Pod{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.findBatchSandboxesForPooledPod)).
		Owns(&sandboxv1alpha1.SandboxSnapshot{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Complete(r)
}

func allocatedPoolPodKeys(obj client.Object) []string {
	batchSandbox := obj.(*sandboxv1alpha1.BatchSandbox)
	if batchSandbox.Spec.PoolRef == "" {
		return nil
	}
	allocation, err := parseSandboxAllocation(batchSandbox)
	if err != nil {
		// Reconcile reports parse errors outside the cache write lock.
		return nil
	}
	keys := make([]string, 0, len(allocation.Pods))
	for _, podName := range allocation.Pods {
		keys = append(keys, allocatedPoolPodKey(batchSandbox.Spec.PoolRef, podName))
	}
	return keys
}

func allocatedPoolPodKey(poolName, podName string) string {
	return poolName + "/" + podName
}

func (r *BatchSandboxReconciler) findBatchSandboxesForPooledPod(ctx context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	poolName := poolNameForPod(pod)
	if poolName == "" {
		return nil
	}

	batchSandboxes := &sandboxv1alpha1.BatchSandboxList{}
	if err := r.List(ctx, batchSandboxes, client.InNamespace(pod.Namespace), client.MatchingFields{
		allocatedPoolPodIndex: allocatedPoolPodKey(poolName, pod.Name),
	}); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to find BatchSandbox for pooled Pod", "pod", pod.Name)
		return nil
	}

	requests := make([]reconcile.Request, 0, 1)
	for i := range batchSandboxes.Items {
		batchSandbox := &batchSandboxes.Items[i]
		// A release request stops event routing before the pool completes recycling.
		released, err := parseSandboxReleased(batchSandbox)
		if err != nil {
			logf.FromContext(ctx).Error(err, "Failed to parse BatchSandbox release", "batchSandbox", batchSandbox.Name)
			continue
		}
		if slices.Contains(released.Pods, pod.Name) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: batchSandbox.Namespace,
			Name:      batchSandbox.Name,
		}})
	}
	return requests
}
