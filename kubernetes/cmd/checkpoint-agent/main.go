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

// Command checkpoint-agent runs a node-local SandboxSnapshot worker or one
// explicitly requested runtime diagnostic checkpoint operation.
//
// The command is deliberately a small, provider-neutral data-plane entry
// point. Watch mode owns CR claim fencing and status writes, while the one-shot
// diagnostic path resolves the runtime/v2 shim and optionally publishes an
// archive. Neither mode creates a CRI sandbox or a Firecracker VM directly.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	checkpointagent "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/checkpoint-agent"
)

type result struct {
	TaskID        string                       `json:"taskId"`
	ShimSocket    string                       `json:"shimSocket"`
	CheckpointDir string                       `json:"checkpointDir"`
	Artifact      *checkpointagent.ArtifactRef `json:"artifact,omitempty"`
	OCIArtifact   *checkpointagent.ArtifactRef `json:"ociArtifact,omitempty"`
	CompletedAt   time.Time                    `json:"completedAt"`
}

func main() {
	var (
		namespace              = flag.String("namespace", "k8s.io", "containerd namespace")
		taskID                 = flag.String("task-id", "", "containerd task/container ID")
		sandboxID              = flag.String("sandbox-id", "", "CRI pod sandbox ID used to locate the runtime/v2 shim; defaults to --task-id")
		containerdSock         = flag.String("containerd-socket", checkpointagent.DefaultContainerdSocket, "containerd socket used to derive the shim socket")
		stateDir               = flag.String("state-dir", checkpointagent.DefaultContainerdStateDir, "containerd state directory")
		checkpointDir          = flag.String("checkpoint-dir", "", "directory in which the shim writes checkpoint artifacts")
		archivePath            = flag.String("archive-path", "", "optional destination tar.gz path for the checkpoint directory")
		ociLayoutPath          = flag.String("oci-layout-path", "", "optional destination OCI layout directory for the checkpoint directory")
		buildOCIOnly           = flag.Bool("build-oci-only", false, "build an OCI layout from --checkpoint-dir without contacting a runtime shim")
		diagnostic             = flag.Bool("diagnostic", false, "enable the unscoped task-id diagnostic path; never use for production CRs")
		timeout                = flag.Duration("timeout", 15*time.Minute, "checkpoint timeout")
		watch                  = flag.Bool("watch", false, "watch SandboxSnapshot VM checkpoint requests instead of running one operation")
		nodeName               = flag.String("node-name", os.Getenv("NODE_NAME"), "node name handled by watch mode")
		agentPodUID            = flag.String("agent-pod-uid", os.Getenv("POD_UID"), "agent Pod UID used for claim fencing")
		scratchDir             = flag.String("scratch-dir", "/var/lib/opensandbox/checkpoint-agent", "node-local checkpoint scratch directory")
		cleanupTerminalScratch = flag.Bool("cleanup-terminal-scratch", false, "in watch mode, reclaim registered terminal checkpoint scratch directories")
		kubeconfig             = flag.String("agent-kubeconfig", "", "optional kubeconfig for one-shot or watch mode")
		onceSnapshot           = flag.String("once-snapshot", "", "process one namespace/name SandboxSnapshot and exit")
		watchNamespace         = flag.String("watch-namespace", "", "optional Kubernetes namespace handled by watch mode")
		runtimeClasses         = flag.String("runtime-class-allow-list", "", "comma-separated explicit RuntimeClasses admitted in watch mode (required for --watch)")
		ociLayoutRoot          = flag.String("oci-layout-root", "", "optional node-local root for containerd-importable OCI checkpoint layouts")
		restoreArtifactRoot    = flag.String("restore-artifact-root", "", "optional containerd CRI resolver root for trusted restore artifacts")
	)
	flag.Parse()
	ctrl.SetLogger(zap.New())
	if *buildOCIOnly {
		if *checkpointDir == "" || *ociLayoutPath == "" {
			fatal(fmt.Errorf("--build-oci-only requires --checkpoint-dir and --oci-layout-path"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		defer cancel()
		artifact, err := checkpointagent.BuildCheckpointOCIIndex(ctx, *checkpointDir, *ociLayoutPath, "", "diagnostic")
		if err != nil {
			fatal(err)
		}
		if err := json.NewEncoder(os.Stdout).Encode(result{CheckpointDir: *checkpointDir, OCIArtifact: &artifact, CompletedAt: time.Now().UTC()}); err != nil {
			fatal(err)
		}
		return
	}
	if *onceSnapshot != "" {
		classes, err := parseRuntimeClassAllowList(*runtimeClasses)
		if err != nil {
			fatal(err)
		}
		if err := runOnce(*onceSnapshot, *kubeconfig, *nodeName, *agentPodUID, *namespace, *containerdSock, *stateDir, *scratchDir, *watchNamespace, classes, *ociLayoutRoot, *restoreArtifactRoot, *timeout); err != nil {
			fatal(err)
		}
		return
	}
	if *watch {
		if err := runWatcher(*nodeName, *agentPodUID, *namespace, *containerdSock, *stateDir, *scratchDir, *watchNamespace, *runtimeClasses, *ociLayoutRoot, *restoreArtifactRoot, *timeout, *cleanupTerminalScratch); err != nil {
			fatal(err)
		}
		return
	}
	if *taskID == "" || *checkpointDir == "" {
		fmt.Fprintln(os.Stderr, "--task-id and --checkpoint-dir are required")
		os.Exit(2)
	}
	if !*diagnostic {
		fatal(fmt.Errorf("--diagnostic is required for the direct task-id path; use --watch or --once-snapshot for scoped CR processing"))
	}

	shimIdentity := shimIdentityFor(*sandboxID, *taskID)
	socket, err := checkpointagent.ShimSocketPath(*containerdSock, *namespace, shimIdentity, *stateDir)
	if err != nil {
		fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	client, err := checkpointagent.DialTTRPCShim(ctx, socket)
	if err != nil {
		fatal(err)
	}
	defer client.Close()
	if err := client.Checkpoint(ctx, checkpointagent.ShimCheckpointRequest{ID: *taskID, Path: *checkpointDir}); err != nil {
		fatal(fmt.Errorf("checkpoint task %s: %w", *taskID, err))
	}

	out := result{TaskID: *taskID, ShimSocket: socket, CheckpointDir: *checkpointDir, CompletedAt: time.Now().UTC()}
	if *archivePath != "" {
		artifact, err := checkpointagent.ArchiveDirectory(*checkpointDir, *archivePath)
		if err != nil {
			fatal(err)
		}
		out.Artifact = &artifact
	}
	if *ociLayoutPath != "" {
		artifact, err := checkpointagent.BuildCheckpointOCIIndex(ctx, *checkpointDir, *ociLayoutPath, "", "diagnostic")
		if err != nil {
			fatal(err)
		}
		out.OCIArtifact = &artifact
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		fatal(err)
	}
}

func shimIdentityFor(sandboxID, taskID string) string {
	if sandboxID != "" {
		return sandboxID
	}
	return taskID
}

func newKubeClient(kubeconfig string) (client.Client, *runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sandboxv1alpha1.AddToScheme(scheme))
	var cfg *rest.Config
	var err error
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		cfg, err = ctrl.GetConfig()
	}
	if err != nil {
		return nil, nil, err
	}
	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, nil, err
	}
	return k8sClient, scheme, nil
}

func runOnce(ref, kubeconfig, nodeName, agentPodUID, containerdNamespace, containerdSock, stateDir, scratchDir, watchNamespace string, runtimeClasses []string, ociLayoutRoot, restoreArtifactRoot string, timeout time.Duration) error {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return fmt.Errorf("--once-snapshot must be namespace/name")
	}
	k8sClient, _, err := newKubeClient(kubeconfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: parts[0], Name: parts[1]}, snapshot); err != nil {
		return err
	}
	if err := validateOnceSnapshot(snapshot, watchNamespace, runtimeClasses); err != nil {
		return err
	}
	provider, trusted := restoreManifestProvider(containerdSock, containerdNamespace)
	return (&checkpointagent.Agent{Client: k8sClient, NodeName: nodeName, AgentPodUID: agentPodUID, ContainerdNamespace: containerdNamespace, ContainerdSocket: containerdSock, ContainerdStateDir: stateDir, ScratchDir: scratchDir, RestoreArtifactRoot: restoreArtifactRoot, RestoreLogicalTemplate: os.Getenv("RESTORE_LOGICAL_TEMPLATE"), Namespace: watchNamespace, RuntimeClassAllowList: runtimeClasses, ArtifactStore: artifactStore(scratchDir, ociLayoutRoot), OCIImporter: ociImporter(containerdNamespace, containerdSock), OCIImageRefPrefix: "osb-vm-snap", RestoreManifestInput: provider, TrustedRestoreManifestInput: trusted, RestoreLeaseEvidence: restoreLeaseEvidenceWriter(containerdSock, stateDir, containerdNamespace), Timeout: timeout}).ProcessSnapshot(context.Background(), snapshot)
}

func validateOnceSnapshot(snapshot *sandboxv1alpha1.SandboxSnapshot, namespace string, runtimeClasses []string) error {
	if namespace == "" {
		return fmt.Errorf("--watch-namespace is required with --once-snapshot")
	}
	if len(runtimeClasses) == 0 {
		return fmt.Errorf("--runtime-class-allow-list is required with --once-snapshot")
	}
	if snapshot.Namespace != namespace {
		return fmt.Errorf("snapshot namespace %q is outside --watch-namespace %q", snapshot.Namespace, namespace)
	}
	for _, runtimeClass := range runtimeClasses {
		if snapshot.Spec.RuntimeClassName == runtimeClass {
			return nil
		}
	}
	return fmt.Errorf("snapshot RuntimeClass %q is not allowlisted", snapshot.Spec.RuntimeClassName)
}

func runWatcher(nodeName, agentPodUID, containerdNamespace, containerdSock, stateDir, scratchDir, watchNamespace, allowedRuntimeClasses, ociLayoutRoot, restoreArtifactRoot string, timeout time.Duration, cleanupTerminalScratch bool) error {
	if nodeName == "" {
		return fmt.Errorf("--node-name or NODE_NAME is required in watch mode")
	}
	classes, err := parseRuntimeClassAllowList(allowedRuntimeClasses)
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sandboxv1alpha1.AddToScheme(scheme))
	options := ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, LeaderElection: false}
	if watchNamespace != "" {
		options.Cache = cache.Options{DefaultNamespaces: map[string]cache.Config{watchNamespace: {}}}
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), options)
	if err != nil {
		return fmt.Errorf("create checkpoint-agent manager: %w", err)
	}
	provider, trusted := restoreManifestProvider(containerdSock, containerdNamespace)
	agent := &checkpointagent.Agent{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), NodeName: nodeName, AgentPodUID: agentPodUID, ContainerdNamespace: containerdNamespace, ContainerdSocket: containerdSock, ContainerdStateDir: stateDir, ScratchDir: scratchDir, RestoreArtifactRoot: restoreArtifactRoot, RestoreLogicalTemplate: os.Getenv("RESTORE_LOGICAL_TEMPLATE"), ArtifactStore: artifactStore(scratchDir, ociLayoutRoot), OCIImporter: ociImporter(containerdNamespace, containerdSock), OCIImageRefPrefix: "osb-vm-snap", RestoreManifestInput: provider, TrustedRestoreManifestInput: trusted, RestoreLeaseEvidence: restoreLeaseEvidenceWriter(containerdSock, stateDir, containerdNamespace), Timeout: timeout}
	agent.Namespace = watchNamespace
	agent.CleanupTerminalScratch = cleanupTerminalScratch
	agent.RuntimeClassAllowList = classes
	if err := agent.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup checkpoint-agent watcher: %w", err)
	}
	warm := &checkpointagent.WarmAgent{Checkpoint: agent, BOM: nodeRestoreManifestProvider(containerdSock, containerdNamespace)}
	reporter, err := warm.NewRuntimeReporter(os.Getenv("POD_NAMESPACE"), os.Getenv("POD_NAME"))
	if err != nil {
		return fmt.Errorf("configure node runtime heartbeat: %w", err)
	}
	if err := mgr.Add(reporter); err != nil {
		return fmt.Errorf("setup node runtime heartbeat: %w", err)
	}
	if err := warm.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup snapshot preparation watcher: %w", err)
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

func artifactStore(scratchDir, ociLayoutRoot string) checkpointagent.ArtifactStore {
	if strings.TrimSpace(ociLayoutRoot) != "" {
		return checkpointagent.NewOCIFileArtifactStore(ociLayoutRoot)
	}
	return nil
}

func ociImporter(namespace, address string) *checkpointagent.ContainerdOCIImporter {
	if strings.TrimSpace(namespace) == "" {
		namespace = "k8s.io"
	}
	if strings.TrimSpace(address) == "" {
		address = checkpointagent.DefaultContainerdSocket
	}
	return &checkpointagent.ContainerdOCIImporter{Namespace: namespace, Address: address, TarRunner: checkpointagent.SparseTarRunner}
}

// restoreManifestProvider defaults to measured node evidence. The file adapter
// remains available only as an explicitly named diagnostic mode; it must not
// silently become the production watch path.
func restoreManifestProvider(containerdSock, containerdNamespace string) (checkpointagent.RestoreManifestInputProvider, bool) {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("RESTORE_MANIFEST_INPUT_MODE")), "file") {
		provider := checkpointagent.FileRestoreManifestInputProvider{}
		return provider.Provide, false
	}
	provider := nodeRestoreManifestProvider(containerdSock, containerdNamespace)
	return provider.Provide, true
}

func nodeRestoreManifestProvider(containerdSock, containerdNamespace string) checkpointagent.NodeRestoreManifestInputProvider {
	return checkpointagent.NodeRestoreManifestInputProvider{
		ContainerdSocket:    containerdSock,
		ContainerdNamespace: containerdNamespace,
		KataStateRoot:       os.Getenv("KATA_STATE_DIR"),
		LogicalTemplate:     os.Getenv("RESTORE_LOGICAL_TEMPLATE"),
		ProfileID:           os.Getenv("RESTORE_PROFILE_ID"),
		CPUProfile:          os.Getenv("RESTORE_CPU_PROFILE"),
		Architecture:        os.Getenv("RESTORE_ARCHITECTURE"),
		FirecrackerPath:     os.Getenv("FIRECRACKER_BIN"),
		JailerPath:          os.Getenv("JAILER_BIN"),
		KernelPath:          os.Getenv("GUEST_KERNEL_PATH"),
		RootfsPath:          os.Getenv("GUEST_ROOTFS_PATH"),
		ShimPath:            os.Getenv("KATA_SHIM_PATH"),
		AgentPath:           os.Getenv("KATA_AGENT_PATH"),
		DMLeaseRoot:         os.Getenv("DM_LEASE_ROOT"),
	}
}

func restoreLeaseEvidenceWriter(containerdSock, stateDir, containerdNamespace string) *checkpointagent.RestoreLeaseEvidenceWriter {
	root := strings.TrimSpace(os.Getenv("DM_LEASE_ROOT"))
	if root == "" {
		return nil
	}
	if strings.TrimSpace(containerdNamespace) == "" {
		containerdNamespace = "k8s.io"
	}
	stateRoot := strings.TrimSpace(os.Getenv("KATA_STATE_DIR"))
	if stateRoot == "" {
		stateRoot = "/run/vc/sbs"
	}
	keyReader := checkpointagent.ContainerdSnapshotKeyReader{Address: containerdSock, Namespace: containerdNamespace, Snapshotter: "devmapper"}
	binder := checkpointagent.ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: checkpointagent.ContainerdSnapshotLeaseReader{Address: containerdSock, Namespace: containerdNamespace, Snapshotter: "devmapper"}}
	return &checkpointagent.RestoreLeaseEvidenceWriter{
		StateRoot:      stateRoot,
		LeaseRoot:      root,
		DeviceIdentity: checkpointagent.MeasuredDMIdentity,
		SnapshotKey:    keyReader.Read,
		Runtime:        &binder,
	}
}

func parseRuntimeClassAllowList(raw string) ([]string, error) {
	var classes []string
	for _, value := range strings.Split(raw, ",") {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf("--runtime-class-allow-list requires explicit nonempty RuntimeClasses")
		}
		classes = append(classes, value)
	}
	return classes, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
