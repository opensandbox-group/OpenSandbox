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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// CommandRunner is injected in tests so importer argument construction can be
// verified without invoking a host binary or a shell.
type CommandRunner func(context.Context, string, ...string) ([]byte, error)

// TransportTarRunner writes an OCI layout to the import transport path.
// Production uses GNU sparse tar so large zero-filled VM disks do not create a
// second fully-expanded temporary file. Tests and portable callers can use the
// pure-Go fallback by leaving it unset.
type TransportTarRunner func(context.Context, string, string) error

// ContainerdOCIImporter imports an OCI layout into a containerd namespace. It
// deliberately uses `--no-unpack`: checkpoint media types are runtime payloads,
// not ordinary rootfs layers, and Kata/CRI consumes them from the content store.
type ContainerdOCIImporter struct {
	Binary    string
	Address   string
	Namespace string
	Runner    CommandRunner
	TarRunner TransportTarRunner
	// StagingDir is an operation-owned directory when invoked by Agent.
	StagingDir string
}

var imageReferencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)

func (i *ContainerdOCIImporter) Import(ctx context.Context, layoutDir, imageRef string) error {
	if i == nil {
		return errors.New("containerd OCI importer is required")
	}
	if strings.TrimSpace(layoutDir) == "" || strings.TrimSpace(i.Namespace) == "" {
		return errors.New("OCI layout and containerd namespace are required")
	}
	if !imageReferencePattern.MatchString(imageRef) {
		return fmt.Errorf("unsafe image reference %q", imageRef)
	}
	if _, err := os.Stat(filepath.Join(layoutDir, "index.json")); err != nil {
		return fmt.Errorf("inspect OCI layout: %w", err)
	}
	// The checkpoint-agent image may not contain a conventional /tmp
	// directory. Stage the transport archive beside the OCI layout, whose
	// parent is already created by the artifact store.
	staging := i.StagingDir
	if staging == "" {
		staging = filepath.Dir(layoutDir)
	}
	if err := validateRealDirectoryAncestors(staging); err != nil {
		return err
	}
	if err := os.MkdirAll(staging, 0o750); err != nil {
		return err
	}
	tarFile, err := os.CreateTemp(staging, ".opensandbox-oci-import-*.tar")
	if err != nil {
		return fmt.Errorf("create OCI import tar: %w", err)
	}
	tarPath := tarFile.Name()
	if err := tarFile.Close(); err != nil {
		_ = os.Remove(tarPath)
		return fmt.Errorf("close OCI import tar: %w", err)
	}
	defer os.Remove(tarPath)
	tarRunner := i.TarRunner
	if tarRunner == nil {
		tarRunner = func(ctx context.Context, layout, output string) error {
			file, err := os.OpenFile(output, os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			defer file.Close()
			return tarLayout(ctx, layout, file)
		}
	}
	if err := tarRunner(ctx, layoutDir, tarPath); err != nil {
		return fmt.Errorf("write OCI import tar: %w", err)
	}
	args := []string{}
	if strings.TrimSpace(i.Address) != "" {
		args = append(args, "--address", i.Address)
	}
	args = append(args, "-n", i.Namespace, "images", "import", "--no-unpack", "--index-name", imageRef, tarPath)
	runner := i.Runner
	if runner == nil {
		runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return execCommand(ctx, name, args...)
		}
	}
	if output, err := runner(ctx, i.binary(), args...); err != nil {
		return fmt.Errorf("import OCI checkpoint into containerd: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// SparseTarRunner uses GNU tar's sparse representation. Containerd receives a
// normal uncompressed tar stream, while holes in checkpoint disk files remain
// holes during transport creation.
func SparseTarRunner(ctx context.Context, layoutDir, tarPath string) error {
	// Keep the same path/type boundary as the portable tar writer. GNU tar
	// otherwise accepts symlink and special-file headers from the input tree.
	if err := filepath.WalkDir(layoutDir, func(path string, entry os.DirEntry, walkErr error) error {
		if err := contextError(ctx); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported OCI layout entry: %s", path)
		}
		return nil
	}); err != nil {
		return err
	}
	// PAX sparse keeps the logical member type regular, as required by the
	// containerd OCI importer. The OCI builder preserves zero extents as
	// filesystem holes so GNU tar can carry them without expanding them.
	if output, err := execCommand(ctx, "tar", "--sparse", "--format=pax", "--sparse-version=1.0", "-C", layoutDir, "-cf", tarPath, "."); err != nil {
		return fmt.Errorf("sparse tar: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (i *ContainerdOCIImporter) binary() string {
	if strings.TrimSpace(i.Binary) == "" {
		return "ctr"
	}
	return i.Binary
}

func execCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if err := inheritWarmMappingLock(ctx, cmd); err != nil {
		return nil, err
	}
	return cmd.CombinedOutput()
}

func tarLayout(ctx context.Context, layoutDir string, output io.Writer) error {
	tw := tar.NewWriter(output)
	err := filepath.WalkDir(layoutDir, func(path string, entry os.DirEntry, walkErr error) error {
		if err := contextError(ctx); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is not allowed in OCI layout: %s", path)
		}
		rel, err := filepath.Rel(layoutDir, path)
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
			return fmt.Errorf("unsupported OCI layout entry: %s", path)
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, &contextReader{ctx: ctx, reader: file})
		closeErr := file.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	closeErr := tw.Close()
	if err != nil {
		return err
	}
	return closeErr
}
