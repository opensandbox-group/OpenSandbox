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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	nodev1 "k8s.io/api/node/v1"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WarmAgent prepares immutable snapshot content on its source node. Runtime
// execution and manager registration are separate from publication validation.
type WarmAgent struct {
	Checkpoint     *Agent
	BOM            NodeRestoreManifestInputProvider
	MeasureRuntime func(context.Context, string) (WarmRuntimeMeasurement, error)
	CRI            criapi.RuntimeServiceClient
	Runtime        *ContainerdWarmRuntime
	AvailableBytes func(string) (uint64, error)
	retainedMu     sync.Mutex
	retainedReads  map[*warmRetainedRead]struct{}
}

// WarmRuntimeMeasurement comes from node measurement, never a WarmMapping spec
// or snapshot's declared fingerprint. It does not require a running source Pod.
type WarmRuntimeMeasurement struct {
	Fingerprint  *sandboxv1alpha1.RuntimeFingerprint
	BOM          RestoreBOM
	Architecture string
}

type warmPublication struct {
	LayoutDir string
	Content   []WarmContent
	SizeBytes int64
}

func (w *WarmAgent) verifyPublication(ctx context.Context, owner WarmOwner) (warmPublication, error) {
	return w.verifyPublicationMode(ctx, owner, true)
}

func (w *WarmAgent) verifyPublicationMode(ctx context.Context, owner WarmOwner, enforceDeadline bool) (warmPublication, error) {
	return w.verifyPublicationPolicy(ctx, owner, enforceDeadline, false)
}

func (w *WarmAgent) verifyPublicationPolicy(ctx context.Context, owner WarmOwner, enforceDeadline, allowDeleting bool) (warmPublication, error) {
	source, err := w.readSourcePolicy(ctx, owner, enforceDeadline, allowDeleting)
	if err != nil {
		return warmPublication{}, err
	}
	if enforceDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, owner.Deadline)
		defer cancel()
	}
	a := w.Checkpoint
	capture := source
	if !source.DeletionTimestamp.IsZero() {
		capture, err = snapshotForPublicationCleanup(source)
		if err != nil {
			return warmPublication{}, err
		}
	}
	journal, expected, err := a.publicationReadIntent(capture, a.ArtifactStore)
	if err != nil {
		return warmPublication{}, err
	}
	record, err := journal.Load(ctx, expected.Owner.Identity)
	if err != nil {
		return warmPublication{}, err
	}
	s, fp := source.Status, source.Status.RuntimeFingerprint
	if !a.matchesPublicationOwner(record.Owner, expected.Owner) || !record.PublisherFinished || record.CleanupStarted || record.CleanupComplete || record.Archive == nil || record.OCI == nil || len(record.Files) == 0 ||
		s.ArtifactURI != record.OCI.URI || s.ArchiveSha256 != record.OCI.Digest || s.ArtifactSizeBytes != record.OCI.SizeBytes || s.ArtifactMediaType != record.OCI.MediaType || s.RestoreManifestDigest != record.ManifestDigest || s.RestoreImageRef != record.Owner.ImageRef ||
		record.Owner.ImportRuntime.Address != owner.Runtime.Address || record.Owner.ImportRuntime.Namespace != owner.Runtime.Namespace || record.Owner.LeaseRuntime.Address != owner.Runtime.Address || record.Owner.LeaseRuntime.Namespace != owner.Runtime.Namespace || record.Owner.LeaseRuntime.Snapshotter != owner.Runtime.Snapshotter ||
		fp.ContainerdNamespace != owner.Runtime.Namespace || fp.RuntimeSnapshotter != owner.Runtime.Snapshotter {
		return warmPublication{}, errors.New("warm source differs from a completed sealed publication")
	}
	// Reject unsafe owned roots and UID path drift before reading payloads.
	// Complete resolver inventory and disk-lease checks follow below; running
	// the cleanup content scan here would hash every resolver payload twice.
	if _, err := planPublicationPaths(ctx, record); err != nil {
		return warmPublication{}, err
	}
	finish := beginWarmStage(ctx, owner, "publication_files")
	verified, manifest, err := verifyWarmPublicationFiles(ctx, record)
	finish(err)
	if err != nil {
		return warmPublication{}, err
	}
	logicalTemplate := strings.TrimSpace(a.RestoreLogicalTemplate)
	if logicalTemplate == "" {
		// WarmAgent.BOM is built from the same node-owned restore configuration
		// as the publication provider. Keep this fallback for direct embedders
		// that construct WarmAgent without the Agent command entrypoint.
		logicalTemplate = strings.TrimSpace(w.BOM.LogicalTemplate)
	}
	if logicalTemplate == "" {
		// Match the node publication provider's legacy default only when no
		// separate logical template was configured.
		logicalTemplate = owner.Binding.RuntimeClassName
	}
	if manifest.LogicalTemplate != logicalTemplate || manifest.Source.Workload.GuestID != source.Annotations[ClaimSourceTaskAnnotation] {
		return warmPublication{}, errors.New("warm manifest differs from the source runtime or workload")
	}
	if a.RestoreLeaseEvidence == nil || a.RestoreLeaseEvidence.Runtime == nil {
		return warmPublication{}, errors.New("warm source disk lease reader is unavailable")
	}
	for _, disk := range manifest.Disks {
		if disk.LeaseID != snapshotLeaseID(owner.Binding.SnapshotUID, disk.SnapshotKey) {
			return warmPublication{}, errors.New("warm disk lease differs from its snapshot UID")
		}
		if owner.NodeName == owner.Binding.SourceNodeName {
			// The publisher still holds the source leases locally.
			if err := a.RestoreLeaseEvidence.Runtime.VerifyOwned(ctx, owner.Binding.SnapshotUID, disk.SnapshotKey); err != nil {
				return warmPublication{}, fmt.Errorf("verify warm source disk lease: %w", err)
			}
			continue
		}
		// A target node cannot query the source containerd. Accept only the
		// sealed, shared evidence written by the publisher after its own check.
		if err := VerifyPublishedLeaseEvidence(a.RestoreLeaseEvidence.LeaseRoot, owner.Binding.SnapshotUID, disk.Device.DMUUID, disk.LeaseID); err != nil {
			return warmPublication{}, fmt.Errorf("verify sealed source disk lease evidence: %w", err)
		}
	}
	measure := w.MeasureRuntime
	if measure == nil {
		measure = w.measureRuntime
	}
	finish = beginWarmStage(ctx, owner, "publication_measurement")
	measured, err := measure(ctx, owner.Binding.RuntimeClassName)
	finish(err)
	if err != nil {
		return warmPublication{}, err
	}
	if validateRuntimeFingerprint(measured.Fingerprint, owner.Binding.RuntimeClassName) != nil || !reflect.DeepEqual(measured.Fingerprint, fp) || measured.BOM != manifest.BOM || measured.Architecture != manifest.Architecture ||
		measured.BOM.Kernel != fp.GuestKernelDigest || measured.BOM.Rootfs != fp.GuestRootfsDigest || measured.BOM.Agent != fp.KataAgentDigest {
		return warmPublication{}, errors.New("warm node runtime or measured BOM is incompatible with the source")
	}
	profile, err := profileEvidenceDigest(manifest.CPUTemplate, manifest.ProfileID, measured.Architecture, measured.BOM, measured.Fingerprint)
	if err != nil || profile != manifest.ProfileEvidence {
		return warmPublication{}, errors.New("warm manifest profile evidence is not bound to the measured runtime")
	}
	if err := validateWarmRecord(WarmRecord{Version: 1, Owner: owner, Content: verified.Content}); err != nil {
		return warmPublication{}, err
	}
	for _, descriptor := range verified.Content {
		verified.SizeBytes += descriptor.SizeBytes
	}
	// File hashing and node measurement can outlive deletion or re-publication.
	// A fresh source and RuntimeClass read fences the result; mapping claim CAS
	// and finalizer validation must still run before any runtime mutation.
	latest, err := w.readSourcePolicy(ctx, owner, enforceDeadline, allowDeleting)
	if err != nil {
		return warmPublication{}, err
	}
	if !reflect.DeepEqual(latest.Status, source.Status) || !reflect.DeepEqual(latest.Spec, source.Spec) {
		return warmPublication{}, errors.New("warm source changed during publication verification")
	}
	for _, key := range []string{ClaimNodeAnnotation, ClaimAgentAnnotation, ClaimOperationAnnotation, ClaimSourcePodAnnotation, ClaimSourceUIDAnnotation, ClaimSourceTaskAnnotation} {
		if latest.Annotations[key] != source.Annotations[key] {
			return warmPublication{}, errors.New("warm source claim changed during publication verification")
		}
	}
	return verified, contextError(ctx)
}

func verifyWarmPublicationFiles(ctx context.Context, record PublicationRecord) (warmPublication, RestoreManifest, error) {
	var verified warmPublication
	var manifest RestoreManifest
	err := runWarmPublicationInventoryChecks(ctx,
		func(ctx context.Context) error {
			var err error
			manifest, err = verifyCompleteResolverPublication(ctx, record)
			return err
		},
		func(ctx context.Context) error {
			if err := VerifyArchiveInventory(ctx, *record.Archive, record.Files); err != nil {
				return fmt.Errorf("verify warm archive: %w", err)
			}
			return nil
		},
		func(ctx context.Context) error {
			var err error
			verified, err = verifyWarmOCIContent(ctx, *record.OCI, record.Files)
			if err != nil {
				return fmt.Errorf("verify warm OCI: %w", err)
			}
			return nil
		})
	if err != nil {
		return warmPublication{}, RestoreManifest{}, err
	}
	return verified, manifest, nil
}

func runWarmPublicationChecks(ctx context.Context, checks ...func(context.Context) error) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	group, checkCtx := errgroup.WithContext(ctx)
	group.SetLimit(2)
	for _, check := range checks {
		group.Go(func() error {
			// Admission may have waited for a slot while another reader failed.
			if err := contextError(checkCtx); err != nil {
				return err
			}
			return check(checkCtx)
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	// Wait cancels checkCtx even after success. The caller's later fences
	// must continue with the still-live parent context.
	return contextError(ctx)
}

func (w *WarmAgent) readSource(ctx context.Context, owner WarmOwner) (*sandboxv1alpha1.SandboxSnapshot, error) {
	return w.readSourceMode(ctx, owner, true)
}

func (w *WarmAgent) readSourceMode(ctx context.Context, owner WarmOwner, enforceDeadline bool) (*sandboxv1alpha1.SandboxSnapshot, error) {
	return w.readSourcePolicy(ctx, owner, enforceDeadline, false)
}

func (w *WarmAgent) readSourcePolicy(ctx context.Context, owner WarmOwner, enforceDeadline, allowDeleting bool) (*sandboxv1alpha1.SandboxSnapshot, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if w == nil || w.Checkpoint == nil || w.Checkpoint.APIReader == nil {
		return nil, errors.New("warm source requires an authoritative API reader")
	}
	a := w.Checkpoint
	if err := validateWarmOwner(owner); err != nil {
		return nil, err
	}
	if owner.NodeName != a.NodeName || owner.WorkRoot != a.scratchDir() || enforceDeadline && !a.clock().Before(owner.Deadline) {
		return nil, errors.New("warm operation node, root or absolute deadline differs")
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.APIReader.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Binding.SnapshotName}, snapshot); err != nil {
		return nil, err
	}
	b, s := owner.Binding, snapshot.Status
	generation := snapshot.Generation
	if !snapshot.DeletionTimestamp.IsZero() {
		if !allowDeleting || !slices.Contains(snapshot.Finalizers, nodeSnapshotCleanupFinalizer) {
			return nil, errors.New("warm source is deleting")
		}
		capture, err := snapshotForPublicationCleanup(snapshot)
		if err != nil {
			return nil, err
		}
		generation = capture.Generation
	}
	if snapshot.UID == "" || string(snapshot.UID) != b.SnapshotUID || generation != b.SnapshotGeneration ||
		snapshot.Spec.Policy.Type != sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot || !a.acceptsSnapshot(snapshot) || s.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed || s.ObservedGeneration != generation ||
		s.SourceNodeName != b.SourceNodeName || snapshot.Spec.RuntimeClassName != b.RuntimeClassName || s.RestoreManifestDigest != b.ManifestDigest || s.ArchiveSha256 != b.ArtifactDigest || s.ArtifactSizeBytes != b.ArtifactSizeBytes || s.ArtifactMediaType != MediaTypeOCIIndex {
		return nil, errors.New("warm source is unavailable or differs from its immutable binding")
	}
	if s.SourcePodName == "" || s.SourcePodName != snapshot.Annotations[ClaimSourcePodAnnotation] || s.SourcePodUID == "" || s.SourcePodUID != snapshot.Annotations[ClaimSourceUIDAnnotation] || snapshot.Annotations[ClaimSourceTaskAnnotation] == "" {
		return nil, errors.New("warm source publication claim is incomplete or changed")
	}
	if err := validateRuntimeFingerprint(s.RuntimeFingerprint, b.RuntimeClassName); err != nil {
		return nil, err
	}
	class := &nodev1.RuntimeClass{}
	if err := a.APIReader.Get(ctx, client.ObjectKey{Name: b.RuntimeClassName}, class); err != nil {
		return nil, err
	}
	if class.Handler != s.RuntimeFingerprint.RuntimeHandler {
		return nil, errors.New("warm source RuntimeClass handler changed")
	}
	return snapshot, nil
}

// verifyWarmOCIContent also rejects unreferenced transport files. The importer
// reads the complete layout, so verifying only index-reachable blobs would let
// unexpected bytes cross the runtime mutation boundary.
func verifyWarmOCIContent(ctx context.Context, artifact ArtifactRef, files []RestoreObject) (warmPublication, error) {
	if err := VerifyOCIInventory(ctx, artifact, files); err != nil {
		return warmPublication{}, err
	}
	return inspectWarmOCITransport(ctx, artifact)
}

// inspectWarmOCITransport is shared with the runtime adapter, whose immutable
// journal already carries the verified full content descriptors. Publication
// callers must additionally verify the checkpoint/resolver file inventory.
func inspectWarmOCITransport(ctx context.Context, artifact ArtifactRef) (warmPublication, error) {
	indexPath, err := FileArtifactPath(artifact)
	if err != nil {
		return warmPublication{}, err
	}
	raw, err := readPublicationObject(ctx, indexPath, artifact.Digest, artifact.SizeBytes, 64*1024)
	if err != nil {
		return warmPublication{}, err
	}
	var index v1.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		return warmPublication{}, err
	}
	verified := warmPublication{LayoutDir: filepath.Dir(indexPath), Content: []WarmContent{{Digest: artifact.Digest, SizeBytes: artifact.SizeBytes, MediaType: artifact.MediaType}}}
	allowed := map[string]bool{"index.json": false, "oci-layout": false, "blobs": true, "blobs/sha256": true}
	for _, descriptor := range index.Manifests {
		// The checkpoint publisher emits unnamed descriptors. ctr interprets
		// descriptor name annotations as extra image references; accepting them
		// would let import modify names outside this warm operation's ownership.
		if len(descriptor.Annotations) != 0 {
			return warmPublication{}, errors.New("warm OCI descriptors must not create additional image references")
		}
		verified.Content = append(verified.Content, WarmContent{Digest: descriptor.Digest.String(), SizeBytes: descriptor.Size, MediaType: descriptor.MediaType})
		allowed["blobs/sha256/"+descriptor.Digest.Encoded()] = false
	}
	layoutPath := filepath.Join(verified.LayoutDir, "oci-layout")
	if err := regularFile(layoutPath); err != nil {
		return warmPublication{}, err
	}
	f, err := os.Open(layoutPath)
	if err != nil {
		return warmPublication{}, err
	}
	layoutRaw, err := io.ReadAll(io.LimitReader(&contextReader{ctx: ctx, reader: warmPublicationReader(ctx, f)}, 4097))
	_ = f.Close()
	if err != nil {
		return warmPublication{}, err
	}
	if len(layoutRaw) == 0 || len(layoutRaw) > 4096 {
		return warmPublication{}, errors.New("warm OCI layout exceeds size limit")
	}
	var layout v1.ImageLayout
	decoder := json.NewDecoder(bytes.NewReader(layoutRaw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&layout) != nil || decoder.Decode(new(any)) != io.EOF || layout.Version != v1.ImageLayoutVersion {
		return warmPublication{}, errors.New("warm OCI layout version is invalid")
	}
	err = filepath.WalkDir(verified.LayoutDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := contextError(ctx); err != nil {
			return err
		}
		if path == verified.LayoutDir {
			return nil
		}
		relative, err := filepath.Rel(verified.LayoutDir, path)
		if err != nil {
			return err
		}
		directory, ok := allowed[filepath.ToSlash(relative)]
		if !ok || directory != entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return errors.New("warm OCI transport contains an unaccounted entry")
		}
		return nil
	})
	if err != nil {
		return warmPublication{}, err
	}
	sort.Slice(verified.Content, func(i, j int) bool { return verified.Content[i].Digest < verified.Content[j].Digest })
	return verified, nil
}
