// Copyright 2025 The OpenSandbox Authors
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

package controller

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/util/filetime"
	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

type uploadError struct {
	status  int
	code    model.ErrorCode
	message string
}

func newUploadError(status int, code model.ErrorCode, message string) *uploadError {
	return &uploadError{status: status, code: code, message: message}
}

func (c *FilesystemController) UploadFile() {
	metadataParts, fileParts, uerr := c.parseUploadForm()
	if uerr != nil {
		c.RespondError(uerr.status, uerr.code, uerr.message)
		return
	}

	for i := range metadataParts {
		if uerr := c.processUploadPair(metadataParts[i], fileParts[i]); uerr != nil {
			c.RespondError(uerr.status, uerr.code, uerr.message)
			return
		}
	}

	c.RespondSuccess(nil)
}

func (c *FilesystemController) parseUploadForm() ([]*multipart.FileHeader, []*multipart.FileHeader, *uploadError) {
	return parseUploadForm(c.ctx)
}

func parseUploadForm(ctx *gin.Context) ([]*multipart.FileHeader, []*multipart.FileHeader, *uploadError) {
	form, err := ctx.MultipartForm()
	if err != nil || form == nil {
		return nil, nil, newUploadError(http.StatusBadRequest, model.ErrorCodeInvalidFile, "multipart form is empty")
	}

	metadataParts := form.File["metadata"]
	fileParts := form.File["file"]

	if len(metadataParts) == 0 {
		return nil, nil, newUploadError(http.StatusBadRequest, model.ErrorCodeInvalidFileMetadata, "metadata file is missing")
	}
	if len(fileParts) == 0 {
		return nil, nil, newUploadError(http.StatusBadRequest, model.ErrorCodeInvalidFileContent, "file is missing")
	}
	if len(metadataParts) != len(fileParts) {
		return nil, nil, newUploadError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidFile,
			fmt.Sprintf("metadata and file count mismatch: %d vs %d", len(metadataParts), len(fileParts)),
		)
	}
	return metadataParts, fileParts, nil
}

func (c *FilesystemController) processUploadPair(metadataHeader, fileHeader *multipart.FileHeader) *uploadError {
	meta, uerr := parseUploadMetadata(metadataHeader)
	if uerr != nil {
		return uerr
	}

	resolvedPath, uerr := resolveUploadTarget(meta.Path, meta.Permission)
	if uerr != nil {
		return uerr
	}

	if uerr := writeUploadFile(resolvedPath, fileHeader, meta); uerr != nil {
		return uerr
	}
	if meta.ModifiedAt == nil {
		return applyUploadPermission(resolvedPath, meta.Permission)
	}
	return nil
}

func parseUploadMetadata(header *multipart.FileHeader) (*model.FileMetadata, *uploadError) {
	metadataFile, err := header.Open()
	if err != nil {
		return nil, newUploadError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidFileMetadata,
			fmt.Sprintf("error opening metadata file. %v", err),
		)
	}
	metaBytes, err := io.ReadAll(metadataFile)
	metadataFile.Close()
	if err != nil {
		return nil, newUploadError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidFileMetadata,
			fmt.Sprintf("error reading metadata content. %v", err),
		)
	}

	var meta model.FileMetadata
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, newUploadError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidFileMetadata,
			fmt.Sprintf("invalid metadata format. %v", err),
		)
	}
	if meta.Path == "" {
		return nil, newUploadError(http.StatusBadRequest, model.ErrorCodeInvalidFileMetadata, "metadata path is empty")
	}
	return &meta, nil
}

func resolveUploadTarget(targetPath string, perm model.Permission) (string, *uploadError) {
	resolvedPath, err := pathutil.ExpandPath(targetPath)
	if err != nil {
		return "", newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error resolving target path %s. %v", targetPath, err),
		)
	}
	targetDir := filepath.Dir(resolvedPath)
	if err := MkdirAllWithOwnership(targetDir, os.ModePerm, perm.Owner, perm.Group); err != nil {
		return "", newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error creating target directory %s. %v", targetDir, err),
		)
	}
	return resolvedPath, nil
}

func writeUploadFile(resolvedPath string, fileHeader *multipart.FileHeader, meta *model.FileMetadata) *uploadError {
	file, err := fileHeader.Open()
	if err != nil {
		return newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error opening file %s. %v", fileHeader.Filename, err),
		)
	}
	defer file.Close()

	return writeUploadStream(resolvedPath, file, meta)
}

// uploadTempPattern prefixes the staging file an upload writes next to its
// destination. The filesystem APIs hide these names while the file is in
// flight or after a crash leaves one behind.
const uploadTempPattern = ".osb-upload-"

// maxUploadSymlinkDepth bounds the final-component symlink walk; it mirrors the
// kernel's ELOOP threshold closely enough to reject a link cycle.
const maxUploadSymlinkDepth = 40

// uploadSetModifiedTime stamps a file's modification time. The staged upload
// path replaces it in tests to observe the stamp ordering or inject failures.
var uploadSetModifiedTime = func(file *os.File, mtime time.Time) error {
	return filetime.SetModifiedTime(file, mtime, func(atime, mtime time.Time) error {
		return os.Chtimes(file.Name(), atime, mtime)
	})
}

// writeUploadStream replaces target with the bytes read from r. When
// modified_at is set, the timestamp is applied to the staging inode before the
// rename publishes it, so a concurrent upload that replaces target afterwards
// keeps its own timestamp instead of inheriting this upload's.
//
// The bytes are staged in this directory and renamed into place only once they
// are fully written and synced, so a write that fails partway - ENOSPC, an I/O
// error, the daemon being killed mid-copy - leaves the file it was replacing
// intact. An in-place O_TRUNC write destroyed it, and a sandbox usually holds
// the only copy of the file an upload overwrites.
func writeUploadStream(target string, r io.Reader, meta *model.FileMetadata) *uploadError {
	resolvedTarget, uerr := resolveUploadTargetPath(target)
	if uerr != nil {
		return uerr
	}

	existing, statErr := os.Stat(resolvedTarget)
	switch {
	case statErr == nil && !existing.Mode().IsRegular():
		// A directory, a device or a FIFO cannot be staged and renamed over
		// without replacing the node with a regular file, so refuse them. The
		// metadata path is what is wrong, so this is the caller's error.
		return uploadNonRegularDestinationError(resolvedTarget)
	case statErr == nil:
		// A rename only needs a writable directory, so probe the file itself to
		// keep rejecting a read-only destination the way an in-place write did.
		// The non-blocking open and descriptor check reject a FIFO swapped in
		// after the stat instead of blocking in open.
		probe, probeInfo, err := openRegularFileNonBlocking(resolvedTarget, os.O_WRONLY, 0)
		if err != nil {
			if errors.Is(err, errNotRegularFile) {
				return uploadNonRegularDestinationError(resolvedTarget)
			}
			return newUploadError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error opening destination file %s. %v", resolvedTarget, err),
			)
		}
		_ = probe.Close()
		existing = probeInfo
	case !errors.Is(statErr, fs.ErrNotExist):
		return newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error opening destination file %s. %v", resolvedTarget, statErr),
		)
	}

	stagingPerm := os.FileMode(os.ModePerm)
	if statErr == nil {
		// The destination mode is applied before the rename. Keep the content
		// private while it is being copied instead of exposing it through the
		// staging file's default mode.
		stagingPerm = 0o600
	}
	tmp, err := createUploadTemp(filepath.Dir(resolvedTarget), stagingPerm)
	if err != nil {
		// A directory that is only traversable (0555, or a 0666 file in it) was
		// writable in place before staging existed. Keep that upload working
		// through the legacy path; its tradeoff is documented on the route.
		if statErr == nil && errors.Is(err, fs.ErrPermission) {
			return writeUploadInPlace(resolvedTarget, r, meta)
		}
		return newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error creating the upload staging file for %s. %v", resolvedTarget, err),
		)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if committed {
			return
		}
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()

	if _, err := io.Copy(tmp, r); err != nil {
		return uploadWriteError(resolvedTarget, err)
	}

	if statErr == nil {
		// Apply metadata after the content: writing and chown both clear
		// setuid/setgid, so doing this before io.Copy silently dropped them.
		if err := copyFileOwnership(tmp, existing); err != nil {
			log.Warn("upload: preserve owner/group of %s: %v", resolvedTarget, err)
		}
		if err := tmp.Chmod(uploadDestinationMode(existing.Mode())); err != nil {
			return uploadWriteError(resolvedTarget, err)
		}
	}

	if uerr := restoreUploadMetadata(tmp, resolvedTarget, meta); uerr != nil {
		return uerr
	}

	if err := tmp.Sync(); err != nil {
		return uploadWriteError(resolvedTarget, err)
	}
	if err := tmp.Close(); err != nil {
		return uploadWriteError(resolvedTarget, err)
	}
	if err := os.Rename(tmpName, resolvedTarget); err != nil {
		return uploadWriteError(resolvedTarget, err)
	}
	committed = true

	// fsync parent directory so the new dirent is durable and visible on
	// weakly-coherent filesystems (virtio-fs, 9pfs, etc.). Best-effort:
	// some filesystems return ENOTSUP for directory fsync.
	targetDir := filepath.Dir(resolvedTarget)
	if d, err := os.Open(targetDir); err == nil {
		if err := d.Sync(); err != nil {
			log.Warn("upload: sync parent dir %s: %v", targetDir, err)
		}
		_ = d.Close()
	}
	return nil
}

// uploadDestinationMode includes the special permission bits that a write
// or replacement can otherwise clear.
func uploadDestinationMode(mode os.FileMode) os.FileMode {
	return mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

func copyUploadInPlace(file *os.File, r io.Reader, meta *model.FileMetadata) error {
	// Truncation and writes can clear set-ID bits. Read the mode from the
	// same open file before truncating so a path replacement cannot supply it.
	before, err := file.Stat()
	if err != nil {
		return err
	}
	if err := file.Truncate(0); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(file, r); err != nil {
		return err
	}
	if (meta == nil || meta.Mode == 0) && before.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return file.Chmod(uploadDestinationMode(before.Mode()))
	}
	return nil
}

// writeUploadInPlace is the legacy path for a destination whose directory is
// not writable but whose file is. Unlike the staged path it truncates first, so
// a copy that fails partway loses the previous content.
func writeUploadInPlace(target string, r io.Reader, meta *model.FileMetadata) *uploadError {
	file, _, err := openRegularFileNonBlocking(target, os.O_WRONLY, 0)
	if err != nil {
		if errors.Is(err, errNotRegularFile) {
			return uploadNonRegularDestinationError(target)
		}
		return newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error opening destination file %s. %v", target, err),
		)
	}
	defer file.Close()
	if err := copyUploadInPlace(file, r, meta); err != nil {
		return uploadWriteError(target, err)
	}
	if uerr := restoreUploadMetadata(file, target, meta); uerr != nil {
		return uerr
	}
	if err := file.Sync(); err != nil {
		return uploadWriteError(target, err)
	}
	return nil
}

func uploadNonRegularDestinationError(path string) *uploadError {
	return newUploadError(
		http.StatusBadRequest,
		model.ErrorCodeInvalidFileMetadata,
		fmt.Sprintf("error opening destination file %s. not a regular file", path),
	)
}

func uploadWriteError(path string, err error) *uploadError {
	return newUploadError(
		http.StatusInternalServerError,
		model.ErrorCodeRuntimeError,
		fmt.Sprintf("error writing file %s. %v", path, err),
	)
}

// Restores use the open descriptor for every metadata change. A path lookup
// after publishing could apply this upload's permissions to a later upload.
func restoreUploadMetadata(file *os.File, target string, meta *model.FileMetadata) *uploadError {
	if meta == nil || meta.ModifiedAt == nil {
		return nil
	}
	ownership, err := resolveFileOwnership(meta.Owner, meta.Group)
	if err != nil {
		return uploadWriteError(target, err)
	}
	if err := ownership.applyToFile(file); err != nil {
		return uploadWriteError(target, err)
	}
	if meta.Mode != 0 {
		mode, err := strconv.ParseUint(strconv.Itoa(meta.Mode), 8, 32)
		if err != nil {
			return uploadWriteError(target, err)
		}
		if err := file.Chmod(os.FileMode(mode)); err != nil {
			return uploadWriteError(target, err)
		}
	}
	if err := uploadSetModifiedTime(file, *meta.ModifiedAt); err != nil {
		return newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error setting modification time for file %s. %v", target, err),
		)
	}
	return nil
}

// isUploadStagingName reports whether name is one of execd's upload staging
// files. The listing and search paths skip these so an in-flight upload, or a
// stage left by a killed daemon, is not returned as a user file.
func isUploadStagingName(name string) bool {
	suffix, ok := strings.CutPrefix(name, uploadTempPattern)
	if !ok || len(suffix) != 16 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

// isAnyStagingName reports whether name is either kind of staging file. The
// ordinary routes take arbitrary host paths, so they can reach an
// isolated-session workspace or a bind source; filtering only their own prefix
// would expose that path's in-flight uploads.
func isAnyStagingName(name string) bool {
	return isUploadStagingName(name) || isolation.IsStagingName(name)
}

// rejectStagingPath refuses a path whose cleaned final component is a staging
// file, so a name-addressed ordinary route cannot read, stat, rename, remove
// or create another route's in-flight upload.
func rejectStagingPath(path string) error {
	if isAnyStagingName(filepath.Base(filepath.Clean(path))) {
		return &os.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	return nil
}

// createUploadTemp creates the staging file with perm. A new destination keeps
// the mode a plain create in this directory has today (os.ModePerm masked by
// the umask); replacing an existing file starts at 0600 until its mode is
// restored before the rename.
func createUploadTemp(dir string, perm os.FileMode) (*os.File, error) {
	var suffix [8]byte
	for range 10 {
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, uploadTempPattern+hex.EncodeToString(suffix[:]))
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, errors.New("could not allocate a unique staging file name")
}

// resolveUploadTargetPath follows a symlink in the final path component, so the
// rename replaces the file an in-place write would have written through the
// link instead of replacing the link itself.
func resolveUploadTargetPath(path string) (string, *uploadError) {
	resolved := path
	for range maxUploadSymlinkDepth {
		info, err := os.Lstat(resolved)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// A new file, or the target of a dangling link.
				return resolved, nil
			}
			return "", newUploadError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error resolving destination file %s. %v", path, err),
			)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return resolved, nil
		}
		link, err := os.Readlink(resolved)
		if err != nil {
			return "", newUploadError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error resolving destination symlink %s. %v", resolved, err),
			)
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(resolved), link)
		}
		resolved = link
	}
	return "", newUploadError(
		http.StatusInternalServerError,
		model.ErrorCodeRuntimeError,
		fmt.Sprintf("error resolving destination file %s. too many levels of symbolic links", path),
	)
}

// applyUploadPermission applies the metadata permission with one retry to
// absorb metadata-propagation delay on weakly-coherent filesystems
// (virtio-fs, 9pfs). ChmodFile always invokes chown under the hood, so a
// freshly-created dirent that has not yet propagated will surface as ENOENT
// here even though the file is fully written and synced.
func applyUploadPermission(resolvedPath string, permission model.Permission) *uploadError {
	chmodErr := ChmodFile(resolvedPath, permission)
	if chmodErr != nil {
		time.Sleep(20 * time.Millisecond)
		chmodErr = ChmodFile(resolvedPath, permission)
	}
	if chmodErr != nil {
		return newUploadError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error chmoding file %s. %v", resolvedPath, chmodErr),
		)
	}
	return nil
}
