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
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// ArtifactStore is the provider-neutral persistence boundary for checkpoint
// archives. Implementations may use a local filesystem or an object store;
// callers only depend on immutable content-addressed references.
type ArtifactStore interface {
	Publish(context.Context, string, string) (ArtifactRef, error)
	Open(context.Context, ArtifactRef) (io.ReadCloser, error)
	Delete(context.Context, ArtifactRef) error
}

// OCIArtifactPublisher is an optional capability implemented by stores that
// can materialize the same checkpoint directory as a containerd-importable OCI
// layout. The base ArtifactStore contract remains archive-compatible.
//
// reference is the image reference the checkpoint layout is published under: the
// CRI checkpoint importer resolves it from the layout index annotation before it
// falls back to the checkpointed container status, so it must be the same
// canonical reference the restore Pod requests.
type OCIArtifactPublisher interface {
	PublishOCI(ctx context.Context, key, reference, sourceDir, runtimeName string) (ArtifactRef, error)
}

// FileArtifactStore stores archives below RootDir and exposes file:// URIs.
// It is intentionally small: it is the node-local contract used before an
// object-storage adapter is enabled.
type FileArtifactStore struct {
	RootDir    string
	stagingDir string
}

func NewFileArtifactStore(rootDir string) *FileArtifactStore {
	return &FileArtifactStore{RootDir: rootDir}
}

// OCIFileArtifactStore is an explicit opt-in wrapper that publishes both the
// legacy archive and a containerd-importable OCI layout. FileArtifactStore
// itself deliberately stays archive-only for backward compatibility.
type OCIFileArtifactStore struct {
	*FileArtifactStore
	stagingDir string
}

func NewOCIFileArtifactStore(rootDir string) *OCIFileArtifactStore {
	return &OCIFileArtifactStore{FileArtifactStore: NewFileArtifactStore(rootDir)}
}

// PublishOCI writes an OCI checkpoint layout below RootDir/oci. The layout index
// records reference, not key: containerd resolves that annotation to find the
// imported checkpoint image for a restore.
func (s *OCIFileArtifactStore) PublishOCI(ctx context.Context, key, reference, sourceDir, runtimeName string) (ArtifactRef, error) {
	if s == nil || strings.TrimSpace(s.RootDir) == "" {
		return ArtifactRef{}, errors.New("artifact store root directory is required")
	}
	if !artifactKeyPattern.MatchString(key) {
		return ArtifactRef{}, fmt.Errorf("unsafe artifact key %q", key)
	}
	if !imageReferencePattern.MatchString(reference) {
		return ArtifactRef{}, fmt.Errorf("invalid checkpoint image reference %q", reference)
	}
	return buildCheckpointOCIIndex(ctx, sourceDir, filepath.Join(s.RootDir, "oci", key), runtimeName, reference, s.stagingDir)
}

var artifactKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (s *FileArtifactStore) Publish(ctx context.Context, key, sourceDir string) (ArtifactRef, error) {
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	if s == nil || strings.TrimSpace(s.RootDir) == "" {
		return ArtifactRef{}, errors.New("artifact store root directory is required")
	}
	if !artifactKeyPattern.MatchString(key) {
		return ArtifactRef{}, fmt.Errorf("unsafe artifact key %q", key)
	}
	root, err := filepath.Abs(s.RootDir)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("resolve artifact store root: %w", err)
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return ArtifactRef{}, fmt.Errorf("create artifact store root: %w", err)
	}
	destination := filepath.Join(root, key+".tar.gz")
	if existing, err := artifactForFileContext(ctx, destination); err == nil {
		if err := verifyArtifact(ctx, existing); err == nil {
			return existing, nil
		}
	}
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	staging := destination + ".staging"
	if s.stagingDir != "" {
		if err := validateRealDirectoryAncestors(s.stagingDir); err != nil {
			return ArtifactRef{}, err
		}
		staging = filepath.Join(s.stagingDir, key+".tar.gz.staging")
	}
	_ = os.Remove(staging)
	artifact, err := archiveDirectory(ctx, sourceDir, staging)
	if err != nil {
		return ArtifactRef{}, err
	}
	if err := contextError(ctx); err != nil {
		_ = os.Remove(staging)
		return ArtifactRef{}, err
	}
	if err := os.Rename(staging, destination); err != nil {
		_ = os.Remove(staging)
		return ArtifactRef{}, fmt.Errorf("publish artifact: %w", err)
	}
	artifact.URI = (&url.URL{Scheme: "file", Path: filepath.ToSlash(destination)}).String()
	return artifact, nil
}

func (s *FileArtifactStore) Open(ctx context.Context, artifact ArtifactRef) (io.ReadCloser, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if err := verifyArtifact(ctx, artifact); err != nil {
		return nil, err
	}
	path, err := FileArtifactPath(artifact)
	if err != nil {
		return nil, err
	}
	if s != nil && !pathWithinRoot(path, s.RootDir) {
		return nil, errors.New("artifact is outside the configured store root")
	}
	return os.Open(path)
}

func (s *FileArtifactStore) Delete(ctx context.Context, artifact ArtifactRef) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	path, err := FileArtifactPath(artifact)
	if err != nil {
		return err
	}
	if s != nil && !pathWithinRoot(path, s.RootDir) {
		return errors.New("artifact is outside the configured store root")
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete artifact: %w", err)
	}
	return nil
}

// ExtractArtifact verifies and safely expands an immutable checkpoint archive
// into a new directory. The destination must not exist; publication is an
// atomic rename after every entry has been validated and written.
func ExtractArtifact(ctx context.Context, store ArtifactStore, artifact ArtifactRef, destination string) error {
	if store == nil {
		return errors.New("artifact store is required")
	}
	if strings.TrimSpace(destination) == "" {
		return errors.New("restore destination is required")
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := ValidateArtifact(artifact); err != nil {
		return err
	}
	if _, err := os.Stat(destination); err == nil {
		return fmt.Errorf("restore destination already exists: %s", destination)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect restore destination: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o750); err != nil {
		return fmt.Errorf("create restore parent: %w", err)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(destination), ".restore-*")
	if err != nil {
		return fmt.Errorf("create restore staging directory: %w", err)
	}
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.RemoveAll(tmp)
		}
	}()

	reader, err := store.Open(ctx, artifact)
	if err != nil {
		return err
	}
	defer reader.Close()
	// Verify exactly the compressed bytes consumed here, rather than trusting
	// an adapter's metadata check or a previous read of a mutable file.
	hash := sha256.New()
	transport := &contextReader{ctx: ctx, reader: reader}
	limited := &io.LimitedReader{R: transport, N: artifact.SizeBytes}
	compressed := bufio.NewReader(io.TeeReader(limited, hash))
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return fmt.Errorf("open checkpoint archive: %w", err)
	}
	// The artifact is one gzip member. Any trailing bytes must be accounted
	// for by the exact-size check below instead of being accepted as a second
	// concatenated archive.
	gz.Multistream(false)
	tarReader := tar.NewReader(gz)
	for {
		if err := contextError(ctx); err != nil {
			_ = gz.Close()
			return err
		}
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = gz.Close()
			return fmt.Errorf("read checkpoint archive: %w", err)
		}
		// GNU tar -C checkpoint --sparse . emits this harmless directory
		// marker. Keep all other paths, including non-directory roots, fenced.
		if header.Typeflag == tar.TypeDir && (header.Name == "." || header.Name == "./") {
			continue
		}
		rel, err := safeArchivePath(header.Name)
		if err != nil {
			_ = gz.Close()
			return err
		}
		entryPath := filepath.Join(tmp, filepath.FromSlash(rel))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(entryPath, 0o750); err != nil {
				_ = gz.Close()
				return fmt.Errorf("create restored directory %s: %w", rel, err)
			}
		case tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse:
			if err := os.MkdirAll(filepath.Dir(entryPath), 0o750); err != nil {
				_ = gz.Close()
				return fmt.Errorf("create restored parent %s: %w", rel, err)
			}
			file, err := os.OpenFile(entryPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(header.Mode)&0o777)
			if err != nil {
				_ = gz.Close()
				return fmt.Errorf("create restored file %s: %w", rel, err)
			}
			_, copyErr := io.Copy(file, tarReader)
			closeErr := file.Close()
			if copyErr != nil {
				_ = gz.Close()
				return fmt.Errorf("write restored file %s: %w", rel, copyErr)
			}
			if closeErr != nil {
				_ = gz.Close()
				return fmt.Errorf("close restored file %s: %w", rel, closeErr)
			}
		default:
			_ = gz.Close()
			return fmt.Errorf("unsupported checkpoint archive entry type %d for %s", header.Typeflag, rel)
		}
	}
	// tar EOF precedes the gzip trailer. Read through gzip EOF so its length
	// and CRC checks run; Close alone does not verify a gzip stream.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		_ = gz.Close()
		return fmt.Errorf("verify checkpoint archive stream: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("close checkpoint archive: %w", err)
	}
	// gzip consumes exactly one member from an io.ByteReader. Bytes read
	// ahead by bufio remain visible here, including an extra gzip member.
	if remaining := limited.N + int64(compressed.Buffered()); remaining != 0 {
		return fmt.Errorf("artifact size mismatch: got %d, want %d", artifact.SizeBytes-remaining, artifact.SizeBytes)
	}
	var extra [1]byte
	if n, err := transport.Read(extra[:]); n != 0 {
		return errors.New("artifact size exceeds the expected size")
	} else if !errors.Is(err, io.EOF) {
		return fmt.Errorf("verify artifact end: %w", err)
	}
	if got := "sha256:" + hex.EncodeToString(hash.Sum(nil)); got != artifact.Digest {
		return fmt.Errorf("artifact digest mismatch: got %s, want %s", got, artifact.Digest)
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := os.Rename(tmp, destination); err != nil {
		return fmt.Errorf("publish restored checkpoint: %w", err)
	}
	removeTmp = false
	return nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := contextError(r.ctx); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func safeArchivePath(name string) (string, error) {
	name = filepath.ToSlash(strings.TrimSpace(name))
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return "", fmt.Errorf("unsafe checkpoint archive path %q", name)
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("unsafe checkpoint archive path %q", name)
	}
	return clean, nil
}

// FileArtifactPath converts a file:// reference into a local path.
func FileArtifactPath(artifact ArtifactRef) (string, error) {
	if err := ValidateArtifact(artifact); err != nil {
		return "", err
	}
	parsed, err := url.Parse(artifact.URI)
	if err != nil || parsed.Scheme != "file" {
		return "", errors.New("artifact URI is not a file URI")
	}
	localPath := parsed.Path
	if parsed.Host != "" {
		localPath = parsed.Host + parsed.Path
	}
	if len(localPath) >= 3 && localPath[0] == '/' && localPath[2] == ':' {
		localPath = localPath[1:]
	}
	if strings.TrimSpace(localPath) == "" {
		return "", errors.New("file artifact URI has an empty path")
	}
	return filepath.Abs(filepath.FromSlash(localPath))
}

func artifactForFile(path string) (ArtifactRef, error) {
	return artifactForFileContext(context.Background(), path)
}

func artifactForFileContext(ctx context.Context, path string) (ArtifactRef, error) {
	if err := contextError(ctx); err != nil {
		return ArtifactRef{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return ArtifactRef{}, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, &contextReader{ctx: ctx, reader: file})
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("hash artifact: %w", err)
	}
	return ArtifactRef{
		URI:       (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String(),
		Digest:    "sha256:" + hex.EncodeToString(hash.Sum(nil)),
		SizeBytes: size,
	}, nil
}

func pathWithinRoot(path, root string) bool {
	absPath, pathErr := filepath.Abs(path)
	absRoot, rootErr := filepath.Abs(root)
	if pathErr != nil || rootErr != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
