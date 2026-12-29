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

package checkpointagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	terminalScratchMarker = ".terminal-scratch-v1.json"
	terminalScratchReview = "sandbox.opensandbox.io/terminal-scratch-review"
)

// Kept outside checkpoint so this enrollment is not copied into artifacts.
// The scratch filesystem is writable only by the agent and trusted runtime.
type terminalScratchEnrollment struct {
	Owner      PublicationOwner `json:"owner"`
	SourcePod  string           `json:"sourcePod"`
	SourceUID  string           `json:"sourceUID"`
	SourceTask string           `json:"sourceTask"`
	SandboxID  string           `json:"sandboxID"`
}

func createTerminalScratch(dir string, owner PublicationOwner, snapshot *sandboxv1alpha1.SandboxSnapshot, sandboxID string) error {
	if err := validateRealDirectoryAncestors(filepath.Dir(dir)); err != nil {
		return err
	}
	for _, root := range []string{owner.ArtifactRoot, owner.ResolverRoot, owner.LeaseRoot} {
		if err := rejectPersistentRootInScratch(owner.ScratchRoot, root); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return err
	}
	// Never enroll a preexisting checkpoint directory.
	if err := os.Mkdir(dir, 0o750); err != nil {
		return err
	}
	annotations := snapshot.GetAnnotations()
	enrollment := terminalScratchEnrollment{Owner: owner, SourcePod: annotations[ClaimSourcePodAnnotation], SourceUID: annotations[ClaimSourceUIDAnnotation], SourceTask: annotations[ClaimSourceTaskAnnotation], SandboxID: sandboxID}
	file, err := os.OpenFile(filepath.Join(filepath.Dir(dir), terminalScratchMarker), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	writeErr := json.NewEncoder(file).Encode(enrollment)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return syncPublicationDirectories(filepath.Dir(dir))
}

func rejectPersistentRootInScratch(scratchRoot, persistentRoot string) error {
	if strings.TrimSpace(persistentRoot) == "" {
		return nil
	}
	absolute, err := filepath.Abs(persistentRoot)
	if err != nil {
		return err
	}
	if err := validateRealDirectoryAncestors(absolute); err != nil {
		return err
	}
	relative, err := filepath.Rel(scratchRoot, absolute)
	if err != nil {
		return nil // Different volumes cannot share a checkpoint subtree.
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) >= 2 && parts[0] != ".." && strings.EqualFold(parts[1], "checkpoint") {
		return errors.New("persistent publication root overlaps checkpoint scratch")
	}
	return nil
}

func (a *Agent) terminalScratchPersistentRoots() []string {
	roots := []string{a.RestoreArtifactRoot}
	switch store := a.ArtifactStore.(type) {
	case *FileArtifactStore:
		if store != nil {
			roots = append(roots, store.RootDir)
		}
	case *OCIFileArtifactStore:
		if store != nil && store.FileArtifactStore != nil {
			roots = append(roots, store.RootDir)
		}
	}
	if a.RestoreLeaseEvidence != nil {
		roots = append(roots, a.RestoreLeaseEvidence.LeaseRoot)
	}
	return roots
}

func loadTerminalScratch(root, uid string) (terminalScratchEnrollment, error) {
	var enrollment terminalScratchEnrollment
	if !artifactKeyPattern.MatchString(uid) || uid == "." || uid == ".." {
		return enrollment, errors.New("invalid terminal scratch UID")
	}
	if err := validateRealDirectoryAncestors(root); err != nil {
		return enrollment, err
	}
	marker := filepath.Join(root, uid, terminalScratchMarker)
	if err := validateCleanupPath(root, marker, false); err != nil {
		return enrollment, err
	}
	file, err := os.Open(marker)
	if err != nil {
		return enrollment, err
	}
	defer file.Close()
	const maxBytes = 32 * 1024
	raw := &io.LimitedReader{R: file, N: maxBytes + 1}
	decoder := json.NewDecoder(raw)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&enrollment); err != nil || decoder.Decode(new(any)) != io.EOF || raw.N == 0 {
		return enrollment, errors.New("invalid terminal scratch enrollment")
	}
	if enrollment.Owner.Identity.CRUID != uid || enrollment.Owner.ScratchRoot != root || enrollment.SourcePod == "" || enrollment.SourceUID == "" || enrollment.SourceTask == "" {
		return enrollment, errors.New("terminal scratch enrollment identity does not match")
	}
	return enrollment, nil
}

func terminalScratchPhase(snapshot *sandboxv1alpha1.SandboxSnapshot) bool {
	return snapshot.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseSucceed || snapshot.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseFailed
}

func (a *Agent) cleanupTerminalScratch(ctx context.Context, observed *sandboxv1alpha1.SandboxSnapshot) error {
	if !a.acceptsSnapshot(observed) || observed.Annotations[ClaimNodeAnnotation] != a.NodeName {
		return nil
	}
	if a.APIReader == nil || a.Client == nil {
		return errors.New("terminal scratch cleanup requires a non-cached Kubernetes reader and client")
	}
	root, err := filepath.Abs(a.scratchDir())
	if err != nil {
		return err
	}
	uid := string(observed.UID)
	if _, err := loadTerminalScratch(root, uid); err != nil {
		return ignoreMissingScratch(err)
	}
	unlock, err := acquireCleanupLock(ctx, root, uid)
	if err != nil {
		return err
	}
	defer unlock()
	current := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.APIReader.Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if current.UID != observed.UID || current.Generation != observed.Generation || !current.DeletionTimestamp.IsZero() || !terminalScratchPhase(current) || current.Spec.Policy.Type != sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot || !a.acceptsSnapshot(current) || current.Annotations[ClaimNodeAnnotation] != a.NodeName {
		return nil
	}
	return a.reapTerminalScratch(ctx, root, uid, current)
}

func (a *Agent) sweepTerminalScratch(ctx context.Context) error {
	if !a.CleanupTerminalScratch {
		return nil
	}
	if a.APIReader == nil || a.Client == nil {
		return errors.New("terminal scratch sweep requires a non-cached Kubernetes reader and client")
	}
	root, err := filepath.Abs(a.scratchDir())
	if err != nil {
		return err
	}
	if err := validateRealDirectoryAncestors(root); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return ignoreMissingScratch(err)
	}
	var scanErr error
	var candidates []string
	for _, entry := range entries {
		if !entry.IsDir() || !artifactKeyPattern.MatchString(entry.Name()) {
			continue
		}
		uid := entry.Name()
		// An enrolled target may be absent after unlink but before a successful fsync.
		enrollment, err := loadTerminalScratch(root, uid)
		if err != nil {
			scanErr = errors.Join(scanErr, ignoreMissingScratch(err))
			continue
		}
		if enrollment.Owner.NodeName == a.NodeName && (a.Namespace == "" || a.Namespace == enrollment.Owner.Namespace) {
			candidates = append(candidates, uid)
		}
	}
	if len(candidates) == 0 {
		return scanErr
	}
	// List after enrollment enumeration. A deleted Kubernetes UID cannot be
	// reused, so it stays absent for the lifetime of this sweep.
	var snapshots sandboxv1alpha1.SandboxSnapshotList
	if err := a.APIReader.List(ctx, &snapshots); err != nil {
		return errors.Join(scanErr, fmt.Errorf("list snapshots across all namespaces for terminal scratch sweep: %w", err))
	}
	if snapshots.Continue != "" {
		return errors.Join(scanErr, errors.New("incomplete cluster-wide snapshot list; terminal scratch sweep skipped"))
	}
	byUID := make(map[string]*sandboxv1alpha1.SandboxSnapshot, len(snapshots.Items))
	for i := range snapshots.Items {
		snapshot := &snapshots.Items[i]
		byUID[string(snapshot.UID)] = snapshot
	}
	for _, uid := range candidates {
		if err := ctx.Err(); err != nil {
			return errors.Join(scanErr, err)
		}
		if snapshot := byUID[uid]; snapshot != nil {
			if snapshot.Spec.Policy.Type == sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot && terminalScratchPhase(snapshot) && snapshot.DeletionTimestamp.IsZero() {
				scanErr = errors.Join(scanErr, a.cleanupTerminalScratch(ctx, snapshot))
			}
			continue
		}
		unlock, err := acquireCleanupLock(ctx, root, uid)
		if err == nil {
			err = a.reapTerminalScratch(ctx, root, uid, nil)
			unlock()
		}
		if err != nil {
			scanErr = errors.Join(scanErr, fmt.Errorf("reap orphan checkpoint scratch %s: %w", uid, err))
		}
	}
	return scanErr
}

func (a *Agent) runTerminalScratchSweep(ctx context.Context) error {
	for {
		scanCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err := a.sweepTerminalScratch(scanCtx)
		cancel()
		if err == nil || ctx.Err() != nil {
			return nil
		}
		log.FromContext(ctx).Error(err, "terminal checkpoint scratch sweep incomplete; retrying")
		timer := time.NewTimer(time.Minute)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func ignoreMissingScratch(err error) error {
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Caller holds the node-local UID lock. A nil current is allowed only after a
// successful cluster-wide non-cached lookup positively excludes the UID.
func (a *Agent) reapTerminalScratch(ctx context.Context, root, uid string, current *sandboxv1alpha1.SandboxSnapshot) error {
	enrollment, err := loadTerminalScratch(root, uid)
	if err != nil {
		return ignoreMissingScratch(err)
	}
	owner := enrollment.Owner
	if owner.NodeName != a.NodeName {
		return nil
	}
	if current != nil {
		annotations := current.GetAnnotations()
		if owner.Namespace != current.Namespace || owner.SnapshotName != current.Name || owner.Identity.Generation != current.Generation || owner.Identity.OperationID != annotations[ClaimOperationAnnotation] || enrollment.SourcePod != annotations[ClaimSourcePodAnnotation] || enrollment.SourceUID != annotations[ClaimSourceUIDAnnotation] || enrollment.SourceTask != annotations[ClaimSourceTaskAnnotation] {
			return errors.New("terminal scratch enrollment differs from snapshot claim")
		}
	}
	path := filepath.Join(uid, "checkpoint")
	for _, persistentRoot := range a.terminalScratchPersistentRoots() {
		if err := rejectPersistentRootInScratch(root, persistentRoot); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(filepath.Join(root, path)); os.IsNotExist(err) {
		// Retry the sync even if a previous attempt already unlinked the tree.
		syncDirectories := a.cleanupSync
		if syncDirectories == nil {
			syncDirectories = syncPublicationDirectories
		}
		return syncDirectories(filepath.Join(root, uid))
	} else if err != nil {
		return err
	}
	journal := PublicationJournal{RootDir: filepath.Join(root, ".publications")}
	record, err := journal.Load(ctx, owner.Identity)
	if err != nil || record.Owner != owner || !record.PublisherFinished {
		if err := a.retainTerminalScratch(ctx, current, "writer-not-confirmed"); err != nil {
			return err
		}
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("read terminal scratch writer record: %w", err)
		}
		return nil
	}
	if record.CleanupStarted || record.CleanupComplete {
		return nil
	}
	if current == nil || current.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseFailed {
		alive, err := a.terminalScratchSourceAlive(ctx, enrollment)
		if !alive {
			return errors.Join(err, a.retainTerminalScratch(ctx, current, "source-recovery-not-confirmed"))
		}
	}
	return removeOwnedPathsWithSync(ctx, root, []ownedCleanupPath{{path: path, directory: true}}, a.cleanupSync)
}

func (a *Agent) retainTerminalScratch(ctx context.Context, current *sandboxv1alpha1.SandboxSnapshot, reason string) error {
	if current == nil {
		return nil
	}
	log.FromContext(ctx).V(1).Info("retaining terminal checkpoint scratch", "snapshot", client.ObjectKeyFromObject(current), "reason", reason)
	if current.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseFailed || current.Annotations[terminalScratchReview] == reason {
		return nil
	}
	base := current.DeepCopy()
	current.Annotations[terminalScratchReview] = reason
	return a.Client.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (a *Agent) terminalScratchSourceAlive(ctx context.Context, enrollment terminalScratchEnrollment) (bool, error) {
	if enrollment.SandboxID == "" {
		return false, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	key := client.ObjectKey{Namespace: enrollment.Owner.Namespace, Name: enrollment.SourcePod}
	pod := &corev1.Pod{}
	if err := a.APIReader.Get(probeCtx, key, pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !pod.DeletionTimestamp.IsZero() || pod.Spec.NodeName != a.NodeName || string(pod.UID) != enrollment.SourceUID || pod.Spec.HostNetwork || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return false, nil
	}
	task, err := runningTaskID(pod)
	if err != nil {
		for _, container := range pod.Status.ContainerStatuses {
			if container.ContainerID == "containerd://"+enrollment.SourceTask && container.State.Terminated != nil {
				return false, nil
			}
		}
		return false, errors.New("original checkpoint source workload is not yet observable")
	}
	if task != enrollment.SourceTask {
		return false, nil
	}
	ip := net.ParseIP(pod.Status.PodIP)
	if pod.Status.Phase != corev1.PodRunning || ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return false, errors.New("original checkpoint source has no usable Pod IP yet")
	}
	runtime := a.terminalScratchCRI
	if runtime == nil {
		resolver, err := dialCRISandboxResolver(probeCtx, a.containerdSocket())
		if err != nil {
			return false, err
		}
		defer resolver.Close()
		runtime = resolver.client
	}
	matches, err := terminalScratchRuntimeMatches(probeCtx, runtime, enrollment, ip)
	if !matches {
		return false, err
	}
	var token string
	for _, env := range pod.Spec.Containers[0].Env {
		if env.Name == "EXECD_ACCESS_TOKEN" {
			if env.ValueFrom != nil || strings.Contains(env.Value, "$(") {
				return false, nil // Do not dereference credentials or guess a kubelet-expanded value.
			}
			token = env.Value
		}
	}
	probe := a.terminalScratchProbe
	if probe == nil {
		probe = pingTerminalScratchSource
	}
	if !probe(probeCtx, ip.String(), token) {
		return false, errors.New("original checkpoint source did not pass execd ping")
	}
	return terminalScratchRuntimeMatches(probeCtx, runtime, enrollment, ip)
}

func terminalScratchRuntimeMatches(ctx context.Context, runtime criapi.RuntimeServiceClient, enrollment terminalScratchEnrollment, ip net.IP) (bool, error) {
	response, err := runtime.PodSandboxStatus(ctx, &criapi.PodSandboxStatusRequest{PodSandboxId: enrollment.SandboxID})
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read original checkpoint CRI sandbox: %w", err)
	}
	sandbox := response.GetStatus()
	metadata := sandbox.GetMetadata()
	if sandbox.GetId() != enrollment.SandboxID || metadata.GetUid() != enrollment.SourceUID || metadata.GetName() != enrollment.SourcePod || metadata.GetNamespace() != enrollment.Owner.Namespace {
		return false, nil
	}
	if sandbox.GetState() != criapi.PodSandboxState_SANDBOX_READY || !ip.Equal(net.ParseIP(sandbox.GetNetwork().GetIp())) {
		return false, errors.New("original checkpoint CRI sandbox not ready at the recorded Pod IP")
	}
	containers, err := runtime.ListContainers(ctx, &criapi.ListContainersRequest{Filter: &criapi.ContainerFilter{Id: enrollment.SourceTask, PodSandboxId: enrollment.SandboxID}})
	if err != nil {
		return false, fmt.Errorf("read original checkpoint CRI workload: %w", err)
	}
	for _, container := range containers.GetContainers() {
		if container.GetId() == enrollment.SourceTask && container.GetPodSandboxId() == enrollment.SandboxID {
			return container.GetState() == criapi.ContainerState_CONTAINER_RUNNING, nil
		}
	}
	return false, nil
}

var terminalScratchHTTPClient = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true}, // Do not proxy node-local health probes.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func pingTerminalScratchSource(ctx context.Context, ip, token string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip, "44772")+"/ping", nil)
	if err != nil {
		return false
	}
	if token != "" {
		req.Header.Set("X-EXECD-ACCESS-TOKEN", token)
	}
	response, err := terminalScratchHTTPClient.Do(req)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode >= 200 && response.StatusCode < 300
}
