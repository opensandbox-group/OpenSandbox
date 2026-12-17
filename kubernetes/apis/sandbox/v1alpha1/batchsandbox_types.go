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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// +kubebuilder:validation:Enum=Pending;Succeed;Pausing;Paused;Resuming;Failed;Completed
// BatchSandboxPhase defines the overall phase of a BatchSandbox.
type BatchSandboxPhase string

const (
	BatchSandboxPhasePending   BatchSandboxPhase = "Pending"
	BatchSandboxPhaseSucceed   BatchSandboxPhase = "Succeed"
	BatchSandboxPhasePausing   BatchSandboxPhase = "Pausing"
	BatchSandboxPhasePaused    BatchSandboxPhase = "Paused"
	BatchSandboxPhaseResuming  BatchSandboxPhase = "Resuming"
	BatchSandboxPhaseFailed    BatchSandboxPhase = "Failed"
	BatchSandboxPhaseCompleted BatchSandboxPhase = "Completed"
)

// ConditionStatus represents the status of a condition
// +kubebuilder:validation:Enum=True;False
const (
	ConditionTrue  = "True"
	ConditionFalse = "False"
)

// BatchSandboxConditionType represents the type of BatchSandbox condition.
// +kubebuilder:validation:Enum=Ready;Progressing;Paused;PauseFailed;ResumeFailed;PodFailed;PoolAllocationPending
type BatchSandboxConditionType string

const (
	// BatchSandboxConditionReady reflects whether the sandbox is currently available.
	BatchSandboxConditionReady BatchSandboxConditionType = "Ready"
	// BatchSandboxConditionProgressing reflects whether the sandbox is transitioning between states.
	BatchSandboxConditionProgressing BatchSandboxConditionType = "Progressing"
	// BatchSandboxConditionPaused reflects whether the sandbox is fully paused.
	BatchSandboxConditionPaused BatchSandboxConditionType = "Paused"
	// BatchSandboxConditionPauseFailed is set when pause operation fails
	BatchSandboxConditionPauseFailed BatchSandboxConditionType = "PauseFailed"
	// BatchSandboxConditionResumeFailed is set when resume operation fails
	BatchSandboxConditionResumeFailed BatchSandboxConditionType = "ResumeFailed"
	// BatchSandboxConditionPodFailed is set when the sandbox pod enters a failed state.
	BatchSandboxConditionPodFailed BatchSandboxConditionType = "PodFailed"
	// BatchSandboxConditionPoolAllocationPending is set while Pool capacity prevents allocation.
	BatchSandboxConditionPoolAllocationPending BatchSandboxConditionType = "PoolAllocationPending"
)

// BatchSandboxCondition represents a condition of a BatchSandbox
type BatchSandboxCondition struct {
	// Type is the condition type
	// +kubebuilder:validation:Required
	Type BatchSandboxConditionType `json:"type"`
	// Status is the condition status
	// +kubebuilder:validation:Enum=True;False
	// +kubebuilder:validation:Required
	Status string `json:"status"`
	// Reason is a brief reason for the condition
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message is a human-readable message about the condition
	// +optional
	Message string `json:"message,omitempty"`
	// LastTransitionTime is the last time the condition transitioned
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
}

// BatchSandboxPodReplacementPolicy controls replacement of started dedicated Pods.
// +kubebuilder:validation:Enum=Recreate;Never
type BatchSandboxPodReplacementPolicy string

const (
	BatchSandboxPodReplacementPolicyRecreate BatchSandboxPodReplacementPolicy = "Recreate"
	BatchSandboxPodReplacementPolicyNever    BatchSandboxPodReplacementPolicy = "Never"
)

// BatchSandboxSpec defines the desired state of BatchSandbox.
type BatchSandboxSpec struct {
	// Replicas is the number of desired replicas.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	Replicas *int32 `json:"replicas,omitempty"`
	// PoolRef references the Pool resource name for pooled sandbox creation.
	// Mutually exclusive with Template - use PoolRef for pool-based allocation or Template for direct sandbox creation.
	// +optional
	// +kubebuilder:validation:Optional
	PoolRef string `json:"poolRef,omitempty"`
	// PodNamePrefix sets the prefix for dedicated Pod names. The controller appends
	// a stable suffix derived from the BatchSandbox UID and the replica index.
	// The kubelet log directory component has a 255-byte limit: reserve 63 for
	// the namespace, 36 for the Pod UID, two underscores and 28 for the name suffix.
	// Only supported when PoolRef is empty.
	// +optional
	// +kubebuilder:validation:MaxLength=126
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	PodNamePrefix string `json:"podNamePrefix,omitempty"`
	// PodReplacementPolicy controls whether to recreate dedicated Pods that disappear
	// after the controller records them as started. Only supported when PoolRef is
	// empty and intended to be set at creation time. Defaults to Recreate when omitted.
	// +optional
	PodReplacementPolicy BatchSandboxPodReplacementPolicy `json:"podReplacementPolicy,omitempty"`
	// +optional
	// Template describes the pods that will be created.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Optional
	Template *corev1.PodTemplateSpec `json:"template"`
	// ShardPatches indicates patching to the Template for BatchSandbox.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +optional
	// +kubebuilder:validation:Optional
	ShardPatches []runtime.RawExtension `json:"shardPatches,omitempty"`
	// ExpireTime - Absolute time when the batch-sandbox is deleted.
	// If a time in the past is provided, the batch-sandbox will be deleted immediately.
	// +optional
	// +kubebuilder:validation:Format="date-time"
	// +kubebuilder:validation:Optional
	ExpireTime *metav1.Time `json:"expireTime,omitempty"`
	// Task is a custom task spec that is automatically dispatched after the sandbox is successfully created.
	// The Sandbox is responsible for managing the lifecycle of the task.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Optional
	TaskTemplate *TaskTemplateSpec `json:"taskTemplate,omitempty"`
	// ShardTaskPatches indicates patching to the TaskTemplate for individual Task.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +optional
	// +kubebuilder:validation:Optional
	ShardTaskPatches []runtime.RawExtension `json:"shardTaskPatches,omitempty"`
	// TaskResourcePolicyWhenCompleted specifies how resources should be handled once a task reaches a completed state (SUCCEEDED or FAILED).
	// - Retain: Keep the resources until the BatchSandbox is deleted.
	// - Release: Free the resources immediately when the task completes.
	// +optional
	// +kubebuilder:default=Retain
	// +kubebuilder:validation:Optional
	TaskResourcePolicyWhenCompleted *TaskResourcePolicy `json:"taskResourcePolicyWhenCompleted,omitempty"`

	// Pause is the pause/resume intent written by Server and executed by Controller.
	// nil = no operation / server retry bridge
	// true = request Pause
	// false = request Resume
	// Controller never clears this field; Server may temporarily patch nil to force a new generation for retries.
	// +optional
	Pause *bool `json:"pause,omitempty"`
}

type TaskResourcePolicy string

const (
	TaskResourcePolicyRetain  TaskResourcePolicy = "Retain"
	TaskResourcePolicyRelease TaskResourcePolicy = "Release"
)

// BatchSandboxStartedPod identifies a dedicated Pod observed to have started execution.
type BatchSandboxStartedPod struct {
	// Index is the dedicated BatchSandbox replica index.
	// +kubebuilder:validation:Minimum=0
	Index int32 `json:"index"`
	// UID is the Kubernetes UID of the started Pod.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	UID types.UID `json:"uid"`
}

// BatchSandboxStatus defines the observed state of BatchSandbox.
type BatchSandboxStatus struct {
	// ObservedGeneration is the most recent generation observed for this BatchSandbox. It corresponds to the
	// BatchSandbox's generation, which is updated on mutation by the API Server.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Replicas is the number of actual Pods
	Replicas int32 `json:"replicas"`
	//	Allocated is the number of actual scheduled Pod
	Allocated int32 `json:"allocated"`
	//	Ready is the number of actual Ready Pod
	Ready int32 `json:"ready"`
	// TaskRunning is the number of Running task
	TaskRunning int32 `json:"taskRunning"`
	// TaskSucceed is the number of Succeed task
	TaskSucceed int32 `json:"taskSucceed"`
	// TaskFailed is the number of Failed task
	TaskFailed int32 `json:"taskFailed"`
	// TaskPending is the number of Pending task which is unassigned
	TaskPending int32 `json:"taskPending"`
	// TaskUnknown is the number of Unknown task
	TaskUnknown int32 `json:"taskUnknown"`
	// TaskLastErrorMessage holds the most recent error message from a failed task.
	// This includes lifecycle hook failures (e.g., ossfs mount timeout or error output).
	// +optional
	TaskLastErrorMessage string `json:"taskLastErrorMessage,omitempty"`

	// Phase is the overall phase of the BatchSandbox, aggregated and written by Controller.
	// Server reads this field directly without combining multiple fields.
	// +optional
	Phase BatchSandboxPhase `json:"phase,omitempty"`

	// PauseObservedGeneration is the generation most recently ACKed by the Controller
	// when entering pause/resume dispatch logic. Written immediately to prevent reentry (idempotent gating).
	// +optional
	PauseObservedGeneration int64 `json:"pauseObservedGeneration,omitempty"`

	// FailedPodUIDs records the UIDs of Pods that caused a steady-state transition into Failed.
	// Recovery from Failed is only permitted when every recorded Pod UID is observed Running and
	// Ready with its main container Running. Resume failures and legacy failures omit or clear
	// this field and remain terminal.
	// +optional
	FailedPodUIDs []string `json:"failedPodUIDs,omitempty"`

	// StartedPods records started dedicated Pods in replica index order under
	// PodReplacementPolicy Never. Cleared on pause or when leaving Never.
	// +optional
	StartedPods []BatchSandboxStartedPod `json:"startedPods,omitempty"`

	// Conditions records lifecycle and operational state details.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []BatchSandboxCondition `json:"conditions,omitempty"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bsbx
// +kubebuilder:printcolumn:name="DESIRED",type="integer",JSONPath=".spec.replicas",description="The desired number of pods."
// +kubebuilder:printcolumn:name="TOTAL",type="integer",JSONPath=".status.replicas",description="The number of currently all pods."
// +kubebuilder:printcolumn:name="ALLOCATED",type="integer",JSONPath=".status.allocated",description="The number of currently all allocated pods."
// +kubebuilder:printcolumn:name="Ready",type="integer",JSONPath=".status.ready",description="The number of currently all ready pods."
// +kubebuilder:printcolumn:name="TASK_RUNNING",type="integer",priority=1,JSONPath=".status.taskRunning",description="The number of currently all running tasks."
// +kubebuilder:printcolumn:name="TASK_SUCCEED",type="integer",priority=1,JSONPath=".status.taskSucceed",description="The number of currently all succeed tasks."
// +kubebuilder:printcolumn:name="TASK_FAILED",type="integer",priority=1,JSONPath=".status.taskFailed",description="The number of currently all failed tasks."
// +kubebuilder:printcolumn:name="TASK_UNKNOWN",type="integer",priority=1,JSONPath=".status.taskUnknown",description="The number of currently all unknown tasks."
// +kubebuilder:printcolumn:name="EXPIRE",type="string",JSONPath=".spec.expireTime",description="sandbox expire time"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp",description="CreationTimestamp is a timestamp representing the server time when this object was created. It is not guaranteed to be set in happens-before order across separate operations. Clients may not set this value. It is represented in RFC3339 form and is in UTC."
// BatchSandbox is the Schema for the batchsandboxes API.
type BatchSandbox struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BatchSandboxSpec   `json:"spec,omitempty"`
	Status BatchSandboxStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BatchSandboxList contains a list of BatchSandbox.
type BatchSandboxList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BatchSandbox `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BatchSandbox{}, &BatchSandboxList{})
}

// TaskTemplateSpec task spec
type TaskTemplateSpec struct {
	// +optional
	Spec TaskSpec `json:"spec,omitempty"`
}

// ExecMode defines where a process should be executed.
// +kubebuilder:validation:Enum=Local;Remote
type ExecMode string

const (
	// ExecModeLocal executes in the task-executor container.
	ExecModeLocal ExecMode = "Local"
	// ExecModeRemote executes in the main container via nsenter.
	ExecModeRemote ExecMode = "Remote"
)

type TaskSpec struct {
	// +optional
	Process *ProcessTask `json:"process,omitempty"`
	// TimeoutSeconds specifies the maximum duration in seconds for task execution.
	// If exceeded, the task executor should terminate the task.
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`
}

type ProcessTask struct {
	// Command command
	// +kubebuilder:validation:Required
	Command []string `json:"command"`
	// Arguments to the entrypoint.
	// +optional
	Args []string `json:"args,omitempty"`
	// List of environment variables to set in the task.
	// +optional
	// +patchMergeKey=name
	// +patchStrategy=merge
	Env []corev1.EnvVar `json:"env,omitempty"`
	// WorkingDir task working directory.
	// +optional
	WorkingDir string `json:"workingDir,omitempty"`
	// ExecMode controls where the process runs.
	// Local: inside task-executor container.
	// Remote: inside main container (via nsenter).
	// If omitted, execution follows the task-executor sidecar mode configuration.
	// +optional
	ExecMode ExecMode `json:"execMode,omitempty"`
	// Lifecycle defines actions to be executed before and after the main process.
	// +optional
	Lifecycle *ProcessLifecycle `json:"lifecycle,omitempty"`
}

// ProcessLifecycle defines lifecycle hooks for a process.
type ProcessLifecycle struct {
	// PreStart is executed before the main process starts.
	// +optional
	PreStart *LifecycleHandler `json:"preStart,omitempty"`
	// PostStop is executed after the main process stops.
	// +optional
	PostStop *LifecycleHandler `json:"postStop,omitempty"`
}

// LifecycleHandler defines a lifecycle action.
type LifecycleHandler struct {
	// Exec specifies the action to take.
	// +optional
	Exec *ExecAction `json:"exec,omitempty"`
	// ExecMode controls where the action runs.
	// If omitted, lifecycle hooks run in the task-executor container.
	// +optional
	// +kubebuilder:default=Local
	ExecMode ExecMode `json:"execMode,omitempty"`
	// TimeoutSeconds is the maximum number of seconds the hook may run.
	// If the hook does not complete within this time, it is killed and the
	// enclosing operation (Start or Stop) is treated as failed.
	// If not set or zero, there is no timeout.
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`
}

// ExecAction describes a "run in container" action.
type ExecAction struct {
	// Command is the command line to execute inside the container.
	// +kubebuilder:validation:Required
	Command []string `json:"command"`
}

// TaskStatus task status
type TaskStatus struct {
	// Details about the task's current condition.
	// +optional
	State TaskState `json:"state,omitempty"`
	// Details about the task's last termination condition.
	// +optional
	LastTerminationState TaskState `json:"lastState,omitempty"`
}

// TaskState holds a possible state of task.
// Only one of its members may be specified.
// If none of them is specified, the default one is TaskStateWaiting.
type TaskState struct {
	// Details about a waiting task
	// +optional
	Waiting *TaskStateWaiting `json:"waiting,omitempty"`
	// Details about a running task
	// +optional
	Running *TaskStateRunning `json:"running,omitempty"`
	// Details about a terminated task
	// +optional
	Terminated *TaskStateTerminated `json:"terminated,omitempty"`
}

// TaskStateWaiting is a waiting state of a task.
type TaskStateWaiting struct {
	// (brief) reason the task is not yet running.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message regarding why the task is not yet running.
	// +optional
	Message string `json:"message,omitempty"`
}

// TaskStateRunning is a running state of a task.
type TaskStateRunning struct {
	// Time at which the task was last (re-)started
	// +optional
	StartedAt metav1.Time `json:"startedAt,omitempty"`
}

// TaskStateTerminated is a terminated state of a task.
type TaskStateTerminated struct {
	// Exit status from the last termination of the task
	ExitCode int32 `json:"exitCode"`
	// Signal from the last termination of the task
	// +optional
	Signal int32 `json:"signal,omitempty"`
	// (brief) reason from the last termination of the task
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message regarding the last termination of the task
	// +optional
	Message string `json:"message,omitempty"`
	// Time at which previous execution of the task started
	// +optional
	StartedAt metav1.Time `json:"startedAt,omitempty"`
	// Time at which the task last terminated
	// +optional
	FinishedAt metav1.Time `json:"finishedAt,omitempty"`
}
