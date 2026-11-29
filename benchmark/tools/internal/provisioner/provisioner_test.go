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

package provisioner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
)

type fakeCmdRunner struct {
	mu    sync.Mutex
	calls [][]string
	err   error
}

func (f *fakeCmdRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	return nil, f.err
}

type fakePodExecer struct {
	mu    sync.Mutex
	calls []execCall
	fn    func(namespace, podName, container string, command []string) (string, string, error)
}

type execCall struct {
	Namespace string
	Pod       string
	Container string
	Command   []string
}

func (f *fakePodExecer) Exec(_ context.Context, namespace, podName, container string, command []string) (string, string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, execCall{
		Namespace: namespace,
		Pod:       podName,
		Container: container,
		Command:   append([]string(nil), command...),
	})
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(namespace, podName, container, command)
	}
	return "", "", nil
}

type fakePodLogReader struct {
	logs string
	err  error
}

func (f fakePodLogReader) ReadLogs(_ context.Context, _ kubernetes.Interface, _, _, _ string) (string, error) {
	return f.logs, f.err
}

type fakeTemplateCatalog struct {
	mu           sync.Mutex
	listFn       func(ctx context.Context, opts opensandbox.ListTemplatesOptions) (*opensandbox.ListTemplatesResponse, error)
	createFn     func(ctx context.Context, req opensandbox.CreateTemplateRequest) (*opensandbox.TemplateInfo, error)
	getFn        func(ctx context.Context, templateID string) (*opensandbox.TemplateInfo, error)
	deleteFn     func(ctx context.Context, templateID string) error
	createCalls  []opensandbox.CreateTemplateRequest
	deleteCalls  []string
	listCalls    int
	getCallCount int
}

func (f *fakeTemplateCatalog) ListTemplates(ctx context.Context, opts opensandbox.ListTemplatesOptions) (*opensandbox.ListTemplatesResponse, error) {
	f.mu.Lock()
	f.listCalls++
	fn := f.listFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, opts)
	}
	return &opensandbox.ListTemplatesResponse{}, nil
}

func (f *fakeTemplateCatalog) CreateTemplate(ctx context.Context, req opensandbox.CreateTemplateRequest) (*opensandbox.TemplateInfo, error) {
	f.mu.Lock()
	f.createCalls = append(f.createCalls, req)
	fn := f.createFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &opensandbox.TemplateInfo{TemplateID: "tpl-created"}, nil
}

func (f *fakeTemplateCatalog) GetTemplate(ctx context.Context, templateID string) (*opensandbox.TemplateInfo, error) {
	f.mu.Lock()
	f.getCallCount++
	fn := f.getFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, templateID)
	}
	return &opensandbox.TemplateInfo{TemplateID: templateID}, nil
}

func (f *fakeTemplateCatalog) DeleteTemplate(ctx context.Context, templateID string) error {
	f.mu.Lock()
	f.deleteCalls = append(f.deleteCalls, templateID)
	fn := f.deleteFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, templateID)
	}
	return nil
}

func newTestProvisioner() *OverlayBDProvisioner {
	p := NewOverlayBDProvisioner()
	p.PollInterval = 5 * time.Millisecond
	p.ReadyTimeout = 500 * time.Millisecond
	return p
}

func newBufferLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, &buf
}

func mustLoadDefaultProfile(t *testing.T) *profile.BenchmarkProfile {
	t.Helper()
	prof, err := profile.LoadEmbedded(profile.DefaultProfileName)
	require.NoError(t, err)
	return prof
}

func newFakeDynamicClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	sc := runtime.NewScheme()
	listKinds := map[schema.GroupVersionResource]string{
		sandboxGVR:         "SandboxList",
		sandboxSnapshotGVR: "SandboxSnapshotList",
		sandboxPoolGVR:     "SandboxPoolList",
		sandboxTemplateGVR: "SandboxTemplateList",
		apiServiceGVR:      "APIServiceList",
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(sc, listKinds, objects...)
}

func TestMergeDockerConfigJSONPreservesExistingCredentials(t *testing.T) {
	acrHost := "opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com"
	ephemeralHost := "opensandbox-bench-registry.opensandbox-bench-run.svc:5000"

	existing := map[string]any{
		"credHelpers": map[string]any{"gcr.io": "gcr"},
		"auths": map[string]any{
			acrHost: map[string]any{
				"username": "acr-user",
				"password": "acr-password",
				"auth":     base64.StdEncoding.EncodeToString([]byte("acr-user:acr-password")),
			},
			// Simulate stale empty {} entry from an older bench run.
			ephemeralHost: map[string]any{},
		},
	}
	rawExisting, err := json.Marshal(existing)
	require.NoError(t, err)

	mergedRaw, err := mergeDockerConfigJSON(rawExisting, ephemeralHost)
	require.NoError(t, err)

	var merged map[string]any
	require.NoError(t, json.Unmarshal(mergedRaw, &merged))
	require.Equal(t, map[string]any{"gcr.io": "gcr"}, merged["credHelpers"])

	auths, ok := merged["auths"].(map[string]any)
	require.True(t, ok)

	acrEntry, ok := auths[acrHost].(map[string]any)
	require.True(t, ok, "existing ACR credentials must be preserved")
	require.Equal(t, "acr-user", acrEntry["username"])
	require.Equal(t, "acr-password", acrEntry["password"])

	benchEntry, ok := auths[ephemeralHost].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "bench", benchEntry["username"])
	require.Equal(t, "bench", benchEntry["password"])
	require.Equal(t, "YmVuY2g6YmVuY2g=", benchEntry["auth"])
	require.True(t, hasNonEphemeralRegistryAuth(mergedRaw, ephemeralHost))

	// Stripping the ephemeral registry must keep ACR credentials intact.
	stripped, hasRemaining, err := stripRegistryFromDockerConfigJSON(mergedRaw, ephemeralHost)
	require.NoError(t, err)
	require.True(t, hasRemaining)
	var afterStrip map[string]any
	require.NoError(t, json.Unmarshal(stripped, &afterStrip))
	afterAuths := afterStrip["auths"].(map[string]any)
	require.Contains(t, afterAuths, acrHost)
	require.NotContains(t, afterAuths, ephemeralHost)

	// Stripping when only ephemeral registry exists returns hasRemaining=false.
	onlyEphemeral, err := buildDockerConfigJSON(ephemeralHost)
	require.NoError(t, err)
	require.False(t, hasNonEphemeralRegistryAuth(onlyEphemeral, ephemeralHost))
	_, hasRemaining, err = stripRegistryFromDockerConfigJSON(onlyEphemeral, ephemeralHost)
	require.NoError(t, err)
	require.False(t, hasRemaining)
}

func TestDeployEphemeralRegistryPreservesACRAndConfiguresRegistryCM(t *testing.T) {
	ctx := context.Background()
	prof := mustLoadDefaultProfile(t)
	prof.Environment.BenchNamespace = "opensandbox-bench-run"
	systemNS, resourceNS, benchNS := resolveNamespaces(prof)
	acrHost := "opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com"
	regHost := ephemeralRegistryHost(benchNS)

	acrCfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			acrHost: map[string]any{
				"username": "acr",
				"password": "secret",
				"auth":     base64.StdEncoding.EncodeToString([]byte("acr:secret")),
			},
		},
	})
	require.NoError(t, err)

	// Pre-existing ACR secret in systemNS (with user labels/annotations), none in resourceNS yet.
	client := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        ociPublishSecretName,
			Namespace:   systemNS,
			Labels:      map[string]string{"owner": "platform-team"},
			Annotations: map[string]string{"note": "do-not-clobber"},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: acrCfg,
		},
	})
	// Mark deployment ready immediately on Create so waitForDeploymentReady succeeds.
	client.PrependReactor("create", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		dep := action.(k8stesting.CreateAction).GetObject().(*appsv1.Deployment).DeepCopy()
		dep.Status.ReadyReplicas = 1
		dep.Status.AvailableReplicas = 1
		return false, dep, nil
	})
	client.PrependReactor("get", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAct := action.(k8stesting.GetAction)
		obj, err := client.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("deployments"), getAct.GetNamespace(), getAct.GetName())
		if err != nil {
			return true, nil, err
		}
		dep := obj.(*appsv1.Deployment).DeepCopy()
		dep.Status.ReadyReplicas = 1
		dep.Status.AvailableReplicas = 1
		return true, dep, nil
	})

	logger, _ := newBufferLogger()
	p := newTestProvisioner()
	rc := &resolvedClients{kube: client, logger: logger}

	require.NoError(t, p.deployEphemeralRegistry(ctx, rc, prof, systemNS, resourceNS, benchNS))

	// Verify systemNS secret preserved ACR creds + metadata AND added bench:bench auth.
	sysSec, err := client.CoreV1().Secrets(systemNS).Get(ctx, ociPublishSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "platform-team", sysSec.Labels["owner"])
	require.Equal(t, "do-not-clobber", sysSec.Annotations["note"])

	var sysCfg map[string]any
	require.NoError(t, json.Unmarshal(sysSec.Data[corev1.DockerConfigJsonKey], &sysCfg))
	sysAuths := sysCfg["auths"].(map[string]any)
	require.Contains(t, sysAuths, acrHost)
	require.Equal(t, "YmVuY2g6YmVuY2g=", sysAuths[regHost].(map[string]any)["auth"])

	// Verify resourceNS secret was seeded with BOTH ACR and ephemeral auths.
	resSec, err := client.CoreV1().Secrets(resourceNS).Get(ctx, ociPublishSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	var resCfg map[string]any
	require.NoError(t, json.Unmarshal(resSec.Data[corev1.DockerConfigJsonKey], &resCfg))
	resAuths := resCfg["auths"].(map[string]any)
	require.Contains(t, resAuths, acrHost)
	require.Equal(t, "YmVuY2g6YmVuY2g=", resAuths[regHost].(map[string]any)["auth"])

	// Verify fast-sandbox-registry ConfigMap includes secretRef even for plainHTTP ephemeral registry.
	require.NoError(t, p.ensureFastSandboxRegistryConfig(ctx, client, prof, resourceNS, benchNS))
	cm, err := client.CoreV1().ConfigMaps(resourceNS).Get(ctx, fastSandboxRegistryConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, cm.Data["registries.yaml"], "plainHTTP: true")
	require.Contains(t, cm.Data["registries.yaml"], "name: "+ociPublishSecretName)

	// Verify cleanupEphemeralPublishSecret strips ephemeral entry and preserves ACR secret.
	p.cleanupEphemeralPublishSecret(ctx, rc, systemNS, ociPublishSecretName, regHost)
	afterDown, err := client.CoreV1().Secrets(systemNS).Get(ctx, ociPublishSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	var afterCfg map[string]any
	require.NoError(t, json.Unmarshal(afterDown.Data[corev1.DockerConfigJsonKey], &afterCfg))
	require.Contains(t, afterCfg["auths"].(map[string]any), acrHost)
	require.NotContains(t, afterCfg["auths"].(map[string]any), regHost)
}

func TestEnsureDataplaneImagePullSecretsAndPoolDefaults(t *testing.T) {
	ctx := context.Background()
	prof := mustLoadDefaultProfile(t)
	prof.Stack.FastSandbox.Pool.ImagePullSecrets = []string{"acr-image-pull-secret"}
	_, resourceNS, benchNS := resolveNamespaces(prof)

	mergedCfg, err := mergeDockerConfigJSON([]byte(`{"auths":{"acr.example.com":{"auth":"YTpi"}}}`), ephemeralRegistryHost(benchNS))
	require.NoError(t, err)

	client := fake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: ociPublishSecretName, Namespace: resourceNS},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: mergedCfg},
		},
		&corev1.ServiceAccount{
			ObjectMeta:       metav1.ObjectMeta{Name: "default", Namespace: resourceNS},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "pre-existing-secret"}},
		},
	)
	logger, _ := newBufferLogger()
	p := newTestProvisioner()
	rc := &resolvedClients{kube: client, logger: logger}

	pullSecrets, err := p.ensureDataplaneImagePullSecrets(ctx, rc, prof, resourceNS, benchNS)
	require.NoError(t, err)
	require.Equal(t, []string{"acr-image-pull-secret", ociPublishSecretName}, pullSecrets)

	for _, saName := range []string{"sandbox-template-builder", "default", "fast-sandbox-fastlet"} {
		sa, err := client.CoreV1().ServiceAccounts(resourceNS).Get(ctx, saName, metav1.GetOptions{})
		require.NoError(t, err, "SA %s should exist", saName)
		var names []string
		for _, ref := range sa.ImagePullSecrets {
			names = append(names, ref.Name)
		}
		require.Contains(t, names, "acr-image-pull-secret")
		require.Contains(t, names, ociPublishSecretName)
		if saName == "default" {
			require.Contains(t, names, "pre-existing-secret")
		}
	}

	// Idempotent second call does not duplicate entries.
	_, err = p.ensureDataplaneImagePullSecrets(ctx, rc, prof, resourceNS, benchNS)
	require.NoError(t, err)
	sa, err := client.CoreV1().ServiceAccounts(resourceNS).Get(ctx, "default", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, sa.ImagePullSecrets, 3)

	// Verify SandboxPool CR carries merged pullSecrets and default maxSandboxesPerPod=1000.
	prof.Stack.FastSandbox.Pool.MaxSandboxesPerPod = 0
	poolCR := buildResourceAwarePoolCRWithPullSecrets(prof, resourceNS, pullSecrets)
	maxPerPod, found, err := unstructured.NestedInt64(poolCR.Object, "spec", "maxSandboxesPerPod")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(profile.DefaultMaxSandboxesPerPod), maxPerPod)

	rawPullSecrets, found, err := unstructured.NestedSlice(poolCR.Object, "spec", "fastletTemplate", "spec", "imagePullSecrets")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []any{
		map[string]any{"name": "acr-image-pull-secret"},
		map[string]any{"name": ociPublishSecretName},
	}, rawPullSecrets)
}

func TestEnsureRunnerRBACIncludesPodsProxy(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	p := newTestProvisioner()

	require.NoError(t, p.ensureRunnerRBAC(ctx, client, "opensandbox-bench"))
	cr, err := client.RbacV1().ClusterRoles().Get(ctx, runnerClusterRoleName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, cr.Rules)
	require.Contains(t, cr.Rules[0].Resources, "pods/proxy")
}

func TestCleanStaleOverlayBDCredentials(t *testing.T) {
	ctx := context.Background()
	const (
		systemNS   = "opensandbox-system"
		resourceNS = "opensandbox-dataplane"
	)

	makeRuntimePod := func(name, node string, ublkdReady, janitorReady bool) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: systemNS,
				Labels:    map[string]string{"app": "fast-sandbox", "component": "firecracker-runtime"},
			},
			Spec: corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "overlaybd-ublkd", Ready: ublkdReady},
					{Name: "janitor", Ready: janitorReady},
				},
			},
		}
	}

	t.Run("removes cred.json on idle nodes and skips nodes with active ublk mounts", func(t *testing.T) {
		kube := fake.NewSimpleClientset(
			makeRuntimePod("firecracker-runtime-a", "node-a", true, true),
			makeRuntimePod("firecracker-runtime-b", "node-b", true, true),
			makeRuntimePod("firecracker-runtime-c", "node-c", false, true),
		)
		dyn := newFakeDynamicClient()
		execer := &fakePodExecer{
			fn: func(_, podName, container string, cmd []string) (string, string, error) {
				joined := strings.Join(cmd, " ")
				if strings.Contains(joined, "/v1/pool") {
					if podName == "firecracker-runtime-b" {
						return `{"idle":10,"active":2}`, "", nil
					}
					return `{"idle":10,"active":0}`, "", nil
				}
				return "REMOVED\n", "", nil
			},
		}
		logger, logBuf := newBufferLogger()
		p := newTestProvisioner()
		rc := &resolvedClients{kube: kube, dyn: dyn, execer: execer, logger: logger}

		require.NoError(t, p.cleanStaleOverlayBDCredentials(ctx, rc, systemNS, resourceNS))

		var rmPods []string
		for _, c := range execer.calls {
			if strings.Contains(strings.Join(c.Command, " "), defaultOverlayBDCredPath) {
				rmPods = append(rmPods, c.Pod+":"+c.Container)
			}
		}
		require.ElementsMatch(t, []string{
			"firecracker-runtime-a:overlaybd-ublkd",
			"firecracker-runtime-c:janitor",
		}, rmPods)
		require.Contains(t, logBuf.String(), "active overlaybd sandboxes detected")
		require.Contains(t, logBuf.String(), "removed stale host overlaybd cred.json")
	})

	t.Run("skips cleanup with warning when active Sandbox CRs exist", func(t *testing.T) {
		kube := fake.NewSimpleClientset(makeRuntimePod("firecracker-runtime-a", "node-a", true, true))
		activeSB := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "sandbox.fast.io/v1alpha2",
				"kind":       "Sandbox",
				"metadata": map[string]any{
					"name":      "sb-active-1",
					"namespace": resourceNS,
				},
			},
		}
		dyn := newFakeDynamicClient()
		_, err := dyn.Resource(sandboxGVR).Namespace(resourceNS).Create(ctx, activeSB, metav1.CreateOptions{})
		require.NoError(t, err)
		execer := &fakePodExecer{}
		logger, logBuf := newBufferLogger()
		p := newTestProvisioner()
		rc := &resolvedClients{kube: kube, dyn: dyn, execer: execer, logger: logger}

		require.NoError(t, p.cleanStaleOverlayBDCredentials(ctx, rc, systemNS, resourceNS))
		require.Empty(t, execer.calls, "must not exec cleanup when active Sandbox CRs exist")
		require.Contains(t, logBuf.String(), "active Sandbox CR(s) exist")
	})
}

func TestIsTransientPollError(t *testing.T) {
	require.True(t, isTransientPollError(io.EOF))
	require.True(t, isTransientPollError(io.ErrUnexpectedEOF))
	require.True(t, isTransientPollError(syscall.ECONNRESET))
	require.True(t, isTransientPollError(errors.New("read tcp 10.0.0.1:1234->47.236.3.82:6443: read: connection reset by peer")))
	require.True(t, isTransientPollError(errors.New("http2: client connection lost")))
	require.True(t, isTransientPollError(errors.New("Client.Timeout exceeded while awaiting headers")))
	require.True(t, isTransientPollError(errors.New("unexpected EOF")))
	require.True(t, isTransientPollError(apierrors.NewTooManyRequests("slow down", 1)))
	require.True(t, isTransientPollError(apierrors.NewServiceUnavailable("unavailable")))
	require.True(t, isTransientPollError(apierrors.NewServerTimeout(schema.GroupResource{Resource: "pods"}, "list", 1)))

	require.False(t, isTransientPollError(nil))
	require.False(t, isTransientPollError(context.Canceled))
	require.False(t, isTransientPollError(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "x", errors.New("denied"))))
	require.False(t, isTransientPollError(apierrors.NewUnauthorized("bad token")))
	require.False(t, isTransientPollError(apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "x")))
	require.False(t, isTransientPollError(errors.New("some permanent domain error")))
}

func TestPollingLoopsRetryTransientErrors(t *testing.T) {
	ctx := context.Background()
	transientErrs := []error{
		errors.New("read tcp 1.2.3.4:443: connection reset by peer"),
		errors.New("http2: client connection lost"),
		io.EOF,
	}

	t.Run("waitForDeploymentReady retries transient errors and fails fast on Forbidden", func(t *testing.T) {
		p := newTestProvisioner()
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "srv", Namespace: "ns"},
			Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(1)},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: 1, AvailableReplicas: 1},
		}
		client := fake.NewSimpleClientset(dep)
		var attempts atomic.Int32
		client.PrependReactor("get", "deployments", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			n := int(attempts.Add(1))
			if n <= len(transientErrs) {
				return true, nil, transientErrs[n-1]
			}
			return true, dep, nil
		})
		require.NoError(t, p.waitForDeploymentReady(ctx, client, "ns", "srv"))
		require.Equal(t, int32(4), attempts.Load())

		// Permanent error fails fast on first attempt.
		clientPerm := fake.NewSimpleClientset(dep)
		var permAttempts atomic.Int32
		clientPerm.PrependReactor("get", "deployments", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			permAttempts.Add(1)
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, "srv", errors.New("forbidden"))
		})
		err := p.waitForDeploymentReady(ctx, clientPerm, "ns", "srv")
		require.Error(t, err)
		require.Equal(t, int32(1), permAttempts.Load())
	})

	t.Run("waitForDaemonSetReady retries transient errors", func(t *testing.T) {
		p := newTestProvisioner()
		ds := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "fc", Namespace: "ns"},
			Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 2, NumberReady: 2},
		}
		client := fake.NewSimpleClientset(ds)
		var attempts atomic.Int32
		client.PrependReactor("get", "daemonsets", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if attempts.Add(1) <= 2 {
				return true, nil, errors.New("connection reset by peer")
			}
			return true, ds, nil
		})
		require.NoError(t, p.waitForDaemonSetReady(ctx, client, "ns", "fc"))
		require.Equal(t, int32(3), attempts.Load())
	})

	t.Run("waitForFirecrackerNodesReady retries transient errors", func(t *testing.T) {
		p := newTestProvisioner()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "n1",
				Labels: map[string]string{firecrackerNodeLabelKey: "true"},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: firecrackerReadyCondition, Status: corev1.ConditionTrue}},
			},
		}
		client := fake.NewSimpleClientset(node)
		var attempts atomic.Int32
		client.PrependReactor("list", "nodes", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if attempts.Add(1) <= 2 {
				return true, nil, io.ErrUnexpectedEOF
			}
			return true, &corev1.NodeList{Items: []corev1.Node{*node}}, nil
		})
		logger, _ := newBufferLogger()
		require.NoError(t, p.waitForFirecrackerNodesReady(ctx, &resolvedClients{kube: client, logger: logger}))
		require.Equal(t, int32(3), attempts.Load())
	})

	t.Run("waitForUblkdPoolWarm retries transient pod list errors", func(t *testing.T) {
		p := newTestProvisioner()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fc-1",
				Namespace: "sys",
				Labels:    map[string]string{"app": "fast-sandbox", "component": "firecracker-runtime"},
			},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		}
		client := fake.NewSimpleClientset(pod)
		var attempts atomic.Int32
		client.PrependReactor("list", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if attempts.Add(1) <= 2 {
				return true, nil, errors.New("http2: client connection lost")
			}
			return true, &corev1.PodList{Items: []corev1.Pod{*pod}}, nil
		})
		execer := &fakePodExecer{
			fn: func(_, _, _ string, _ []string) (string, string, error) {
				return `{"idle":16,"active":0}`, "", nil
			},
		}
		logger, _ := newBufferLogger()
		require.NoError(t, p.waitForUblkdPoolWarm(ctx, &resolvedClients{kube: client, execer: execer, logger: logger}, "sys", 8))
		require.Equal(t, int32(3), attempts.Load())
	})

	t.Run("waitForSandboxTemplateReady retries transient errors", func(t *testing.T) {
		p := newTestProvisioner()
		tmpl := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "sandbox.fast.io/v1alpha2",
				"kind":       "SandboxTemplate",
				"metadata":   map[string]any{"name": defaultTemplateName, "namespace": "dp"},
				"status": map[string]any{
					"phase":       "Succeeded",
					"manifestRef": "oci://reg/opensandbox/templates@sha256:abc",
				},
			},
		}
		dyn := newFakeDynamicClient(tmpl)
		var attempts atomic.Int32
		dyn.PrependReactor("get", "sandboxtemplates", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if attempts.Add(1) <= 2 {
				return true, nil, errors.New("connection reset by peer")
			}
			return true, tmpl, nil
		})
		logger, _ := newBufferLogger()
		res := dyn.Resource(sandboxTemplateGVR).Namespace("dp")
		require.NoError(t, p.waitForSandboxTemplateReady(ctx, &resolvedClients{dyn: dyn, logger: logger}, res, "dp", defaultTemplateName))
		require.Equal(t, int32(3), attempts.Load())
	})

	t.Run("waitForSandboxPoolReady retries transient pod list errors", func(t *testing.T) {
		p := newTestProvisioner()
		fastlet := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pool-fastlet-1",
				Namespace: "dp",
				Labels:    map[string]string{"app": "sandbox-fastlet"},
			},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: "egress", Ready: true}},
			},
		}
		client := fake.NewSimpleClientset(fastlet)
		var attempts atomic.Int32
		client.PrependReactor("list", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if attempts.Add(1) <= 2 {
				return true, nil, errors.New("i/o timeout")
			}
			return true, &corev1.PodList{Items: []corev1.Pod{*fastlet}}, nil
		})
		logger, _ := newBufferLogger()
		require.NoError(t, p.waitForSandboxPoolReady(ctx, &resolvedClients{kube: client, logger: logger}, "dp", 1, true))
		require.Equal(t, int32(3), attempts.Load())
	})

	t.Run("waitForPodTerminal and waitForJobComplete retry transient errors", func(t *testing.T) {
		p := newTestProvisioner()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "probe-1", Namespace: "bench"},
			Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
		}
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "prep-1", Namespace: "bench"},
			Status:     batchv1.JobStatus{Succeeded: 1},
		}
		client := fake.NewSimpleClientset(pod, job)
		var podAttempts, jobAttempts atomic.Int32
		client.PrependReactor("get", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if podAttempts.Add(1) <= 2 {
				return true, nil, io.EOF
			}
			return true, pod, nil
		})
		client.PrependReactor("get", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if jobAttempts.Add(1) <= 2 {
				return true, nil, syscall.ECONNRESET
			}
			return true, job, nil
		})
		require.NoError(t, p.waitForPodTerminal(ctx, client, "bench", "probe-1"))
		require.Equal(t, int32(3), podAttempts.Load())
		require.NoError(t, p.waitForJobComplete(ctx, client, "bench", "prep-1"))
		require.Equal(t, int32(3), jobAttempts.Load())
	})
}

func TestEnsureGoldenTemplateViaServerCatalog(t *testing.T) {
	ctx := context.Background()
	prof := mustLoadDefaultProfile(t)
	systemNS, resourceNS, benchNS := resolveNamespaces(prof)

	t.Run("reuses existing Succeeded golden template without creating duplicate", func(t *testing.T) {
		p := newTestProvisioner()
		catalog := &fakeTemplateCatalog{
			listFn: func(_ context.Context, opts opensandbox.ListTemplatesOptions) (*opensandbox.ListTemplatesResponse, error) {
				require.Equal(t, 200, opts.PageSize)
				return &opensandbox.ListTemplatesResponse{
					Items: []opensandbox.TemplateInfo{
						{
							TemplateID: "tpl-existing-golden",
							Image:      prof.Stack.Template.BaseImage,
							Format:     opensandbox.TemplateFormatOverlayBD,
							Metadata: map[string]string{
								managedByLabelKey:     managedByLabelValue,
								goldenTemplateRoleKey: goldenTemplateRoleValue,
							},
							Status: opensandbox.TemplateStatus{
								Phase:       opensandbox.TemplatePhaseSucceeded,
								ManifestRef: "oci://reg/opensandbox/templates@sha256:1234",
							},
						},
					},
				}, nil
			},
		}
		logger, _ := newBufferLogger()
		rc := &resolvedClients{templates: catalog, logger: logger}
		require.NoError(t, p.ensureGoldenTemplate(ctx, rc, prof, systemNS, resourceNS, benchNS))
		require.Empty(t, catalog.createCalls)
	})

	t.Run("waits on in-flight Building template instead of duplicating", func(t *testing.T) {
		p := newTestProvisioner()
		var polls atomic.Int32
		catalog := &fakeTemplateCatalog{
			listFn: func(_ context.Context, _ opensandbox.ListTemplatesOptions) (*opensandbox.ListTemplatesResponse, error) {
				return &opensandbox.ListTemplatesResponse{
					Items: []opensandbox.TemplateInfo{
						{
							TemplateID: "tpl-building",
							Image:      prof.Stack.Template.BaseImage,
							Format:     opensandbox.TemplateFormatOverlayBD,
							Metadata:   map[string]string{goldenTemplateRoleKey: goldenTemplateRoleValue},
							Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseBuilding},
						},
					},
				}, nil
			},
			getFn: func(_ context.Context, id string) (*opensandbox.TemplateInfo, error) {
				require.Equal(t, "tpl-building", id)
				switch polls.Add(1) {
				case 1:
					return nil, errors.New("connection reset by peer")
				case 2:
					return &opensandbox.TemplateInfo{
						TemplateID: id,
						Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseBuilding},
					}, nil
				default:
					return &opensandbox.TemplateInfo{
						TemplateID: id,
						Status: opensandbox.TemplateStatus{
							Phase:       opensandbox.TemplatePhaseSucceeded,
							ManifestRef: "oci://reg/opensandbox/templates@sha256:5678",
						},
					}, nil
				}
			},
		}
		logger, _ := newBufferLogger()
		rc := &resolvedClients{templates: catalog, logger: logger}
		require.NoError(t, p.ensureGoldenTemplate(ctx, rc, prof, systemNS, resourceNS, benchNS))
		require.Empty(t, catalog.createCalls)
		require.Equal(t, int32(3), polls.Load())
	})

	t.Run("creates golden template via POST /v1/templates with bench metadata", func(t *testing.T) {
		p := newTestProvisioner()
		var polls atomic.Int32
		catalog := &fakeTemplateCatalog{
			listFn: func(_ context.Context, _ opensandbox.ListTemplatesOptions) (*opensandbox.ListTemplatesResponse, error) {
				return &opensandbox.ListTemplatesResponse{}, nil
			},
			createFn: func(_ context.Context, req opensandbox.CreateTemplateRequest) (*opensandbox.TemplateInfo, error) {
				require.Equal(t, prof.Stack.Template.BaseImage, req.Image)
				require.Equal(t, opensandbox.TemplateFormatOverlayBD, req.Format)
				require.Equal(t, managedByLabelValue, req.Metadata[managedByLabelKey])
				require.Equal(t, goldenTemplateRoleValue, req.Metadata[goldenTemplateRoleKey])
				return &opensandbox.TemplateInfo{
					TemplateID: "tpl-new-1",
					Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhasePending},
				}, nil
			},
			getFn: func(_ context.Context, id string) (*opensandbox.TemplateInfo, error) {
				if polls.Add(1) == 1 {
					return nil, errors.New("http2: client connection lost")
				}
				return &opensandbox.TemplateInfo{
					TemplateID: id,
					Status: opensandbox.TemplateStatus{
						Phase:       opensandbox.TemplatePhaseSucceeded,
						ManifestRef: "oci://reg/opensandbox/templates@sha256:9999",
					},
				}, nil
			},
		}
		logger, _ := newBufferLogger()
		rc := &resolvedClients{templates: catalog, logger: logger}
		require.NoError(t, p.ensureGoldenTemplate(ctx, rc, prof, systemNS, resourceNS, benchNS))
		require.Len(t, catalog.createCalls, 1)
	})

	t.Run("falls back to direct SandboxTemplate CR when /v1/templates returns 404", func(t *testing.T) {
		p := newTestProvisioner()
		catalog := &fakeTemplateCatalog{
			listFn: func(_ context.Context, _ opensandbox.ListTemplatesOptions) (*opensandbox.ListTemplatesResponse, error) {
				return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound}
			},
		}
		dyn := newFakeDynamicClient()
		dyn.PrependReactor("get", "sandboxtemplates", func(action k8stesting.Action) (bool, runtime.Object, error) {
			getAct := action.(k8stesting.GetAction)
			obj, err := dyn.Tracker().Get(sandboxTemplateGVR, getAct.GetNamespace(), getAct.GetName())
			if err != nil {
				return true, nil, err
			}
			cp := obj.(*unstructured.Unstructured).DeepCopy()
			_ = unstructured.SetNestedMap(cp.Object, map[string]any{
				"phase":       "Succeeded",
				"manifestRef": "oci://reg/opensandbox/templates@sha256:fallback",
			}, "status")
			return true, cp, nil
		})
		logger, _ := newBufferLogger()
		rc := &resolvedClients{dyn: dyn, templates: catalog, logger: logger}
		require.NoError(t, p.ensureGoldenTemplate(ctx, rc, prof, systemNS, resourceNS, benchNS))

		cr, err := dyn.Resource(sandboxTemplateGVR).Namespace(resourceNS).Get(ctx, defaultTemplateName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, goldenTemplateRoleValue, cr.GetLabels()[goldenTemplateRoleKey])
	})
}

func TestEnsureHelmChartDependencies(t *testing.T) {
	ctx := context.Background()

	setupChartTree := func(t *testing.T, umbrellaDepVer, subChartVer, packedFile string, touchSubChartAfter bool) string {
		t.Helper()
		root := t.TempDir()
		umbrellaDir := filepath.Join(root, "opensandbox")
		baseDir := filepath.Join(root, "base")
		require.NoError(t, os.MkdirAll(umbrellaDir, 0o755))
		require.NoError(t, os.MkdirAll(baseDir, 0o755))

		umbrellaYAML := fmt.Sprintf(`apiVersion: v2
name: opensandbox
version: %s
dependencies:
  - name: base
    version: "%s"
    repository: "file://../base"
`, umbrellaDepVer, umbrellaDepVer)
		require.NoError(t, os.WriteFile(filepath.Join(umbrellaDir, "Chart.yaml"), []byte(umbrellaYAML), 0o644))

		baseYAML := fmt.Sprintf("apiVersion: v2\nname: base\nversion: %s\n", subChartVer)
		baseYAMLPath := filepath.Join(baseDir, "Chart.yaml")
		require.NoError(t, os.WriteFile(baseYAMLPath, []byte(baseYAML), 0o644))

		if packedFile != "" {
			chartsDir := filepath.Join(umbrellaDir, "charts")
			require.NoError(t, os.MkdirAll(chartsDir, 0o755))
			tgzPath := filepath.Join(chartsDir, packedFile)
			require.NoError(t, os.WriteFile(tgzPath, []byte("tgz"), 0o644))
			now := time.Now()
			if touchSubChartAfter {
				require.NoError(t, os.Chtimes(tgzPath, now.Add(-time.Minute), now.Add(-time.Minute)))
				require.NoError(t, os.Chtimes(baseYAMLPath, now, now))
			} else {
				require.NoError(t, os.Chtimes(baseYAMLPath, now.Add(-time.Minute), now.Add(-time.Minute)))
				require.NoError(t, os.Chtimes(tgzPath, now, now))
			}
		}
		return umbrellaDir
	}

	t.Run("skips helm dependency update when local archives match", func(t *testing.T) {
		chartDir := setupChartTree(t, "1.3.0-rc.4", "1.3.0-rc.4", "base-1.3.0-rc.4.tgz", false)
		cmd := &fakeCmdRunner{}
		logger, _ := newBufferLogger()
		p := newTestProvisioner()
		require.NoError(t, p.ensureHelmChartDependencies(ctx, &resolvedClients{cmd: cmd, logger: logger}, chartDir))
		require.Empty(t, cmd.calls)
	})

	t.Run("runs helm dependency update when charts/*.tgz has stale version", func(t *testing.T) {
		chartDir := setupChartTree(t, "1.3.0-rc.4", "1.3.0-rc.4", "base-1.3.0-rc.2.tgz", false)
		cmd := &fakeCmdRunner{}
		logger, logBuf := newBufferLogger()
		p := newTestProvisioner()
		require.NoError(t, p.ensureHelmChartDependencies(ctx, &resolvedClients{cmd: cmd, logger: logger}, chartDir))
		require.Equal(t, [][]string{{"helm", "dependency", "update", chartDir}}, cmd.calls)
		require.Contains(t, logBuf.String(), "stale subchart archive base-1.3.0-rc.2.tgz")
	})

	t.Run("runs helm dependency update when charts/ directory is missing", func(t *testing.T) {
		chartDir := setupChartTree(t, "1.3.0-rc.4", "1.3.0-rc.4", "", false)
		cmd := &fakeCmdRunner{}
		logger, logBuf := newBufferLogger()
		p := newTestProvisioner()
		require.NoError(t, p.ensureHelmChartDependencies(ctx, &resolvedClients{cmd: cmd, logger: logger}, chartDir))
		require.Equal(t, [][]string{{"helm", "dependency", "update", chartDir}}, cmd.calls)
		require.Contains(t, logBuf.String(), "charts/ directory is missing")
	})

	t.Run("runs helm dependency update when local subchart Chart.yaml is newer than tgz", func(t *testing.T) {
		chartDir := setupChartTree(t, "1.3.0-rc.4", "1.3.0-rc.4", "base-1.3.0-rc.4.tgz", true)
		cmd := &fakeCmdRunner{}
		logger, _ := newBufferLogger()
		p := newTestProvisioner()
		require.NoError(t, p.ensureHelmChartDependencies(ctx, &resolvedClients{cmd: cmd, logger: logger}, chartDir))
		require.Equal(t, [][]string{{"helm", "dependency", "update", chartDir}}, cmd.calls)
	})

	t.Run("ignores non-directory chart references", func(t *testing.T) {
		cmd := &fakeCmdRunner{}
		logger, _ := newBufferLogger()
		p := newTestProvisioner()
		require.NoError(t, p.ensureHelmChartDependencies(ctx, &resolvedClients{cmd: cmd, logger: logger}, "oci://registry.example.com/charts/opensandbox"))
		require.Empty(t, cmd.calls)
	})
}

func TestPreflightWarnsOnUnavailableAPIService(t *testing.T) {
	ctx := context.Background()
	prof := mustLoadDefaultProfile(t)

	readyNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-1",
			Labels: map[string]string{firecrackerNodeLabelKey: "true"},
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{Architecture: "amd64", KernelVersion: "6.6.0"},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
		},
	}

	kube := fake.NewSimpleClientset(readyNode)
	kube.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAct := action.(k8stesting.GetAction)
		obj, err := kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), getAct.GetNamespace(), getAct.GetName())
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		pod.Status.Phase = corev1.PodSucceeded
		return true, pod, nil
	})

	brokenMetricsAPI := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apiregistration.k8s.io/v1",
			"kind":       "APIService",
			"metadata":   map[string]any{"name": "v1beta1.metrics.k8s.io"},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":    "Available",
						"status":  "False",
						"reason":  "ServiceNotFound",
						"message": "service/metrics-server in kube-system is not present",
					},
				},
			},
		},
	}
	healthyAppsAPI := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apiregistration.k8s.io/v1",
			"kind":       "APIService",
			"metadata":   map[string]any{"name": "v1.apps"},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":   "Available",
						"status": "True",
					},
				},
			},
		},
	}

	dyn := newFakeDynamicClient(brokenMetricsAPI, healthyAppsAPI)
	logger, logBuf := newBufferLogger()
	p := newTestProvisioner()
	p.DynamicClient = dyn
	p.LogReader = fakePodLogReader{
		logs: strings.Join([]string{
			"KVM_READY=true",
			"CGROUP_V2=true",
			"PSI_READY=true",
			"UBLK_READY=true",
			"STATEROOT_FS=xfs",
			"REFLINK_SUPPORTED=true",
			"SPILL_DIR_AVAILABLE=true",
			"CPU_IDENTITY=GenuineIntel:6:143:8",
		}, "\n"),
	}

	fp, err := p.Preflight(ctx, prof, Options{
		KubeContext: "ack",
		Client:      kube,
		Logger:      logger,
	})
	require.NoError(t, err)
	require.NotNil(t, fp)
	require.Len(t, fp.Nodes, 1)

	out := logBuf.String()
	require.Contains(t, out, "v1beta1.metrics.k8s.io")
	require.Contains(t, out, "Helm discovery hangs")
	require.Contains(t, out, "kubectl --context ack delete apiservice v1beta1.metrics.k8s.io")
	require.NotContains(t, out, "v1.apps")
}
