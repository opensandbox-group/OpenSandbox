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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// writeCheckpointTar writes a deterministic, uncompressed tar stream. It is
// shared by the legacy gzip archive and the OCI checkpoint payload builder.
func writeCheckpointTar(ctx context.Context, sourceDir string, output io.Writer) error {
	if strings.TrimSpace(sourceDir) == "" {
		return errors.New("checkpoint source is required")
	}
	sourceInfo, err := os.Stat(sourceDir)
	if err != nil {
		return fmt.Errorf("stat checkpoint directory: %w", err)
	}
	if !sourceInfo.IsDir() {
		return fmt.Errorf("checkpoint source is not a directory: %s", sourceDir)
	}
	tarWriter := tar.NewWriter(output)
	err = filepath.WalkDir(sourceDir, func(path string, entry os.DirEntry, walkErr error) error {
		if err := contextError(ctx); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is not allowed in checkpoint archive: %s", path)
		}
		rel, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type in checkpoint archive: %s", path)
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if strings.Contains(header.Name, "\\") {
			return fmt.Errorf("unsafe checkpoint archive path %q", header.Name)
		}
		header.ModTime = time.Unix(0, 0)
		header.AccessTime = time.Unix(0, 0)
		header.ChangeTime = time.Unix(0, 0)
		header.Uname = ""
		header.Gname = ""
		header.Uid = 0
		header.Gid = 0
		if err := tarWriter.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tarWriter, &contextReader{ctx: ctx, reader: file})
		closeErr := file.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err == nil {
		err = tarWriter.Close()
	} else {
		_ = tarWriter.Close()
	}
	return err
}

// ArchiveDirectory writes a deterministic gzip-compressed tar archive and
// returns its content address. The destination is published atomically so a
// failed export cannot be mistaken for a usable checkpoint artifact.
func ArchiveDirectory(sourceDir, destination string) (ArtifactRef, error) {
	return archiveDirectory(context.Background(), sourceDir, destination)
}

func archiveDirectory(ctx context.Context, sourceDir, destination string) (ArtifactRef, error) {
	if strings.TrimSpace(sourceDir) == "" || strings.TrimSpace(destination) == "" {
		return ArtifactRef{}, errors.New("source and destination are required")
	}
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	sourceInfo, err := os.Stat(sourceDir)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("stat checkpoint directory: %w", err)
	}
	if !sourceInfo.IsDir() {
		return ArtifactRef{}, fmt.Errorf("checkpoint source is not a directory: %s", sourceDir)
	}
	if sourceAbs, destAbs := filepath.Clean(sourceDir), filepath.Clean(destination); strings.HasPrefix(destAbs, sourceAbs+string(filepath.Separator)) {
		return ArtifactRef{}, errors.New("archive destination must be outside checkpoint directory")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o750); err != nil {
		return ArtifactRef{}, fmt.Errorf("create archive parent: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(destination), ".checkpoint-archive-*")
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("create temporary archive: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()

	hashWriter := tmp
	// Checkpoint disks are large sparse logical files. Optimize the encoder
	// for throughput without changing their tar members or digest semantics.
	gz, err := gzip.NewWriterLevel(hashWriter, gzip.BestSpeed)
	if err != nil {
		return ArtifactRef{}, err
	}
	// gzip timestamps otherwise make identical checkpoint directories differ.
	gz.Header.ModTime = time.Unix(0, 0)
	err = writeCheckpointTar(ctx, sourceDir, gz)
	if err == nil {
		err = gz.Close()
	}
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("write checkpoint archive: %w", err)
	}
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	if err := tmp.Sync(); err != nil {
		return ArtifactRef{}, fmt.Errorf("sync checkpoint archive: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return ArtifactRef{}, fmt.Errorf("close checkpoint archive: %w", err)
	}
	artifact, err := artifactForFileContext(ctx, tmpName)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("identify checkpoint archive: %w", err)
	}
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	if err := os.Rename(tmpName, destination); err != nil {
		return ArtifactRef{}, fmt.Errorf("publish checkpoint archive: %w", err)
	}

	artifact.URI = (&url.URL{Scheme: "file", Path: filepath.ToSlash(destination)}).String()
	return artifact, nil
}

// VerifyArtifact validates a file:// artifact's digest and size before status
// publication. Other URI schemes are intentionally left to their storage
// adapter, which can use the same digest contract after download.
func VerifyArtifact(artifact ArtifactRef) error {
	return verifyArtifact(context.Background(), artifact)
}

func verifyArtifact(ctx context.Context, artifact ArtifactRef) error {
	if err := ValidateArtifact(artifact); err != nil {
		return err
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	parsed, err := url.Parse(artifact.URI)
	if err != nil || parsed.Scheme != "file" {
		return nil
	}
	localPath := parsed.Path
	if parsed.Host != "" {
		// url.Parse("file://C:/...") treats the drive as a host on Windows.
		localPath = parsed.Host + parsed.Path
	}
	if len(localPath) >= 3 && localPath[0] == '/' && localPath[2] == ':' {
		localPath = localPath[1:]
	}
	localPath = filepath.FromSlash(localPath)
	file, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("read artifact %s: %w", artifact.URI, err)
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, &contextReader{ctx: ctx, reader: file})
	if err != nil {
		return fmt.Errorf("read artifact %s: %w", artifact.URI, err)
	}
	gotDigest := "sha256:" + hex.EncodeToString(hash.Sum(nil))
	if gotDigest != artifact.Digest {
		return fmt.Errorf("artifact digest mismatch: got %s, want %s", gotDigest, artifact.Digest)
	}
	if size != artifact.SizeBytes {
		return fmt.Errorf("artifact size mismatch: got %d, want %d", size, artifact.SizeBytes)
	}
	return nil
}
