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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
)

type fakeRemoteFile struct {
	data []byte
	mode string
}

// simulatedPodExecer models the Runner Pod shell commands used by K8sRunner
// (sha256sum check, chunk upload, gzip assembly/verification, rm -rf cleanup, and bundle pull)
// with deterministic fault injection for silent SPDY truncation and broken pipe errors.
type simulatedPodExecer struct {
	mu           sync.Mutex
	files        map[string]*fakeRemoteFile
	commands     []string
	chunkCalls   map[string]int
	onChunkWrite func(partPath string, attempt int, stdin []byte) (written []byte, execErr error)
	pullPayload  []byte
}

func newSimulatedPodExecer() *simulatedPodExecer {
	return &simulatedPodExecer{
		files:      make(map[string]*fakeRemoteFile),
		chunkCalls: make(map[string]int),
	}
}

var (
	reCheckSHA  = regexp.MustCompile(`sha256sum '([^']+)'`)
	reChunkCmd  = regexp.MustCompile(`cat > '([^']+)' && sha256sum '([^']+)'`)
	reCatParts  = regexp.MustCompile(`cat (.*?) > '([^']+)'`)
	reQuotedArg = regexp.MustCompile(`'([^']+)'`)
	reChmod     = regexp.MustCompile(`chmod ([0-7]{4}) '([^']+)'`)
	reMove      = regexp.MustCompile(`mv -f '([^']+)' '([^']+)'`)
)

func (e *simulatedPodExecer) Exec(_ context.Context, req ExecRequest) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	joined := strings.Join(req.Command, " ")
	e.commands = append(e.commands, joined)

	// rm -rf <dir>
	if len(req.Command) >= 3 && req.Command[0] == "rm" && req.Command[1] == "-rf" {
		prefix := req.Command[2]
		for k := range e.files {
			if k == prefix || strings.HasPrefix(k, prefix+"/") {
				delete(e.files, k)
			}
		}
		return nil
	}

	if len(req.Command) < 3 || req.Command[0] != "sh" || req.Command[1] != "-c" {
		return fmt.Errorf("unexpected exec command: %v", req.Command)
	}
	script := req.Command[2]

	// 1. PullBundle gzipped tar stream.
	if strings.Contains(script, "tar -czf - .") {
		if req.Stdout != nil {
			_, err := req.Stdout.Write(e.pullPayload)
			return err
		}
		return nil
	}

	// 2. Chunk upload: mkdir -p <dir> && cat > <part> && sha256sum <part>
	if m := reChunkCmd.FindStringSubmatch(script); len(m) == 3 {
		partPath := m[1]
		var in []byte
		if req.Stdin != nil {
			var err error
			in, err = io.ReadAll(req.Stdin)
			if err != nil {
				return err
			}
		}
		e.chunkCalls[partPath]++
		attempt := e.chunkCalls[partPath]
		written := in
		if e.onChunkWrite != nil {
			var injErr error
			written, injErr = e.onChunkWrite(partPath, attempt, in)
			if injErr != nil {
				if req.Stderr != nil {
					_, _ = io.WriteString(req.Stderr, injErr.Error())
				}
				return injErr
			}
		}
		e.files[partPath] = &fakeRemoteFile{data: append([]byte(nil), written...), mode: "0644"}
		if req.Stdout != nil {
			_, _ = fmt.Fprintf(req.Stdout, "%s  %s\n", BytesSHA256(written), partPath)
		}
		return nil
	}

	// 3. RemoteFileSHA256 check: if [ -f <p> ] ...; then sha256sum <p>; fi
	if strings.HasPrefix(script, "if [ -f ") {
		m := reCheckSHA.FindStringSubmatch(script)
		if len(m) != 2 {
			return fmt.Errorf("failed to parse sha256 check script: %s", script)
		}
		target := m[1]
		f, ok := e.files[target]
		if !ok {
			return nil
		}
		if strings.Contains(script, "[ -x ") && f.mode != "0755" {
			return nil
		}
		if req.Stdout != nil {
			_, _ = fmt.Fprintf(req.Stdout, "%s  %s\n", BytesSHA256(f.data), target)
		}
		return nil
	}

	// 4. Assemble, verify gz & raw SHA-256, gunzip, chmod, atomic mv, rm -rf staging.
	if strings.Contains(script, "gzip -dc ") {
		catMatch := reCatParts.FindStringSubmatch(script)
		if len(catMatch) != 3 {
			return fmt.Errorf("failed to parse assemble cat: %s", script)
		}
		partArgs := reQuotedArg.FindAllStringSubmatch(catMatch[1], -1)
		var gzBuf bytes.Buffer
		for _, pa := range partArgs {
			f, ok := e.files[pa[1]]
			if !ok {
				return fmt.Errorf("missing chunk part %s", pa[1])
			}
			gzBuf.Write(f.data)
		}

		// Verify gzip SHA-256 assertion embedded in script.
		gzSum := BytesSHA256(gzBuf.Bytes())
		if !strings.Contains(script, fmt.Sprintf(`if [ "$1" != '%s' ]`, gzSum)) {
			if req.Stderr != nil {
				_, _ = fmt.Fprintf(req.Stderr, "compressed payload sha256 mismatch: got %s\n", gzSum)
			}
			return errors.New("exit status 1")
		}

		gzr, err := gzip.NewReader(bytes.NewReader(gzBuf.Bytes()))
		if err != nil {
			return fmt.Errorf("gunzip failed: %w", err)
		}
		rawBytes, err := io.ReadAll(gzr)
		if err != nil {
			return fmt.Errorf("gunzip read failed: %w", err)
		}
		if err := gzr.Close(); err != nil {
			return fmt.Errorf("gunzip close failed: %w", err)
		}

		rawSum := BytesSHA256(rawBytes)
		if !strings.Contains(script, fmt.Sprintf(`if [ "$1" != '%s' ]`, rawSum)) {
			if req.Stderr != nil {
				_, _ = fmt.Fprintf(req.Stderr, "uncompressed payload sha256 mismatch: got %s\n", rawSum)
			}
			return errors.New("exit status 1")
		}

		mode := "0644"
		if cm := reChmod.FindStringSubmatch(script); len(cm) == 3 {
			mode = cm[1]
		}
		mv := reMove.FindStringSubmatch(script)
		if len(mv) != 3 {
			return fmt.Errorf("failed to parse mv in assemble script")
		}
		destPath := mv[2]
		e.files[destPath] = &fakeRemoteFile{data: rawBytes, mode: mode}

		// Remove staging files just like `rm -rf <stagingDir>`.
		stagingDir := filepath.Dir(catMatch[2])
		for k := range e.files {
			if strings.HasPrefix(k, stagingDir+"/") {
				delete(e.files, k)
			}
		}
		return nil
	}

	return fmt.Errorf("unhandled shell script: %s", script)
}

func TestK8sRunner_InjectBinary_CompressedChunkedRetriesAndSkip(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "opensandbox-bench-linux-amd64")
	// Build a pseudo-random + structured payload so compressed size spans multiple chunks at 1 KiB chunkSize.
	var payloadBuf bytes.Buffer
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&payloadBuf, "chunk-line-%04d-%x-opensandbox-worker\n", i, i*2654435761)
	}
	wantBytes := payloadBuf.Bytes()
	require.NoError(t, os.WriteFile(srcPath, wantBytes, 0o755))

	execer := newSimulatedPodExecer()
	truncatedOnce := false
	brokenPipeOnce := false
	execer.onChunkWrite = func(partPath string, attempt int, stdin []byte) ([]byte, error) {
		if strings.HasSuffix(partPath, "part-0000") && attempt == 1 {
			// Simulate silent SPDY truncation: exit 0, but only half the bytes arrived!
			truncatedOnce = true
			return stdin[:len(stdin)/2], nil
		}
		if strings.HasSuffix(partPath, "part-0001") && attempt == 1 {
			// Simulate remote ACK SPDY broken pipe error.
			brokenPipeOnce = true
			return nil, errors.New("io: read/write on closed pipe")
		}
		return stdin, nil
	}

	r := &K8sRunner{
		Execer:           execer,
		UploadChunkSize:  512,
		UploadMaxRetries: 4,
		UploadRetryDelay: time.Millisecond,
	}

	err := r.InjectBinary(context.Background(), "opensandbox-bench", "runner-1", srcPath, DefaultRemoteBinaryPath)
	require.NoError(t, err)
	require.True(t, truncatedOnce, "expected simulated silent truncation to trigger")
	require.True(t, brokenPipeOnce, "expected simulated broken pipe to trigger")

	gotFile := execer.files[DefaultRemoteBinaryPath]
	require.NotNil(t, gotFile)
	require.Equal(t, wantBytes, gotFile.data)
	require.Equal(t, "0755", gotFile.mode)
	// Staging directory should be completely cleaned up.
	require.Len(t, execer.files, 1)

	// Second InjectBinary with identical local binary must skip upload completely via SHA-256 check!
	cmdsBefore := len(execer.commands)
	require.NoError(t, r.InjectBinary(context.Background(), "opensandbox-bench", "runner-1", srcPath, DefaultRemoteBinaryPath))
	require.Equal(t, cmdsBefore+1, len(execer.commands), "expected only 1 remote sha256 check exec when binary already matches")
}

func TestK8sRunner_InjectBinary_FailsCleanlyOnPersistentTruncation(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "worker")
	require.NoError(t, os.WriteFile(srcPath, bytes.Repeat([]byte("abc123"), 500), 0o755))

	execer := newSimulatedPodExecer()
	// Pre-existing binary must not be corrupted if upload fails.
	execer.files[DefaultRemoteBinaryPath] = &fakeRemoteFile{data: []byte("previous-good-binary"), mode: "0755"}
	execer.onChunkWrite = func(_ string, _ int, stdin []byte) ([]byte, error) {
		return stdin[:1], nil // always silently truncated
	}

	r := &K8sRunner{
		Execer:           execer,
		UploadChunkSize:  256,
		UploadMaxRetries: 2,
		UploadRetryDelay: time.Millisecond,
	}

	err := r.InjectBinary(context.Background(), "opensandbox-bench", "runner-1", srcPath, DefaultRemoteBinaryPath)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sha256 mismatch")
	require.Contains(t, err.Error(), "failed after 2 attempts")
	// Existing binary untouched and staging dir cleaned up.
	require.Equal(t, []byte("previous-good-binary"), execer.files[DefaultRemoteBinaryPath].data)
	require.Len(t, execer.files, 1)
}

func TestK8sRunner_InjectBytes_VerifiedWithMode(t *testing.T) {
	execer := newSimulatedPodExecer()
	r := &K8sRunner{
		Execer:           execer,
		UploadChunkSize:  128,
		UploadMaxRetries: 3,
		UploadRetryDelay: time.Millisecond,
	}

	secret := []byte("super-secret-api-key-12345")
	require.NoError(t, r.InjectBytes(context.Background(), "opensandbox-bench", "runner-1", secret, DefaultRemoteAPIKeyPath, 0o600))
	got := execer.files[DefaultRemoteAPIKeyPath]
	require.NotNil(t, got)
	require.Equal(t, secret, got.data)
	require.Equal(t, "0600", got.mode)
}

func TestK8sRunner_EnsureNamedRunnerPod_ReuseCreateAndRejectTerminal(t *testing.T) {
	prof := &profile.BenchmarkProfile{}
	prof.Environment.BenchNamespace = "opensandbox-bench"

	t.Run("reuses existing ready pod", func(t *testing.T) {
		cs := fake.NewSimpleClientset(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench"}},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "my-runner", Namespace: "opensandbox-bench"},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					}},
				},
			},
		)
		r := &K8sRunner{Clientset: cs, PollInterval: time.Millisecond, ReadyTimeout: time.Second}
		got, err := r.EnsureNamedRunnerPod(context.Background(), prof, "my-runner")
		require.NoError(t, err)
		require.Equal(t, "my-runner", got)
	})

	t.Run("creates named pod when missing", func(t *testing.T) {
		cs := fake.NewSimpleClientset(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench"}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: DefaultRunnerServiceAccountName, Namespace: "opensandbox-bench"}},
		)
		r := &K8sRunner{
			Clientset:                   cs,
			PollInterval:                5 * time.Millisecond,
			ReadyTimeout:                2 * time.Second,
			RequireRunnerServiceAccount: true,
		}
		go func() {
			for i := 0; i < 40; i++ {
				pod, err := cs.CoreV1().Pods("opensandbox-bench").Get(context.Background(), "fresh-runner", metav1.GetOptions{})
				if err == nil {
					pod.Status.Phase = corev1.PodRunning
					pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
					_, _ = cs.CoreV1().Pods("opensandbox-bench").UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()

		got, err := r.EnsureNamedRunnerPod(context.Background(), prof, "fresh-runner")
		require.NoError(t, err)
		require.Equal(t, "fresh-runner", got)
	})

	t.Run("rejects failed pod instead of silently replacing", func(t *testing.T) {
		cs := fake.NewSimpleClientset(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench"}},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "dead-runner", Namespace: "opensandbox-bench"},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed},
			},
		)
		r := &K8sRunner{Clientset: cs, PollInterval: time.Millisecond, ReadyTimeout: time.Second}
		_, err := r.EnsureNamedRunnerPod(context.Background(), prof, "dead-runner")
		require.Error(t, err)
		require.Contains(t, err.Error(), "terminal phase Failed")
	})
}

func TestK8sRunner_PullBundle_GzipRoundTripAndDetectsTruncation(t *testing.T) {
	var tarBuf bytes.Buffer
	require.NoError(t, WriteBytesTar(&tarBuf, "report.json", []byte(`{"status":"ok"}`), 0o644))

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, err := gzw.Write(tarBuf.Bytes())
	require.NoError(t, err)
	require.NoError(t, gzw.Close())

	t.Run("valid gzipped bundle extracts cleanly", func(t *testing.T) {
		execer := newSimulatedPodExecer()
		execer.pullPayload = gzBuf.Bytes()
		r := &K8sRunner{Execer: execer}

		outDir := t.TempDir()
		require.NoError(t, r.PullBundle(context.Background(), "opensandbox-bench", "runner-1", "/tmp/run-bundle", outDir))
		got, readErr := os.ReadFile(filepath.Join(outDir, "report.json"))
		require.NoError(t, readErr)
		require.Equal(t, `{"status":"ok"}`, string(got))
	})

	t.Run("truncated gzip trailer is rejected", func(t *testing.T) {
		execer := newSimulatedPodExecer()
		full := gzBuf.Bytes()
		execer.pullPayload = full[:len(full)-4] // chop off gzip trailer
		r := &K8sRunner{Execer: execer}

		err := r.PullBundle(context.Background(), "opensandbox-bench", "runner-1", "/tmp/run-bundle", t.TempDir())
		require.Error(t, err)
		require.Contains(t, err.Error(), "gzip")
	})
}
