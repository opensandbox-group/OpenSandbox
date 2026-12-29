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
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// The complete inventory checks already verify the outer digest and length.
// Only legacy publications without an inventory need a separate digest pass.
func verifyCheckpointPublicationArtifact(ctx context.Context, artifact ArtifactRef, files []RestoreObject, oci bool) error {
	if len(files) == 0 {
		return verifyArtifact(ctx, artifact)
	}
	if oci {
		return VerifyOCIInventory(ctx, artifact, files)
	}
	return VerifyArchiveInventory(ctx, artifact, files)
}

// VerifyOCIInventory binds the entire imported checkpoint and its OCI config to
// the same measured file set used by resolver staging. It streams large disks
// and never logs file contents or guest tokens.
func VerifyOCIInventory(ctx context.Context, artifact ArtifactRef, files []RestoreObject) error {
	if artifact.MediaType != MediaTypeOCIIndex || len(files) == 0 {
		return errors.New("OCI publication and checkpoint inventory are required")
	}
	if err := validateCheckpointInventory(files); err != nil {
		return err
	}
	indexPath, err := FileArtifactPath(artifact)
	if err != nil {
		return err
	}
	root := filepath.Dir(indexPath)
	if filepath.Base(indexPath) != "index.json" {
		return errors.New("OCI index path is invalid")
	}
	if err := validateRealDirectoryAncestors(filepath.Join(root, "blobs", "sha256")); err != nil {
		return err
	}
	raw, err := readPublicationObject(ctx, indexPath, artifact.Digest, artifact.SizeBytes, 64*1024)
	if err != nil {
		return err
	}
	var index v1.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		return errors.New("invalid checkpoint OCI index")
	}
	if index.SchemaVersion != 2 || len(index.Manifests) != 2 {
		return errors.New("checkpoint OCI index requires two descriptors")
	}
	expected := map[string]RestoreObject{}
	for _, object := range files {
		expected[object.Name] = object
	}
	seen := map[string]bool{}
	for _, descriptor := range index.Manifests {
		if descriptor.Size <= 0 || descriptor.Size == math.MaxInt64 || !restoreDigestRE.MatchString(descriptor.Digest.String()) || seen[descriptor.MediaType] {
			return errors.New("invalid checkpoint OCI descriptor")
		}
		seen[descriptor.MediaType] = true
		path := filepath.Join(root, "blobs", "sha256", descriptor.Digest.Encoded())
		switch descriptor.MediaType {
		case MediaTypeContainerdCheckpoint:
			if err := verifyPublicationTar(ctx, path, descriptor.Digest.String(), descriptor.Size, expected); err != nil {
				return err
			}
		case MediaTypeContainerdCheckpointConfig:
			raw, err := readPublicationObject(ctx, path, descriptor.Digest.String(), descriptor.Size, publicationRecordMaxBytes)
			if err != nil {
				return err
			}
			var config anypb.Any
			if err := proto.Unmarshal(raw, &config); err != nil || config.TypeUrl != "io.containerd.checkpoint.config.v1" {
				return errors.New("invalid checkpoint OCI config")
			}
			spec, ok := expected["spec.dump"]
			sum := sha256.Sum256(config.Value)
			if !ok || spec.Size != uint64(len(config.Value)) || spec.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
				return errors.New("OCI config differs from checkpoint spec inventory")
			}
		default:
			return errors.New("unexpected checkpoint OCI media type")
		}
	}
	return nil
}

func readPublicationObject(ctx context.Context, path, digest string, size int64, maximum int) ([]byte, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if size <= 0 || size > int64(maximum) {
		return nil, errors.New("publication object exceeds size limit")
	}
	if err := regularFile(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(&contextReader{ctx: ctx, reader: warmPublicationReader(ctx, f)}, size+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if int64(len(raw)) != size || digest != "sha256:"+hex.EncodeToString(sum[:]) {
		return nil, errors.New("publication object digest or size mismatch")
	}
	return raw, nil
}

func verifyPublicationTar(ctx context.Context, path, digest string, size int64, expected map[string]RestoreObject) error {
	if err := regularFile(path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	limited := &io.LimitedReader{R: &contextReader{ctx: ctx, reader: warmPublicationReader(ctx, f)}, N: size + 1}
	stream := io.TeeReader(limited, hash)
	if err := verifyInventoryTar(stream, expected); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return err
	}
	if size+1-limited.N != size || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("OCI checkpoint descriptor mismatch")
	}
	return nil
}

func verifyInventoryTar(stream io.Reader, expected map[string]RestoreObject) error {
	reader := tar.NewReader(stream)
	seen := map[string]bool{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read OCI checkpoint inventory: %w", err)
		}
		if header.Typeflag == tar.TypeDir && (header.Name == "." || header.Name == "./") {
			continue
		}
		name, err := safeArchivePath(header.Name)
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeDir {
			continue
		}
		want, ok := expected[name]
		if !ok || seen[name] || header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA && header.Typeflag != tar.TypeGNUSparse || header.Size < 0 || uint64(header.Size) != want.Size {
			return errors.New("OCI checkpoint file set differs from publication inventory")
		}
		fileHash := sha256.New()
		if _, err := io.Copy(fileHash, reader); err != nil {
			return err
		}
		if "sha256:"+hex.EncodeToString(fileHash.Sum(nil)) != want.Digest {
			return fmt.Errorf("OCI checkpoint file %s differs from publication inventory", name)
		}
		seen[name] = true
	}
	if len(seen) != len(expected) {
		return errors.New("checkpoint file inventory mismatch")
	}
	return nil
}

// VerifyArchiveInventory reads exactly the gzip archive addressed by the
// publication and compares its extracted file bytes without writing a second
// disk copy. The gzip trailer and the compressed digest are both checked.
func VerifyArchiveInventory(ctx context.Context, artifact ArtifactRef, files []RestoreObject) error {
	if err := validateCheckpointInventory(files); err != nil {
		return err
	}
	if len(files) == 0 || artifact.MediaType == MediaTypeOCIIndex || artifact.SizeBytes == math.MaxInt64 {
		return errors.New("archive publication and inventory are required")
	}
	path, err := FileArtifactPath(artifact)
	if err != nil {
		return err
	}
	if err := validateRealDirectoryAncestors(filepath.Dir(path)); err != nil {
		return err
	}
	if err := regularFile(path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	limited := &io.LimitedReader{R: &contextReader{ctx: ctx, reader: warmPublicationReader(ctx, f)}, N: artifact.SizeBytes + 1}
	compressed := bufio.NewReader(io.TeeReader(limited, hash))
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)
	expected := map[string]RestoreObject{}
	for _, object := range files {
		expected[object.Name] = object
	}
	if err := verifyInventoryTar(gz, expected); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return err
	}
	if _, err := compressed.ReadByte(); err != io.EOF {
		return errors.New("checkpoint archive has trailing data")
	}
	if artifact.SizeBytes+1-limited.N != artifact.SizeBytes || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != artifact.Digest {
		return errors.New("checkpoint archive digest or size mismatch")
	}
	return nil
}
