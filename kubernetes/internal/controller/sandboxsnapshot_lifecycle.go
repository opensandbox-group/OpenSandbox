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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	snapshotcontract "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshot"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
)

// handlePending resolves the source Pod and creates the commit Job.
func (r *SandboxSnapshotReconciler) handlePending(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// A retry must keep the targets already recorded for an existing commit Job.
	existingJob := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: r.getJobName(snapshot)}, existingJob); err == nil {
		log.Info("Commit job already exists", "job", existingJob.Name)
		if err := r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, "Committing", "Commit job already exists"); err != nil {
			return ctrl.Result{}, fmt.Errorf("update snapshot status for existing commit job: %w", err)
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	} else if !errors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	if r.SnapshotRegistry == "" {
		msg := "snapshot-registry not configured in controller manager"
		log.Error(nil, msg)
		_ = r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "RegistryNotConfigured", msg)
		return ctrl.Result{}, nil
	}

	bs := &sandboxv1alpha1.BatchSandbox{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      snapshot.Spec.SandboxName,
		Namespace: snapshot.Namespace,
	}, bs); err != nil {
		msg := fmt.Sprintf("failed to get BatchSandbox %s: %v", snapshot.Spec.SandboxName, err)
		_ = r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "BatchSandboxLookupFailed", msg)
		return ctrl.Result{}, nil
	}

	pod, err := r.findPodForSandbox(ctx, bs, snapshot.Namespace)
	if err != nil {
		msg := fmt.Sprintf("source pod not found: %v", err)
		log.Error(err, msg)
		_ = r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "SourcePodNotFound", msg)
		return ctrl.Result{}, nil
	}
	workloadContract, err := snapshotcontract.ContractFromPod(pod)
	if err != nil {
		msg := fmt.Sprintf("invalid checkpoint contract: %v", err)
		_ = r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "InvalidCheckpointContract", msg)
		return ctrl.Result{}, nil
	}
	snapshotFormat := sandboxv1alpha1.SandboxSnapshotFormatRootfsV1
	if workloadContract.Provider == snapshotcontract.ProviderQEMU {
		snapshotFormat = sandboxv1alpha1.SandboxSnapshotFormatQEMUV1
	}

	sourcePodName := pod.Name
	sourceNodeName := pod.Spec.NodeName

	sourceContainers := pod.Spec.Containers
	if bs.Spec.Template != nil {
		sourceContainers = bs.Spec.Template.Spec.Containers
	}

	if len(sourceContainers) == 0 {
		msg := fmt.Sprintf("no containers found in BatchSandbox %s template", bs.Name)
		_ = r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "NoContainers", msg)
		return ctrl.Result{}, nil
	}
	containers, vmStateImageURI, err := r.resolveSnapshotImages(snapshot, bs, sourceContainers, workloadContract.Provider == snapshotcontract.ProviderQEMU)
	if err != nil {
		if statusErr := r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "InvalidSnapshotImage", err.Error()); statusErr != nil {
			return ctrl.Result{}, fmt.Errorf("persist snapshot image validation failure: %w", statusErr)
		}
		return ctrl.Result{}, nil
	}

	if err := r.persistResolvedData(ctx, snapshot, sourcePodName, sourceNodeName, snapshotFormat, containers); err != nil {
		return ctrl.Result{}, err
	}
	snapshot.Status.SourcePodName = sourcePodName
	snapshot.Status.SourceNodeName = sourceNodeName
	snapshot.Status.Format = snapshotFormat
	snapshot.Status.Containers = containers

	job, err := r.buildCommitJob(snapshot, string(pod.UID), vmStateImageURI, workloadContract)
	if err != nil {
		msg := fmt.Sprintf("failed to build commit job: %v", err)
		_ = r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "BuildCommitJobFailed", msg)
		return ctrl.Result{}, nil
	}

	if err := r.Create(ctx, job); err != nil {
		log.Error(err, "Failed to create commit job")
		r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "FailedCreateJob", "Failed to create commit job: %v", err)
		return ctrl.Result{}, err
	}

	log.Info("Created commit job", "job", job.Name)
	r.Recorder.Eventf(snapshot, corev1.EventTypeNormal, "CreatedJob", "Created commit job: %s", job.Name)
	_ = r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, "Committing", "Commit job created")

	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// handleCommitting checks the commit Job status and transitions to Succeed or Failed.
func (r *SandboxSnapshotReconciler) handleCommitting(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	jobName := r.getJobName(snapshot)
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: jobName}, job); err != nil {
		if errors.IsNotFound(err) {
			if recovering, sourcePodUID, failureMessage, checkErr := r.activeUnpauseRecoveryContext(ctx, snapshot); checkErr != nil {
				return ctrl.Result{}, checkErr
			} else if recovering {
				return r.completeFailedCommitWithRecovery(ctx, snapshot, sourcePodUID, failureMessage)
			}
			log.Info("Commit job not found, re-creating", "job", jobName)
			return r.handlePending(ctx, snapshot)
		}
		return ctrl.Result{}, err
	}

	if job.Status.Succeeded > 0 {
		log.Info("Commit job succeeded", "job", jobName)
		if err := r.updateSnapshotStatusFromSucceededCommitJob(ctx, snapshot, job); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(snapshot, corev1.EventTypeNormal, "JobSucceeded", "Commit job succeeded")
		return ctrl.Result{}, nil
	}

	if failedCond := findJobCondition(job.Status.Conditions, batchv1.JobFailed); failedCond != nil {
		message := "Commit job failed"
		if failedCond.Message != "" {
			message = failedCond.Message
		}
		return r.completeFailedCommitWithRecovery(ctx, snapshot, imageCommitterEnvValue(job, "SOURCE_POD_UID"), message)
	}

	log.Info("Commit job still running", "job", jobName)
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

func findJobCondition(conditions []batchv1.JobCondition, conditionType batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range conditions {
		if conditions[i].Type == conditionType && conditions[i].Status == corev1.ConditionTrue {
			return &conditions[i]
		}
	}
	return nil
}

// handleDeletion cleans up the commit job and removes the finalizer.
func (r *SandboxSnapshotReconciler) handleDeletion(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	jobName := r.getJobName(snapshot)
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: jobName}, job); err == nil {
		if deleteErr := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); deleteErr != nil && !errors.IsNotFound(deleteErr) {
			return ctrl.Result{}, deleteErr
		}
		log.Info("Deleted commit job", "job", jobName)
	}

	unpauseJobName := r.getUnpauseJobName(snapshot)
	unpauseJob := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: unpauseJobName}, unpauseJob); err == nil {
		if deleteErr := r.Delete(ctx, unpauseJob, client.PropagationPolicy(metav1.DeletePropagationBackground)); deleteErr != nil && !errors.IsNotFound(deleteErr) {
			return ctrl.Result{}, deleteErr
		}
		log.Info("Deleted unpause job", "job", unpauseJobName)
	}

	if controllerutil.ContainsFinalizer(snapshot, sandboxSnapshotFinalizer) {
		if err := utils.UpdateFinalizer(r.Client, snapshot, utils.RemoveFinalizerOpType, sandboxSnapshotFinalizer); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// findPodForSandbox finds the running pod belonging to a BatchSandbox.
func (r *SandboxSnapshotReconciler) findPodForSandbox(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, namespace string) (*corev1.Pod, error) {
	alloc, err := parseSandboxAllocation(bs)
	if err == nil && len(alloc.Pods) > 0 {
		for _, podName := range alloc.Pods {
			pod := &corev1.Pod{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: podName}, pod); err == nil {
				if pod.Status.Phase == corev1.PodRunning {
					return pod, nil
				}
			}
		}
	}

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList,
		client.InNamespace(namespace),
		client.MatchingLabels{labelBatchSandboxNameKey: bs.Name},
	); err != nil {
		return nil, fmt.Errorf("failed to list pods: %w", err)
	}
	for i := range podList.Items {
		if podList.Items[i].Status.Phase == corev1.PodRunning {
			return &podList.Items[i], nil
		}
	}

	podName := batchSandboxPodName(bs, batchSandboxFirstPodIndex)
	pod := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: podName}, pod); err == nil {
		if pod.Status.Phase == corev1.PodRunning {
			return pod, nil
		}
	}

	return nil, fmt.Errorf("no running pod found for BatchSandbox %s", bs.Name)
}

func snapshotImageTag(snapshot *sandboxv1alpha1.SandboxSnapshot, bs *sandboxv1alpha1.BatchSandbox) string {
	if hasBatchSandboxControllerOwner(snapshot) {
		return fmt.Sprintf("snap-gen%d", bs.Generation)
	}
	return publicSnapshotImageTag(snapshot.Name)
}

func hasBatchSandboxControllerOwner(snapshot *sandboxv1alpha1.SandboxSnapshot) bool {
	for _, owner := range snapshot.OwnerReferences {
		if owner.Kind != "BatchSandbox" {
			continue
		}
		if owner.Controller != nil && *owner.Controller {
			return true
		}
	}
	return false
}

func publicSnapshotImageTag(snapshotName string) string {
	const publicSnapshotNamePrefix = "osb-snap-"
	if strings.HasPrefix(snapshotName, publicSnapshotNamePrefix) {
		suffix := strings.TrimPrefix(snapshotName, publicSnapshotNamePrefix)
		if isLowerHex(suffix) && len(suffix) == 32 {
			return "snap-" + suffix
		}
	}

	sum := sha256.Sum256([]byte(snapshotName))
	return fmt.Sprintf("snap-%x", sum)[:37]
}

func isLowerHex(value string) bool {
	for _, ch := range value {
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') {
			continue
		}
		return false
	}
	return true
}

func (r *SandboxSnapshotReconciler) imageCommitterImage() string {
	if r.ImageCommitterImage != "" {
		return r.ImageCommitterImage
	}
	return "image-committer:dev"
}

func (r *SandboxSnapshotReconciler) containerdSocketPath() string {
	if r.ContainerdSocketPath != "" {
		return r.ContainerdSocketPath
	}
	return ContainerdSocketPath
}

func (r *SandboxSnapshotReconciler) imageCommitterPullSecrets() []corev1.LocalObjectReference {
	if r.ImageCommitterPullSecret == "" {
		return nil
	}
	return []corev1.LocalObjectReference{{Name: r.ImageCommitterPullSecret}}
}

func commitJobSecurityContext(requiresHostPID bool) *corev1.SecurityContext {
	securityContext := &corev1.SecurityContext{
		RunAsUser:                ptrToInt64(0),
		RunAsNonRoot:             ptrToBool(false),
		AllowPrivilegeEscalation: ptrToBool(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
	}
	if requiresHostPID {
		securityContext.Capabilities.Add = []corev1.Capability{"SYS_PTRACE"}
	}
	return securityContext
}

func (r *SandboxSnapshotReconciler) buildCommitJob(snapshot *sandboxv1alpha1.SandboxSnapshot, sourcePodUID, vmStateImageURI string, contracts ...snapshotcontract.WorkloadContract) (*batchv1.Job, error) {
	jobName := r.getJobName(snapshot)
	imageCommitterImage := r.imageCommitterImage()

	fifoDirType := corev1.HostPathDirectoryOrCreate
	volumeMounts := []corev1.VolumeMount{
		{Name: "containerd-sock", MountPath: ContainerdSocketPath},
		{Name: "containerd-fifo", MountPath: containerdFIFODir},
	}
	volumes := []corev1.Volume{
		{
			Name: "containerd-sock",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: r.containerdSocketPath()},
			},
		},
		{
			Name: "containerd-fifo",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: containerdFIFODir, Type: &fifoDirType},
			},
		},
	}
	workloadContract := snapshotcontract.WorkloadContract{Provider: snapshotcontract.ProviderRootfs}
	if len(contracts) > 0 {
		workloadContract = contracts[0]
	}
	requiresHostPID := workloadContract.Provider == snapshotcontract.ProviderQEMU
	if requiresHostPID {
		// nerdctl exec exchanges stdio with containerd-shim through FIFOs beside
		// the socket. The QEMU worker therefore needs the runtime directory at
		// the same path, while rootfs-only workers keep the narrower socket mount.
		volumeMounts[0].MountPath = filepath.Dir(ContainerdSocketPath)
		volumes[0].HostPath.Path = filepath.Dir(r.containerdSocketPath())
	}
	if snapshot.Status.Format == sandboxv1alpha1.SandboxSnapshotFormatQEMUV1 && workloadContract.Provider != snapshotcontract.ProviderQEMU {
		return nil, fmt.Errorf("qemu-v1 snapshot requires the resolved QEMU workload contract")
	}

	if r.SnapshotPushSecret != "" {
		volumes = append(volumes, corev1.Volume{
			Name: "registry-creds",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: r.SnapshotPushSecret,
					Items: []corev1.KeyToPath{
						{Key: ".dockerconfigjson", Path: "config.json"},
					},
				},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name: "registry-creds", MountPath: "/var/run/opensandbox/registry", ReadOnly: true,
		})
	}

	var containerSpecs []string
	for _, cs := range snapshot.Status.Containers {
		containerSpecs = append(containerSpecs, fmt.Sprintf("%s:%s", cs.ContainerName, cs.ImageURI))
	}
	args := append([]string{snapshot.Status.SourcePodName, snapshot.Namespace}, containerSpecs...)
	env := []corev1.EnvVar{{Name: "CONTAINERD_SOCKET", Value: ContainerdSocketPath}}
	if sourcePodUID != "" {
		env = append(env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: sourcePodUID})
	}
	resources := corev1.ResourceRequirements{}
	if workloadContract.Provider == snapshotcontract.ProviderQEMU {
		if vmStateImageURI == "" {
			return nil, fmt.Errorf("qemu-v1 snapshot requires a resolved VM-state image URI")
		}
		request := snapshotcontract.Request{
			Version:           snapshotcontract.RequestVersionV1,
			PodName:           snapshot.Status.SourcePodName,
			PodUID:            sourcePodUID,
			Namespace:         snapshot.Namespace,
			Provider:          workloadContract.Provider,
			Containers:        make([]snapshotcontract.ContainerTarget, 0, len(snapshot.Status.Containers)),
			VMStateImageURI:   vmStateImageURI,
			LeaveSourceFrozen: hasBatchSandboxControllerOwner(snapshot),
			QEMU: &snapshotcontract.QEMURequest{
				ContainerName:      workloadContract.QEMU.ContainerName,
				QMPSocketPath:      workloadContract.QEMU.QMPSocketPath,
				LaunchManifestPath: workloadContract.QEMU.LaunchManifestPath,
				RequiredNodeClass:  workloadContract.QEMU.RequiredNodeClass,
				VolumeMountPaths:   workloadContract.QEMU.VolumeMountPaths,
			},
		}
		for _, container := range snapshot.Status.Containers {
			request.Containers = append(request.Containers, snapshotcontract.ContainerTarget{Name: container.ContainerName, ImageURI: container.ImageURI})
		}
		requestData, err := json.Marshal(request)
		if err != nil {
			return nil, fmt.Errorf("marshal QEMU snapshot request: %w", err)
		}
		args = []string{"snapshot", "--request-base64", base64.StdEncoding.EncodeToString(requestData)}
		volumes = append(volumes, corev1.Volume{
			Name: "vmstate-work",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				SizeLimit: resource.NewQuantity(64<<30, resource.BinarySI),
			}},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{Name: "vmstate-work", MountPath: "/workspace/checkpoint"})
		env = append(env,
			corev1.EnvVar{Name: "SNAPSHOT_VMSTATE_WORK_DIR", Value: "/workspace/checkpoint"},
			corev1.EnvVar{Name: "SNAPSHOT_VMSTATE_MAX_BYTES", Value: fmt.Sprintf("%d", int64(32<<30))},
		)
		resources.Requests = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")}
		resources.Limits = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("64Gi")}
	}
	if r.SnapshotRegistryInsecure {
		env = append(env, corev1.EnvVar{Name: "SNAPSHOT_REGISTRY_INSECURE", Value: "true"})
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: snapshot.Namespace,
			Labels: map[string]string{
				labelSandboxSnapshotName:  snapshot.Name,
				labelPrivilegedNodeAccess: "true",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptrToInt32(DefaultCommitJobBackoffLimit),
			TTLSecondsAfterFinished: ptrToInt32(int32(defaultTTLSecondsAfterFinished)),
			ActiveDeadlineSeconds:   ptrToInt64(int64(r.getCommitJobTimeout().Seconds())),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:    corev1.RestartPolicyNever,
					HostPID:          requiresHostPID,
					ImagePullSecrets: r.imageCommitterPullSecrets(),
					Containers: []corev1.Container{
						{
							Name:            commitJobContainerName,
							Image:           imageCommitterImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Command:         []string{"/usr/local/bin/image-committer"},
							Args:            args,
							VolumeMounts:    volumeMounts,
							Env:             env,
							Resources:       resources,
							SecurityContext: commitJobSecurityContext(requiresHostPID),
						},
					},
					Volumes:  volumes,
					NodeName: snapshot.Status.SourceNodeName,
				},
			},
		},
	}

	if err := r.applyImageCommitterPodTemplate(&job.Spec.Template); err != nil {
		return nil, err
	}
	if err := ctrl.SetControllerReference(snapshot, job, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference: %w", err)
	}
	return job, nil
}

func (r *SandboxSnapshotReconciler) applyImageCommitterPodTemplate(generated *corev1.PodTemplateSpec) error {
	if generated == nil {
		return fmt.Errorf("generated image-committer Pod template is required")
	}

	var overlay *corev1.PodTemplateSpec
	if r.ImageCommitterPodTemplate != nil {
		overlay = r.ImageCommitterPodTemplate.DeepCopy()
	} else {
		overlay = &corev1.PodTemplateSpec{}
	}

	generated.Labels = mergeStringMaps(overlay.Labels, generated.Labels)
	generated.Annotations = mergeStringMaps(overlay.Annotations, generated.Annotations)

	generatedContainer := generated.Spec.Containers[0]
	commitContainer := corev1.Container{Name: commitJobContainerName}
	commitCount := 0
	containers := make([]corev1.Container, 0, len(overlay.Spec.Containers)+1)
	for _, container := range overlay.Spec.Containers {
		if container.Name != commitJobContainerName {
			containers = append(containers, container)
			continue
		}
		commitCount++
		commitContainer = container
	}
	if commitCount > 1 {
		return fmt.Errorf("image-committer Pod template contains multiple %q containers", commitJobContainerName)
	}

	commitContainer.Name = generatedContainer.Name
	commitContainer.Image = generatedContainer.Image
	commitContainer.ImagePullPolicy = generatedContainer.ImagePullPolicy
	commitContainer.Command = generatedContainer.Command
	commitContainer.Args = generatedContainer.Args
	commitContainer.Env = mergeEnvVars(commitContainer.Env, generatedContainer.Env)
	commitContainer.VolumeMounts = mergeVolumeMounts(commitContainer.VolumeMounts, generatedContainer.VolumeMounts)
	commitContainer.Resources = mergeResourceRequirements(commitContainer.Resources, generatedContainer.Resources)
	commitContainer.SecurityContext = generatedContainer.SecurityContext
	commitContainer.TerminationMessagePath = "/dev/termination-log"
	commitContainer.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	containers = append([]corev1.Container{commitContainer}, containers...)

	overlay.Spec.Containers = containers
	overlay.Spec.Volumes = mergeVolumes(overlay.Spec.Volumes, generated.Spec.Volumes)
	overlay.Spec.ImagePullSecrets = mergeLocalObjectReferences(overlay.Spec.ImagePullSecrets, generated.Spec.ImagePullSecrets)
	overlay.Spec.HostPID = generated.Spec.HostPID
	overlay.Spec.RestartPolicy = generated.Spec.RestartPolicy
	overlay.Spec.NodeName = generated.Spec.NodeName

	generated.Spec = overlay.Spec
	return nil
}

func mergeStringMaps(maps ...map[string]string) map[string]string {
	var result map[string]string
	for _, values := range maps {
		for key, value := range values {
			if result == nil {
				result = make(map[string]string)
			}
			result[key] = value
		}
	}
	return result
}

func mergeEnvVars(base, required []corev1.EnvVar) []corev1.EnvVar {
	result := append([]corev1.EnvVar(nil), base...)
	for _, value := range required {
		replaced := false
		for i := range result {
			if result[i].Name == value.Name {
				result[i] = value
				replaced = true
				break
			}
		}
		if !replaced {
			result = append(result, value)
		}
	}
	return result
}

func mergeVolumeMounts(base, required []corev1.VolumeMount) []corev1.VolumeMount {
	result := append([]corev1.VolumeMount(nil), base...)
	for _, value := range required {
		replaced := false
		for i := range result {
			if result[i].Name == value.Name {
				result[i] = value
				replaced = true
				break
			}
		}
		if !replaced {
			result = append(result, value)
		}
	}
	return result
}

func mergeResourceRequirements(base, required corev1.ResourceRequirements) corev1.ResourceRequirements {
	result := *base.DeepCopy()
	if result.Limits == nil && len(required.Limits) > 0 {
		result.Limits = corev1.ResourceList{}
	}
	for name, quantity := range required.Limits {
		result.Limits[name] = quantity.DeepCopy()
	}
	if result.Requests == nil && len(required.Requests) > 0 {
		result.Requests = corev1.ResourceList{}
	}
	for name, quantity := range required.Requests {
		result.Requests[name] = quantity.DeepCopy()
	}
	for _, claim := range required.Claims {
		replaced := false
		for i := range result.Claims {
			if result.Claims[i].Name == claim.Name {
				result.Claims[i] = claim
				replaced = true
				break
			}
		}
		if !replaced {
			result.Claims = append(result.Claims, claim)
		}
	}
	return result
}

func mergeVolumes(base, required []corev1.Volume) []corev1.Volume {
	result := append([]corev1.Volume(nil), base...)
	for _, value := range required {
		replaced := false
		for i := range result {
			if result[i].Name == value.Name {
				result[i] = value
				replaced = true
				break
			}
		}
		if !replaced {
			result = append(result, value)
		}
	}
	return result
}

func mergeLocalObjectReferences(base, required []corev1.LocalObjectReference) []corev1.LocalObjectReference {
	result := append([]corev1.LocalObjectReference(nil), base...)
	for _, value := range required {
		found := false
		for _, existing := range result {
			if existing.Name == value.Name {
				found = true
				break
			}
		}
		if !found {
			result = append(result, value)
		}
	}
	return result
}

func (r *SandboxSnapshotReconciler) activeUnpauseRecoveryContext(
	ctx context.Context,
	snapshot *sandboxv1alpha1.SandboxSnapshot,
) (bool, string, string, error) {
	if hasUnpauseRecoveryMarker(snapshot) {
		msg := snapshot.Annotations[annotationUnpauseFailureMessage]
		if msg == "" {
			msg = "Commit job failed"
		}
		return true, snapshot.Annotations[annotationUnpauseSourcePodUID], msg, nil
	}

	unpauseJob := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: r.getUnpauseJobName(snapshot)}, unpauseJob); err != nil {
		if errors.IsNotFound(err) {
			return false, "", "", nil
		}
		return false, "", "", err
	}
	msg := ""
	if unpauseJob.Annotations != nil {
		msg = unpauseJob.Annotations[annotationUnpauseFailureMessage]
	}
	if msg == "" {
		msg = "Commit job failed"
	}
	return true, imageCommitterEnvValue(unpauseJob, "SOURCE_POD_UID"), msg, nil
}

func (r *SandboxSnapshotReconciler) completeFailedCommitWithRecovery(
	ctx context.Context,
	snapshot *sandboxv1alpha1.SandboxSnapshot,
	sourcePodUID string,
	failureMessage string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if failureMessage == "" {
		failureMessage = "Commit job failed"
	}

	if err := r.ensureUnpauseRecoveryContext(ctx, snapshot, sourcePodUID, failureMessage); err != nil {
		log.Error(err, "Failed to persist source unpause recovery context", "snapshot", snapshot.Name)
		return ctrl.Result{}, err
	}

	settled, err := r.reconcileUnpauseRecovery(ctx, snapshot, sourcePodUID, failureMessage)
	if err != nil {
		log.Error(err, "Failed to reconcile source unpause recovery", "snapshot", snapshot.Name)
		return ctrl.Result{}, err
	}
	if !settled {
		log.Info("Waiting for source unpause recovery to settle before marking snapshot Failed", "snapshot", snapshot.Name)
		return ctrl.Result{RequeueAfter: unpauseRecoveryRequeueInterval}, nil
	}

	log.Info("Commit job failed and source recovery settled", "snapshot", snapshot.Name, "message", failureMessage)
	r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "JobFailed", "Commit job failed")
	if err := r.updateSnapshotStatus(ctx, snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "CommitJobFailed", failureMessage); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// reconcileUnpauseRecovery ensures any source Pod frozen by a failed commit Job is
// unpaused before the snapshot transitions to Failed. It returns settled=true once
// recovery is no longer needed, has succeeded, or has exhausted maxUnpauseRecoveryAttempts.
func (r *SandboxSnapshotReconciler) reconcileUnpauseRecovery(
	ctx context.Context,
	snapshot *sandboxv1alpha1.SandboxSnapshot,
	sourcePodUID string,
	failureMessage string,
) (bool, error) {
	log := logf.FromContext(ctx)
	if snapshot.Status.SourcePodName == "" || snapshot.Status.SourceNodeName == "" || len(snapshot.Status.Containers) == 0 {
		return true, nil
	}

	sourcePod := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Status.SourcePodName}, sourcePod); err != nil {
		if errors.IsNotFound(err) {
			log.Info("Source pod no longer exists; skipping unpause recovery", "pod", snapshot.Status.SourcePodName)
			if cleanupErr := r.deleteUnpauseJobIfPresent(ctx, snapshot); cleanupErr != nil {
				return false, cleanupErr
			}
			return true, nil
		}
		return false, fmt.Errorf("get source Pod %s for unpause recovery: %w", snapshot.Status.SourcePodName, err)
	}
	if !sourcePod.DeletionTimestamp.IsZero() ||
		sourcePod.Status.Phase == corev1.PodSucceeded ||
		sourcePod.Status.Phase == corev1.PodFailed {
		log.Info("Source pod is terminating or in terminal phase; skipping unpause recovery",
			"pod", sourcePod.Name, "phase", sourcePod.Status.Phase)
		if cleanupErr := r.deleteUnpauseJobIfPresent(ctx, snapshot); cleanupErr != nil {
			return false, cleanupErr
		}
		return true, nil
	}
	if sourcePodUID != "" && string(sourcePod.UID) != sourcePodUID {
		log.Info("Source pod UID mismatch; skipping unpause recovery to avoid touching replacement pod",
			"pod", sourcePod.Name, "expectedUID", sourcePodUID, "actualUID", sourcePod.UID)
		if cleanupErr := r.deleteUnpauseJobIfPresent(ctx, snapshot); cleanupErr != nil {
			return false, cleanupErr
		}
		return true, nil
	}

	failedAttempts := parseUnpauseFailedAttempts(snapshot)
	jobName := r.getUnpauseJobName(snapshot)
	existingJob := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: jobName}, existingJob); err != nil {
		if !errors.IsNotFound(err) {
			return false, err
		}
		if failedAttempts >= maxUnpauseRecoveryAttempts {
			log.Error(nil, "Unpause recovery exhausted bounded retry limit",
				"snapshot", snapshot.Name, "attempts", failedAttempts)
			r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "UnpauseRecoveryExhausted",
				"Unpause recovery failed after %d attempts", failedAttempts)
			return true, nil
		}

		attempt := failedAttempts + 1
		job, contractValid, buildErr := r.buildSourceUnpauseJobForPod(snapshot, sourcePod, sourcePodUID, failureMessage, attempt)
		if buildErr != nil {
			if !contractValid {
				log.Error(buildErr, "Source pod recovery contract is invalid; skipping unpause recovery", "pod", sourcePod.Name)
				r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "InvalidUnpauseContract",
					"Cannot build unpause recovery job: %v", buildErr)
				return true, nil
			}
			return false, buildErr
		}
		if err := r.ensureUnpauseRecoveryContext(ctx, snapshot, sourcePodUID, failureMessage); err != nil {
			return false, err
		}
		if createErr := r.Create(ctx, job); createErr != nil {
			if errors.IsAlreadyExists(createErr) {
				return false, nil
			}
			r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "FailedCreateUnpauseJob",
				"Failed to create unpause recovery job (attempt %d/%d): %v", attempt, maxUnpauseRecoveryAttempts, createErr)
			return false, createErr
		}
		log.Info("Created unpause recovery job", "job", job.Name, "attempt", attempt, "maxAttempts", maxUnpauseRecoveryAttempts)
		r.Recorder.Eventf(snapshot, corev1.EventTypeNormal, "CreatedUnpauseJob",
			"Created unpause recovery job %s (attempt %d/%d)", job.Name, attempt, maxUnpauseRecoveryAttempts)
		return false, nil
	}

	if !existingJob.DeletionTimestamp.IsZero() {
		log.Info("Waiting for failed unpause recovery job deletion", "job", existingJob.Name)
		return false, nil
	}

	if existingJob.Status.Succeeded > 0 {
		log.Info("Unpause recovery job succeeded", "job", existingJob.Name)
		r.Recorder.Eventf(snapshot, corev1.EventTypeNormal, "UnpauseSucceeded",
			"Unpause recovery job %s succeeded", existingJob.Name)
		return true, nil
	}

	if failedCond := findJobCondition(existingJob.Status.Conditions, batchv1.JobFailed); failedCond != nil {
		jobAttempt := parseJobUnpauseAttempt(existingJob)
		if jobAttempt <= 0 {
			jobAttempt = 1
		}
		if err := r.recordFailedUnpauseAttempt(ctx, snapshot, jobAttempt, sourcePodUID, failureMessage); err != nil {
			return false, err
		}
		if jobAttempt >= maxUnpauseRecoveryAttempts {
			log.Error(nil, "Unpause recovery job failed and exhausted retry limit",
				"job", existingJob.Name, "attempt", jobAttempt, "message", failedCond.Message)
			r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "UnpauseRecoveryExhausted",
				"Unpause recovery job %s failed after %d attempts: %s", existingJob.Name, jobAttempt, failedCond.Message)
			return true, nil
		}
		log.Info("Unpause recovery job failed; deleting to retry",
			"job", existingJob.Name, "attempt", jobAttempt, "maxAttempts", maxUnpauseRecoveryAttempts, "message", failedCond.Message)
		r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "UnpauseJobFailed",
			"Unpause recovery job %s failed (attempt %d/%d): %s", existingJob.Name, jobAttempt, maxUnpauseRecoveryAttempts, failedCond.Message)
		if deleteErr := r.Delete(
			ctx,
			existingJob,
			client.PropagationPolicy(metav1.DeletePropagationBackground),
			client.Preconditions{UID: &existingJob.UID},
		); deleteErr != nil && !errors.IsNotFound(deleteErr) && !errors.IsConflict(deleteErr) {
			return false, deleteErr
		}
		return false, nil
	}

	log.Info("Unpause recovery job still running", "job", existingJob.Name)
	return false, nil
}

func (r *SandboxSnapshotReconciler) buildSourceUnpauseJobForPod(
	snapshot *sandboxv1alpha1.SandboxSnapshot,
	sourcePod *corev1.Pod,
	sourcePodUID string,
	failureMessage string,
	attempt int,
) (*batchv1.Job, bool, error) {
	workloadContract := snapshotcontract.WorkloadContract{Provider: snapshotcontract.ProviderRootfs}
	if snapshot.Status.Format == sandboxv1alpha1.SandboxSnapshotFormatQEMUV1 {
		var err error
		workloadContract, err = snapshotcontract.ContractFromPod(sourcePod)
		if err != nil {
			return nil, false, fmt.Errorf("resolve QEMU recovery contract: %w", err)
		}
	}
	job, err := r.buildUnpauseJob(snapshot, workloadContract)
	if err != nil {
		return nil, false, err
	}
	if job.Annotations == nil {
		job.Annotations = make(map[string]string)
	}
	job.Annotations[annotationUnpauseJobAttempt] = strconv.Itoa(attempt)
	if failureMessage != "" {
		job.Annotations[annotationUnpauseFailureMessage] = failureMessage
	}
	// Propagate the source Pod UID from the commit job so image-committer can
	// do secure container matching on unpause, consistent with the commit path.
	if sourcePodUID != "" {
		for i := range job.Spec.Template.Spec.Containers {
			if job.Spec.Template.Spec.Containers[i].Name == commitJobContainerName {
				job.Spec.Template.Spec.Containers[i].Env = append(
					job.Spec.Template.Spec.Containers[i].Env,
					corev1.EnvVar{Name: "SOURCE_POD_UID", Value: sourcePodUID},
				)
				break
			}
		}
	}
	return job, true, nil
}

func (r *SandboxSnapshotReconciler) deleteUnpauseJobIfPresent(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) error {
	unpauseJob := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: r.getUnpauseJobName(snapshot)}, unpauseJob); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !unpauseJob.DeletionTimestamp.IsZero() {
		return nil
	}
	if deleteErr := r.Delete(ctx, unpauseJob, client.PropagationPolicy(metav1.DeletePropagationBackground)); deleteErr != nil && !errors.IsNotFound(deleteErr) {
		return deleteErr
	}
	return nil
}

func hasUnpauseRecoveryMarker(snapshot *sandboxv1alpha1.SandboxSnapshot) bool {
	if snapshot == nil || snapshot.Annotations == nil {
		return false
	}
	_, exists := snapshot.Annotations[annotationUnpauseFailedAttempts]
	return exists
}

func (r *SandboxSnapshotReconciler) ensureUnpauseRecoveryContext(
	ctx context.Context,
	snapshot *sandboxv1alpha1.SandboxSnapshot,
	sourcePodUID string,
	failureMessage string,
) error {
	if hasUnpauseRecoveryMarker(snapshot) {
		return nil
	}
	return r.persistUnpauseRecoveryState(ctx, snapshot, 0, sourcePodUID, failureMessage)
}

func (r *SandboxSnapshotReconciler) recordFailedUnpauseAttempt(
	ctx context.Context,
	snapshot *sandboxv1alpha1.SandboxSnapshot,
	failedAttempt int,
	sourcePodUID string,
	failureMessage string,
) error {
	return r.persistUnpauseRecoveryState(ctx, snapshot, failedAttempt, sourcePodUID, failureMessage)
}

func (r *SandboxSnapshotReconciler) persistUnpauseRecoveryState(
	ctx context.Context,
	snapshot *sandboxv1alpha1.SandboxSnapshot,
	failedAttempt int,
	sourcePodUID string,
	failureMessage string,
) error {
	var updated *sandboxv1alpha1.SandboxSnapshot
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.SandboxSnapshot{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Name}, latest); err != nil {
			return err
		}
		if hasUnpauseRecoveryMarker(latest) && parseUnpauseFailedAttempts(latest) >= failedAttempt {
			updated = latest.DeepCopy()
			return nil
		}
		patch := client.MergeFrom(latest.DeepCopy())
		if latest.Annotations == nil {
			latest.Annotations = make(map[string]string)
		}
		latest.Annotations[annotationUnpauseFailedAttempts] = strconv.Itoa(failedAttempt)
		if sourcePodUID != "" {
			latest.Annotations[annotationUnpauseSourcePodUID] = sourcePodUID
		}
		if failureMessage != "" {
			latest.Annotations[annotationUnpauseFailureMessage] = failureMessage
		}
		if err := r.Patch(ctx, latest, patch); err != nil {
			return err
		}
		updated = latest.DeepCopy()
		return nil
	}); err != nil {
		return err
	}
	if updated != nil {
		snapshot.ObjectMeta = updated.ObjectMeta
	}
	return nil
}

func parseUnpauseFailedAttempts(snapshot *sandboxv1alpha1.SandboxSnapshot) int {
	if snapshot == nil || snapshot.Annotations == nil {
		return 0
	}
	val, err := strconv.Atoi(snapshot.Annotations[annotationUnpauseFailedAttempts])
	if err != nil || val < 0 {
		return 0
	}
	return val
}

func parseJobUnpauseAttempt(job *batchv1.Job) int {
	if job == nil || job.Annotations == nil {
		return 0
	}
	val, err := strconv.Atoi(job.Annotations[annotationUnpauseJobAttempt])
	if err != nil || val < 0 {
		return 0
	}
	return val
}

func (r *SandboxSnapshotReconciler) getUnpauseJobTimeout() time.Duration {
	commitTimeout := r.getCommitJobTimeout()
	if commitTimeout < defaultUnpauseJobTimeout {
		return commitTimeout
	}
	return defaultUnpauseJobTimeout
}

func (r *SandboxSnapshotReconciler) buildUnpauseJob(snapshot *sandboxv1alpha1.SandboxSnapshot, contracts ...snapshotcontract.WorkloadContract) (*batchv1.Job, error) {
	var containerNames []string
	for _, cs := range snapshot.Status.Containers {
		containerNames = append(containerNames, cs.ContainerName)
	}
	args := append([]string{"unpause", snapshot.Status.SourcePodName, snapshot.Namespace}, containerNames...)
	requiresHostPID := len(contracts) > 0 && contracts[0].Provider == snapshotcontract.ProviderQEMU
	containerdHostPath := r.containerdSocketPath()
	containerdMountPath := ContainerdSocketPath
	if requiresHostPID {
		containerdHostPath = filepath.Dir(containerdHostPath)
		containerdMountPath = filepath.Dir(containerdMountPath)
	}
	if requiresHostPID {
		contract := contracts[0]
		if contract.QEMU == nil {
			return nil, fmt.Errorf("QEMU recovery contract is incomplete")
		}
		args = append([]string{
			"recover-qemu",
			snapshot.Status.SourcePodName,
			snapshot.Namespace,
			contract.QEMU.ContainerName,
			contract.QEMU.QMPSocketPath,
		}, containerNames...)
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.getUnpauseJobName(snapshot),
			Namespace: snapshot.Namespace,
			Labels: map[string]string{
				labelSandboxSnapshotName:  snapshot.Name,
				labelPrivilegedNodeAccess: "true",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptrToInt32(0),
			TTLSecondsAfterFinished: ptrToInt32(int32(defaultTTLSecondsAfterFinished)),
			ActiveDeadlineSeconds:   ptrToInt64(int64(r.getUnpauseJobTimeout().Seconds())),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:    corev1.RestartPolicyNever,
					HostPID:          requiresHostPID,
					ImagePullSecrets: r.imageCommitterPullSecrets(),
					Containers: []corev1.Container{
						{
							Name:            commitJobContainerName,
							Image:           r.imageCommitterImage(),
							ImagePullPolicy: corev1.PullIfNotPresent,
							Command:         []string{"/usr/local/bin/image-committer"},
							Args:            args,
							VolumeMounts: []corev1.VolumeMount{
								{Name: "containerd-sock", MountPath: containerdMountPath},
							},
							Env: []corev1.EnvVar{
								{Name: "CONTAINERD_SOCKET", Value: ContainerdSocketPath},
							},
							SecurityContext: commitJobSecurityContext(requiresHostPID),
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "containerd-sock",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: containerdHostPath},
							},
						},
					},
					NodeName: snapshot.Status.SourceNodeName,
				},
			},
		},
	}

	if err := ctrl.SetControllerReference(snapshot, job, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference: %w", err)
	}
	return job, nil
}

type commitJobResult = snapshotcontract.Result

func (r *SandboxSnapshotReconciler) updateSnapshotStatusFromSucceededCommitJob(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot, job *batchv1.Job) error {
	result, found, err := r.getCommitJobResult(ctx, snapshot.Namespace, job.Name)
	if err != nil {
		return err
	}
	digests := map[string]string{}
	if found {
		digests = make(map[string]string, len(result.Containers))
		for _, container := range result.Containers {
			if container.Name == "" || container.Digest == "" {
				continue
			}
			digests[container.Name] = container.Digest
		}
	}

	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.SandboxSnapshot{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Name}, latest); err != nil {
			return err
		}
		if isTerminalSnapshotPhase(latest.Status.Phase) && latest.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed {
			return nil
		}
		for i := range latest.Status.Containers {
			if digest, ok := digests[latest.Status.Containers[i].ContainerName]; ok {
				latest.Status.Containers[i].ImageDigest = digest
			}
		}
		// resume restores rootfs-v1 containers exclusively by digest, so a
		// snapshot published without them can never be resumed once
		// completePause has deleted the pods. The commit result is the only
		// source of those digests and lives only in the commit pod.
		if latest.Status.Format == sandboxv1alpha1.SandboxSnapshotFormatRootfsV1 &&
			latest.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed {
			if missing := containersWithoutDigest(latest.Status.Containers); len(missing) > 0 {
				reason := "CommitResultIncomplete"
				message := fmt.Sprintf("commit job succeeded without image digests for containers: %s", strings.Join(missing, ", "))
				if !found {
					reason = "CommitResultUnavailable"
					message = fmt.Sprintf("commit job succeeded but its result is no longer available; image digests were not recorded for containers: %s", strings.Join(missing, ", "))
				}
				latest.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed
				applySnapshotPhaseConditions(&latest.Status, reason, message)
				return r.Status().Update(ctx, latest)
			}
		}
		if latest.Status.Format == sandboxv1alpha1.SandboxSnapshotFormatQEMUV1 {
			if !found || result.VirtualMachine == nil {
				return fmt.Errorf("successful QEMU commit job did not report virtualMachine result")
			}
			vm := result.VirtualMachine
			latest.Status.VirtualMachine = &sandboxv1alpha1.VirtualMachineSnapshot{
				ImageURI:       vm.ImageURI,
				ImageDigest:    vm.ImageDigest,
				PayloadDigest:  vm.PayloadDigest,
				SizeBytes:      vm.SizeBytes,
				Compression:    vm.Compression,
				ManifestDigest: vm.ManifestDigest,
				Compatibility: sandboxv1alpha1.QEMUCompatibility{
					Architecture:      vm.Compatibility.Architecture,
					QEMUVersion:       vm.Compatibility.QEMUVersion,
					MachineType:       vm.Compatibility.MachineType,
					CPUModel:          vm.Compatibility.CPUModel,
					VCPUs:             vm.Compatibility.VCPUs,
					MemoryBytes:       vm.Compatibility.MemoryBytes,
					QEMUConfigDigest:  vm.Compatibility.QEMUConfigDigest,
					RequiredNodeClass: vm.Compatibility.RequiredNodeClass,
				},
			}
		}
		latest.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseSucceed
		applySnapshotPhaseConditions(&latest.Status, "", "")
		return r.Status().Update(ctx, latest)
	})
}

func containersWithoutDigest(containers []sandboxv1alpha1.ContainerSnapshot) []string {
	var missing []string
	for _, container := range containers {
		if container.ImageDigest == "" {
			missing = append(missing, container.ContainerName)
		}
	}
	return missing
}

func (r *SandboxSnapshotReconciler) getCommitJobResult(ctx context.Context, namespace, jobName string) (*commitJobResult, bool, error) {
	result, found, err := findCommitJobResult(ctx, r.Client, namespace, jobName)
	if err != nil || found {
		return result, found, err
	}
	// The informer cache can lag behind the commit Job status: a Job is
	// reported Succeeded only after its Pod reached a terminal state, but the
	// Pod update may not have reached the cache yet. Reading the Pod from the
	// API server keeps a cache miss from being mistaken for a lost result,
	// which would be an unrecoverable pause failure.
	if r.APIReader == nil {
		return nil, false, nil
	}
	return findCommitJobResult(ctx, r.APIReader, namespace, jobName)
}

func findCommitJobResult(ctx context.Context, reader client.Reader, namespace, jobName string) (*commitJobResult, bool, error) {
	for _, labelKey := range []string{"job-name", "batch.kubernetes.io/job-name"} {
		podList := &corev1.PodList{}
		if err := reader.List(ctx, podList,
			client.InNamespace(namespace),
			client.MatchingLabels{labelKey: jobName},
		); err != nil {
			return nil, false, err
		}
		for i := range podList.Items {
			if result, found, err := snapshotResultFromPod(&podList.Items[i]); found || err != nil {
				return result, found, err
			}
		}
	}
	return nil, false, nil
}

func snapshotResultFromPod(pod *corev1.Pod) (*commitJobResult, bool, error) {
	if pod == nil {
		return nil, false, nil
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != commitJobContainerName || status.State.Terminated == nil {
			continue
		}
		if status.State.Terminated.ExitCode != 0 {
			continue
		}
		message := strings.TrimSpace(status.State.Terminated.Message)
		if message == "" {
			return nil, false, nil
		}
		var result commitJobResult
		if err := json.Unmarshal([]byte(message), &result); err != nil {
			return nil, false, fmt.Errorf("failed to parse commit job termination message from pod %s: %w", pod.Name, err)
		}
		return &result, true, nil
	}
	return nil, false, nil
}

func imageCommitterEnvValue(job *batchv1.Job, name string) string {
	if job == nil {
		return ""
	}
	for _, container := range job.Spec.Template.Spec.Containers {
		if container.Name != commitJobContainerName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == name {
				return env.Value
			}
		}
	}
	return ""
}

func (r *SandboxSnapshotReconciler) getJobName(snapshot *sandboxv1alpha1.SandboxSnapshot) string {
	return fmt.Sprintf("%s-commit", snapshot.Name)
}

func (r *SandboxSnapshotReconciler) getUnpauseJobName(snapshot *sandboxv1alpha1.SandboxSnapshot) string {
	return fmt.Sprintf("%s-unpause", snapshot.Name)
}
