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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func publicationFixture(t *testing.T) (PublicationJournal, PublicationRecord) {
	t.Helper()
	root := t.TempDir()
	return PublicationJournal{RootDir: filepath.Join(root, "journal")}, PublicationRecord{
		Version: 1,
		Owner:   PublicationOwner{Identity: OperationIdentity{CRUID: "snapshot-a", Generation: 2, Operation: OperationCheckpoint, OperationID: "snapshot-a-2"}, Namespace: "test", SnapshotName: "snapshot", NodeName: "node-221", ScratchRoot: filepath.Join(root, "scratch"), ArtifactRoot: filepath.Join(root, "store"), ResolverRoot: filepath.Join(root, "resolver"), ImageRef: "osb-vm-snap/snapshot-a"},
	}
}

func TestPublicationJournalPersistsIntentAndMonotonicBindings(t *testing.T) {
	ctx := context.Background()
	journal, record := publicationFixture(t)
	if err := journal.Save(ctx, record); err != nil {
		t.Fatal(err)
	}
	// A replacement worker must read the intent from disk before any result
	// exists in Kubernetes status.
	restarted := PublicationJournal{RootDir: journal.RootDir}
	got, err := restarted.Load(ctx, record.Owner.Identity)
	if err != nil || !reflect.DeepEqual(got, record) {
		t.Fatalf("persisted intent mismatch: %v", err)
	}
	record.ManifestDigest = "sha256:" + strings.Repeat("a", 64)
	record.Files = []RestoreObject{{Name: "config.dump", Digest: "sha256:" + strings.Repeat("b", 64), Size: 42}}
	if err := restarted.Save(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Save(ctx, record); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	got, err = journal.Load(ctx, record.Owner.Identity)
	if err != nil || !reflect.DeepEqual(got, record) {
		t.Fatalf("binding lost across restart: %v", err)
	}
}

func TestPublicationJournalRejectsOwnerAndBindingChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*PublicationRecord)
	}{
		{"generation", func(r *PublicationRecord) { r.Owner.Identity.Generation++ }},
		{"node", func(r *PublicationRecord) { r.Owner.NodeName = "other-node" }},
		{"root", func(r *PublicationRecord) { r.Owner.ResolverRoot += "-changed" }},
		{"image", func(r *PublicationRecord) { r.Owner.ImageRef += "-changed" }},
		{"manifest", func(r *PublicationRecord) { r.ManifestDigest = "sha256:" + strings.Repeat("c", 64) }},
		{"lost manifest", func(r *PublicationRecord) { r.ManifestDigest = "" }},
		{"files", func(r *PublicationRecord) { r.Files[0].Size++ }},
		{"lost files", func(r *PublicationRecord) { r.Files = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journal, record := publicationFixture(t)
			record.ManifestDigest = "sha256:" + strings.Repeat("a", 64)
			record.Files = []RestoreObject{{Name: "config.dump", Digest: "sha256:" + strings.Repeat("b", 64), Size: 42}}
			if err := journal.Save(context.Background(), record); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(record)
			var changed PublicationRecord
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			tc.mutate(&changed)
			if err := journal.Save(context.Background(), changed); err == nil {
				t.Fatal("conflicting journal update accepted")
			}
			got, err := journal.Load(context.Background(), record.Owner.Identity)
			if err != nil || !reflect.DeepEqual(got, record) {
				t.Fatalf("old ownership record changed: %v", err)
			}
		})
	}
}

func TestPublicationJournalRejectsCorruptionTraversalAndCancellation(t *testing.T) {
	ctx := context.Background()
	journal, record := publicationFixture(t)
	if err := journal.Save(ctx, record); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(journal.RootDir, "snapshot-a", "snapshot-a-2.json")
	if err := os.WriteFile(path, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Load(ctx, record.Owner.Identity); err == nil {
		t.Fatal("corruption accepted")
	}
	if err := journal.Save(ctx, record); err == nil {
		t.Fatal("corrupt ownership overwritten")
	}
	if raw, _ := os.ReadFile(path); string(raw) != "corrupt" {
		t.Fatal("corrupt evidence was lost")
	}
	for _, key := range []string{"", ".", "..", "../escape", `..\escape`} {
		record.Owner.Identity.CRUID = key
		if err := journal.Save(ctx, record); err == nil {
			t.Fatalf("unsafe owner %q accepted", key)
		}
	}
	journal, record = publicationFixture(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := journal.Save(canceled, record); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
	if _, err := os.Stat(journal.RootDir); !os.IsNotExist(err) {
		t.Fatal("canceled write mutated journal")
	}
}

func TestCheckpointInventoryMeasuresAllFilesWithoutPayload(t *testing.T) {
	source, files := flatKataCheckpointFixture(t)
	inventory, err := BuildCheckpointInventory(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory) != len(files) {
		t.Fatalf("inventory misses checkpoint files: %d", len(inventory))
	}
	seen := map[string]bool{}
	for _, object := range inventory {
		seen[object.Name] = true
		sum := sha256.Sum256([]byte(files[object.Name]))
		if int(object.Size) != len(files[object.Name]) || object.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
			t.Fatalf("invalid inventory object %s", object.Name)
		}
	}
	for _, name := range []string{"config.dump", "spec.dump", "memory", "state", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		if !seen[name] {
			t.Fatalf("missing %s", name)
		}
	}
	raw, _ := json.Marshal(inventory)
	if strings.Contains(string(raw), "infra-token") || strings.Contains(string(raw), "workload-token") {
		t.Fatal("inventory exposes guest credentials")
	}
	writeFile(t, filepath.Join(source, "rootfs-diff.drive_1"), "modified-writable-disk")
	if err := VerifyCheckpointInventory(context.Background(), source, inventory); err == nil {
		t.Fatal("changed disk accepted")
	}
}

func TestAgentPersistsPublicationIntentBeforeCheckpoint(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	root := t.TempDir()
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: root, RuntimeFingerprint: validTestFingerprint,
		ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
	}
	checked := false
	a.DialShim = func(context.Context, string) (ShimAPI, error) {
		return &callbackCheckpointClient{checkpoint: func() error {
			checked = true
			journal := PublicationJournal{RootDir: filepath.Join(root, ".publications")}
			identity := OperationIdentity{CRUID: "snapshot-uid", Generation: 1, Operation: OperationCheckpoint, OperationID: "snapshot-uid-1"}
			record, err := journal.Load(context.Background(), identity)
			if err != nil {
				t.Errorf("checkpoint started without durable publication intent: %v", err)
			} else if record.Owner.NodeName != "node-221" || record.Owner.ScratchRoot != root || record.Owner.Namespace != "default" {
				t.Error("publication intent lost source or roots")
			}
			return errors.New("checkpoint interrupted")
		}}, nil
	}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("checkpoint boundary not exercised")
	}
}

func TestAgentPublicationJournalFailurePreventsCheckpoint(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".publications"), "not-a-directory")
	shim := &fakeCheckpointClient{err: errors.New("checkpoint must not run")}
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: root, RuntimeFingerprint: validTestFingerprint,
		ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		DialShim:      func(context.Context, string) (ShimAPI, error) { return shim, nil },
	}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if shim.called {
		t.Fatal("checkpoint ran despite failed ownership persistence")
	}
	got := loadClaimSnapshot(t, c)
	if got.Status.Phase != "Failed" || got.Status.ErrorCode != ErrorArtifactUploadFailed {
		t.Fatalf("journal failure not surfaced: %s/%s", got.Status.Phase, got.Status.ErrorCode)
	}
}

func TestAgentSealsPublicationBindingsBeforeRuntimeImportAndResolver(t *testing.T) {
	for _, mode := range []string{"success", "import-error", "disk-changed-after-import"} {
		t.Run(mode, func(t *testing.T) {
			snapshot, pod := claimFixture()
			c := agentTestClient(t, snapshot, pod)
			root := t.TempDir()
			_, files := flatKataCheckpointFixture(t)
			checkpoint := filepath.Join(root, "scratch", "snapshot-uid", "checkpoint")
			journal := PublicationJournal{RootDir: filepath.Join(root, "scratch", ".publications")}
			identity := OperationIdentity{CRUID: "snapshot-uid", Generation: 1, Operation: OperationCheckpoint, OperationID: "snapshot-uid-1"}
			imported := false
			const wantImage = "docker.io/osb-vm-snap/snapshot-uid:latest"
			a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: filepath.Join(root, "scratch"),
				ArtifactStore: NewOCIFileArtifactStore(filepath.Join(root, "store")), RestoreArtifactRoot: filepath.Join(root, "resolver"),
				RuntimeFingerprint: validTestFingerprint, TrustedRestoreManifestInput: true,
				ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
				DialShim: func(context.Context, string) (ShimAPI, error) {
					return &callbackCheckpointClient{checkpoint: func() error {
						for name, body := range files {
							writeFile(t, filepath.Join(checkpoint, name), body)
						}
						return nil
					}}, nil
				},
				RestoreManifestInput: func(context.Context, string, *sandboxv1alpha1.SandboxSnapshot, *corev1.Pod, *sandboxv1alpha1.RuntimeFingerprint) (RestoreManifestInput, error) {
					if mode == "disk-changed-after-import" {
						writeFile(t, filepath.Join(checkpoint, "rootfs-diff.drive_1"), "modified-writable-disk")
					}
					return validRestoreManifestInput(checkpoint), nil
				},
				OCIImporter: &ContainerdOCIImporter{Namespace: "k8s.io", Runner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
					imported = true
					if len(args) < 2 || args[len(args)-2] != wantImage {
						t.Errorf("import arguments %q do not publish %q", args, wantImage)
					}
					record, err := journal.Load(context.Background(), identity)
					if err != nil || len(record.Files) != len(files) || record.Archive == nil || record.OCI == nil {
						t.Errorf("runtime import started without sealed bindings: %v", err)
					}
					if mode == "import-error" {
						return nil, errors.New("runtime import interrupted")
					}
					return nil, nil
				}},
			}
			ctx, output := warmTimingContext()
			if err := a.ProcessSnapshot(ctx, snapshot); err != nil {
				t.Fatal(err)
			}
			if !imported {
				t.Fatal("runtime import not exercised")
			}
			got := loadClaimSnapshot(t, c)
			if mode == "success" {
				assertCheckpointPublishTiming(t, output, got, mode)
			}
			if mode != "success" {
				if got.Status.Phase != "Failed" {
					t.Fatalf("unsafe/failed publication became %s", got.Status.Phase)
				}
				return
			}
			if got.Status.Phase != "Succeed" {
				t.Fatalf("publication failed: %s", got.Status.ErrorCode)
			}
			record, err := journal.Load(context.Background(), identity)
			if err != nil || record.ManifestDigest == "" || record.ManifestDigest != got.Status.RestoreManifestDigest {
				t.Fatalf("manifest not journaled: %v", err)
			}
			if got.Status.RestoreImageRef != wantImage || record.Owner.ImageRef != wantImage {
				t.Fatalf("image identity: status=%q journal=%q expected=%q", got.Status.RestoreImageRef, record.Owner.ImageRef, wantImage)
			}
			if err := VerifyOCIInventory(context.Background(), *record.OCI, record.Files); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublicationIntentRejectsRuntimeContextDrift(t *testing.T) {
	snapshot, _ := claimFixture()
	snapshot.Annotations = map[string]string{ClaimNodeAnnotation: "node-221", ClaimOperationAnnotation: "snapshot-uid-1"}
	for _, field := range []string{"namespace", "socket"} {
		t.Run(field, func(t *testing.T) {
			root := t.TempDir()
			a := &Agent{NodeName: "node-221", ScratchDir: filepath.Join(root, "scratch"), OCIImporter: &ContainerdOCIImporter{Address: "/run/containerd/a.sock", Namespace: "original"}}
			store := NewOCIFileArtifactStore(filepath.Join(root, "store"))
			journal, record, err := a.publicationIntent(snapshot, store)
			if err != nil {
				t.Fatal(err)
			}
			if err := journal.Save(context.Background(), record); err != nil {
				t.Fatal(err)
			}
			if field == "namespace" {
				a.OCIImporter.Namespace = "changed"
			} else {
				a.OCIImporter.Address = "/run/containerd/b.sock"
			}
			_, changed, err := a.publicationIntent(snapshot, store)
			if err != nil {
				t.Fatal(err)
			}
			if err := journal.Save(context.Background(), changed); err == nil {
				t.Fatal("runtime context drift accepted for an existing publication")
			}
		})
	}
}

func TestAgentRejectsUnjournaledPublisherBeforeSideEffects(t *testing.T) {
	for _, failed := range []bool{false, true} {
		snapshot, pod := claimFixture()
		c := agentTestClient(t, snapshot, pod)
		shim := &fakeCheckpointClient{}
		called := false
		a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(), RuntimeFingerprint: validTestFingerprint,
			ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
			DialShim:      func(context.Context, string) (ShimAPI, error) { return shim, nil },
			RestorePublisher: func(context.Context, string, *sandboxv1alpha1.SandboxSnapshot, *corev1.Pod, *sandboxv1alpha1.RuntimeFingerprint) (string, string, error) {
				called = true
				if failed {
					return "", "", errors.New("publisher interrupted")
				}
				return "sha256:" + strings.Repeat("d", 64), "osb-vm-snap/snapshot-uid", nil
			},
		}
		if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
			t.Fatal(err)
		}
		if called || shim.called {
			t.Fatal("unaccounted publisher/checkpoint side effects were invoked")
		}
		if got := loadClaimSnapshot(t, c); got.Status.ErrorCode != ErrorCapabilityUnsupported || got.Status.Phase != "Failed" {
			t.Fatal("unsupported publisher not surfaced")
		}
	}
}

func TestAgentImportTransportUsesOwnedStagingRoot(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	root := t.TempDir()
	_, files := flatKataCheckpointFixture(t)
	checkpoint := filepath.Join(root, "scratch", "snapshot-uid", "checkpoint")
	checked := false
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: filepath.Join(root, "scratch"), RuntimeFingerprint: validTestFingerprint,
		ArtifactStore: NewOCIFileArtifactStore(filepath.Join(root, "store")),
		ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		DialShim: func(context.Context, string) (ShimAPI, error) {
			return &callbackCheckpointClient{checkpoint: func() error {
				for name, body := range files {
					writeFile(t, filepath.Join(checkpoint, name), body)
				}
				return nil
			}}, nil
		},
		OCIImporter: &ContainerdOCIImporter{Namespace: "k8s.io", TarRunner: func(_ context.Context, _ string, tarPath string) error {
			checked = true
			want := filepath.Join(root, "store", ".staging", "snapshot-uid", "snapshot-uid-1", "import")
			if filepath.Dir(tarPath) != want {
				t.Errorf("unowned import staging parent %s", filepath.Dir(tarPath))
			}
			return errors.New("stop before runtime import")
		}},
	}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("transport boundary not exercised")
	}
}

func TestAgentRejectsDivergentImageReferencesBeforeCheckpoint(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	root := t.TempDir()
	shim := &fakeCheckpointClient{err: errors.New("checkpoint must not run")}
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: filepath.Join(root, "scratch"), RuntimeFingerprint: validTestFingerprint,
		ArtifactStore: NewOCIFileArtifactStore(filepath.Join(root, "store")), RestoreArtifactRoot: filepath.Join(root, "resolver"),
		OCIImageRefPrefix: "imported-snapshots", RestoreImageRefPrefix: "different-snapshots", TrustedRestoreManifestInput: true,
		OCIImporter:   &ContainerdOCIImporter{Namespace: "k8s.io"},
		ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		DialShim:      func(context.Context, string) (ShimAPI, error) { return shim, nil },
		RestoreManifestInput: func(context.Context, string, *sandboxv1alpha1.SandboxSnapshot, *corev1.Pod, *sandboxv1alpha1.RuntimeFingerprint) (RestoreManifestInput, error) {
			t.Fatal("manifest provider must not run")
			return RestoreManifestInput{}, nil
		},
	}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if shim.called {
		t.Fatal("checkpoint ran with divergent import and restore image references")
	}
	if got := loadClaimSnapshot(t, c); got.Status.Phase != "Failed" || got.Status.ErrorCode != ErrorArtifactUploadFailed {
		t.Fatal("image reference mismatch not surfaced before checkpoint")
	}
}

func TestPublicationIntentRejectsLeaseRuntimeContextDrift(t *testing.T) {
	snapshot, _ := claimFixture()
	snapshot.Annotations = map[string]string{ClaimNodeAnnotation: "node-221", ClaimOperationAnnotation: "snapshot-uid-1"}
	for _, field := range []string{"namespace", "socket", "snapshotter"} {
		t.Run(field, func(t *testing.T) {
			root := t.TempDir()
			runtime := &ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Address: "/run/containerd/a.sock", Namespace: "original", Snapshotter: "devmapper"}}
			a := &Agent{NodeName: "node-221", ScratchDir: filepath.Join(root, "scratch"), RestoreLeaseEvidence: &RestoreLeaseEvidenceWriter{LeaseRoot: filepath.Join(root, "leases"), Runtime: runtime}}
			store := NewOCIFileArtifactStore(filepath.Join(root, "store"))
			journal, record, err := a.publicationIntent(snapshot, store)
			if err != nil {
				t.Fatal(err)
			}
			if err := journal.Save(context.Background(), record); err != nil {
				t.Fatal(err)
			}
			switch field {
			case "namespace":
				runtime.Namespace = "changed"
			case "socket":
				runtime.Address = "/run/containerd/b.sock"
			case "snapshotter":
				runtime.Snapshotter = "changed"
			}
			_, changed, err := a.publicationIntent(snapshot, store)
			if err != nil {
				t.Fatal(err)
			}
			if err := journal.Save(context.Background(), changed); err == nil {
				t.Fatal("lease runtime context drift accepted")
			}
		})
	}
}

func TestAgentPublicationSurvivesTransportProcessExit(t *testing.T) {
	const childRootEnv = "OSB_TEST_PUBLICATION_CRASH_ROOT"
	if root := os.Getenv(childRootEnv); root != "" {
		snapshot, pod := claimFixture()
		_, files := flatKataCheckpointFixture(t)
		checkpoint := filepath.Join(root, "scratch", "snapshot-uid", "checkpoint")
		a := &Agent{Client: agentTestClient(t, snapshot, pod), NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: filepath.Join(root, "scratch"), RuntimeFingerprint: validTestFingerprint,
			ArtifactStore: NewOCIFileArtifactStore(filepath.Join(root, "store")),
			ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
			DialShim: func(context.Context, string) (ShimAPI, error) {
				return &callbackCheckpointClient{checkpoint: func() error {
					for name, body := range files {
						writeFile(t, filepath.Join(checkpoint, name), body)
					}
					return nil
				}}, nil
			},
			OCIImporter: &ContainerdOCIImporter{Namespace: "k8s.io", TarRunner: func(_ context.Context, _ string, path string) error {
				file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.WriteString("interrupted transport"); err != nil {
					t.Fatal(err)
				}
				if err := file.Sync(); err != nil {
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
				os.Exit(23)
				return nil
			}, Runner: func(context.Context, string, ...string) ([]byte, error) { os.Exit(24); return nil, nil }},
		}
		if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
			t.Fatal(err)
		}
		t.Fatal("child did not reach transport crash boundary")
	}
	root := t.TempDir()
	foreign := filepath.Join(root, "store", ".staging", "other-uid", "other-op", "import", "keep.tar")
	historical := filepath.Join(root, "store", ".opensandbox-oci-import-historical.tar")
	writeFile(t, foreign, "foreign")
	writeFile(t, historical, "historical")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgentPublicationSurvivesTransportProcessExit$", "-test.v")
	cmd.Env = append(os.Environ(), childRootEnv+"="+root, "TMPDIR="+root, "TEMP="+root, "TMP="+root)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatalf("child exit = %v: %s", err, output)
	}
	journal := PublicationJournal{RootDir: filepath.Join(root, "scratch", ".publications")}
	identity := OperationIdentity{CRUID: "snapshot-uid", Generation: 1, Operation: OperationCheckpoint, OperationID: "snapshot-uid-1"}
	record, err := journal.Load(context.Background(), identity)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "store", ".staging", identity.CRUID, identity.OperationID, "import")
	if record.Owner.Staging.Import != want || record.Archive == nil || record.OCI == nil {
		t.Fatal("crash lost operation ownership or publication bindings")
	}
	entries, err := os.ReadDir(want)
	if err != nil || len(entries) != 1 {
		t.Fatalf("owned residual inventory = %d: %v", len(entries), err)
	}
	if raw, err := os.ReadFile(filepath.Join(want, entries[0].Name())); err != nil || string(raw) != "interrupted transport" {
		t.Fatal("partial transport no longer attributable")
	}
	for _, path := range []string{foreign, historical} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("unrelated evidence changed", err)
		}
	}
}

func TestPublicationOwnerAcceptsOnlyExactLegacyImageReference(t *testing.T) {
	a := &Agent{NodeName: "node-221", ScratchDir: t.TempDir(), OCIImporter: &ContainerdOCIImporter{Namespace: "k8s.io"}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	snapshot.UID = "snapshot-uid"
	snapshot.Annotations = map[string]string{ClaimNodeAnnotation: a.NodeName}
	_, intent, err := a.publicationIntent(snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ref   string
		allow bool
	}{
		{"docker.io/osb-vm-snap/snapshot-uid:latest", true},
		{"osb-vm-snap/snapshot-uid", true},
		{"osb-vm-snap/snapshot-uid:latest", false},
		{"osb-vm-snap/another-snapshot", false},
		{"other.example/osb-vm-snap/snapshot-uid:latest", false},
	} {
		owner := intent.Owner
		owner.ImageRef = tc.ref
		if got := a.matchesPublicationOwner(owner, intent.Owner); got != tc.allow {
			t.Errorf("image %q matches=%t, want %t", tc.ref, got, tc.allow)
		}
		owner.ImportRuntime.Namespace = "other"
		if a.matchesPublicationOwner(owner, intent.Owner) {
			t.Errorf("accepted wrong runtime namespace for %q", tc.ref)
		}
	}
}
