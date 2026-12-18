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

package runner

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
)

const (
	DefaultRunnerPodName            = "opensandbox-bench-runner"
	DefaultRunnerServiceAccountName = "opensandbox-bench-runner"
	DefaultRunnerContainerName      = "runner"
	DefaultRemoteBinaryPath         = "/tmp/opensandbox-bench"
	DefaultRemoteProfilePath        = "/tmp/bench-profile.yaml"
	DefaultRemoteAPIKeyPath         = "/tmp/.opensandbox-api-key"
	DefaultRemoteBundleDir          = "/tmp/run-bundle"
	FirecrackerNodeLabelKey         = "fast-sandbox.io/firecracker-node"
	RunnerPodLabelKey               = "bench.opensandbox.io/runner"
	RunnerSpecHashAnnotation        = "bench.opensandbox.io/runner-spec-hash"
)

// ExecRequest describes a single command executed inside a container via pods/exec.
type ExecRequest struct {
	Namespace string
	PodName   string
	Container string
	Command   []string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
}

// PodExecer abstracts Kubernetes pods/exec streaming so K8sRunner can be unit-tested without a live API server.
type PodExecer interface {
	Exec(ctx context.Context, req ExecRequest) error
}

// SPDYPodExecer implements PodExecer using client-go SPDY remotecommand.
type SPDYPodExecer struct {
	RestConfig *rest.Config
	Clientset  kubernetes.Interface
}

func (e *SPDYPodExecer) Exec(ctx context.Context, req ExecRequest) error {
	if e.RestConfig == nil || e.Clientset == nil {
		return fmt.Errorf("SPDYPodExecer requires non-nil RestConfig and Clientset")
	}
	postReq := e.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(req.PodName).
		Namespace(req.Namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: req.Container,
			Command:   req.Command,
			Stdin:     req.Stdin != nil,
			Stdout:    req.Stdout != nil,
			Stderr:    req.Stderr != nil,
			TTY:       false,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(e.RestConfig, http.MethodPost, postReq.URL())
	if err != nil {
		return fmt.Errorf("create SPDY executor: %w", err)
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  req.Stdin,
		Stdout: req.Stdout,
		Stderr: req.Stderr,
	})
}

// K8sRunner implements RemoteRunner using client-go and pods/exec streaming.
type K8sRunner struct {
	Clientset                   kubernetes.Interface
	Execer                      PodExecer
	Logger                      *slog.Logger
	PollInterval                time.Duration
	ReadyTimeout                time.Duration
	DeleteTimeout               time.Duration
	ExtractLimits               ExtractLimits
	RequireRunnerServiceAccount bool
	UploadChunkSize             int
	UploadMaxRetries            int
	UploadRetryDelay            time.Duration
}

func (r *K8sRunner) logger() *slog.Logger {
	if r != nil && r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

func (r *K8sRunner) uploadChunkSize() int {
	if r != nil && r.UploadChunkSize > 0 {
		return r.UploadChunkSize
	}
	return DefaultUploadChunkSize
}

func (r *K8sRunner) uploadMaxRetries() int {
	if r != nil && r.UploadMaxRetries > 0 {
		return r.UploadMaxRetries
	}
	return DefaultUploadMaxRetries
}

func (r *K8sRunner) uploadRetryDelay() time.Duration {
	if r != nil && r.UploadRetryDelay > 0 {
		return r.UploadRetryDelay
	}
	return DefaultUploadRetryDelay
}

func NewK8sRunner(kc *KubeClients, log *slog.Logger) *K8sRunner {
	if log == nil {
		log = slog.Default()
	}
	return &K8sRunner{
		Clientset: kc.Clientset,
		Execer: &SPDYPodExecer{
			RestConfig: kc.RestConfig,
			Clientset:  kc.Clientset,
		},
		Logger:                      log,
		PollInterval:                500 * time.Millisecond,
		ReadyTimeout:                2 * time.Minute,
		DeleteTimeout:               30 * time.Second,
		ExtractLimits:               DefaultExtractLimits(),
		RequireRunnerServiceAccount: true,
	}
}

// EnsureRunnerPod ensures the benchmark namespace exists and launches a fresh, per-invocation
// Runner Pod matching the profile so concurrent runs never share credentials, binaries, or bundles.
// If readiness fails, it best-effort deletes the pod to avoid orphaning it.
func (r *K8sRunner) EnsureRunnerPod(ctx context.Context, prof *profile.BenchmarkProfile) (string, error) {
	ns := prof.Environment.BenchNamespace
	if ns == "" {
		ns = "opensandbox-bench"
	}
	if err := r.ensureNamespace(ctx, ns); err != nil {
		return "", err
	}

	podName, err := generateRunnerPodName()
	if err != nil {
		return "", err
	}
	if err := r.createRunnerPod(ctx, ns, podName, prof); err != nil {
		return "", err
	}

	if err := r.waitForPodReady(ctx, ns, podName); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if delErr := r.DeleteRunnerPod(cleanupCtx, ns, podName); delErr != nil {
			r.logger().Warn("failed to clean up unready runner pod", "namespace", ns, "pod", podName, "error", delErr)
		}
		return "", err
	}
	return podName, nil
}

// EgressEchoServiceName returns the deterministic ClusterIP Service name for podName's
// egress-scale in-guest echo server, truncated to the 63-char RFC 1123 label limit.
func EgressEchoServiceName(podName string) string {
	svcName := podName + "-echo"
	if len(svcName) > 63 {
		svcName = svcName[:58] + "-echo"
	}
	return svcName
}

// EnsureEgressEchoServiceWithClient ensures podName carries the runner selector label
// and creates or reconciles a ClusterIP Service on port 80 forwarding to targetPort
// on podName inside ns.
func EnsureEgressEchoServiceWithClient(ctx context.Context, clientset kubernetes.Interface, ns, podName string, targetPort int, logger *slog.Logger) (svcName, host string, err error) {
	if clientset == nil {
		return "", "", fmt.Errorf("egress echo service requires kubernetes clientset")
	}
	podName = strings.TrimSpace(podName)
	if podName == "" {
		return "", "", fmt.Errorf("pod name must be non-empty")
	}
	if ns == "" {
		ns = "opensandbox-bench"
	}
	if targetPort <= 0 {
		targetPort = 18088
	}
	if existingPod, getErr := clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{}); getErr == nil {
		if existingPod.Labels[RunnerPodLabelKey] != podName {
			if patchErr := ensureRunnerPodLabelWithClient(ctx, clientset, ns, podName, logger); patchErr != nil {
				return "", "", patchErr
			}
		}
	} else if !apierrors.IsNotFound(getErr) {
		return "", "", fmt.Errorf("get runner pod %s/%s: %w", ns, podName, getErr)
	}

	svcName = EgressEchoServiceName(podName)
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "opensandbox-bench-egress-echo",
				"app.kubernetes.io/managed-by": "opensandbox-bench",
				RunnerPodLabelKey:              podName,
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			Selector: map[string]string{
				RunnerPodLabelKey: podName,
			},
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Protocol:   corev1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromInt(targetPort),
				},
			},
		},
	}
	if _, err := clientset.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", "", fmt.Errorf("create egress echo service %s/%s: %w", ns, svcName, err)
		}
		existing, getErr := clientset.CoreV1().Services(ns).Get(ctx, svcName, metav1.GetOptions{})
		if getErr != nil {
			return "", "", fmt.Errorf("get existing egress echo service %s/%s: %w", ns, svcName, getErr)
		}
		updated := existing.DeepCopy()
		if updated.Labels == nil {
			updated.Labels = make(map[string]string, len(svc.Labels))
		}
		for k, v := range svc.Labels {
			updated.Labels[k] = v
		}
		updated.Spec.Selector = svc.Spec.Selector
		updated.Spec.Ports = svc.Spec.Ports
		if _, updErr := clientset.CoreV1().Services(ns).Update(ctx, updated, metav1.UpdateOptions{}); updErr != nil {
			return "", "", fmt.Errorf("reconcile existing egress echo service %s/%s: %w", ns, svcName, updErr)
		}
	}
	return svcName, fmt.Sprintf("%s.%s.svc.cluster.local", svcName, ns), nil
}

// DeleteEgressEchoServiceWithClient removes the ClusterIP echo Service for podName in ns.
// It returns deleted=false without error when the Service is already absent.
func DeleteEgressEchoServiceWithClient(ctx context.Context, clientset kubernetes.Interface, ns, podName string) (svcName string, deleted bool, err error) {
	if clientset == nil {
		return "", false, fmt.Errorf("delete egress echo service requires kubernetes clientset")
	}
	podName = strings.TrimSpace(podName)
	if podName == "" {
		return "", false, fmt.Errorf("pod name must be non-empty")
	}
	if ns == "" {
		ns = "opensandbox-bench"
	}
	svcName = EgressEchoServiceName(podName)
	if delErr := clientset.CoreV1().Services(ns).Delete(ctx, svcName, metav1.DeleteOptions{}); delErr != nil {
		if apierrors.IsNotFound(delErr) {
			return svcName, false, nil
		}
		return svcName, false, fmt.Errorf("delete egress echo service %s/%s: %w", ns, svcName, delErr)
	}
	return svcName, true, nil
}

// EnsureEgressEchoService creates a temporary ClusterIP Service on port 80 forwarding
// to targetPort on podName so egress-scale can verify real in-guest HTTP/MITM dataplane
// policy and credential-vault enforcement via Kubernetes Service DNS.
func (r *K8sRunner) EnsureEgressEchoService(ctx context.Context, ns, podName string, targetPort int) (string, func(context.Context) error, error) {
	_, host, err := EnsureEgressEchoServiceWithClient(ctx, r.Clientset, ns, podName, targetPort, r.logger())
	if err != nil {
		return "", nil, err
	}
	cleanup := func(delCtx context.Context) error {
		_, _, delErr := DeleteEgressEchoServiceWithClient(delCtx, r.Clientset, ns, podName)
		return delErr
	}
	return host, cleanup, nil
}

// EnsureNamedRunnerPod reuses an existing Running/Ready Runner Pod with the exact name podName
// in benchNamespace, waits if it is still starting, or creates it if it does not exist yet.
// Terminal (Failed/Succeeded) or terminating pods return an actionable error instead of being silently deleted.
func (r *K8sRunner) EnsureNamedRunnerPod(ctx context.Context, prof *profile.BenchmarkProfile, podName string) (string, error) {
	podName = strings.TrimSpace(podName)
	if podName == "" {
		return r.EnsureRunnerPod(ctx, prof)
	}
	ns := prof.Environment.BenchNamespace
	if ns == "" {
		ns = "opensandbox-bench"
	}
	if err := r.ensureNamespace(ctx, ns); err != nil {
		return "", err
	}

	existing, err := r.Clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err == nil {
		if existing.DeletionTimestamp != nil {
			return "", fmt.Errorf("runner pod %s/%s is currently terminating; wait for deletion or choose another --runner-pod name", ns, podName)
		}
		if existing.Status.Phase == corev1.PodFailed || existing.Status.Phase == corev1.PodSucceeded {
			return "", fmt.Errorf("existing runner pod %s/%s is in terminal phase %s; delete it before reusing", ns, podName, existing.Status.Phase)
		}
		if existing.Labels[RunnerPodLabelKey] != podName {
			if err := r.ensureRunnerPodLabel(ctx, ns, podName); err != nil {
				return "", err
			}
		}
		if existing.Status.Phase == corev1.PodRunning && isPodReady(existing) {
			r.logger().Info("reusing existing ready runner pod", "namespace", ns, "pod", podName, "node", existing.Spec.NodeName)
			return podName, nil
		}
		r.logger().Info("waiting for existing runner pod to become ready", "namespace", ns, "pod", podName, "phase", existing.Status.Phase)
		if err := r.waitForPodReady(ctx, ns, podName); err != nil {
			return "", err
		}
		return podName, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("get runner pod %s/%s: %w", ns, podName, err)
	}

	if err := r.createRunnerPod(ctx, ns, podName, prof); err != nil {
		return "", err
	}
	if err := r.waitForPodReady(ctx, ns, podName); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if delErr := r.DeleteRunnerPod(cleanupCtx, ns, podName); delErr != nil {
			r.logger().Warn("failed to clean up unready runner pod", "namespace", ns, "pod", podName, "error", delErr)
		}
		return "", err
	}
	return podName, nil
}

func (r *K8sRunner) ensureRunnerPodLabel(ctx context.Context, ns, podName string) error {
	return ensureRunnerPodLabelWithClient(ctx, r.Clientset, ns, podName, r.logger())
}

func ensureRunnerPodLabelWithClient(ctx context.Context, clientset kubernetes.Interface, ns, podName string, logger *slog.Logger) error {
	patchBody, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"labels": map[string]string{
				RunnerPodLabelKey: podName,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("marshal runner pod label patch for %s/%s: %w", ns, podName, err)
	}
	if _, err := clientset.CoreV1().Pods(ns).Patch(ctx, podName, types.MergePatchType, patchBody, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patch label %s=%s on reused runner pod %s/%s: %w", RunnerPodLabelKey, podName, ns, podName, err)
	}
	if logger != nil {
		logger.Info("patched runner selector label onto reused runner pod", "namespace", ns, "pod", podName, "label", RunnerPodLabelKey)
	}
	return nil
}

func generateRunnerPodName() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate runner pod suffix: %w", err)
	}
	return fmt.Sprintf("%s-%s", DefaultRunnerPodName, hex.EncodeToString(b[:])), nil
}

// DeleteRunnerPod removes the Runner Pod if it exists.
func (r *K8sRunner) DeleteRunnerPod(ctx context.Context, namespace, podName string) error {
	grace := int64(0)
	err := r.Clientset.CoreV1().Pods(namespace).Delete(ctx, podName, metav1.DeleteOptions{
		GracePeriodSeconds: &grace,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete runner pod %s/%s: %w", namespace, podName, err)
	}
	return nil
}

// DetectClusterArch determines the GOARCH (amd64 / arm64) of the node hosting the Runner Pod.
func (r *K8sRunner) DetectClusterArch(ctx context.Context, namespace, podName string) (string, error) {
	pod, err := r.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get runner pod %s/%s: %w", namespace, podName, err)
	}
	if pod.Spec.NodeName == "" {
		return "amd64", nil
	}
	node, err := r.Clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get node %q for runner pod: %w", pod.Spec.NodeName, err)
	}
	arch := node.Labels[corev1.LabelArchStable]
	if arch == "" {
		arch = node.Status.NodeInfo.Architecture
	}
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "arm64", "aarch64":
		return "arm64", nil
	case "amd64", "x86_64", "":
		return "amd64", nil
	default:
		return arch, nil
	}
}

// RemoteFileSHA256 returns the lowercase hex SHA-256 digest of remotePath inside the Runner Pod,
// or "" if the file does not exist (or is not executable when requireExec is true).
func (r *K8sRunner) RemoteFileSHA256(ctx context.Context, namespace, podName, remotePath string, requireExec bool) (string, error) {
	checkExpr := fmt.Sprintf("[ -f %s ]", shellQuote(remotePath))
	if requireExec {
		checkExpr = fmt.Sprintf("[ -f %s ] && [ -x %s ]", shellQuote(remotePath), shellQuote(remotePath))
	}
	var stdout, stderr bytes.Buffer
	cmd := []string{"sh", "-c", fmt.Sprintf("if %s; then sha256sum %s; fi", checkExpr, shellQuote(remotePath))}
	err := r.Execer.Exec(ctx, ExecRequest{
		Namespace: namespace,
		PodName:   podName,
		Container: DefaultRunnerContainerName,
		Command:   cmd,
		Stdout:    &stdout,
		Stderr:    &stderr,
	})
	if err != nil {
		return "", fmt.Errorf("check remote sha256 for %q in %s/%s: %w (stderr: %s)", remotePath, namespace, podName, err, strings.TrimSpace(stderr.String()))
	}
	return ParseSHA256SumOutput(stdout.String()), nil
}

// InjectBinary uploads a local static binary into the Runner Pod at remotePath with 0755 permissions
// using gzip compression, chunked transfer with per-chunk SHA-256 verification and retry, and atomic rename.
// If remotePath already exists in the pod with a matching SHA-256 digest, the upload is skipped.
func (r *K8sRunner) InjectBinary(ctx context.Context, namespace, podName, localBinaryPath, remotePath string) error {
	localSHA, err := FileSHA256(localBinaryPath)
	if err != nil {
		return err
	}
	if remoteSHA, checkErr := r.RemoteFileSHA256(ctx, namespace, podName, remotePath, true); checkErr == nil && remoteSHA == localSHA {
		r.logger().Info("remote worker binary matches local SHA-256; skipping upload",
			"namespace", namespace, "pod", podName, "remotePath", remotePath, "sha256", localSHA[:12])
		return nil
	}

	payload, err := CompressFileToGzip(localBinaryPath)
	if err != nil {
		return err
	}
	r.logger().Info("uploading compressed worker binary",
		"namespace", namespace, "pod", podName, "remotePath", remotePath,
		"rawBytes", payload.RawSize, "gzipBytes", len(payload.GzipData), "sha256", payload.RawSHA256[:12])
	return r.uploadGzipChunked(ctx, namespace, podName, payload, remotePath, 0o755)
}

// InjectBytes uploads in-memory content (e.g. BenchmarkProfile YAML or API key) into the Runner Pod
// at remotePath using gzip compression, SHA-256 verification with retry, and atomic rename.
func (r *K8sRunner) InjectBytes(ctx context.Context, namespace, podName string, data []byte, remotePath string, mode int64) error {
	if mode == 0 {
		mode = 0o644
	}
	payload, err := CompressReaderToGzip(bytes.NewReader(data))
	if err != nil {
		return err
	}
	return r.uploadGzipChunked(ctx, namespace, podName, payload, remotePath, mode)
}

func (r *K8sRunner) uploadGzipChunked(ctx context.Context, namespace, podName string, payload *CompressedPayload, remotePath string, mode int64) error {
	remoteDir := path.Dir(remotePath)
	if remoteDir == "" || remoteDir == "." {
		remoteDir = "/tmp"
	}
	nonce, err := randomHex(4)
	if err != nil {
		return fmt.Errorf("generate upload staging nonce: %w", err)
	}
	stagingDir := path.Join(remoteDir, ".upload-"+nonce)
	assembled := false
	defer func() {
		if assembled {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.Execer.Exec(cleanCtx, ExecRequest{
			Namespace: namespace,
			PodName:   podName,
			Container: DefaultRunnerContainerName,
			Command:   []string{"rm", "-rf", stagingDir},
		})
	}()

	chunks := SplitUploadChunks(payload.GzipData, r.uploadChunkSize())
	maxRetries := r.uploadMaxRetries()
	retryDelay := r.uploadRetryDelay()

	partPaths := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		partPath := path.Join(stagingDir, fmt.Sprintf("part-%04d", chunk.Index))
		partPaths = append(partPaths, partPath)

		var lastErr error
		for attempt := 1; attempt <= maxRetries; attempt++ {
			var stdout, stderr bytes.Buffer
			cmd := []string{
				"sh", "-c",
				fmt.Sprintf("mkdir -p %s && cat > %s && sha256sum %s",
					shellQuote(stagingDir), shellQuote(partPath), shellQuote(partPath)),
			}
			chunkCtx, chunkCancel := context.WithTimeout(ctx, 45*time.Second)
			execErr := r.Execer.Exec(chunkCtx, ExecRequest{
				Namespace: namespace,
				PodName:   podName,
				Container: DefaultRunnerContainerName,
				Command:   cmd,
				Stdin:     bytes.NewReader(chunk.Data),
				Stdout:    &stdout,
				Stderr:    &stderr,
			})
			chunkCancel()
			if execErr != nil {
				lastErr = fmt.Errorf("exec error: %w (stderr: %s)", execErr, strings.TrimSpace(stderr.String()))
			} else {
				gotSHA := ParseSHA256SumOutput(stdout.String())
				if gotSHA == chunk.SHA256 {
					lastErr = nil
					break
				}
				lastErr = fmt.Errorf("chunk sha256 mismatch (likely silent SPDY truncation): got %q, want %q", gotSHA, chunk.SHA256)
			}

			r.logger().Warn("chunk upload failed; retrying",
				"remotePath", remotePath, "chunk", chunk.Index+1, "totalChunks", len(chunks),
				"attempt", attempt, "maxAttempts", maxRetries, "error", lastErr)
			if attempt < maxRetries {
				select {
				case <-ctx.Done():
					return fmt.Errorf("upload %q chunk %d/%d cancelled: %w", remotePath, chunk.Index+1, len(chunks), ctx.Err())
				case <-time.After(retryDelay * time.Duration(attempt)):
				}
			}
		}
		if lastErr != nil {
			return fmt.Errorf("upload %q chunk %d/%d into %s/%s failed after %d attempts: %w",
				remotePath, chunk.Index+1, len(chunks), namespace, podName, maxRetries, lastErr)
		}
	}

	quotedParts := make([]string, 0, len(partPaths))
	for _, p := range partPaths {
		quotedParts = append(quotedParts, shellQuote(p))
	}
	gzPath := path.Join(stagingDir, "payload.gz")
	rawPath := path.Join(stagingDir, "payload.raw")
	modeStr := fmt.Sprintf("%04o", mode&0o777)

	assembleScript := fmt.Sprintf(`set -e
cat %s > %s
set -- $(sha256sum %s)
if [ "$1" != %s ]; then
  echo "compressed payload sha256 mismatch: got $1 want %s" >&2
  exit 1
fi
gzip -dc %s > %s
set -- $(sha256sum %s)
if [ "$1" != %s ]; then
  echo "uncompressed payload sha256 mismatch: got $1 want %s" >&2
  exit 1
fi
chmod %s %s
mkdir -p %s
mv -f %s %s
rm -rf %s
`,
		strings.Join(quotedParts, " "), shellQuote(gzPath),
		shellQuote(gzPath),
		shellQuote(payload.GzipSHA256), payload.GzipSHA256,
		shellQuote(gzPath), shellQuote(rawPath),
		shellQuote(rawPath),
		shellQuote(payload.RawSHA256), payload.RawSHA256,
		modeStr, shellQuote(rawPath),
		shellQuote(remoteDir),
		shellQuote(rawPath), shellQuote(remotePath),
		shellQuote(stagingDir),
	)

	var stderr bytes.Buffer
	if err := r.Execer.Exec(ctx, ExecRequest{
		Namespace: namespace,
		PodName:   podName,
		Container: DefaultRunnerContainerName,
		Command:   []string{"sh", "-c", assembleScript},
		Stderr:    &stderr,
	}); err != nil {
		return fmt.Errorf("assemble and verify %q in %s/%s: %w (stderr: %s)",
			remotePath, namespace, podName, err, strings.TrimSpace(stderr.String()))
	}
	assembled = true
	return nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ExecWorker runs the injected opensandbox-bench binary inside the Runner Pod, streaming stdout/stderr.
func (r *K8sRunner) ExecWorker(ctx context.Context, namespace, podName, remoteBinaryPath string, args []string, stdout, stderr io.Writer) error {
	cmd := append([]string{remoteBinaryPath}, args...)
	return r.Execer.Exec(ctx, ExecRequest{
		Namespace: namespace,
		PodName:   podName,
		Container: DefaultRunnerContainerName,
		Command:   cmd,
		Stdout:    stdout,
		Stderr:    stderr,
	})
}

// PullBundle streams remoteBundleDir out of the Runner Pod as a gzip-compressed tar archive
// (detecting SPDY truncation via gzip CRC32/EOF) and unpacks it directly to localOutputDir.
func (r *K8sRunner) PullBundle(ctx context.Context, namespace, podName, remoteBundleDir, localOutputDir string) error {
	limits := r.ExtractLimits
	if limits.MaxEntries == 0 && limits.MaxEntryBytes == 0 && limits.MaxTotalBytes == 0 {
		limits = DefaultExtractLimits()
	}

	pr, pw := io.Pipe()
	extractErrCh := make(chan error, 1)
	go func() {
		gzr, err := gzip.NewReader(pr)
		if err != nil {
			_ = pr.CloseWithError(err)
			extractErrCh <- fmt.Errorf("open gzip bundle stream: %w", err)
			return
		}
		extractErr := ExtractTarWithLimits(gzr, localOutputDir, limits)
		if extractErr == nil {
			// Drain remaining tar padding so gzip.Reader reaches EOF and validates the CRC32/ISIZE trailer.
			if _, drainErr := io.Copy(io.Discard, gzr); drainErr != nil {
				extractErr = fmt.Errorf("verify gzip bundle stream: %w", drainErr)
			}
		}
		closeErr := gzr.Close()
		if extractErr == nil && closeErr != nil {
			extractErr = fmt.Errorf("close gzip bundle stream: %w", closeErr)
		}
		_ = pr.CloseWithError(extractErr)
		extractErrCh <- extractErr
	}()

	var stderr bytes.Buffer
	cmd := []string{"sh", "-c", fmt.Sprintf("cd %s && tar -czf - .", shellQuote(remoteBundleDir))}
	execErr := r.Execer.Exec(ctx, ExecRequest{
		Namespace: namespace,
		PodName:   podName,
		Container: DefaultRunnerContainerName,
		Command:   cmd,
		Stdout:    pw,
		Stderr:    &stderr,
	})
	_ = pw.CloseWithError(execErr)
	extractErr := <-extractErrCh

	if execErr != nil {
		return fmt.Errorf("pull bundle %q from %s/%s: %w (stderr: %s)", remoteBundleDir, namespace, podName, execErr, strings.TrimSpace(stderr.String()))
	}
	return extractErr
}

func (r *K8sRunner) ensureNamespace(ctx context.Context, ns string) error {
	_, err := r.Clientset.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get namespace %q: %w", ns, err)
	}
	_, err = r.Clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: ns,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "opensandbox-bench",
			},
		},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create namespace %q: %w", ns, err)
	}
	return nil
}

func (r *K8sRunner) createRunnerPod(ctx context.Context, ns, podName string, prof *profile.BenchmarkProfile) error {
	pod, err := BuildRunnerPodSpec(ns, podName, prof)
	if err != nil {
		return err
	}
	if _, saErr := r.Clientset.CoreV1().ServiceAccounts(ns).Get(ctx, DefaultRunnerServiceAccountName, metav1.GetOptions{}); saErr == nil {
		pod.Spec.ServiceAccountName = DefaultRunnerServiceAccountName
	} else if r.RequireRunnerServiceAccount {
		return fmt.Errorf("runner ServiceAccount %s/%s not found (%w); provision benchmark RBAC (e.g. 'opensandbox-bench env up') instead of falling back to unprivileged 'default' ServiceAccount", ns, DefaultRunnerServiceAccountName, saErr)
	} else {
		r.logger().Warn("runner ServiceAccount not found; falling back to default ServiceAccount — in-cluster telemetry and leak audit probes may fail with 403",
			"namespace", ns, "serviceAccount", DefaultRunnerServiceAccountName, "error", saErr)
	}
	r.logger().Info("creating runner pod", "namespace", ns, "pod", podName, "image", pod.Spec.Containers[0].Image, "serviceAccount", pod.Spec.ServiceAccountName)
	_, err = r.Clientset.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create runner pod %s/%s: %w", ns, podName, err)
	}
	return nil
}

// BuildRunnerPodSpec constructs the in-cluster Bench Bastion/Runner Pod specification.
// It prefers scheduling off fast-sandbox Firecracker runtime nodes to avoid contending with microVMs.
func BuildRunnerPodSpec(namespace, podName string, prof *profile.BenchmarkProfile) (*corev1.Pod, error) {
	image := prof.Environment.Runner.BaseImage
	if image == "" {
		image = "alpine:3.20"
	}
	limits := corev1.ResourceList{}
	requests := corev1.ResourceList{}
	if prof.Environment.Runner.CPULimit != "" {
		q, err := resource.ParseQuantity(prof.Environment.Runner.CPULimit)
		if err != nil {
			return nil, fmt.Errorf("parse runner.cpuLimit %q: %w", prof.Environment.Runner.CPULimit, err)
		}
		limits[corev1.ResourceCPU] = q
		requests[corev1.ResourceCPU] = q
	}
	if prof.Environment.Runner.MemoryLimit != "" {
		q, err := resource.ParseQuantity(prof.Environment.Runner.MemoryLimit)
		if err != nil {
			return nil, fmt.Errorf("parse runner.memoryLimit %q: %w", prof.Environment.Runner.MemoryLimit, err)
		}
		limits[corev1.ResourceMemory] = q
		requests[corev1.ResourceMemory] = q
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "opensandbox-bench-runner",
				"app.kubernetes.io/managed-by": "opensandbox-bench",
				RunnerPodLabelKey:              podName,
			},
			Annotations: map[string]string{
				RunnerSpecHashAnnotation: runnerSpecHash(prof),
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Affinity: &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
						{
							Weight: 100,
							Preference: corev1.NodeSelectorTerm{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      FirecrackerNodeLabelKey,
										Operator: corev1.NodeSelectorOpNotIn,
										Values:   []string{"true"},
									},
								},
							},
						},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name:    DefaultRunnerContainerName,
					Image:   image,
					Command: []string{"sh", "-c", "trap 'exit 0' TERM INT; while true; do sleep 3600; done"},
					Resources: corev1.ResourceRequirements{
						Requests: requests,
						Limits:   limits,
					},
				},
			},
		},
	}, nil
}

func runnerSpecHash(prof *profile.BenchmarkProfile) string {
	image := prof.Environment.Runner.BaseImage
	if image == "" {
		image = "alpine:3.20"
	}
	raw := fmt.Sprintf("image=%s|cpu=%s|mem=%s", image, prof.Environment.Runner.CPULimit, prof.Environment.Runner.MemoryLimit)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func (r *K8sRunner) waitForPodReady(ctx context.Context, ns, podName string) error {
	err := wait.PollUntilContextTimeout(ctx, r.pollInterval(), r.readyTimeout(), true, func(ctx context.Context) (bool, error) {
		pod, err := r.Clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("poll runner pod %s/%s: %w", ns, podName, err)
		}
		if pod.Status.Phase == corev1.PodRunning && isPodReady(pod) {
			return true, nil
		}
		if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			return false, fmt.Errorf("runner pod %s/%s exited prematurely in phase %s", ns, podName, pod.Status.Phase)
		}
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("timed out waiting for runner pod %s/%s to become Ready: %w", ns, podName, err)
	}
	return err
}

func (r *K8sRunner) waitForPodDeleted(ctx context.Context, ns, podName string) error {
	err := wait.PollUntilContextTimeout(ctx, r.pollInterval(), r.deleteTimeout(), true, func(ctx context.Context) (bool, error) {
		_, err := r.Clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("timed out waiting for runner pod %s/%s to terminate: %w", ns, podName, err)
	}
	return err
}

func (r *K8sRunner) pollInterval() time.Duration {
	if r.PollInterval > 0 {
		return r.PollInterval
	}
	return 500 * time.Millisecond
}

func (r *K8sRunner) readyTimeout() time.Duration {
	if r.ReadyTimeout > 0 {
		return r.ReadyTimeout
	}
	return 2 * time.Minute
}

func (r *K8sRunner) deleteTimeout() time.Duration {
	if r.DeleteTimeout > 0 {
		return r.DeleteTimeout
	}
	return 30 * time.Second
}

func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
