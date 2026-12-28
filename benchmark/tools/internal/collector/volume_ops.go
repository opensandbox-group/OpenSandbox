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
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

const (
	VolumeStoreReadyLabelKey = "fast-sandbox.io/volume-store-ready"
	defaultVolumeStoreRoot   = "/var/lib/fast-sandbox-volumes/store"
)

// VolumeClaimMeta represents parsed fields from a claim's meta.json on the shared volume store.
type VolumeClaimMeta struct {
	Missing       bool   `json:"missing,omitempty"`
	NeedsRecovery bool   `json:"needs_recovery"`
	RawJSON       string `json:"raw_json,omitempty"`
}

// VolumeE2fsckResult holds the exit code and tail output from an offline `e2fsck -fn` check.
type VolumeE2fsckResult struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output,omitempty"`
}

// VolumeStoreHealth summarizes claim directories, staged `.deleting-*` directories, and seed images.
type VolumeStoreHealth struct {
	ClaimCount       int      `json:"claim_count"`
	DeletingDirCount int      `json:"deleting_dir_count"`
	Seeds            []string `json:"seeds,omitempty"`
}

// DeletedFastletInfo captures pre-delete identity and pool baseline for a force-deleted Fastlet Pod.
type DeletedFastletInfo struct {
	PodName         string
	PoolName        string
	NodeName        string
	UID             string
	ExistingPodUIDs map[string]struct{}
}

// VolumeOps provides driver-agnostic cluster and volume-store inspection/fault helpers
// for the opt-in volume-benchmark and volume-fault suites. All store operations execute
// inside an existing firecracker-runtime Pod (firecracker-agent container), which mounts
// the shared volume store via HostToContainer and ships e2fsck without requiring host
// privileged pods or extra Runner Pod mounts.
type VolumeOps struct {
	cfg     Config
	clients *Clients
}

// NewVolumeOps constructs a VolumeOps helper.
func NewVolumeOps(cfg Config, clients *Clients) *VolumeOps {
	cfg.applyDefaults()
	return &VolumeOps{cfg: cfg, clients: clients}
}

func sanitizeClaimSegment(seg string) (string, error) {
	s := strings.TrimSpace(seg)
	if s == "" || strings.Contains(s, "/") || strings.Contains(s, "\\") || s == "." || s == ".." || strings.Contains(s, "..") {
		return "", fmt.Errorf("invalid volume claim/dir segment %q", seg)
	}
	return s, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func (v *VolumeOps) storeRoot(override string) string {
	trimmed := strings.TrimSpace(override)
	if trimmed == "" {
		return defaultVolumeStoreRoot
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "/" || !strings.HasPrefix(cleaned, "/") {
		return defaultVolumeStoreRoot
	}
	return cleaned
}

func (v *VolumeOps) pickRuntimePod(ctx context.Context) (*corev1.Pod, string, error) {
	if v == nil || v.clients == nil || v.clients.Clientset == nil || v.clients.Execer == nil {
		return nil, "", fmt.Errorf("VolumeOps requires kubernetes clientset and pod execer")
	}
	readyNodes, err := v.VolumeReadyNodes(ctx)
	if err != nil {
		return nil, "", err
	}
	if len(readyNodes) == 0 {
		return nil, "", fmt.Errorf("no ready node labeled %s=true found", VolumeStoreReadyLabelKey)
	}
	readyNodeSet := make(map[string]struct{}, len(readyNodes))
	for _, n := range readyNodes {
		readyNodeSet[n] = struct{}{}
	}
	pods, err := listFirecrackerRuntimePods(ctx, v.clients.Clientset, v.cfg.SystemNamespace, v.cfg.ResourceNamespace)
	if err != nil {
		return nil, "", err
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Spec.NodeName < pods[j].Spec.NodeName })
	for i := range pods {
		p := &pods[i]
		if _, ok := readyNodeSet[p.Spec.NodeName]; !ok {
			continue
		}
		if p.DeletionTimestamp == nil && isPodContainersReady(p) {
			ctr := pickRuntimeContainer(p, DefaultFirecrackerAgentContainer, DefaultUblkdContainer)
			return p, ctr, nil
		}
	}
	return nil, "", fmt.Errorf("no ready firecracker-runtime pod found on a node labeled %s=true", VolumeStoreReadyLabelKey)
}

func (v *VolumeOps) execOnRuntimePod(ctx context.Context, script string, timeout time.Duration) (string, string, error) {
	pod, ctr, err := v.pickRuntimePod(ctx)
	if err != nil {
		return "", "", err
	}
	if timeout <= 0 {
		timeout = v.cfg.ExecTimeout
	}
	return execCommand(ctx, v.clients.Execer, pod.Namespace, pod.Name, ctr, []string{"/bin/sh", "-c", script}, timeout)
}

// VolumeReadyNodes returns sorted node names labeled fast-sandbox.io/volume-store-ready=true.
func (v *VolumeOps) VolumeReadyNodes(ctx context.Context) ([]string, error) {
	if v == nil || v.clients == nil || v.clients.Clientset == nil {
		return nil, fmt.Errorf("VolumeOps requires kubernetes clientset")
	}
	list, err := v.clients.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: VolumeStoreReadyLabelKey + "=true",
	})
	if err != nil {
		return nil, fmt.Errorf("list volume-store-ready nodes: %w", err)
	}
	nodes := make([]string, 0, len(list.Items))
	for i := range list.Items {
		n := &list.Items[i]
		if n.Spec.Unschedulable {
			continue
		}
		ready := false
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		if ready {
			nodes = append(nodes, n.Name)
		}
	}
	sort.Strings(nodes)
	return nodes, nil
}

// SandboxUID returns the Kubernetes metadata.uid of the Sandbox CR named sandboxID.
func (v *VolumeOps) SandboxUID(ctx context.Context, sandboxID string) (string, error) {
	if v == nil || v.clients == nil || v.clients.DynamicClient == nil {
		return "", fmt.Errorf("VolumeOps requires dynamic client")
	}
	obj, err := v.clients.DynamicClient.Resource(SandboxGVRV1Alpha2).Namespace(v.cfg.ResourceNamespace).Get(ctx, sandboxID, metav1.GetOptions{})
	if err != nil && apierrors.IsNotFound(err) {
		obj, err = v.clients.DynamicClient.Resource(SandboxGVRV1Alpha1).Namespace(v.cfg.ResourceNamespace).Get(ctx, sandboxID, metav1.GetOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("get sandbox %s uid: %w", sandboxID, err)
	}
	return string(obj.GetUID()), nil
}

// SandboxFastletPod returns the exact assigned Fastlet Pod name from the Sandbox CR status.
func (v *VolumeOps) SandboxFastletPod(ctx context.Context, sandboxID string) (string, error) {
	if v == nil || v.clients == nil || v.clients.DynamicClient == nil {
		return "", fmt.Errorf("VolumeOps requires dynamic client")
	}
	obj, err := v.clients.DynamicClient.Resource(SandboxGVRV1Alpha2).Namespace(v.cfg.ResourceNamespace).Get(ctx, sandboxID, metav1.GetOptions{})
	if err != nil && apierrors.IsNotFound(err) {
		obj, err = v.clients.DynamicClient.Resource(SandboxGVRV1Alpha1).Namespace(v.cfg.ResourceNamespace).Get(ctx, sandboxID, metav1.GetOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("get sandbox %s assigned fastlet pod: %w", sandboxID, err)
	}
	for _, fields := range [][]string{
		{"status", "placement", "fastletName"},
		{"status", "assignment", "fastletPod"},
		{"status", "assignment", "fastletName"},
		{"status", "fastletName"},
		{"status", "assignedPod"},
		{"status", "podName"},
		{"status", "pod"},
	} {
		if pod, found, _ := unstructured.NestedString(obj.Object, fields...); found && strings.TrimSpace(pod) != "" {
			return strings.TrimSpace(pod), nil
		}
	}
	return "", fmt.Errorf("sandbox %s has no assigned fastlet pod in status", sandboxID)
}

// RunE2fsck runs offline read-only `e2fsck -fn` against a claim's disk.ext4 image.
func (v *VolumeOps) RunE2fsck(ctx context.Context, storeRoot, claim string) (*VolumeE2fsckResult, error) {
	safeClaim, err := sanitizeClaimSegment(claim)
	if err != nil {
		return nil, err
	}
	img := path.Join(v.storeRoot(storeRoot), "claims", v.cfg.ResourceNamespace, safeClaim, "disk.ext4")
	script := fmt.Sprintf(`if [ ! -f %s ]; then echo "missing disk.ext4"; printf '\n__E2FSCK_RC__=254\n'; exit 0; fi
e2fsck -fn %s 2>&1
rc=$?
printf '\n__E2FSCK_RC__=%%d\n' "$rc"
exit 0`, shellQuote(img), shellQuote(img))

	stdout, stderr, execErr := v.execOnRuntimePod(ctx, script, 60*time.Second)
	if execErr != nil {
		return nil, fmt.Errorf("exec e2fsck on %s: %w (stderr=%s)", safeClaim, execErr, strings.TrimSpace(stderr))
	}
	rc := -1
	var lines []string
	for _, ln := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(ln, "__E2FSCK_RC__=") {
			if parsed, pErr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(ln, "__E2FSCK_RC__="))); pErr == nil {
				rc = parsed
			}
			continue
		}
		lines = append(lines, ln)
	}
	out := strings.TrimSpace(strings.Join(lines, "\n"))
	if len(out) > 600 {
		out = out[len(out)-600:]
	}
	return &VolumeE2fsckResult{ExitCode: rc, Output: out}, nil
}

// ReadClaimMeta reads and parses meta.json for a claim on the shared volume store.
func (v *VolumeOps) ReadClaimMeta(ctx context.Context, storeRoot, claim string) (*VolumeClaimMeta, error) {
	safeClaim, err := sanitizeClaimSegment(claim)
	if err != nil {
		return nil, err
	}
	metaPath := path.Join(v.storeRoot(storeRoot), "claims", v.cfg.ResourceNamespace, safeClaim, "meta.json")
	script := fmt.Sprintf(`if [ ! -f %s ]; then echo "__MISSING__"; exit 0; fi; cat %s`, shellQuote(metaPath), shellQuote(metaPath))
	stdout, stderr, execErr := v.execOnRuntimePod(ctx, script, 20*time.Second)
	if execErr != nil {
		return nil, fmt.Errorf("read meta.json for %s: %w (stderr=%s)", safeClaim, execErr, strings.TrimSpace(stderr))
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "__MISSING__" || trimmed == "" {
		return &VolumeClaimMeta{Missing: true}, nil
	}
	var parsed struct {
		NeedsRecovery bool `json:"needsRecovery"`
	}
	if jErr := json.Unmarshal([]byte(trimmed), &parsed); jErr != nil {
		return nil, fmt.Errorf("parse meta.json for %s: %w", safeClaim, jErr)
	}
	return &VolumeClaimMeta{
		NeedsRecovery: parsed.NeedsRecovery,
		RawJSON:       trimmed,
	}, nil
}

// ListClaimLeases lists active `*.json` lease files under a claim's leases/ directory.
func (v *VolumeOps) ListClaimLeases(ctx context.Context, storeRoot, claim string) ([]string, error) {
	safeClaim, err := sanitizeClaimSegment(claim)
	if err != nil {
		return nil, err
	}
	leasesDir := path.Join(v.storeRoot(storeRoot), "claims", v.cfg.ResourceNamespace, safeClaim, "leases")
	script := fmt.Sprintf(`if [ ! -d %s ]; then exit 0; fi; ls -1 %s 2>/dev/null | grep '\.json$' || true`, shellQuote(leasesDir), shellQuote(leasesDir))
	stdout, stderr, execErr := v.execOnRuntimePod(ctx, script, 20*time.Second)
	if execErr != nil {
		return nil, fmt.Errorf("list leases for %s: %w (stderr=%s)", safeClaim, execErr, strings.TrimSpace(stderr))
	}
	var leases []string
	for _, ln := range strings.Split(stdout, "\n") {
		if f := strings.TrimSpace(ln); f != "" {
			leases = append(leases, f)
		}
	}
	sort.Strings(leases)
	return leases, nil
}

// ClaimExists reports whether a claim or staged `.deleting-*` directory exists in the resource namespace.
func (v *VolumeOps) ClaimExists(ctx context.Context, storeRoot, name string) (bool, error) {
	safeName, err := sanitizeClaimSegment(name)
	if err != nil {
		return false, err
	}
	dir := path.Join(v.storeRoot(storeRoot), "claims", v.cfg.ResourceNamespace, safeName)
	script := fmt.Sprintf(`if [ -e %s ]; then echo YES; else echo NO; fi`, shellQuote(dir))
	stdout, stderr, execErr := v.execOnRuntimePod(ctx, script, 20*time.Second)
	if execErr != nil {
		return false, fmt.Errorf("stat %s: %w (stderr=%s)", safeName, execErr, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout) == "YES", nil
}

// RemoveClaimDir removes a test claim or `.deleting-*` directory from the shared volume store.
func (v *VolumeOps) RemoveClaimDir(ctx context.Context, storeRoot, name string) error {
	safeName, err := sanitizeClaimSegment(name)
	if err != nil {
		return err
	}
	dir := path.Join(v.storeRoot(storeRoot), "claims", v.cfg.ResourceNamespace, safeName)
	script := fmt.Sprintf(`rm -rf %s`, shellQuote(dir))
	_, stderr, execErr := v.execOnRuntimePod(ctx, script, 30*time.Second)
	if execErr != nil {
		return fmt.Errorf("remove claim dir %s: %w (stderr=%s)", safeName, execErr, strings.TrimSpace(stderr))
	}
	return nil
}

// StoreHealth counts claim dirs, `.deleting-*` dirs, and lists `.seeds` images on the volume store.
func (v *VolumeOps) StoreHealth(ctx context.Context, storeRoot string) (*VolumeStoreHealth, error) {
	root := v.storeRoot(storeRoot)
	nsDir := path.Join(root, "claims", v.cfg.ResourceNamespace)
	seedDir := path.Join(root, ".seeds")
	script := fmt.Sprintf(`
claims=0
del=0
if [ -d %s ]; then
  for e in $(ls -1A %s 2>/dev/null); do
    case "$e" in
      .deleting-*) del=$((del + 1)) ;;
      .*) ;;
      *) claims=$((claims + 1)) ;;
    esac
  done
fi
echo "CLAIMS=$claims"
echo "DELETING=$del"
if [ -d %s ]; then
  for s in $(ls -1 %s 2>/dev/null | grep '\.seed$' | sort); do
    echo "SEED=$s"
  done
fi`, shellQuote(nsDir), shellQuote(nsDir), shellQuote(seedDir), shellQuote(seedDir))

	stdout, stderr, execErr := v.execOnRuntimePod(ctx, script, 20*time.Second)
	if execErr != nil {
		return nil, fmt.Errorf("inspect store health: %w (stderr=%s)", execErr, strings.TrimSpace(stderr))
	}
	h := &VolumeStoreHealth{}
	for _, ln := range strings.Split(stdout, "\n") {
		ln = strings.TrimSpace(ln)
		switch {
		case strings.HasPrefix(ln, "CLAIMS="):
			h.ClaimCount, _ = strconv.Atoi(strings.TrimPrefix(ln, "CLAIMS="))
		case strings.HasPrefix(ln, "DELETING="):
			h.DeletingDirCount, _ = strconv.Atoi(strings.TrimPrefix(ln, "DELETING="))
		case strings.HasPrefix(ln, "SEED="):
			h.Seeds = append(h.Seeds, strings.TrimPrefix(ln, "SEED="))
		}
	}
	return h, nil
}

// InjectOrphanArtifacts creates backdated stale vs. fresh foreign `rw.json` leases and
// `.deleting-*` directories to test NodeJanitor's periodic ReconcileOrphans sweep.
func (v *VolumeOps) InjectOrphanArtifacts(
	ctx context.Context,
	storeRoot, staleClaim, freshClaim, staleDeleting, freshDeleting, fakeNode string,
	staleAge, freshAge time.Duration,
) error {
	for _, seg := range []string{staleClaim, freshClaim, staleDeleting, freshDeleting} {
		if _, err := sanitizeClaimSegment(seg); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	tStale := now.Add(-staleAge)
	tFresh := now.Add(-freshAge)

	makeLease := func(uidPrefix string, ts time.Time) (string, error) {
		rec := map[string]any{
			"sandboxUID":         uidPrefix + "-0000-4000-8000-000000000001",
			"sandboxName":        "fsb-dead-" + uidPrefix,
			"instanceGeneration": 1,
			"assignmentAttempt":  1,
			"runtimeInstanceId":  uidPrefix + "-0000-4000-8000-000000000002",
			"fastletPodUid":      uidPrefix + "-0000-4000-8000-000000000003",
			"node":               fakeNode,
			"cacheType":          "Unsafe",
			"state":              "Running",
			"epoch":              1,
			"updatedAt":          ts.Format(time.RFC3339),
		}
		b, err := json.Marshal(rec)
		return string(b), err
	}
	staleJSON, err := makeLease("dead0001", tStale)
	if err != nil {
		return err
	}
	freshJSON, err := makeLease("dead0002", tFresh)
	if err != nil {
		return err
	}

	nsDir := path.Join(v.storeRoot(storeRoot), "claims", v.cfg.ResourceNamespace)
	pStaleLease := path.Join(nsDir, staleClaim, "leases", "rw.json")
	pFreshLease := path.Join(nsDir, freshClaim, "leases", "rw.json")
	pStaleDir := path.Join(nsDir, staleDeleting)
	pFreshDir := path.Join(nsDir, freshDeleting)

	staleTouch := tStale.Format("200601021504.05")
	freshTouch := tFresh.Format("200601021504.05")

	script := fmt.Sprintf(`set -e
mkdir -p %s %s %s %s
printf '%%s\n' %s > %s
TZ=UTC touch -t %s %s
printf '%%s\n' %s > %s
TZ=UTC touch -t %s %s
: > %s/lock
echo "staged-deleting-test" > %s/marker.txt
TZ=UTC touch -t %s %s
: > %s/lock
echo "staged-deleting-test" > %s/marker.txt
TZ=UTC touch -t %s %s`,
		shellQuote(path.Dir(pStaleLease)),
		shellQuote(path.Dir(pFreshLease)),
		shellQuote(pStaleDir),
		shellQuote(pFreshDir),
		shellQuote(staleJSON), shellQuote(pStaleLease), staleTouch, shellQuote(pStaleLease),
		shellQuote(freshJSON), shellQuote(pFreshLease), freshTouch, shellQuote(pFreshLease),
		shellQuote(pStaleDir), shellQuote(pStaleDir), staleTouch, shellQuote(pStaleDir),
		shellQuote(pFreshDir), shellQuote(pFreshDir), freshTouch, shellQuote(pFreshDir),
	)
	_, stderr, execErr := v.execOnRuntimePod(ctx, script, 25*time.Second)
	if execErr != nil {
		return fmt.Errorf("inject orphan volume artifacts: %w (stderr=%s)", execErr, strings.TrimSpace(stderr))
	}
	return nil
}

// ForceDeleteFastletPod captures pool/UID baseline for podName and immediately force-deletes
// (gracePeriodSeconds=0) that exact Fastlet Pod.
func (v *VolumeOps) ForceDeleteFastletPod(ctx context.Context, podName string) (*DeletedFastletInfo, error) {
	if v == nil || v.clients == nil || v.clients.Clientset == nil {
		return nil, fmt.Errorf("VolumeOps requires kubernetes clientset")
	}
	podName = strings.TrimSpace(podName)
	if podName == "" {
		return nil, fmt.Errorf("fastlet pod name must be non-empty")
	}
	pod, err := v.clients.Clientset.CoreV1().Pods(v.cfg.ResourceNamespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get fastlet pod %s before force-delete: %w", podName, err)
	}
	info := &DeletedFastletInfo{
		PodName:         pod.Name,
		PoolName:        strings.TrimSpace(pod.Labels["fast-sandbox.io/pool"]),
		NodeName:        pod.Spec.NodeName,
		UID:             string(pod.UID),
		ExistingPodUIDs: map[string]struct{}{string(pod.UID): {}},
	}
	selector := "fast-sandbox.io/pool"
	if info.PoolName != "" {
		selector = "fast-sandbox.io/pool=" + info.PoolName
	}
	if pods, lErr := v.clients.Clientset.CoreV1().Pods(v.cfg.ResourceNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	}); lErr == nil {
		for i := range pods.Items {
			p := &pods.Items[i]
			if p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning && isPodContainersReady(p) {
				info.ExistingPodUIDs[string(p.UID)] = struct{}{}
			}
		}
	}
	zero := int64(0)
	if err := v.clients.Clientset.CoreV1().Pods(v.cfg.ResourceNamespace).Delete(ctx, podName, metav1.DeleteOptions{
		GracePeriodSeconds: &zero,
	}); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("force-delete fastlet pod %s: %w", podName, err)
	}
	return info, nil
}

// WaitFastletReplacementReady polls the exact pool of the force-deleted Fastlet Pod until a brand-new
// replacement Fastlet Pod (distinct UID and name from pre-delete pods) is Ready and the pool has
// returned to at least its pre-delete Ready pod count.
func (v *VolumeOps) WaitFastletReplacementReady(ctx context.Context, killed *DeletedFastletInfo, timeout time.Duration) error {
	if v == nil || v.clients == nil || v.clients.Clientset == nil {
		return fmt.Errorf("VolumeOps requires kubernetes clientset")
	}
	if killed == nil || strings.TrimSpace(killed.PodName) == "" {
		return fmt.Errorf("killed fastlet info is required")
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	selector := "fast-sandbox.io/pool"
	if killed.PoolName != "" {
		selector = "fast-sandbox.io/pool=" + killed.PoolName
	}
	minReady := max(len(killed.ExistingPodUIDs), 2)

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		pods, err := v.clients.Clientset.CoreV1().Pods(v.cfg.ResourceNamespace).List(waitCtx, metav1.ListOptions{
			LabelSelector: selector,
		})
		if err == nil {
			readyCount := 0
			newReadyCount := 0
			for i := range pods.Items {
				p := &pods.Items[i]
				if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || !isPodContainersReady(p) {
					continue
				}
				uid := string(p.UID)
				if uid == killed.UID || p.Name == killed.PodName {
					continue
				}
				readyCount++
				if _, existed := killed.ExistingPodUIDs[uid]; !existed {
					newReadyCount++
				}
			}
			if newReadyCount >= 1 && readyCount >= minReady {
				return nil
			}
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("timed out waiting for replacement fastlet pod in selector %q (need >=1 new ready and >=%d total ready): %w", selector, minReady, waitCtx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

// RestartController triggers a rolling restart of deploymentName in SystemNamespace and waits for rollout completion.
func (v *VolumeOps) RestartController(ctx context.Context, deploymentName string, timeout time.Duration) error {
	if v == nil || v.clients == nil || v.clients.Clientset == nil {
		return fmt.Errorf("VolumeOps requires kubernetes clientset")
	}
	if strings.TrimSpace(deploymentName) == "" {
		deploymentName = "fast-sandbox-controller"
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	depClient := v.clients.Clientset.AppsV1().Deployments(v.cfg.SystemNamespace)
	patch := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]string{
						"kubectl.kubernetes.io/restartedAt": time.Now().UTC().Format(time.RFC3339),
					},
				},
			},
		},
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	updated, err := depClient.Patch(ctx, deploymentName, types.StrategicMergePatchType, raw, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("restart deployment %s/%s: %w", v.cfg.SystemNamespace, deploymentName, err)
	}
	targetGen := updated.Generation

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		cur, gErr := depClient.Get(waitCtx, deploymentName, metav1.GetOptions{})
		if gErr == nil {
			desired := int32(1)
			if cur.Spec.Replicas != nil {
				desired = *cur.Spec.Replicas
			}
			if cur.Status.ObservedGeneration >= targetGen &&
				cur.Status.UpdatedReplicas >= desired &&
				cur.Status.ReadyReplicas >= desired &&
				cur.Status.AvailableReplicas >= desired {
				return nil
			}
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("timed out waiting for deployment %s/%s rollout: %w", v.cfg.SystemNamespace, deploymentName, waitCtx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

// ScrapeNodeMetrics best-effort scrapes Prometheus text metrics from http://<nodeInternalIP>:<port>/metrics
// on every volume-ready node (for example, JuiceFS :9567/metrics). Returns node -> raw metric text.
func (v *VolumeOps) ScrapeNodeMetrics(ctx context.Context, port int) map[string]string {
	if v == nil || v.clients == nil || v.clients.Clientset == nil || port <= 0 {
		return nil
	}
	list, err := v.clients.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: VolumeStoreReadyLabelKey + "=true",
	})
	if err != nil {
		return nil
	}
	hc := &http.Client{Timeout: 4 * time.Second}
	out := make(map[string]string, len(list.Items))
	for i := range list.Items {
		n := &list.Items[i]
		var ip string
		for _, addr := range n.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP && addr.Address != "" {
				ip = addr.Address
				break
			}
		}
		if ip == "" {
			continue
		}
		req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s:%d/metrics", ip, port), nil)
		if rErr != nil {
			continue
		}
		resp, dErr := hc.Do(req)
		if dErr != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && len(body) > 0 {
			out[n.Name] = string(body)
		}
	}
	return out
}
