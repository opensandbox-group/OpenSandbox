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

package scheduler

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

var _ Task = &taskNode{}

var (
	timeNow = func() time.Time {
		return time.Now()
	}
)

type taskSpec struct {
	Process         *api.Process
	PodTemplateSpec *corev1.PodTemplateSpec
}

type taskNode struct {
	metav1.ObjectMeta
	Spec taskSpec

	// status
	Status  *api.Task
	IP      string
	PodName string
	PodUID  types.UID

	// collect from endpoints
	tState              TaskState
	tStateLastTransTime *time.Time

	// inner sch state
	sStateLastTransTime *time.Time
	sState              string

	// rebind mode: how often the task lost its Pod, and when it started
	// waiting for a replacement that has not yet accepted the task.
	replacementAttempts int
	replacementSince    *time.Time
}

func (t *taskNode) GetPodName() string {
	return t.PodName
}

func (t *taskNode) GetState() TaskState {
	return t.tState
}

func (t *taskNode) IsResourceReleased() bool {
	return t.sState == stateReleased
}

func (t *taskNode) IsAwaitingPod() bool {
	return t.IP == "" && t.PodName != "" && !t.IsResourceReleased()
}

// GetTerminatedMessage returns the failure message from the task status, including
// lifecycle hook stderr output. It is used by the controller to populate
// BatchSandboxStatus.TaskLastErrorMessage.
func (t *taskNode) GetTerminatedMessage() string {
	if t.Status == nil {
		return ""
	}
	if t.Status.ProcessStatus != nil && t.Status.ProcessStatus.Terminated != nil {
		return t.Status.ProcessStatus.Terminated.Message
	}
	return ""
}

func (t *taskNode) isTaskCompleted() bool {
	return t.tState == SucceedTaskState || t.tState == FailedTaskState
}

func (t *taskNode) isTaskDeleted() bool {
	return t.Status == nil
}

func (t *taskNode) transSchState(to string, log logr.Logger) {
	if t.sState == to {
		return
	}
	from := t.sState
	t.sState = to
	var lat time.Duration
	now := timeNow()
	if t.sStateLastTransTime != nil {
		lat = now.Sub(*t.sStateLastTransTime)
	}
	t.sStateLastTransTime = ptr.To[time.Time](now)
	log.Info("task node trans sch state", "name", t.Name, "namespace", t.Namespace, "from", from, "to", to, "latencyMs", lat.Milliseconds())
}

func (t *taskNode) transTaskState(to TaskState, log logr.Logger) {
	if t.tState == to {
		return
	}
	from := t.tState
	t.tState = to
	var lat time.Duration
	now := timeNow()
	if t.tStateLastTransTime != nil {
		lat = now.Sub(*t.tStateLastTransTime)
	}
	t.tStateLastTransTime = ptr.To[time.Time](now)
	log.Info("task node trans task state", "name", t.Name, "namespace", t.Namespace, "from", from, "to", to, "latencyMs", lat.Milliseconds())
}

const (
	// FSM: TaskNode Sch State Machine
	/*
	   $start --> pending

	   pending -- "when task is assigned to Pod" --> assigned
	   pending -- "when BatchSandbox's deletion timestamp != 0" --> released

	   assigned -- "when BatchSandbox's deletion timestamp != 0" --> releasing
	   assigned -- "when task state is SUCCEED && policy is allowed" --> releasing
	   assigned -- "when task state is FAILED && policy is allowed" --> releasing
	   assigned -- "set Task"

	   releasing -- "when endpoint returns nil task or the assigned pod is gone (e.g., force-deleted), endpoint is nil(unassigned)" --> released

	   released --> $end
	*/
	stateReleasing = "releasing"
	stateReleased  = "released"
	stateUnknown   = "unknown"
)

type taskClient interface {
	Set(ctx context.Context, task *api.Task) (*api.Task, error)
	Get(ctx context.Context) (*api.Task, error)
}

const (
	defaultTimeout                  time.Duration = 3 * time.Second
	defaultUnboundedPreStartTimeout time.Duration = 30 * time.Minute
	defaultTaskPort                               = "5758"
	defaultSchConcurrency           int           = 10
)

func newTaskClient(ip string) taskClient {
	return api.NewClient(fmtEndpoint(ip))
}

func fmtEndpoint(podIP string) string {
	return fmt.Sprintf("http://%s:%s", podIP, defaultTaskPort)
}

type defaultTaskScheduler struct {
	freePods []*corev1.Pod
	allPods  []*corev1.Pod

	taskNodes           []*taskNode
	taskNodeByNameIndex map[string]*taskNode

	maxConcurrency int

	taskStatusCollector       taskStatusCollector
	taskClientCreator         taskClientCreator
	resPolicyWhenTaskComplete sandboxv1alpha1.TaskResourcePolicy
	replacement               *PodReplacement
	name                      string
	logger                    logr.Logger
}

func newTaskScheduler(name string, tasks []*api.Task, pods []*corev1.Pod, resPolicyWhenTaskComplete sandboxv1alpha1.TaskResourcePolicy, replacement *PodReplacement, logger logr.Logger) (*defaultTaskScheduler, error) {
	sch := &defaultTaskScheduler{
		allPods:                   pods,
		maxConcurrency:            defaultSchConcurrency,
		taskClientCreator:         newTaskClient,
		taskStatusCollector:       newTaskStatusCollector(newTaskClient, logger),
		resPolicyWhenTaskComplete: resPolicyWhenTaskComplete,
		replacement:               replacement,
		name:                      name,
		logger:                    logger,
	}
	taskNodes, err := initTaskNodes(tasks)
	if err != nil {
		return nil, fmt.Errorf("scheduler: failed to init task node err %w", err)
	}
	sch.taskNodes = taskNodes
	sch.taskNodeByNameIndex = indexByName(taskNodes)
	logger.Info("successfully init task nodes", "scheduler", name, "size", len(taskNodes))
	// TODO: Optimization – skip recovery for a brand-new scheduler.
	// Recovery is unnecessary in this case and incurs significant overhead.
	if err := sch.recover(); err != nil {
		return nil, fmt.Errorf("scheduler: failed to recover, err %w", err)
	}
	logger.Info("successfully recover", "scheduler", name)
	return sch, nil
}

func indexByName(taskNodes []*taskNode) map[string]*taskNode {
	ret := make(map[string]*taskNode, len(taskNodes))
	for i := range taskNodes {
		ret[taskNodes[i].Name] = taskNodes[i]
	}
	return ret
}

func (sch *defaultTaskScheduler) Schedule() error {
	sch.refreshFreePods()
	sch.collectTaskStatus(sch.taskNodes)
	sch.awaitMissingPinnedPods()
	sch.expireReplacements()
	return sch.scheduleTaskNodes()
}

func (sch *defaultTaskScheduler) UpdatePods(pods []*corev1.Pod) {
	sch.allPods = pods
}

func (sch *defaultTaskScheduler) SetPodReplacement(cfg *PodReplacement) {
	sch.replacement = cfg
}

// AddTasks registers task specs that are not yet tracked by the scheduler.
// Tasks whose names are already tracked are silently skipped, making this
// safe to call with the full task list during a scale-out reconciliation.
func (sch *defaultTaskScheduler) AddTasks(tasks []*api.Task) error {
	newNodes, err := initTaskNodes(tasks)
	if err != nil {
		return err
	}
	for _, node := range newNodes {
		if _, exists := sch.taskNodeByNameIndex[node.Name]; !exists {
			sch.taskNodes = append(sch.taskNodes, node)
			sch.taskNodeByNameIndex[node.Name] = node
		}
	}
	return nil
}

func (sch *defaultTaskScheduler) ListTask() []Task {
	ret := make([]Task, len(sch.taskNodes), len(sch.taskNodes))
	for i := range sch.taskNodes {
		ret[i] = sch.taskNodes[i]
	}
	return ret
}

func (sch *defaultTaskScheduler) StopTask() []Task {
	deletedTask := make([]Task, len(sch.taskNodes), len(sch.taskNodes))
	for i := range sch.taskNodes {
		if sch.taskNodes[i].DeletionTimestamp != nil {
			continue
		}
		sch.taskNodes[i].DeletionTimestamp = &metav1.Time{Time: timeNow()}
		deletedTask[i] = sch.taskNodes[i]
	}
	return deletedTask
}

func initTaskNodes(tasks []*api.Task) ([]*taskNode, error) {
	size := len(tasks)
	taskNodes := make([]*taskNode, size)
	for idx := 0; idx < size; idx++ {
		task := tasks[idx]
		tNode := &taskNode{
			ObjectMeta: metav1.ObjectMeta{
				Name: task.Name,
			},
			Spec: taskSpec{
				Process:         task.Process,
				PodTemplateSpec: task.PodTemplateSpec,
			},
		}
		taskNodes[idx] = tNode
	}
	return taskNodes, nil
}

// collectTaskStatus from Pod via endpoint
func (sch *defaultTaskScheduler) collectTaskStatus(taskNodes []*taskNode) {
	ips := []string{}
	for _, tNode := range taskNodes {
		// unassigned no need to collect task status
		if tNode.IP == "" || tNode.IsResourceReleased() {
			continue
		}
		if !sch.hasValidPodBinding(tNode) {
			sch.handleInvalidBinding(tNode)
			continue
		}
		ips = append(ips, tNode.IP)
	}
	if len(ips) == 0 {
		return
	}
	// Failed queries are logged by the collector and left out of the result.
	tasks, _ := sch.taskStatusCollector.Collect(context.Background(), ips)
	for _, tNode := range taskNodes {
		if tNode.IP == "" || tNode.IsResourceReleased() {
			continue
		}
		task, ok := tasks[tNode.IP]
		if !ok {
			// The bound pod still exists; a failed query does not prove the
			// task has stopped, so retain its last known status.
			continue
		}
		tNode.Status = task
		if task != nil {
			tNode.transTaskState(parseTaskState(task), sch.logger)
		}
	}
}

// A terminating Pod can still report its IP after its network has been torn down.
func hasTaskEndpoint(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.PodIP != ""
}

// hasValidPodBinding reports whether the pod the task node is bound to still
// exists with the same UID and IP. Name and IP alone can both be reused by a
// replacement pod, and a terminating Pod can no longer safely serve requests.
func (sch *defaultTaskScheduler) hasValidPodBinding(tNode *taskNode) bool {
	for _, pod := range sch.allPods {
		if pod.Name == tNode.PodName && pod.UID == tNode.PodUID && pod.Status.PodIP == tNode.IP && hasTaskEndpoint(pod) {
			return true
		}
	}
	return false
}

func (sch *defaultTaskScheduler) releaseMissingPod(tNode *taskNode) {
	// Never send the cleanup request to the old IP: it may already belong to
	// another executor. Keep a completed task's outcome when its pod disappears
	// or is terminating.
	if !tNode.isTaskCompleted() {
		tNode.Status = nil
		tNode.transTaskState(FailedTaskState, sch.logger)
	}
	tNode.transSchState(stateReleased, sch.logger)
	tNode.replacementSince = nil
}

// handleInvalidBinding releases a task whose Pod is gone, unless rebind mode
// lets it wait for a replacement Pod with the same name.
func (sch *defaultTaskScheduler) handleInvalidBinding(tNode *taskNode) {
	if !sch.canAwaitReplacement(tNode) {
		sch.releaseMissingPod(tNode)
		return
	}
	tNode.replacementAttempts++
	if tNode.replacementAttempts > sch.replacement.MaxAttempts {
		sch.logger.Info("pod replacement attempts exhausted", "taskName", tNode.Name, "podName", tNode.PodName, "attempts", tNode.replacementAttempts-1)
		sch.releaseMissingPod(tNode)
		return
	}
	if tNode.replacementSince == nil {
		tNode.replacementSince = ptr.To(timeNow())
	}
	// Keep the Pod name so the task is bound back to the same Pod, and with it
	// the same Pod-name-keyed volume paths.
	sch.logger.Info("task waits for pod replacement", "taskName", tNode.Name, "podName", tNode.PodName, "attempt", tNode.replacementAttempts)
	tNode.IP = ""
	tNode.PodUID = ""
	tNode.Status = nil
	tNode.tState = ""
}

func (sch *defaultTaskScheduler) canAwaitReplacement(tNode *taskNode) bool {
	if sch.replacement == nil || tNode.DeletionTimestamp != nil || tNode.isTaskCompleted() || tNode.sState == stateReleasing {
		return false
	}
	return sch.replacement.PinnedPods[tNode.Name] == tNode.PodName
}

// controlledByPool reports whether rebind mode may bind a task to the Pod:
// the Pool must control it, since anyone can create a Pod under a free name.
// Without rebind mode every Pod is accepted, as before.
func (sch *defaultTaskScheduler) controlledByPool(pod *corev1.Pod) bool {
	if sch.replacement == nil {
		return true
	}
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.UID == sch.replacement.PoolUID
}

// awaitMissingPinnedPods starts the replacement budget for unbound tasks whose
// pinned Pod is gone, e.g. deleted while the controller was down. A Pod under
// the pinned name that the Pool does not control never gets the task, so it
// counts as gone too.
func (sch *defaultTaskScheduler) awaitMissingPinnedPods() {
	if sch.replacement == nil {
		return
	}
	present := make(map[string]bool, len(sch.allPods))
	for _, pod := range sch.allPods {
		if sch.controlledByPool(pod) {
			present[pod.Name] = true
		}
	}
	for _, tNode := range sch.taskNodes {
		podName := sch.replacement.PinnedPods[tNode.Name]
		if tNode.PodName != "" || podName == "" || present[podName] || tNode.DeletionTimestamp != nil || tNode.isTaskCompleted() {
			continue
		}
		tNode.PodName = podName
		sch.handleInvalidBinding(tNode)
	}
}

// expireReplacements gives up on tasks whose replacement did not accept the
// task in time, or whose rebind mode was turned off while they waited.
func (sch *defaultTaskScheduler) expireReplacements() {
	now := timeNow()
	for _, tNode := range sch.taskNodes {
		if tNode.replacementSince == nil || tNode.IsResourceReleased() {
			continue
		}
		if sch.replacement == nil && tNode.IP != "" {
			// Already bound to its replacement; it runs on like any other task.
			tNode.replacementSince = nil
			continue
		}
		if sch.replacement != nil && now.Sub(*tNode.replacementSince) <= sch.replacement.Timeout {
			continue
		}
		sch.logger.Info("pod replacement timed out", "taskName", tNode.Name, "podName", tNode.PodName, "since", *tNode.replacementSince)
		sch.releaseMissingPod(tNode)
	}
}

func parseTaskState(task *api.Task) TaskState {
	if task.ProcessStatus != nil {
		return parseProcessTaskState(task.ProcessStatus)
	}
	if task.PodStatus != nil {
		return parsePodTaskState(task.PodStatus)
	}
	return UnknownTaskState
}

func parseProcessTaskState(status *api.ProcessStatus) TaskState {
	if status.Running != nil {
		return RunningTaskState
	} else if status.Terminated != nil {
		if status.Terminated.ExitCode == 0 {
			return SucceedTaskState
		} else {
			return FailedTaskState
		}
	}
	return UnknownTaskState
}

func parsePodTaskState(status *corev1.PodStatus) TaskState {
	switch status.Phase {
	case corev1.PodRunning:
		if utils.IsPodReadyConditionTrue(*status) {
			return RunningTaskState
		}
	case corev1.PodSucceeded:
		return SucceedTaskState
	case corev1.PodFailed:
		return FailedTaskState
	}
	return UnknownTaskState
}

func (sch *defaultTaskScheduler) scheduleTaskNodes() error {
	if sch.replacement != nil {
		sch.freePods = assignPinnedTaskNodes(sch.taskNodes, sch.freePods, sch.replacement, sch.logger)
	} else {
		sch.freePods = assignTaskNodes(sch.taskNodes, sch.freePods, sch.logger)
	}
	semaphore := make(chan struct{}, sch.maxConcurrency)
	var wg sync.WaitGroup
	for idx := range sch.taskNodes {
		tNode := sch.taskNodes[idx]
		semaphore <- struct{}{}
		wg.Add(1)
		go func(node *taskNode) {
			defer func() {
				<-semaphore
				wg.Done()
			}()
			// This sender-side snapshot check can race with Pod replacement; closing
			// that window requires owner fencing in the task-executor.
			if node.IP != "" && !node.IsResourceReleased() && !sch.hasValidPodBinding(node) {
				sch.handleInvalidBinding(node)
			}
			scheduleSingleTaskNode(node, sch.taskClientCreator, sch.resPolicyWhenTaskComplete, sch.logger)
		}(tNode)
	}
	wg.Wait()
	return nil
}

func (sch *defaultTaskScheduler) refreshFreePods() {
	assignedPods := make(map[string]bool, len(sch.allPods)/2)
	for _, tNode := range sch.taskNodes {
		if tNode.IP != "" && tNode.PodName != "" {
			assignedPods[tNode.PodName] = true
		}
	}
	sch.freePods = make([]*corev1.Pod, 0, len(sch.allPods)/2)
	for _, pod := range sch.allPods {
		// Assignment is not retried, so exclude explicitly unready pods; missing PodReady remains eligible.
		if !assignedPods[pod.Name] && hasTaskEndpoint(pod) && !utils.IsPodExplicitlyNotReady(pod.Status) {
			sch.freePods = append(sch.freePods, pod)
		}
	}
}

// assignTaskNodes handles all unassigned tasks in batch
func assignTaskNodes(taskNodes []*taskNode, freePods []*corev1.Pod, log logr.Logger) []*corev1.Pod {
	for _, tNode := range taskNodes {
		if len(freePods) == 0 {
			break
		}
		// A released task keeps its Pod name for the handback, so it must not
		// take another Pod.
		if tNode.IP != "" || tNode.IsResourceReleased() {
			continue
		}
		pod := freePods[0]
		log.Info("assign Pod to task node", "podName", pod.Name, "podNamespace", pod.Namespace, "podIP", pod.Status.PodIP, "taskName", tNode.Name)
		tNode.IP = pod.Status.PodIP
		tNode.PodName = pod.Name
		tNode.PodUID = pod.UID
		freePods = freePods[1:]
	}
	return freePods
}

// assignPinnedTaskNodes binds each unassigned task only to its pinned Pod, so a
// task returns to the same Pod name, and with it the same Pod-name-keyed data.
// The Pod must be controlled by the Pool: anyone can create a Pod under a free name.
func assignPinnedTaskNodes(taskNodes []*taskNode, freePods []*corev1.Pod, cfg *PodReplacement, log logr.Logger) []*corev1.Pod {
	for _, tNode := range taskNodes {
		if tNode.IP != "" || tNode.IsResourceReleased() {
			continue
		}
		podName := cfg.PinnedPods[tNode.Name]
		for i, pod := range freePods {
			if pod.Name != podName {
				continue
			}
			if owner := metav1.GetControllerOf(pod); owner == nil || owner.UID != cfg.PoolUID {
				log.Info("pinned Pod is not controlled by the Pool; not assigning", "podName", pod.Name, "taskName", tNode.Name)
				break
			}
			log.Info("assign pinned Pod to task node", "podName", pod.Name, "podNamespace", pod.Namespace, "podIP", pod.Status.PodIP, "taskName", tNode.Name)
			tNode.IP = pod.Status.PodIP
			tNode.PodName = pod.Name
			tNode.PodUID = pod.UID
			freePods = append(freePods[:i:i], freePods[i+1:]...)
			break
		}
	}
	return freePods
}

func needRelease(tNode *taskNode, policy sandboxv1alpha1.TaskResourcePolicy) bool {
	if tNode.DeletionTimestamp != nil {
		return true
	}
	if policy == sandboxv1alpha1.TaskResourcePolicyRelease && tNode.isTaskCompleted() {
		return true
	}
	return false
}

// scheduleSingleTaskNode handles scheduling for a single task node based on its state
func scheduleSingleTaskNode(tNode *taskNode, taskClientCreator func(endpoint string) taskClient, resPolicyWhenTaskComplete sandboxv1alpha1.TaskResourcePolicy, log logr.Logger) {
	if tNode.IsResourceReleased() {
		return
	}
	// pending
	if tNode.IP == "" {
		if tNode.DeletionTimestamp != nil {
			tNode.transSchState(stateReleased, log)
		}
	} else {
		// assigned
		if needRelease(tNode, resPolicyWhenTaskComplete) {
			tNode.transSchState(stateReleasing, log)
		} else {
			// no need to setTask if task is completed to avoid unnecessary network overhead
			if !tNode.isTaskCompleted() {
				task := &api.Task{
					Name:            tNode.Name,
					Process:         tNode.Spec.Process,
					PodTemplateSpec: tNode.Spec.PodTemplateSpec,
				}
				_, err := setTask(taskClientCreator(tNode.IP), task, log)
				if err != nil {
					log.Error(err, "Failed to set task", "taskName", tNode.Name, "endpoint", tNode.IP)
				} else {
					// The replacement accepted the task; stop its replacement deadline.
					tNode.replacementSince = nil
				}
			}
		}
	}
	if tNode.sState == stateReleasing {
		if tNode.isTaskDeleted() {
			tNode.transSchState(stateReleased, log)
		} else {
			_, err := setTask(taskClientCreator(tNode.IP), nil, log)
			if err != nil {
				log.Error(err, "Failed to notify executor about releasing task", "taskName", tNode.Name, "endpoint", tNode.IP)
			} else {
				log.Info("Successfully to notify client to release task", "taskName", tNode.Name, "endpoint", tNode.IP)
			}
		}
	}
}

func setTask(client taskClient, task *api.Task, log logr.Logger) (*api.Task, error) {
	ctx, cancel := contextForSetTask(task)
	defer cancel()
	verboseLog := log.V(3)
	if verboseLog.Enabled() {
		verboseLog.Info("client set task", "task", utils.DumpJSON(task))
	}
	return client.Set(ctx, task)
}

func contextForSetTask(task *api.Task) (context.Context, context.CancelFunc) {
	timeout, ok := setTaskTimeout(task)
	if !ok {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), timeout)
}

func setTaskTimeout(task *api.Task) (time.Duration, bool) {
	if task != nil &&
		task.Process != nil &&
		task.Process.Lifecycle != nil &&
		task.Process.Lifecycle.PreStart != nil {
		timeoutSeconds := task.Process.Lifecycle.PreStart.TimeoutSeconds
		if timeoutSeconds == nil || *timeoutSeconds <= 0 {
			return defaultUnboundedPreStartTimeout + defaultTimeout, true
		}
		return time.Duration(*timeoutSeconds)*time.Second + defaultTimeout, true
	}
	return defaultTimeout, true
}
