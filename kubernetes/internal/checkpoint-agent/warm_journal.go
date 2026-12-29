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
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

const warmTimeout = 15 * time.Minute

// WarmOwner is immutable intent for one mapping operation. It contains no
// guest payload or credentials. Agent replacement does not transfer authority:
// a future executor must revalidate Kubernetes ownership and runtime effects.
type WarmOwner struct {
	Identity    OperationIdentity                   `json:"identity"`
	Namespace   string                              `json:"namespace"`
	MappingName string                              `json:"mappingName"`
	NodeName    string                              `json:"nodeName"`
	Binding     sandboxv1alpha1.WarmSnapshotBinding `json:"binding"`
	WorkRoot    string                              `json:"workRoot"`
	Runtime     PublicationRuntime                  `json:"runtime"`
	ImageRef    string                              `json:"imageRef"`
	LeaseID     string                              `json:"leaseID"`
	StartedAt   time.Time                           `json:"startedAt"`
	Deadline    time.Time                           `json:"deadline"`
}

// WarmContent records each immutable content descriptor, including the OCI
// index. Disk-retention leases are separate and cannot be represented here.
type WarmContent struct {
	Digest    string `json:"digest"`
	SizeBytes int64  `json:"sizeBytes"`
	MediaType string `json:"mediaType"`
}

// WarmRecord records intent before runtime mutations. The flags are monotonic
// receipts, not proof on their own that an interrupted runtime call stopped.
// Cleanup still requires authoritative consumer/ownership and runtime checks.
type WarmRecord struct {
	Version int           `json:"version"`
	Owner   WarmOwner     `json:"owner"`
	Content []WarmContent `json:"content"`
	// PreparationOnly is durable preflight intent with no sealed content and
	// no runtime writes. Seal the content in a separate save before starting.
	CompletionFenceVersion int `json:"completionFenceVersion,omitempty"`
	// CompletionRecovery intents can only advance by re-verifying the final
	// runtime commit; they must never be replayed as a fresh import.
	CompletionRecovery bool `json:"completionRecovery,omitempty"`
	PreparationOnly    bool `json:"preparationOnly,omitempty"`
	MutationsStarted   bool `json:"mutationsStarted,omitempty"`
	MutationsFinished  bool `json:"mutationsFinished,omitempty"`
	CleanupStarted     bool `json:"cleanupStarted,omitempty"`
	CleanupComplete    bool `json:"cleanupComplete,omitempty"`
}

type WarmJournal struct{ RootDir string }

// warmOwnerFromMapping only describes a previously persisted, finalizer-bound
// operation. Claim CAS, source reads, deadline expiry and runtime measurement
// belong to the executor; this helper cannot authorize any side effect.
func warmOwnerFromMapping(mapping *sandboxv1alpha1.WarmMapping, node, workRoot string, runtime PublicationRuntime) (WarmOwner, error) {
	if mapping == nil || mapping.UID == "" || mapping.Namespace == "" || mapping.Name == "" || mapping.ResourceVersion == "" || !mapping.DeletionTimestamp.IsZero() {
		return WarmOwner{}, errors.New("warm operation requires a live mapping identity")
	}
	finalized := false
	for _, finalizer := range mapping.Finalizers {
		finalized = finalized || finalizer == snapshotuse.WarmConsumerFinalizer
	}
	s := mapping.Status
	if !finalized || s.OperationGeneration != mapping.Generation || s.AgentPodUID == "" || s.StartTime == nil || s.Deadline == nil || snapshotuse.ValidateWarmSnapshotBinding(s.Binding) != nil {
		return WarmOwner{}, errors.New("warm operation requires a persisted consumer, claim, binding and deadline")
	}
	// The binding's source node records where the sealed artifacts were
	// published; it is not necessarily this execution node.
	if node == "" || s.NodeName != node || mapping.Spec.NodeName != node || s.Binding.SnapshotName != mapping.Spec.SnapshotName {
		return WarmOwner{}, errors.New("warm operation differs from its persisted claim")
	}
	identity := OperationIdentity{CRUID: string(mapping.UID), Generation: s.OperationGeneration, Operation: OperationWarm, OperationID: s.OperationID}
	owner := WarmOwner{Identity: identity, Namespace: mapping.Namespace, MappingName: mapping.Name, NodeName: node, Binding: *s.Binding, WorkRoot: workRoot, Runtime: runtime,
		ImageRef: warmImageRef(identity), LeaseID: warmLeaseID(identity), StartedAt: s.StartTime.Time.UTC(), Deadline: s.Deadline.Time.UTC()}
	if s.ImageRef != "" && s.ImageRef != owner.ImageRef || s.LeaseID != "" && s.LeaseID != owner.LeaseID {
		return WarmOwner{}, errors.New("warm status refers to another operation's runtime assets")
	}
	return owner, validateWarmOwner(owner)
}

func warmOperationKey(identity OperationIdentity) string {
	// JSON array framing prevents ambiguity between UID, generation and ID.
	raw, _ := json.Marshal([]string{identity.CRUID, strconv.FormatInt(identity.Generation, 10), string(identity.Operation), identity.OperationID})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:48]
}

func warmLeaseID(identity OperationIdentity) string { return "osb-warm-" + warmOperationKey(identity) }

func warmImageRef(identity OperationIdentity) string { return "osb-warm/" + warmOperationKey(identity) }

func validateWarmIdentity(identity OperationIdentity) error {
	if ValidateOperationIdentity(identity) != nil || identity.Operation != OperationWarm || !artifactKeyPattern.MatchString(identity.CRUID) || !artifactKeyPattern.MatchString(identity.OperationID) {
		return errors.New("invalid warm journal operation identity")
	}
	return nil
}

func validateWarmOwner(owner WarmOwner) error {
	if err := validateWarmIdentity(owner.Identity); err != nil {
		return err
	}
	if err := snapshotuse.ValidateWarmSnapshotBinding(&owner.Binding); err != nil {
		return err
	}
	for _, value := range []string{owner.Namespace, owner.MappingName, owner.NodeName, owner.Runtime.Address, owner.Runtime.Namespace, owner.Runtime.Snapshotter} {
		if value == "" || strings.TrimSpace(value) != value {
			return errors.New("warm journal ownership or runtime is incomplete")
		}
	}
	// NodeName is the execution node that owns the warm image, content lease
	// and journal. Binding.SourceNodeName is the artifact publisher and may be
	// a different node that shares the verified publication roots.
	if !strings.HasPrefix(owner.Runtime.Address, "/") || !filepath.IsAbs(owner.WorkRoot) || filepath.Clean(owner.WorkRoot) != owner.WorkRoot {
		return errors.New("warm journal has a noncanonical runtime/root")
	}
	if owner.ImageRef != warmImageRef(owner.Identity) || owner.LeaseID != warmLeaseID(owner.Identity) {
		return errors.New("warm image or content lease is outside the operation")
	}
	if owner.StartedAt.IsZero() || owner.Deadline.IsZero() || !owner.Deadline.After(owner.StartedAt) || owner.Deadline.Sub(owner.StartedAt) > warmTimeout {
		return errors.New("warm journal requires an absolute deadline of at most fifteen minutes")
	}
	return nil
}

func validateWarmRecord(record WarmRecord) error {
	if record.Version != 1 {
		return errors.New("unsupported warm journal version")
	}
	if err := validateWarmOwner(record.Owner); err != nil {
		return err
	}
	if record.CompletionFenceVersion < 0 || record.CompletionFenceVersion > 1 {
		return errors.New("unsupported warm completion-fence protocol")
	}
	if record.CompletionRecovery && (record.CompletionFenceVersion != 1 || record.PreparationOnly) {
		return errors.New("warm reconstruction requires sealed final-write protocol 1")
	}
	if record.PreparationOnly {
		if record.CompletionFenceVersion != 0 || len(record.Content) != 0 || record.MutationsStarted || record.MutationsFinished || record.CleanupStarted || record.CleanupComplete {
			return errors.New("preparation-only warm intent cannot contain content or runtime progress")
		}
		return nil
	}
	if record.MutationsFinished && !record.MutationsStarted || record.CleanupStarted && !record.MutationsFinished || record.CleanupComplete && !record.CleanupStarted {
		return errors.New("warm journal receipts are incomplete or out of order")
	}
	// The supported checkpoint OCI format has exactly an index, checkpoint tar
	// and protobuf config. Reject additional media rather than importing bytes
	// outside the verified publication inventory.
	if len(record.Content) != 3 {
		return errors.New("warm journal requires the complete checkpoint content inventory")
	}
	media := map[string]bool{}
	var total int64
	for i, descriptor := range record.Content {
		if !sha256Digest.MatchString(descriptor.Digest) || descriptor.SizeBytes <= 0 || descriptor.SizeBytes > math.MaxInt64-total || i > 0 && descriptor.Digest <= record.Content[i-1].Digest || media[descriptor.MediaType] {
			return errors.New("invalid warm content descriptor or aggregate size")
		}
		switch descriptor.MediaType {
		case MediaTypeOCIIndex:
			if descriptor.Digest != record.Owner.Binding.ArtifactDigest || descriptor.SizeBytes != record.Owner.Binding.ArtifactSizeBytes {
				return errors.New("warm OCI index differs from the snapshot binding")
			}
		case MediaTypeContainerdCheckpoint, MediaTypeContainerdCheckpointConfig:
		default:
			return errors.New("unsupported warm content media type")
		}
		media[descriptor.MediaType] = true
		total += descriptor.SizeBytes
	}
	return nil
}

func (j WarmJournal) recordPath(identity OperationIdentity) (string, error) {
	if err := validateWarmIdentity(identity); err != nil {
		return "", err
	}
	if !filepath.IsAbs(j.RootDir) || filepath.Clean(j.RootDir) != j.RootDir {
		return "", errors.New("warm journal root must be absolute and canonical")
	}
	if err := validateRealDirectoryAncestors(j.RootDir); err != nil {
		return "", err
	}
	path := filepath.Join(j.RootDir, identity.CRUID, strconv.FormatInt(identity.Generation, 10), identity.OperationID+".json")
	return path, validateCleanupPath(j.RootDir, path, false)
}

func (j WarmJournal) Load(ctx context.Context, identity OperationIdentity) (WarmRecord, error) {
	if err := contextError(ctx); err != nil {
		return WarmRecord{}, err
	}
	path, err := j.recordPath(identity)
	if err != nil {
		return WarmRecord{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return WarmRecord{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(&contextReader{ctx: ctx, reader: f}, publicationRecordMaxBytes+1))
	if err != nil {
		return WarmRecord{}, err
	}
	if len(raw) > publicationRecordMaxBytes {
		return WarmRecord{}, errors.New("warm journal exceeds size limit")
	}
	var record WarmRecord
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return WarmRecord{}, errors.New("invalid warm journal")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return WarmRecord{}, errors.New("warm journal has trailing data")
	}
	if err := validateWarmRecord(record); err != nil {
		return WarmRecord{}, err
	}
	if record.Owner.Identity != identity || j.RootDir != filepath.Join(record.Owner.WorkRoot, ".warm-journals") {
		return WarmRecord{}, errors.New("warm journal identity or configured root differs")
	}
	return record, nil
}

func (j WarmJournal) Save(ctx context.Context, record WarmRecord) error {
	return j.save(ctx, record, false)
}

// createRecoveryIntent checks absence under the receipt lock. A file that
// appeared during proof verification must remain untouched, even if valid.
func (j WarmJournal) createRecoveryIntent(ctx context.Context, record WarmRecord) error {
	if !record.CompletionRecovery {
		return errors.New("warm reconstruction requires explicit recovery intent")
	}
	return j.save(ctx, record, true)
}

func (j WarmJournal) save(ctx context.Context, record WarmRecord, requireAbsent bool) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := validateWarmRecord(record); err != nil {
		return err
	}
	if j.RootDir != filepath.Join(record.Owner.WorkRoot, ".warm-journals") {
		return errors.New("warm journal configured root differs from ownership")
	}
	path, err := j.recordPath(record.Owner.Identity)
	if err != nil {
		return err
	}
	// Reuse the node's kernel-lock primitive with a warm-specific hashed key.
	// Kubernetes CAS must still fence the operation; this serializes disk receipt
	// updates from overlapping old/replacement processes without stale rollback.
	unlock, err := acquireCleanupLock(ctx, record.Owner.WorkRoot, record.Owner.LeaseID)
	if err != nil {
		return err
	}
	defer unlock()
	previous, err := j.Load(ctx, record.Owner.Identity)
	if requireAbsent && !os.IsNotExist(err) {
		return errors.New("warm reconstruction refuses an existing journal")
	}
	if err == nil {
		oldOwner, newOwner := previous.Owner, record.Owner
		oldOwner.StartedAt, oldOwner.Deadline = oldOwner.StartedAt.UTC(), oldOwner.Deadline.UTC()
		newOwner.StartedAt, newOwner.Deadline = newOwner.StartedAt.UTC(), newOwner.Deadline.UTC()
		sealing := previous.PreparationOnly && !record.PreparationOnly
		if sealing && (record.MutationsStarted || record.MutationsFinished || record.CleanupStarted || record.CleanupComplete) {
			return errors.New("warm content must be durably sealed before mutation start")
		}
		if !reflect.DeepEqual(oldOwner, newOwner) || previous.CompletionRecovery != record.CompletionRecovery || !sealing && previous.CompletionFenceVersion != record.CompletionFenceVersion || !sealing && !reflect.DeepEqual(previous.Content, record.Content) || !previous.PreparationOnly && record.PreparationOnly ||
			previous.MutationsStarted && !record.MutationsStarted || previous.MutationsFinished && !record.MutationsFinished || previous.CleanupStarted && !record.CleanupStarted || previous.CleanupComplete && !record.CleanupComplete {
			return errors.New("warm journal ownership, content or monotonic receipt changed")
		}
		if record.MutationsFinished && !previous.MutationsStarted || record.CleanupStarted && !previous.MutationsFinished || record.CleanupComplete && !previous.CleanupStarted {
			return errors.New("warm journal progress requires a durable preceding receipt")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if record.MutationsStarted || record.MutationsFinished || record.CleanupStarted || record.CleanupComplete {
		return errors.New("warm journal must persist intent before recording runtime progress")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(raw) > publicationRecordMaxBytes {
		return errors.New("warm journal exceeds size limit")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), record.Owner.Identity.OperationID+".journal-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncPublicationDirectories(filepath.Dir(path))
}
