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
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	MediaTypeOCIIndex                   = "application/vnd.oci.image.index.v1+json"
	MediaTypeContainerdCheckpoint       = "application/vnd.containerd.container.criu.checkpoint.criu.tar"
	MediaTypeContainerdCheckpointConfig = "application/vnd.containerd.container.checkpoint.config.v1+proto"
	AnnotationCheckpointRuntime         = "io.containerd.checkpoint.runtime"
	AnnotationCheckpointReference       = "org.opencontainers.image.ref.name"
)

// BuildCheckpointOCIIndex converts a node-local checkpoint directory into an
// OCI image layout that containerd's CRI checkpoint importer can consume. The
// checkpoint payload is an uncompressed tar blob (the format expected by
// archive.Apply), while the config descriptor is a protobuf Any carrying the
// original spec.dump bytes. All blobs and index.json are content addressed and
// the complete layout is published with one atomic rename.
func BuildCheckpointOCIIndex(ctx context.Context, sourceDir, layoutDir, runtimeName, referenceName string) (ArtifactRef, error) {
	return buildCheckpointOCIIndex(ctx, sourceDir, layoutDir, runtimeName, referenceName, "")
}

func buildCheckpointOCIIndex(ctx context.Context, sourceDir, layoutDir, runtimeName, referenceName, stagingRoot string) (ArtifactRef, error) {
	if strings.TrimSpace(sourceDir) == "" || strings.TrimSpace(layoutDir) == "" {
		return ArtifactRef{}, errors.New("checkpoint source and OCI layout directory are required")
	}
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	info, err := os.Stat(sourceDir)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("stat checkpoint source: %w", err)
	}
	if !info.IsDir() {
		return ArtifactRef{}, fmt.Errorf("checkpoint source is not a directory: %s", sourceDir)
	}
	specBytes, err := os.ReadFile(filepath.Join(sourceDir, "spec.dump"))
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("read checkpoint spec.dump: %w", err)
	}
	if len(specBytes) == 0 {
		return ArtifactRef{}, errors.New("checkpoint spec.dump is empty")
	}
	if err := validateCheckpointPayload(sourceDir); err != nil {
		return ArtifactRef{}, err
	}

	parent := filepath.Dir(filepath.Clean(layoutDir))
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return ArtifactRef{}, fmt.Errorf("create OCI layout parent: %w", err)
	}
	if _, err := os.Stat(layoutDir); err == nil {
		return ArtifactRef{}, fmt.Errorf("OCI layout already exists: %s", layoutDir)
	} else if !os.IsNotExist(err) {
		return ArtifactRef{}, fmt.Errorf("inspect OCI layout: %w", err)
	}
	if stagingRoot == "" {
		stagingRoot = parent
	}
	if err := validateRealDirectoryAncestors(stagingRoot); err != nil {
		return ArtifactRef{}, err
	}
	if err := os.MkdirAll(stagingRoot, 0o750); err != nil {
		return ArtifactRef{}, err
	}
	tmp, err := os.MkdirTemp(stagingRoot, ".checkpoint-oci-*")
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("create OCI staging directory: %w", err)
	}
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.RemoveAll(tmp)
		}
	}()
	blobDir := filepath.Join(tmp, "blobs", "sha256")
	if err := os.MkdirAll(blobDir, 0o750); err != nil {
		return ArtifactRef{}, fmt.Errorf("create OCI blob directory: %w", err)
	}

	checkpointBlob, err := writeCheckpointPayloadBlob(ctx, sourceDir, blobDir)
	if err != nil {
		return ArtifactRef{}, err
	}
	configAny, err := proto.Marshal(&anypb.Any{TypeUrl: "io.containerd.checkpoint.config.v1", Value: specBytes})
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("marshal checkpoint config: %w", err)
	}
	configBlob, err := writeOCIBytes(blobDir, configAny)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("write checkpoint config blob: %w", err)
	}

	index := v1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []v1.Descriptor{
			{MediaType: MediaTypeContainerdCheckpoint, Digest: checkpointBlob.digest, Size: checkpointBlob.size},
			{MediaType: MediaTypeContainerdCheckpointConfig, Digest: configBlob.digest, Size: configBlob.size},
		},
		Annotations: map[string]string{
			AnnotationCheckpointRuntime:   strings.TrimSpace(runtimeName),
			AnnotationCheckpointReference: strings.TrimSpace(referenceName),
		},
	}
	rawIndex, err := json.Marshal(index)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("marshal OCI index: %w", err)
	}
	indexDigest := sha256.Sum256(rawIndex)
	if err := os.WriteFile(filepath.Join(tmp, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`+"\n"), 0o640); err != nil {
		return ArtifactRef{}, fmt.Errorf("write OCI layout marker: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "index.json"), rawIndex, 0o640); err != nil {
		return ArtifactRef{}, fmt.Errorf("write OCI index: %w", err)
	}
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	if err := os.Rename(tmp, layoutDir); err != nil {
		return ArtifactRef{}, fmt.Errorf("publish OCI layout: %w", err)
	}
	removeTmp = false
	return ArtifactRef{
		URI:       fileURI(filepath.Join(layoutDir, "index.json")),
		Digest:    "sha256:" + hex.EncodeToString(indexDigest[:]),
		SizeBytes: int64(len(rawIndex)),
		MediaType: MediaTypeOCIIndex,
	}, nil
}

// Kata's direct Checkpoint RPC emits a flat directory. Containerd accepts that
// form as well as the nested checkpoint/ archive layout. Do not fabricate a
// nested directory or omit raw writable drives merely to satisfy packaging.
func validateCheckpointPayload(sourceDir string) error {
	info, err := os.Stat(filepath.Join(sourceDir, "checkpoint"))
	if err == nil {
		if !info.IsDir() {
			return errors.New("checkpoint payload must be a directory")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("inspect checkpoint payload directory: %w", err)
	}
	for _, name := range []string{"memory", "state", "config.dump", "status.dump"} {
		if err := regularFile(filepath.Join(sourceDir, name)); err != nil {
			return fmt.Errorf("flat Kata checkpoint %s: %w", name, err)
		}
	}
	configPath := filepath.Join(sourceDir, "config.dump")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var dump struct {
		ID          string        `json:"id"`
		Name        string        `json:"name"`
		Source      RestoreSource `json:"source"`
		BlockDrives []struct {
			GuestID string `json:"guest_id"`
			DriveID string `json:"block_drive_id"`
			Slot    string `json:"slot"`
			File    string `json:"file"`
			Format  string `json:"format"`
		} `json:"block_drives"`
	}
	if err := json.Unmarshal(raw, &dump); err != nil {
		return fmt.Errorf("decode flat Kata checkpoint drives: %w", err)
	}
	if err := validateRestoreSource(dump.Source); err != nil {
		return err
	}
	if dump.ID != dump.Source.Workload.GuestID || dump.Name != dump.ID {
		return errors.New("flat Kata checkpoint config does not match source workload")
	}
	if len(dump.BlockDrives) != 2 {
		return errors.New("flat Kata checkpoint requires infra and workload raw drives")
	}
	guests, slots := map[string]bool{}, map[string]bool{}
	for _, drive := range dump.BlockDrives {
		if drive.GuestID != dump.Source.Infra.GuestID && drive.GuestID != dump.Source.Workload.GuestID || guests[drive.GuestID] || slots[drive.Slot] || !restoreIDRE.MatchString(drive.Slot) || drive.DriveID != drive.Slot || drive.File != "rootfs-diff."+drive.Slot || drive.Format != "raw" {
			return errors.New("invalid flat Kata checkpoint drive declaration")
		}
		if err := regularFile(filepath.Join(sourceDir, drive.File)); err != nil {
			return fmt.Errorf("flat Kata checkpoint drive %s: %w", drive.Slot, err)
		}
		guests[drive.GuestID], slots[drive.Slot] = true, true
	}
	return nil
}

type ociBlob struct {
	digest digest.Digest
	size   int64
}

func writeCheckpointPayloadBlob(ctx context.Context, sourceDir, blobDir string) (ociBlob, error) {
	tmp, err := os.CreateTemp(blobDir, ".checkpoint-payload-*")
	if err != nil {
		return ociBlob{}, fmt.Errorf("create checkpoint payload blob: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = tmp.Close(); _ = os.Remove(name) }()
	hash := sha256.New()
	sparse := &sparsePayloadWriter{file: tmp}
	writer := io.MultiWriter(sparse, hash)
	if err := writeDeterministicTar(ctx, sourceDir, writer); err != nil {
		return ociBlob{}, fmt.Errorf("write checkpoint payload: %w", err)
	}
	// A trailing zero extent only advances the file offset. Set the logical
	// length explicitly so the byte stream and descriptor digest stay intact.
	if err := tmp.Truncate(sparse.size); err != nil {
		return ociBlob{}, fmt.Errorf("finalize checkpoint payload size: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return ociBlob{}, fmt.Errorf("sync checkpoint payload: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return ociBlob{}, fmt.Errorf("close checkpoint payload: %w", err)
	}
	digest := digest.NewDigestFromEncoded(digest.SHA256, hex.EncodeToString(hash.Sum(nil)))
	destination := filepath.Join(blobDir, digest.Encoded())
	if err := os.Rename(name, destination); err != nil {
		return ociBlob{}, fmt.Errorf("publish checkpoint payload blob: %w", err)
	}
	stat, err := os.Stat(destination)
	if err != nil {
		return ociBlob{}, err
	}
	return ociBlob{digest: digest, size: stat.Size()}, nil
}

// sparsePayloadWriter stores all-zero writes as holes. The hash receives the
// original bytes through MultiWriter, so OCI content identity is unchanged.
type sparsePayloadWriter struct {
	file *os.File
	size int64
}

func (w *sparsePayloadWriter) Write(p []byte) (int, error) {
	zero := true
	for _, b := range p {
		if b != 0 {
			zero = false
			break
		}
	}
	if zero {
		if _, err := w.file.Seek(int64(len(p)), io.SeekCurrent); err != nil {
			return 0, err
		}
		w.size += int64(len(p))
		return len(p), nil
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func writeOCIBytes(blobDir string, data []byte) (ociBlob, error) {
	digestBytes := sha256.Sum256(data)
	digest := digest.NewDigestFromEncoded(digest.SHA256, hex.EncodeToString(digestBytes[:]))
	path := filepath.Join(blobDir, digest.Encoded())
	if err := os.WriteFile(path, data, 0o640); err != nil {
		return ociBlob{}, err
	}
	return ociBlob{digest: digest, size: int64(len(data))}, nil
}

// writeDeterministicTar is shared by gzip archive publication and OCI payload
// publication so both formats apply identical path/type/ownership safeguards.
func writeDeterministicTar(ctx context.Context, sourceDir string, output io.Writer) error {
	// This helper is implemented in archive.go alongside the canonical archive
	// walker. Keeping the declaration here documents the OCI dependency while
	// allowing the existing archive implementation to remain the source of truth.
	return writeCheckpointTar(ctx, sourceDir, output)
}

func fileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}
