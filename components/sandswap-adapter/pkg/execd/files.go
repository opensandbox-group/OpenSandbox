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

package execd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/sandswap"
)

// workspaceRoot is the only directory the Sandswap file API reaches: its
// paths are relative to the sandbox workspace, everything else needs a command.
const workspaceRoot = "/workspace"

// readChunk is below the gateway's single-op cap (16 MiB - 64 KiB).
const readChunk = 16<<20 - 128<<10

// rawWriteChunk keeps its base64 form under the same cap.
const rawWriteChunk = 10 << 20

func workspaceRel(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("path must not be empty")
	}
	if !strings.HasPrefix(p, "/") {
		p = workspaceRoot + "/" + p
	}
	clean := path.Clean(p)
	if clean == workspaceRoot {
		// The gateway accepts the workspace root as "/"; only stat/list use it.
		return "/", nil
	}
	if !strings.HasPrefix(clean, workspaceRoot+"/") {
		return "", fmt.Errorf("%s is outside %s; on sandswap only the workspace is reachable through the file API, use a command instead", p, workspaceRoot)
	}
	return strings.TrimPrefix(clean, workspaceRoot+"/"), nil
}

// octalIntToBits converts execd's octal-looking mode (755) to permission bits.
func octalIntToBits(mode int) (uint32, error) {
	if mode == 0 {
		return 0, nil
	}
	value, err := strconv.ParseUint(strconv.Itoa(mode), 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid mode %d", mode)
	}
	return uint32(value), nil
}

// bitsToOctalInt converts permission bits to execd's octal-looking mode.
func bitsToOctalInt(bits uint32) int {
	value, err := strconv.ParseInt(strconv.FormatUint(uint64(bits&0o7777), 8), 10, 32)
	if err != nil {
		return 0
	}
	return int(value)
}

func fileTime(raw string) string {
	if raw == "" {
		return time.Unix(0, 0).UTC().Format(time.RFC3339)
	}
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		sec, frac := ms/1000, ms%1000
		if sec > 1e12 { // already microseconds or a full timestamp; best effort
			return time.Unix(0, ms*1000).UTC().Format(time.RFC3339)
		}
		return time.Unix(sec, frac*1e6).UTC().Format(time.RFC3339)
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed.UTC().Format(time.RFC3339)
	}
	return raw
}

func fileTypeName(kind string) string {
	switch strings.ToLower(kind) {
	case "file":
		return "file"
	case "dir", "directory":
		return "directory"
	case "symlink", "link":
		return "symlink"
	case "":
		return "file"
	default:
		return "other"
	}
}

// stat returns the entry and the timing breakdown of the gateway call.
func (h *Handlers) stat(ctx context.Context, sandfsID, rel, absPath string) (FileInfo, string, *sandswap.APIError) {
	if rel == "/" {
		now := time.Now().UTC().Format(time.RFC3339)
		return FileInfo{Path: workspaceRoot, Type: "directory", Size: 0, ModifiedAt: now, CreatedAt: now,
			Owner: "root", Group: "root", Mode: 755}, "", nil
	}
	resp, err := h.deps.Client.File(ctx, sandswap.FileRequest{SandfsID: sandfsID, Action: "stat", Path: rel})
	if err != nil {
		return FileInfo{}, "", err
	}
	if problem := resp.StatError(); problem != nil {
		return FileInfo{}, "", &sandswap.APIError{Status: http.StatusBadGateway, Message: problem.Error()}
	}
	entry := resp.Entry
	return FileInfo{
		Path:       absPath,
		Type:       fileTypeName(entry.FileType),
		Size:       entry.Size,
		ModifiedAt: fileTime(entry.ModifiedTime),
		CreatedAt:  fileTime(entry.ModifiedTime),
		Owner:      "root",
		Group:      "root",
		Mode:       bitsToOctalInt(entry.Mode),
	}, resp.TimingString("stat"), nil
}

func writeFileError(w http.ResponseWriter, err *sandswap.APIError) {
	switch {
	case err.IsNotFound() || isFileMissing(err):
		writeError(w, http.StatusNotFound, CodeFileNotFound, err.Error())
	case err.Status == http.StatusServiceUnavailable:
		writeError(w, http.StatusServiceUnavailable, CodeServiceUnavail, err.Error())
	case err.Status == http.StatusConflict:
		// Lifecycle gates such as SANDFS_NOT_ACTIVE are retryable once the
		// operator's template swap completes; keep the gateway's status.
		writeError(w, http.StatusConflict, CodeRuntimeError, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, CodeInternal, err.Error())
	}
}

// queryPaths returns the repeated path query parameter, or a 400.
func queryPaths(w http.ResponseWriter, r *http.Request) []string {
	paths := r.URL.Query()["path"]
	if len(paths) == 0 {
		writeError(w, http.StatusBadRequest, CodeMissingQuery, "missing path query parameter")
		return nil
	}
	return paths
}

// FilesInfo is GET /files/info?path=...
func (h *Handlers) FilesInfo(w http.ResponseWriter, r *http.Request, sandfsID string) {
	paths := queryPaths(w, r)
	if paths == nil {
		return
	}
	out := make(map[string]FileInfo, len(paths))
	for _, p := range paths {
		rel, err := workspaceRel(p)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		info, timing, apiErr := h.stat(r.Context(), sandfsID, rel, path.Clean(joinWorkspace(p)))
		if apiErr != nil {
			writeFileError(w, apiErr)
			return
		}
		out[info.Path] = info
		writeFileTiming(w, timing)
	}
	writeJSON(w, http.StatusOK, out)
}

// writeFileTiming sets the breakdown of a handler's gateway file op, when
// the handler made one.
func writeFileTiming(w http.ResponseWriter, timing string) {
	if timing != "" {
		w.Header().Set(TimingHeader, timing)
	}
}

func joinWorkspace(p string) string {
	if !strings.HasPrefix(p, "/") {
		return workspaceRoot + "/" + p
	}
	return p
}

// RemoveFiles is DELETE /files?path=...
func (h *Handlers) RemoveFiles(w http.ResponseWriter, r *http.Request, sandfsID string) {
	paths := queryPaths(w, r)
	if paths == nil {
		return
	}
	for _, p := range paths {
		rel, err := workspaceRel(p)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		if _, apiErr := h.deps.Client.File(r.Context(), sandswap.FileRequest{SandfsID: sandfsID, Action: "remove", Path: rel}); apiErr != nil && !isFileMissing(apiErr) && !apiErr.IsNotFound() {
			writeFileError(w, apiErr)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// RenameFiles is POST /files/mv.
func (h *Handlers) RenameFiles(w http.ResponseWriter, r *http.Request, sandfsID string) {
	var items []RenameItem
	if err := json.NewDecoder(r.Body).Decode(&items); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "error parsing request, MAYBE invalid body format. "+err.Error())
		return
	}
	type pair struct{ src, dst string }
	pairs := make([]pair, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item.Src) == "" || strings.TrimSpace(item.Dest) == "" {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, "rename items need non-empty src and dest")
			return
		}
		src, err := workspaceRel(item.Src)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		dst, err := workspaceRel(item.Dest)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		pairs = append(pairs, pair{src, dst})
	}
	for _, p := range pairs {
		if _, apiErr := h.deps.Client.File(r.Context(), sandswap.FileRequest{SandfsID: sandfsID, Action: "rename", Path: p.src, NewPath: p.dst}); apiErr != nil {
			writeFileError(w, apiErr)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// ChmodFiles is POST /files/permissions: only the mode is honored; every
// sandswap file is owned by root.
func (h *Handlers) ChmodFiles(w http.ResponseWriter, r *http.Request, sandboxID, sandfsID string) {
	var body map[string]Permission
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "error parsing request, MAYBE invalid body format. "+err.Error())
		return
	}
	var sb strings.Builder
	for _, p := range sortedKeysInt(body) {
		perm := body[p]
		if (perm.Owner != "" && perm.Owner != "root") || (perm.Group != "" && perm.Group != "root") {
			writeError(w, http.StatusNotImplemented, CodeNotSupported, "changing owner/group is not supported on sandswap")
			return
		}
		bits, err := octalIntToBits(perm.Mode)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		fmt.Fprintf(&sb, "chmod %o %s\n", bits, shellQuote(joinWorkspace(p)))
	}
	if err := h.runShell(r.Context(), sandboxID, sandfsID, sb.String()); err != nil {
		writeError(w, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// runShell runs a shell snippet synchronously and returns its error output.
func (h *Handlers) runShell(ctx context.Context, sandboxID, sandfsID, script string) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	resp, apiErr := h.deps.Client.Execute(ctx, sandswap.ExecuteRequest{
		SandfsID: sandfsID, Code: script, Language: "shell", Timeout: 60,
	})
	if apiErr != nil {
		return apiErr
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("chmod failed with exit code %d: %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	return nil
}

// UploadFile is POST /files/upload: metadata part followed by a file part,
// repeated.
func (h *Handlers) UploadFile(w http.ResponseWriter, r *http.Request, sandfsID string) {
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "error parsing request, MAYBE invalid body format. "+err.Error())
		return
	}
	var pending *FileMetadata
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		switch part.FormName() {
		case "metadata":
			var meta FileMetadata
			if err := json.NewDecoder(io.LimitReader(part, 1<<20)).Decode(&meta); err != nil {
				writeError(w, http.StatusBadRequest, CodeInvalidFileMeta, "invalid metadata part: "+err.Error())
				return
			}
			pending = &meta
		case "file":
			if pending == nil {
				writeError(w, http.StatusBadRequest, CodeInvalidRequest, "file part without a preceding metadata part")
				return
			}
			data, err := io.ReadAll(io.LimitReader(part, h.deps.MaxUploadBytes+1))
			if err != nil {
				writeError(w, http.StatusBadRequest, CodeInvalidFile, "reading file part: "+err.Error())
				return
			}
			if int64(len(data)) > h.deps.MaxUploadBytes {
				writeError(w, http.StatusRequestEntityTooLarge, CodeInvalidFile, "upload exceeds the adapter limit")
				return
			}
			if apiErr := h.upload(sandfsID, *pending, data); apiErr != nil {
				writeFileError(w, apiErr)
				return
			}
			pending = nil
		default:
			_ = part.Close()
		}
		_ = part.Close()
	}
	if pending != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "metadata part without a file part")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handlers) upload(sandfsID string, meta FileMetadata, data []byte) *sandswap.APIError {
	rel, err := workspaceRel(meta.Path)
	if err != nil {
		return &sandswap.APIError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	bits, err := octalIntToBits(meta.Mode)
	if err != nil {
		return &sandswap.APIError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	for offset := 0; ; {
		end := offset + rawWriteChunk
		if end > len(data) {
			end = len(data)
		}
		if apiErr := h.deps.Client.WriteFile(context.Background(), sandfsID, rel, data[offset:end], bits, offset > 0); apiErr != nil {
			return apiErr
		}
		if end >= len(data) {
			return nil
		}
		offset = end
	}
}

// DownloadFile is GET /files/download?path= with optional Range or line mode.
func (h *Handlers) DownloadFile(w http.ResponseWriter, r *http.Request, sandfsID string) {
	p := r.URL.Query().Get("path")
	rel, err := workspaceRel(p)
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
		return
	}
	info, timing, apiErr := h.stat(r.Context(), sandfsID, rel, joinWorkspace(p))
	if apiErr != nil {
		writeFileError(w, apiErr)
		return
	}
	writeFileTiming(w, timing)
	query := r.URL.Query()
	if query.Get("offset") != "" || query.Get("limit") != "" {
		data, apiErr := h.readAll(r.Context(), sandfsID, rel, int(info.Size))
		if apiErr != nil {
			writeFileError(w, apiErr)
			return
		}
		lines := strings.SplitAfter(string(data), "\n")
		start := 0
		if raw := query.Get("offset"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, CodeInvalidRequest, "offset must be a positive line number")
				return
			}
			start = n - 1
		}
		if start > len(lines) {
			start = len(lines)
		}
		end := len(lines)
		if raw := query.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, CodeInvalidRequest, "limit must be a positive line count")
				return
			}
			if start+n < end {
				end = start + n
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Join(lines[start:end], "")))
		return
	}
	if raw := r.Header.Get("Range"); raw != "" {
		start, length, ok := parseRange(raw, info.Size)
		if !ok {
			writeError(w, http.StatusRequestedRangeNotSatisfiable, CodeInvalidRequest, "unsatisfiable range")
			return
		}
		chunk, apiErr := h.deps.Client.ReadFile(r.Context(), sandfsID, rel, start, length)
		if apiErr != nil {
			writeFileError(w, apiErr)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+int64(len(chunk))-1, info.Size))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(joinWorkspace(p))}))
	w.WriteHeader(http.StatusOK)
	for offset := int64(0); offset < info.Size; {
		chunk, apiErr := h.deps.Client.ReadFile(r.Context(), sandfsID, rel, offset, readChunk)
		if apiErr != nil {
			// Headers are committed; the short body is the only signal left.
			return
		}
		if len(chunk) == 0 {
			return
		}
		if _, err := w.Write(chunk); err != nil {
			return
		}
		offset += int64(len(chunk))
	}
}

func (h *Handlers) readAll(ctx context.Context, sandfsID, rel string, size int) ([]byte, *sandswap.APIError) {
	out := make([]byte, 0, size)
	for offset := int64(0); ; {
		chunk, apiErr := h.deps.Client.ReadFile(ctx, sandfsID, rel, offset, readChunk)
		if apiErr != nil {
			return nil, apiErr
		}
		if len(chunk) == 0 {
			return out, nil
		}
		out = append(out, chunk...)
		offset += int64(len(chunk))
	}
}

func parseRange(raw string, size int64) (start, length int64, ok bool) {
	raw = strings.TrimPrefix(raw, "bytes=")
	parts := strings.SplitN(raw, "-", 2)
	if len(parts) != 2 || size <= 0 {
		return 0, 0, false
	}
	if parts[0] == "" {
		suffix, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix > size {
			suffix = size
		}
		return size - suffix, suffix, true
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start {
			return 0, 0, false
		}
		if end > size-1 {
			end = size - 1
		}
	}
	return start, end - start + 1, true
}

// ListDirectory is GET /directories/list?path=&depth=.
func (h *Handlers) ListDirectory(w http.ResponseWriter, r *http.Request, sandfsID string) {
	p := r.URL.Query().Get("path")
	rel, err := workspaceRel(p)
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
		return
	}
	depth := 1
	if raw := r.URL.Query().Get("depth"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, "depth must be a non-negative integer")
			return
		}
		depth = n
	}
	if depth == 0 {
		writeJSON(w, http.StatusOK, []FileInfo{})
		return
	}
	listPath := rel
	if listPath == "/" {
		listPath = "."
	}
	resp, apiErr := h.deps.Client.File(r.Context(), sandswap.FileRequest{SandfsID: sandfsID, Action: "list_dir", Path: listPath,
		Depth: uint32(depth - 1)})
	if apiErr != nil {
		writeFileError(w, apiErr)
		return
	}
	writeFileTiming(w, resp.TimingString("list_dir"))
	entries, err := resp.FileEntries()
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	out := make([]FileInfo, 0, len(entries))
	for _, entry := range entries {
		// Sandswap reports entry paths relative to the workspace root.
		relPath := strings.TrimPrefix(entry.Path, "./")
		out = append(out, FileInfo{
			Path:       workspaceRoot + "/" + relPath,
			Type:       fileTypeName(entry.FileType),
			Size:       entry.Size,
			ModifiedAt: fileTime(entry.ModifiedTime),
			CreatedAt:  fileTime(entry.ModifiedTime),
			Owner:      "root",
			Group:      "root",
			Mode:       bitsToOctalInt(entry.Mode),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// MakeDirs is POST /directories.
func (h *Handlers) MakeDirs(w http.ResponseWriter, r *http.Request, sandfsID string) {
	var body map[string]Permission
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "error parsing request, MAYBE invalid body format. "+err.Error())
		return
	}
	for _, p := range sortedKeysInt(body) {
		rel, err := workspaceRel(p)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		bits, err := octalIntToBits(body[p].Mode)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		if _, apiErr := h.deps.Client.File(r.Context(), sandswap.FileRequest{SandfsID: sandfsID, Action: "mkdir", Path: rel, Mode: bits}); apiErr != nil {
			writeFileError(w, apiErr)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// RemoveDirs is DELETE /directories?path=....
func (h *Handlers) RemoveDirs(w http.ResponseWriter, r *http.Request, sandfsID string) {
	paths := queryPaths(w, r)
	if paths == nil {
		return
	}
	for _, p := range paths {
		rel, err := workspaceRel(p)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
			return
		}
		if _, apiErr := h.deps.Client.File(r.Context(), sandswap.FileRequest{SandfsID: sandfsID, Action: "remove", Path: rel, Recursive: true}); apiErr != nil && !isFileMissing(apiErr) && !apiErr.IsNotFound() {
			writeFileError(w, apiErr)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func sortedKeysInt[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	// Deterministic order keeps batch errors reproducible.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}
