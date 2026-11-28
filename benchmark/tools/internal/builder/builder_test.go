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

package builder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/runner"
)

func TestResolveComponents_DependencyOrderAndAliases(t *testing.T) {
	all, err := ResolveComponents([]string{"all"}, "")
	require.NoError(t, err)
	require.Equal(t, "oci-tools", all[0].Name, "oci-tools must be prepended automatically when firecracker-runtime/sandboxtemplate-builder are selected")
	require.Len(t, all, 12) // 5 OSB + 6 FSB + oci-tools

	// With ociToolsOverride, oci-tools should NOT be automatically injected.
	withOverride, err := ResolveComponents([]string{"fsb-firecracker-runtime"}, "acr.example/opensandbox/oci-tools:pinned")
	require.NoError(t, err)
	require.Len(t, withOverride, 1)
	require.Equal(t, "fsb-firecracker-runtime", withOverride[0].Name)

	// OpenSandbox-only alias should never pull oci-tools.
	osbOnly, err := ResolveComponents([]string{"opensandbox"}, "")
	require.NoError(t, err)
	require.Len(t, osbOnly, 5)
	for _, c := range osbOnly {
		require.Equal(t, RepoOpenSandbox, c.Repo)
	}

	// Unknown component fails clearly.
	_, err = ResolveComponents([]string{"does-not-exist"}, "")
	require.Error(t, err)
}

func TestArchiveRepoContext_SelectiveInclusionAndVirtualBinary(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "build"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "cmd/controller"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/fsb\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build/Dockerfile.controller"), []byte("FROM alpine:3.19\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git/config"), []byte("secret"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte(".git\n*.env\n**/*.env\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "local.env"), []byte("SECRET=0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cmd/controller/local.env"), []byte("SECRET=1\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cmd/controller/main.go"), []byte("package main\n"), 0o644))

	comps, err := ResolveComponents([]string{"fsb-controller"}, "")
	require.NoError(t, err)
	tarGz, err := ArchiveRepoContext(dir, RepoFastSandbox, comps, []VirtualFile{
		{ArchivePath: ".build/linux-amd64/controller", Data: []byte("ELF-BIN"), Mode: 0o755},
	})
	require.NoError(t, err)

	gzr, err := gzip.NewReader(bytes.NewReader(tarGz))
	require.NoError(t, err)
	defer gzr.Close()
	tr := tar.NewReader(gzr)

	entries := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			entries[hdr.Name] = data
		}
	}

	require.Contains(t, entries, "go.mod")
	require.Contains(t, entries, "build/Dockerfile.controller")
	require.Contains(t, entries, "cmd/controller/main.go")
	require.Equal(t, []byte("ELF-BIN"), entries[".build/linux-amd64/controller"])
	require.NotContains(t, entries, ".git/config")
	require.NotContains(t, entries, "cmd/controller/local.env")
}

func TestArchiveRepoContext_HonorsDockerfileAllowlistIgnore(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "server/opensandbox_server"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server/Dockerfile"), []byte("FROM python:3.10-slim\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server/Dockerfile.dockerignore"), []byte("**\n!Dockerfile\n!pyproject.toml\n!opensandbox_server/**\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server/pyproject.toml"), []byte("[project]\nname='x'\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server/opensandbox_server/app.py"), []byte("print('ok')\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server/.env"), []byte("API_KEY=topsecret\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server/local-creds.json"), []byte("{}\n"), 0o644))

	comps, err := ResolveComponents([]string{"server"}, "")
	require.NoError(t, err)
	tarGz, err := ArchiveRepoContext(dir, RepoOpenSandbox, comps, nil)
	require.NoError(t, err)

	gzr, err := gzip.NewReader(bytes.NewReader(tarGz))
	require.NoError(t, err)
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	entries := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			entries[hdr.Name] = true
		}
	}

	require.True(t, entries["server/Dockerfile"])
	require.True(t, entries["server/pyproject.toml"])
	require.True(t, entries["server/opensandbox_server/app.py"])
	require.False(t, entries["server/.env"], "ignored .env must not be uploaded")
	require.False(t, entries["server/local-creds.json"], "ignored credential fixture must not be uploaded")
}

type fakeBuildExecer struct {
	mu       sync.Mutex
	commands [][]string
	uploads  int
	metaJSON map[string]string
}

func (f *fakeBuildExecer) Exec(_ context.Context, req runner.ExecRequest) error {
	f.mu.Lock()
	f.commands = append(f.commands, append([]string(nil), req.Command...))
	f.mu.Unlock()

	if len(req.Command) >= 3 && req.Command[0] == "sh" && strings.Contains(req.Command[2], "tar -xzf") {
		f.mu.Lock()
		f.uploads++
		f.mu.Unlock()
		if req.Stdin != nil {
			_, _ = io.Copy(io.Discard, req.Stdin)
		}
		return nil
	}
	if len(req.Command) >= 4 && req.Command[0] == "buildctl" && req.Command[3] == "build" {
		// Write concurrently to Stdout and Stderr to mirror client-go SPDY streaming
		// and verify zero data races under `go test -race`.
		var streamWG sync.WaitGroup
		if req.Stdout != nil {
			streamWG.Add(1)
			go func() {
				defer streamWG.Done()
				for i := 0; i < 8; i++ {
					_, _ = io.WriteString(req.Stdout, "stdout line\n")
				}
			}()
		}
		if req.Stderr != nil {
			streamWG.Add(1)
			go func() {
				defer streamWG.Done()
				for i := 0; i < 8; i++ {
					_, _ = io.WriteString(req.Stderr, "#1 DONE\n")
				}
			}()
		}
		streamWG.Wait()
		// Record digest for the requested metadata file.
		for i := 0; i+1 < len(req.Command); i++ {
			if req.Command[i] == "--metadata-file" {
				metaPath := req.Command[i+1]
				f.mu.Lock()
				if f.metaJSON == nil {
					f.metaJSON = make(map[string]string)
				}
				f.metaJSON[metaPath] = `{"containerimage.digest":"sha256:deadbeef0123456789"}`
				f.mu.Unlock()
			}
		}
		return nil
	}
	if len(req.Command) == 2 && req.Command[0] == "cat" {
		f.mu.Lock()
		val := f.metaJSON[req.Command[1]]
		f.mu.Unlock()
		if req.Stdout != nil {
			_, _ = io.WriteString(req.Stdout, val)
		}
		return nil
	}
	return nil
}

func TestBuildKitRunner_RunAutoDetectsACRAndMirrorsSecret(t *testing.T) {
	osbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "server"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "server/Dockerfile"), []byte("FROM python:3.10-slim\n"), 0o644))

	fsbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(fsbDir, "build"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(fsbDir, "build/Dockerfile.oci-tools"), []byte("FROM ubuntu:22.04\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(fsbDir, "build/Dockerfile.firecracker-runtime"), []byte("FROM ubuntu:22.04\n"), 0o644))

	dockerCfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com": map[string]any{
				"auth": "dGVzdDp0ZXN0",
			},
		},
	})
	require.NoError(t, err)

	cs := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-system"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      DefaultRegistrySecretName,
				Namespace: "opensandbox-system",
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: dockerCfg,
			},
		},
	)

	// Mark newly created BuildKit pod Running asynchronously so waitBuildKitReady completes.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ticker.C:
				pods, err := cs.CoreV1().Pods("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
				if err != nil {
					continue
				}
				for i := range pods.Items {
					p := &pods.Items[i]
					if p.Status.Phase != corev1.PodRunning {
						p.Status.Phase = corev1.PodRunning
						p.Spec.NodeName = "ack-x86-node-1"
						_, _ = cs.CoreV1().Pods("opensandbox-bench-run").UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
					}
				}
			}
		}
	}()

	execer := &fakeBuildExecer{}
	var prebuiltPkgs []string
	bk := &BuildKitRunner{
		Clientset:    cs,
		Execer:       execer,
		PollInterval: 15 * time.Millisecond,
		ReadyTimeout: 5 * time.Second,
		PrebuildFunc: func(_ context.Context, _, pkg, _ string) (VirtualFile, error) {
			prebuiltPkgs = append(prebuiltPkgs, pkg)
			return VirtualFile{ArchivePath: ".build/linux-amd64/" + pkg, Data: []byte("BIN"), Mode: 0o755}, nil
		},
	}

	var progressBuf bytes.Buffer
	manifest, err := bk.Run(context.Background(), Options{
		Namespace:      "opensandbox-bench-run",
		Tag:            "test-v1",
		Components:     []string{"server", "fsb-firecracker-runtime"},
		OpenSandboxDir: osbDir,
		FastSandboxDir: fsbDir,
		Concurrency:    2,
		ProgressWriter: &progressBuf,
	})
	require.NoError(t, err)
	require.Equal(t, "opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com", manifest.Registry)
	require.Equal(t, DefaultRegistrySecretName, manifest.RegistrySecret)
	require.Equal(t, "linux/amd64", manifest.Platform)
	require.Equal(t, []string{"firecracker-runtime"}, prebuiltPkgs)
	require.Len(t, manifest.Images, 3) // oci-tools + server + fsb-firecracker-runtime
	require.Equal(t, "oci-tools", manifest.Images[0].Component)
	require.Equal(t, "opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com/opensandbox/oci-tools:test-v1", manifest.Images[0].Image)
	require.Equal(t, "sha256:deadbeef0123456789", manifest.Images[0].Digest)
	require.Equal(t, 2, execer.uploads)

	// Verify oci-tools build command ran BEFORE fsb-firecracker-runtime with OCI_TOOLS_IMAGE arg.
	var ociIdx, rtIdx int
	ociIdx, rtIdx = -1, -1
	for i, cmd := range execer.commands {
		joined := strings.Join(cmd, " ")
		if strings.Contains(joined, "filename=Dockerfile.oci-tools") {
			ociIdx = i
		}
		if strings.Contains(joined, "filename=Dockerfile.firecracker-runtime") {
			rtIdx = i
			require.Contains(t, joined, "build-arg:OCI_TOOLS_IMAGE=opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com/opensandbox/oci-tools:test-v1")
			require.Contains(t, joined, "platform=linux/amd64")
			require.Contains(t, joined, "push=true")
		}
	}
	require.GreaterOrEqual(t, ociIdx, 0)
	require.Greater(t, rtIdx, ociIdx)

	// Verify temporary BuildKit pod and mirrored secret were cleaned up.
	pods, err := cs.CoreV1().Pods("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, pods.Items)
	secrets, err := cs.CoreV1().Secrets("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, secrets.Items)

	// Verify Helm overrides generation enables optional charts.
	overrides := BuildHelmOverrides(manifest.Registry, manifest.RepoPrefix, manifest.Tag, manifest.Images)
	require.Contains(t, overrides, "opensandbox-server")
	require.Contains(t, overrides, "fast-sandbox")
	fsbMap := overrides["fast-sandbox"].(map[string]any)
	require.Equal(t, true, fsbMap["enabled"])

	ingressOverrides := BuildHelmOverrides(manifest.Registry, manifest.RepoPrefix, manifest.Tag, []ComponentBuildResult{
		{Component: "ingress", Image: manifest.Registry + "/opensandbox/ingress:" + manifest.Tag},
	})
	igMap := ingressOverrides["ingress-gateway"].(map[string]any)
	require.Equal(t, true, igMap["enabled"])
}

func TestBuildKitRunner_PlainHTTPRegistryAutoConfig(t *testing.T) {
	osbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "server"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "server/Dockerfile"), []byte("FROM python:3.10-slim\n"), 0o644))

	dockerCfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"opensandbox-bench-registry.opensandbox-bench-run.svc:5000": map[string]any{"auth": "dGVzdDp0ZXN0"},
		},
	})
	require.NoError(t, err)

	cs := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultRegistrySecretName, Namespace: "opensandbox-bench-run"},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerCfg},
		},
	)

	var seenPodArgs string
	var seenAutomountSA *bool
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ticker.C:
				pods, err := cs.CoreV1().Pods("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
				if err != nil {
					continue
				}
				for i := range pods.Items {
					p := &pods.Items[i]
					if len(p.Spec.Containers) > 0 && seenPodArgs == "" {
						seenPodArgs = strings.Join(p.Spec.Containers[0].Args, " ")
						seenAutomountSA = p.Spec.AutomountServiceAccountToken
					}
					if p.Status.Phase != corev1.PodRunning {
						p.Status.Phase = corev1.PodRunning
						_, _ = cs.CoreV1().Pods("opensandbox-bench-run").UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
					}
				}
			}
		}
	}()

	execer := &fakeBuildExecer{}
	bk := &BuildKitRunner{Clientset: cs, Execer: execer, PollInterval: 15 * time.Millisecond, ReadyTimeout: 5 * time.Second}
	_, err = bk.Run(context.Background(), Options{
		Namespace:      "opensandbox-bench-run",
		Tag:            "test-http",
		Components:     []string{"server"},
		OpenSandboxDir: osbDir,
	})
	require.NoError(t, err)
	require.NotNil(t, seenAutomountSA, "BuildKit pod must explicitly disable AutomountServiceAccountToken")
	require.False(t, *seenAutomountSA)

	// Verify the shell command actually renders valid multi-line TOML (no literal \n escapes).
	parts := strings.SplitN(seenPodArgs, " && exec buildkitd", 2)
	require.Len(t, parts, 2)
	tmpCfg := filepath.Join(t.TempDir(), "buildkitd.toml")
	renderCmd := strings.ReplaceAll(parts[0], "/etc/buildkit/buildkitd.toml", tmpCfg)
	renderCmd = strings.ReplaceAll(renderCmd, "mkdir -p /etc/buildkit && ", "")
	out, shErr := exec.Command("/bin/sh", "-c", renderCmd).CombinedOutput()
	require.NoError(t, shErr, "sh failed: %s", string(out))
	renderedTOML, err := os.ReadFile(tmpCfg)
	require.NoError(t, err)
	expectedTOML := "[registry.\"opensandbox-bench-registry.opensandbox-bench-run.svc:5000\"]\n  http = true\n"
	require.Equal(t, expectedTOML, string(renderedTOML))

	foundInsecure := false
	for _, cmd := range execer.commands {
		if strings.Contains(strings.Join(cmd, " "), "registry.insecure=true") {
			foundInsecure = true
		}
	}
	require.True(t, foundInsecure, "plain-HTTP registry must pass registry.insecure=true to buildctl")
}

func TestBuildKitRunner_RejectsNonAMD64Platform(t *testing.T) {
	bk := &BuildKitRunner{
		Clientset: fake.NewSimpleClientset(),
		Execer:    &fakeBuildExecer{},
	}
	for _, comp := range []string{"fsb-controller", "server"} {
		_, err := bk.Run(context.Background(), Options{
			Components:     []string{comp},
			OpenSandboxDir: t.TempDir(),
			FastSandboxDir: t.TempDir(),
			Platform:       "linux/arm64",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "linux/amd64")
	}
}

func TestBuildKitRunner_MultiHostSecretRequiresExplicitRegistry(t *testing.T) {
	osbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "server"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "server/Dockerfile"), []byte("FROM python:3.10-slim\n"), 0o644))

	dockerCfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"registry-public.example.com": map[string]any{"auth": "dGVzdDp0ZXN0"},
			"registry-vpc.example.com":    map[string]any{"auth": "dGVzdDp0ZXN0"},
		},
	})
	require.NoError(t, err)

	cs := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultRegistrySecretName, Namespace: "opensandbox-bench-run"},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerCfg},
		},
	)
	bk := &BuildKitRunner{Clientset: cs, Execer: &fakeBuildExecer{}}
	_, err = bk.Run(context.Background(), Options{
		Namespace:      "opensandbox-bench-run",
		Components:     []string{"server"},
		OpenSandboxDir: osbDir,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "multiple registry hosts")
	require.Contains(t, err.Error(), "registry-public.example.com")
	require.Contains(t, err.Error(), "registry-vpc.example.com")
}

func TestBuildKitRunner_WaitReadyToleratesTransientGetError(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "bk-pod", Namespace: "opensandbox-bench-run"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
	)
	var getCalls atomic.Int32
	cs.PrependReactor("get", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if getCalls.Add(1) == 1 {
			return true, nil, fmt.Errorf("transient apiserver blip")
		}
		return false, nil, nil
	})

	bk := &BuildKitRunner{
		Clientset:    cs,
		Execer:       &fakeBuildExecer{},
		PollInterval: 10 * time.Millisecond,
		ReadyTimeout: 2 * time.Second,
	}
	err := bk.waitBuildKitReady(context.Background(), "opensandbox-bench-run", "bk-pod")
	require.NoError(t, err)
	require.GreaterOrEqual(t, getCalls.Load(), int32(2))
}

func TestDefaultAutoTag_CoversBothReposAndDirtyState(t *testing.T) {
	now := time.Date(2026, 11, 28, 5, 30, 0, 0, time.UTC)
	require.Equal(t, "bench-osb-11111111-fsb-22222222", defaultAutoTag(true, "11111111aa", false, true, "22222222bb", false, now))
	require.Equal(t, "bench-osb-11111111-fsb-22222222-dirty-20261128053000", defaultAutoTag(true, "11111111aa", false, true, "22222222bb", true, now))
	require.Equal(t, "bench-fsb-22222222", defaultAutoTag(false, "", false, true, "22222222bb", false, now))
}

func TestBuildKitRunner_NoPushRejectsOCIToolsDependentsWithoutOverride(t *testing.T) {
	bk := &BuildKitRunner{
		Clientset: fake.NewSimpleClientset(),
		Execer:    &fakeBuildExecer{},
	}
	_, err := bk.Run(context.Background(), Options{
		Components:     []string{"fsb-firecracker-runtime"},
		FastSandboxDir: t.TempDir(),
		NoPush:         true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "--no-push")
	require.Contains(t, err.Error(), "--oci-tools-image")
}

func TestPEP440VersionFromTag(t *testing.T) {
	require.Equal(t, "1.3.0rc4", pep440VersionFromTag("release-1.3.0-rc.4"))
	require.Equal(t, "1.3.0rc5", pep440VersionFromTag("v1.3.0-rc.5"))
	require.Equal(t, "1.3.0", pep440VersionFromTag("v1.3.0"))
	require.Equal(t, "0.2.2", pep440VersionFromTag("0.2.2"))
	require.Equal(t, "", pep440VersionFromTag("bench-6817b13ee"))
	require.Equal(t, "", pep440VersionFromTag("dev"))
}

func TestBuildHelmOverrides_ExecdEgressConfigTomlAndImagePullSecrets(t *testing.T) {
	reg := "acr.example.com"
	prefix := "opensandbox"
	tag := "v1.3.0-test"
	results := []ComponentBuildResult{
		{Component: "server", Image: FullImageRef(reg, prefix, "server", tag)},
		{Component: "controller", Image: FullImageRef(reg, prefix, "controller", tag)},
		{Component: "ingress", Image: FullImageRef(reg, prefix, "ingress", tag)},
		{Component: "execd", Image: FullImageRef(reg, prefix, "execd", tag)},
		{Component: "egress", Image: FullImageRef(reg, prefix, "egress", tag)},
		{Component: "fsb-controller", Image: FullImageRef(reg, prefix, "fsb-controller", tag)},
		{Component: "fsb-fastlet", Image: FullImageRef(reg, prefix, "fsb-fastlet", tag)},
		{Component: "fsb-fastlet-proxy", Image: FullImageRef(reg, prefix, "fsb-fastlet-proxy", tag)},
		{Component: "fsb-janitor", Image: FullImageRef(reg, prefix, "fsb-janitor", tag)},
		{Component: "fsb-firecracker-runtime", Image: FullImageRef(reg, prefix, "fsb-firecracker-runtime", tag)},
		{Component: "fsb-sandboxtemplate-builder", Image: FullImageRef(reg, prefix, "fsb-sandboxtemplate-builder", tag)},
	}

	overrides := BuildHelmOverridesWithOptions(reg, prefix, tag, results, HelmOverrideOptions{
		ImagePullSecrets: []string{"template-oci-publish-secret", "extra-pull-secret", "template-oci-publish-secret", " "},
	})

	expectedPullSecrets := []map[string]any{
		{"name": "template-oci-publish-secret"},
		{"name": "extra-pull-secret"},
	}
	for _, chartKey := range []string{"opensandbox-server", "opensandbox-controller", "ingress-gateway", "fast-sandbox"} {
		chartMap, ok := overrides[chartKey].(map[string]any)
		require.True(t, ok, "missing subchart %s", chartKey)
		require.Equal(t, expectedPullSecrets, chartMap["imagePullSecrets"], "subchart %s must carry imagePullSecrets", chartKey)
	}

	serverMap := overrides["opensandbox-server"].(map[string]any)
	require.NotContains(t, serverMap, "configToml", "configToml must not be emitted by default so layered helm upgrades do not clobber cluster settings")

	profileImgs := overrides["benchmarkProfileImages"].(map[string]any)
	require.Equal(t, FullImageRef(reg, prefix, "execd", tag), profileImgs["execd"])
	require.Equal(t, FullImageRef(reg, prefix, "egress", tag), profileImgs["egress"])
	require.Equal(t, FullImageRef(reg, prefix, "fsb-fastlet", tag), profileImgs["fsb-fastlet"])

	// Opt-in BaseServerConfigToml patches [runtime].execd_image and [egress].image
	// in-place while preserving cluster-specific settings.
	baseToml := `[server]
host = "0.0.0.0"
port = 80
api_key = "secret-key"

[runtime]
type = "kubernetes"
execd_image = "old.example.com/opensandbox/execd:old"

[kubernetes]
namespace = "opensandbox-dataplane"
workload_provider = "fastsandbox"
fastpath_endpoint = "fast-sandbox-fastpath.opensandbox-system.svc.cluster.local:9090"

[egress]
image = "old.example.com/opensandbox/egress:old"
mode = "dns+nft"
`
	patched := BuildHelmOverridesWithOptions(reg, prefix, tag, results, HelmOverrideOptions{
		ImagePullSecrets:     []string{"template-oci-publish-secret"},
		BaseServerConfigToml: baseToml,
	})
	patchedServerMap := patched["opensandbox-server"].(map[string]any)
	configToml, ok := patchedServerMap["configToml"].(string)
	require.True(t, ok, "opensandbox-server.configToml must be emitted when BaseServerConfigToml is provided")
	require.Contains(t, configToml, fmt.Sprintf("execd_image = %q", FullImageRef(reg, prefix, "execd", tag)))
	require.Contains(t, configToml, fmt.Sprintf("image = %q", FullImageRef(reg, prefix, "egress", tag)))
	require.Contains(t, configToml, `api_key = "secret-key"`)
	require.Contains(t, configToml, `workload_provider = "fastsandbox"`)
	require.Contains(t, configToml, `fastpath_endpoint = "fast-sandbox-fastpath.opensandbox-system.svc.cluster.local:9090"`)

	// Building only execd without BaseServerConfigToml must not emit opensandbox-server.
	execdOnly := BuildHelmOverrides(reg, prefix, tag, []ComponentBuildResult{
		{Component: "execd", Image: FullImageRef(reg, prefix, "execd", tag)},
	})
	require.NotContains(t, execdOnly, "opensandbox-server")
	require.Equal(t, FullImageRef(reg, prefix, "execd", tag), execdOnly["benchmarkProfileImages"].(map[string]any)["execd"])

	// Building only execd WITH BaseServerConfigToml patches only execd_image and keeps existing egress image.
	execdPatched := BuildHelmOverridesWithOptions(reg, prefix, tag, []ComponentBuildResult{
		{Component: "execd", Image: FullImageRef(reg, prefix, "execd", tag)},
	}, HelmOverrideOptions{BaseServerConfigToml: baseToml})
	execdToml := execdPatched["opensandbox-server"].(map[string]any)["configToml"].(string)
	require.Contains(t, execdToml, fmt.Sprintf("execd_image = %q", FullImageRef(reg, prefix, "execd", tag)))
	require.Contains(t, execdToml, `image = "old.example.com/opensandbox/egress:old"`)
}

func TestBuildKitRunner_OptionalRegistrySecretForNoPushAndPlainHTTP(t *testing.T) {
	osbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "server"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "server/Dockerfile"), []byte("FROM python:3.10-slim\n"), 0o644))

	runCase := func(t *testing.T, opts Options) (*BuildManifest, *corev1.Pod, error) {
		t.Helper()
		cs := fake.NewSimpleClientset(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}},
		)
		var (
			podMu   sync.Mutex
			seenPod *corev1.Pod
		)
		stopWatch := make(chan struct{})
		defer close(stopWatch)
		go func() {
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopWatch:
					return
				case <-ticker.C:
					pods, err := cs.CoreV1().Pods("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
					if err != nil {
						continue
					}
					for i := range pods.Items {
						p := &pods.Items[i]
						podMu.Lock()
						if seenPod == nil {
							seenPod = p.DeepCopy()
						}
						podMu.Unlock()
						if p.Status.Phase != corev1.PodRunning {
							p.Status.Phase = corev1.PodRunning
							_, _ = cs.CoreV1().Pods("opensandbox-bench-run").UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
						}
					}
				}
			}
		}()

		bk := &BuildKitRunner{
			Clientset:    cs,
			Execer:       &fakeBuildExecer{},
			PollInterval: 10 * time.Millisecond,
			ReadyTimeout: 3 * time.Second,
		}
		manifest, err := bk.Run(context.Background(), opts)
		podMu.Lock()
		captured := seenPod
		podMu.Unlock()
		return manifest, captured, err
	}

	t.Run("no-push without registry secret succeeds", func(t *testing.T) {
		manifest, pod, err := runCase(t, Options{
			Namespace:          "opensandbox-bench-run",
			Tag:                "nopush-v1",
			Components:         []string{"server"},
			OpenSandboxDir:     osbDir,
			RegistrySecretName: DefaultRegistrySecretName,
			NoPush:             true,
		})
		require.NoError(t, err)
		require.Empty(t, manifest.RegistrySecret)
		require.NotNil(t, pod)
		require.Empty(t, pod.Spec.ImagePullSecrets)
		for _, v := range pod.Spec.Volumes {
			require.NotEqual(t, "docker-config", v.Name)
		}
		for _, vm := range pod.Spec.Containers[0].VolumeMounts {
			require.NotEqual(t, "docker-config", vm.Name)
		}
	})

	t.Run("plain-http with explicit registry without secret succeeds", func(t *testing.T) {
		manifest, pod, err := runCase(t, Options{
			Namespace:          "opensandbox-bench-run",
			Registry:           "registry.local:5000",
			Tag:                "http-v1",
			Components:         []string{"server"},
			OpenSandboxDir:     osbDir,
			RegistrySecretName: DefaultRegistrySecretName,
			PlainHTTP:          true,
		})
		require.NoError(t, err)
		require.Equal(t, "registry.local:5000", manifest.Registry)
		require.Empty(t, manifest.RegistrySecret)
		require.NotNil(t, pod)
		require.Empty(t, pod.Spec.ImagePullSecrets)
	})

	t.Run("auto-detected plain-http with explicit registry without secret succeeds", func(t *testing.T) {
		manifest, pod, err := runCase(t, Options{
			Namespace:          "opensandbox-bench-run",
			Registry:           "opensandbox-bench-registry.opensandbox-bench-run.svc:5000",
			Tag:                "auto-http-v1",
			Components:         []string{"server"},
			OpenSandboxDir:     osbDir,
			RegistrySecretName: DefaultRegistrySecretName,
		})
		require.NoError(t, err)
		require.Empty(t, manifest.RegistrySecret)
		require.NotNil(t, pod)
		require.Empty(t, pod.Spec.ImagePullSecrets)
	})

	t.Run("authenticated HTTPS push without secret still fails", func(t *testing.T) {
		_, _, err := runCase(t, Options{
			Namespace:          "opensandbox-bench-run",
			Registry:           "acr.example.com",
			Tag:                "https-v1",
			Components:         []string{"server"},
			OpenSandboxDir:     osbDir,
			RegistrySecretName: DefaultRegistrySecretName,
		})
		require.Error(t, err)
		require.ErrorIs(t, err, errRegistrySecretNotFound)
	})
}

func TestParseToleration_AndPodTolerations(t *testing.T) {
	cases := []struct {
		spec    string
		want    corev1.Toleration
		wantErr bool
	}{
		{
			spec: "dedicated=build:NoSchedule",
			want: corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "build", Effect: corev1.TaintEffectNoSchedule},
		},
		{
			spec: "node-role.kubernetes.io/control-plane:PreferNoSchedule",
			want: corev1.Toleration{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectPreferNoSchedule},
		},
		{
			spec: "dedicated=build",
			want: corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "build"},
		},
		{
			spec: "gpu",
			want: corev1.Toleration{Key: "gpu", Operator: corev1.TolerationOpExists},
		},
		{
			spec: ":NoExecute",
			want: corev1.Toleration{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		},
		{
			spec: "*",
			want: corev1.Toleration{Operator: corev1.TolerationOpExists},
		},
		{spec: "", wantErr: true},
		{spec: "=val:NoSchedule", wantErr: true},
		{spec: "key=val:BadEffect", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ParseToleration(tc.spec)
		if tc.wantErr {
			require.Error(t, err, "spec=%q", tc.spec)
			continue
		}
		require.NoError(t, err, "spec=%q", tc.spec)
		require.Equal(t, tc.want, got, "spec=%q", tc.spec)
	}

	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}})
	bk := &BuildKitRunner{Clientset: cs, Execer: &fakeBuildExecer{}}
	tols := []corev1.Toleration{
		{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "build", Effect: corev1.TaintEffectNoSchedule},
	}
	err := bk.createBuildKitPod(context.Background(), Options{
		Namespace:     "opensandbox-bench-run",
		BuildKitImage: DefaultBuildKitImage,
		Tolerations:   tols,
	}, "bk-tol-test", "")
	require.NoError(t, err)
	pod, err := cs.CoreV1().Pods("opensandbox-bench-run").Get(context.Background(), "bk-tol-test", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, tols, pod.Spec.Tolerations)
}

type verifyingStreamExecer struct {
	mu           sync.Mutex
	failUpload   bool
	extracted    map[string]bool
	failComps    map[string]error
	compDelay    time.Duration
	startedComps []string
}

func (e *verifyingStreamExecer) Exec(ctx context.Context, req runner.ExecRequest) error {
	if len(req.Command) >= 3 && req.Command[0] == "sh" && strings.Contains(req.Command[2], "tar -xzf") {
		if e.failUpload {
			return fmt.Errorf("simulated exec stream failure")
		}
		gzr, err := gzip.NewReader(req.Stdin)
		if err != nil {
			return err
		}
		defer gzr.Close()
		tr := tar.NewReader(gzr)
		e.mu.Lock()
		if e.extracted == nil {
			e.extracted = make(map[string]bool)
		}
		e.mu.Unlock()
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if hdr.Typeflag == tar.TypeReg {
				_, _ = io.Copy(io.Discard, tr)
				e.mu.Lock()
				e.extracted[hdr.Name] = true
				e.mu.Unlock()
			}
		}
		return nil
	}
	if len(req.Command) >= 4 && req.Command[0] == "buildctl" && req.Command[3] == "build" {
		var comp string
		for i := 0; i+1 < len(req.Command); i++ {
			if req.Command[i] == "--metadata-file" {
				base := filepath.Base(req.Command[i+1])
				comp = strings.TrimSuffix(strings.TrimPrefix(base, "meta-"), ".json")
			}
		}
		e.mu.Lock()
		e.startedComps = append(e.startedComps, comp)
		failErr := e.failComps[comp]
		delay := e.compDelay
		e.mu.Unlock()
		if failErr != nil {
			return failErr
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	if len(req.Command) == 2 && req.Command[0] == "cat" {
		if req.Stdout != nil {
			_, _ = io.WriteString(req.Stdout, `{"containerimage.digest":"sha256:abc123"}`)
		}
		return nil
	}
	return nil
}

func TestBuildKitRunner_StreamRepoContextIntegrityAndEarlyExecError(t *testing.T) {
	osbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "server"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "server/Dockerfile"), []byte("FROM python:3.10-slim\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "server/app.py"), []byte("print('hi')\n"), 0o644))

	comps, err := ResolveComponents([]string{"server"}, "")
	require.NoError(t, err)

	execer := &verifyingStreamExecer{}
	bk := &BuildKitRunner{Clientset: fake.NewSimpleClientset(), Execer: execer}
	require.NoError(t, bk.streamRepoContext(context.Background(), "ns", "pod", "/workspace/opensandbox", osbDir, RepoOpenSandbox, comps, nil))
	require.True(t, execer.extracted["server/Dockerfile"])
	require.True(t, execer.extracted["server/app.py"])

	// Early exec error must return cleanly without deadlocking the pipe writer goroutine.
	failExecer := &verifyingStreamExecer{failUpload: true}
	bkFail := &BuildKitRunner{Clientset: fake.NewSimpleClientset(), Execer: failExecer}
	err = bkFail.streamRepoContext(context.Background(), "ns", "pod", "/workspace/opensandbox", osbDir, RepoOpenSandbox, comps, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "simulated exec stream failure")
}

func TestBuildKitRunner_Stage2DoesNotCancelSiblingsAndReturnsPartialManifest(t *testing.T) {
	osbDir := t.TempDir()
	for _, rel := range []string{
		"server/Dockerfile",
		"kubernetes/Dockerfile",
		"components/ingress/Dockerfile",
		"components/egress/Dockerfile",
	} {
		full := filepath.Join(osbDir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte("FROM scratch\n"), 0o644))
	}

	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}})
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ticker.C:
				pods, err := cs.CoreV1().Pods("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
				if err != nil {
					continue
				}
				for i := range pods.Items {
					p := &pods.Items[i]
					if p.Status.Phase != corev1.PodRunning {
						p.Status.Phase = corev1.PodRunning
						_, _ = cs.CoreV1().Pods("opensandbox-bench-run").UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
					}
				}
			}
		}
	}()

	execer := &verifyingStreamExecer{
		compDelay: 60 * time.Millisecond,
		failComps: map[string]error{
			"controller": fmt.Errorf("controller compile error"),
			"egress":     fmt.Errorf("egress compile error"),
		},
	}
	bk := &BuildKitRunner{
		Clientset:    cs,
		Execer:       execer,
		PollInterval: 10 * time.Millisecond,
		ReadyTimeout: 3 * time.Second,
	}

	manifest, err := bk.Run(context.Background(), Options{
		Namespace:      "opensandbox-bench-run",
		Registry:       "127.0.0.1:5000",
		Tag:            "partial-v1",
		Components:     []string{"server", "controller", "ingress", "egress"},
		OpenSandboxDir: osbDir,
		Concurrency:    4,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "2 component build(s) failed")
	require.Contains(t, err.Error(), "controller compile error")
	require.Contains(t, err.Error(), "egress compile error")

	// Healthy sibling builds ("server" and "ingress") must have finished and been recorded
	// in the partial manifest despite "controller" and "egress" failing immediately.
	require.NotNil(t, manifest)
	require.Len(t, manifest.Images, 2)
	require.Equal(t, "server", manifest.Images[0].Component)
	require.Equal(t, "ingress", manifest.Images[1].Component)
}

func TestBuildKitRunner_CacheMemoryAndMutualExclusion(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}})
	bk := &BuildKitRunner{Clientset: cs, Execer: &fakeBuildExecer{}}

	// Mutual exclusion fails before touching the cluster.
	_, err := bk.Run(context.Background(), Options{
		Namespace:      "opensandbox-bench-run",
		Components:     []string{"server"},
		OpenSandboxDir: t.TempDir(),
		CacheMemory:    true,
		CacheHostPath:  "/dev/shm/buildkit",
		NoPush:         true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "--cache-memory")
	require.Contains(t, err.Error(), "--cache-host-path")
	require.Contains(t, err.Error(), "mutually exclusive")

	// CacheMemory backs /var/lib/buildkit with EmptyDir{Medium: Memory}.
	require.NoError(t, bk.createBuildKitPod(context.Background(), Options{
		Namespace:     "opensandbox-bench-run",
		BuildKitImage: DefaultBuildKitImage,
		CacheMemory:   true,
	}, "bk-mem-test", ""))

	pod, err := cs.CoreV1().Pods("opensandbox-bench-run").Get(context.Background(), "bk-mem-test", metav1.GetOptions{})
	require.NoError(t, err)
	var stateVol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == "buildkit-state" {
			stateVol = &pod.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, stateVol)
	require.NotNil(t, stateVol.EmptyDir)
	require.Equal(t, corev1.StorageMediumMemory, stateVol.EmptyDir.Medium)
	require.Nil(t, stateVol.HostPath)
}

func TestBuildKitRunner_EvictionDiagnosticOnBuildFailure(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "bk-evicted", Namespace: "opensandbox-bench-run"},
			Status: corev1.PodStatus{
				Phase:   corev1.PodFailed,
				Reason:  "Evicted",
				Message: "The node was low on resource: ephemeral-storage. Container buildkitd was using 18Gi.",
			},
		},
	)
	execer := &verifyingStreamExecer{
		failComps: map[string]error{
			"server": fmt.Errorf("error executing command in container: EOF"),
		},
	}
	bk := &BuildKitRunner{Clientset: cs, Execer: execer}

	comp, err := ResolveComponents([]string{"server"}, "")
	require.NoError(t, err)

	_, err = bk.buildComponent(context.Background(), Options{
		Namespace:  "opensandbox-bench-run",
		Registry:   "127.0.0.1:5000",
		RepoPrefix: DefaultRepoPrefix,
		Tag:        "evict-test",
		Platform:   DefaultPlatform,
		PlainHTTP:  true,
	}, "bk-evicted", comp[0], "", "abc123", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "Evicted")
	require.Contains(t, err.Error(), "ephemeral-storage")
	require.Contains(t, err.Error(), "--cache-memory")
	require.Contains(t, err.Error(), "--cache-host-path /dev/shm/")
}

func TestArchiveRepoContext_ExcludesVendorDirectory(t *testing.T) {
	osbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "components/execd/vendor/example.com/pkg"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "components/internal"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "components/execd/Dockerfile"), []byte("FROM golang:1.24\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "components/execd/go.mod"), []byte("module example.com/execd\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "components/execd/main.go"), []byte("package main\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "components/execd/vendor/modules.txt"), []byte("# stale vendor\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "components/execd/vendor/example.com/pkg/pkg.go"), []byte("package pkg\n"), 0o644))

	comps, err := ResolveComponents([]string{"execd"}, "")
	require.NoError(t, err)
	tarGz, err := ArchiveRepoContext(osbDir, RepoOpenSandbox, comps, nil)
	require.NoError(t, err)

	gzr, err := gzip.NewReader(bytes.NewReader(tarGz))
	require.NoError(t, err)
	defer gzr.Close()
	tr := tar.NewReader(gzr)

	entries := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			entries[hdr.Name] = true
		}
	}

	require.True(t, entries["components/execd/Dockerfile"])
	require.True(t, entries["components/execd/go.mod"])
	require.True(t, entries["components/execd/main.go"])
	require.False(t, entries["components/execd/vendor/modules.txt"], "stale vendor/ must be excluded from uploaded context")
	require.False(t, entries["components/execd/vendor/example.com/pkg/pkg.go"], "stale vendor/ must be excluded from uploaded context")
}

func TestBuildKitRunner_DeletesPodAndSecretOnContextCancellation(t *testing.T) {
	osbDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(osbDir, "server"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(osbDir, "server/Dockerfile"), []byte("FROM python:3.10-slim\n"), 0o644))

	dockerCfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"acr.example.com": map[string]any{"auth": "dGVzdDp0ZXN0"},
		},
	})
	require.NoError(t, err)

	cs := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-system"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opensandbox-bench-run"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultRegistrySecretName, Namespace: "opensandbox-system"},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerCfg},
		},
	)

	var (
		delMu          sync.Mutex
		podDelOpts     *metav1.DeleteOptions
		secretDelOpts  *metav1.DeleteOptions
	)
	cs.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if da, ok := action.(k8stesting.DeleteAction); ok {
			opts := da.GetDeleteOptions()
			delMu.Lock()
			podDelOpts = &opts
			delMu.Unlock()
		}
		return false, nil, nil
	})
	cs.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if da, ok := action.(k8stesting.DeleteAction); ok {
			opts := da.GetDeleteOptions()
			delMu.Lock()
			secretDelOpts = &opts
			delMu.Unlock()
		}
		return false, nil, nil
	})

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ticker.C:
				pods, err := cs.CoreV1().Pods("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
				if err != nil {
					continue
				}
				for i := range pods.Items {
					p := &pods.Items[i]
					if p.Status.Phase != corev1.PodRunning {
						p.Status.Phase = corev1.PodRunning
						_, _ = cs.CoreV1().Pods("opensandbox-bench-run").UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
					}
				}
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	execer := &verifyingStreamExecer{compDelay: 5 * time.Second}
	go func() {
		// Wait until buildctl starts, then cancel ctx to simulate SIGINT/SIGTERM.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			execer.mu.Lock()
			started := len(execer.startedComps) > 0
			execer.mu.Unlock()
			if started {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	bk := &BuildKitRunner{
		Clientset:    cs,
		Execer:       execer,
		PollInterval: 10 * time.Millisecond,
		ReadyTimeout: 3 * time.Second,
	}
	_, err = bk.Run(ctx, Options{
		Namespace:      "opensandbox-bench-run",
		Tag:            "cancel-v1",
		Components:     []string{"server"},
		OpenSandboxDir: osbDir,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)

	// Both BuildKit pod and mirrored registry secret must be deleted despite ctx cancellation.
	pods, err := cs.CoreV1().Pods("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, pods.Items)
	secrets, err := cs.CoreV1().Secrets("opensandbox-bench-run").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, secrets.Items)

	delMu.Lock()
	defer delMu.Unlock()
	require.NotNil(t, podDelOpts)
	require.NotNil(t, podDelOpts.PropagationPolicy)
	require.Equal(t, metav1.DeletePropagationBackground, *podDelOpts.PropagationPolicy)
	require.NotNil(t, secretDelOpts)
	require.NotNil(t, secretDelOpts.PropagationPolicy)
	require.Equal(t, metav1.DeletePropagationBackground, *secretDelOpts.PropagationPolicy)
}
