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

package isolation

import (
	"errors"
	"path/filepath"
	"strings"
)

// ErrDiffLimitExceeded reports that the uncompressed regular-file bytes in an
// overlay upper directory exceed Config.DiffMaxBytes.
var ErrDiffLimitExceeded = errors.New("isolation: diff uncompressed size exceeds configured limit")

// ArtifactFilter configures internal execd control/staging exclusions when
// scanning an overlay upper directory for diff or commit.
type ArtifactFilter struct {
	// ExcludeBackgroundRunDir excludes .execd/background-runs, preflight
	// .probe-* markers, and root fallback <runID>.{log,code,sh} files on the
	// session's primary overlay. When .execd in upper is non-opaque and holds
	// only excluded internal children, .execd itself is omitted too.
	ExcludeBackgroundRunDir bool
	// BackgroundRunIDs is the set of detached background run IDs belonging to
	// the session, used to filter workspace-root fallback files.
	BackgroundRunIDs map[string]struct{}
	// ProtectedRelPrefixes lists clean relative POSIX paths (without leading
	// "/") that must never be exported or mutated on the lower filesystem —
	// e.g. the host upper_root subtree when an overlay is mounted at "/".
	ProtectedRelPrefixes []string
}

// CommitStats summarizes mutations applied to one or more lower directories.
type CommitStats struct {
	FilesWritten   int
	EntriesDeleted int
}

// CommitFaultHookForTesting, when non-nil in tests, is invoked while staging a
// regular file or symlink (before replacing the lower target) during
// CommitUpper/CommitUpperToFD to exercise mid-merge ENOSPC/I/O recovery and
// idempotent retry behavior.
var CommitFaultHookForTesting func(entryName string) error

// OverlayPathDepth counts segments of a cleaned absolute mount path:
// "/" -> 0, "/workspace" -> 1, "/workspace/sub" -> 2.
func OverlayPathDepth(p string) int {
	cleaned := filepath.Clean(p)
	if cleaned == "/" {
		return 0
	}
	return strings.Count(cleaned, "/")
}

const (
	opaqueWhiteoutMarker = ".wh..wh..opq"
	whiteoutPrefix       = ".wh."
	probeMarkerPrefix    = ".probe-"
	uploadStagingPrefix  = ".execd-upload-"
)

func isInternalStagingOrWhiteout(name string) bool {
	trimmed := strings.TrimPrefix(name, whiteoutPrefix)
	return strings.HasPrefix(name, stagingPrefix) ||
		strings.HasPrefix(trimmed, stagingPrefix) ||
		strings.HasPrefix(name, uploadStagingPrefix) ||
		strings.HasPrefix(trimmed, uploadStagingPrefix)
}

func isExcludedOverlayEntry(dirRel, name string, filter ArtifactFilter) (excluded bool, internalExecdChild bool) {
	if isInternalStagingOrWhiteout(name) {
		return true, dirRel == ".execd"
	}
	trimmed := strings.TrimPrefix(name, whiteoutPrefix)
	if len(filter.ProtectedRelPrefixes) > 0 && trimmed != "" && name != opaqueWhiteoutMarker {
		candRel := trimmed
		if dirRel != "" {
			candRel = dirRel + "/" + trimmed
		}
		for _, prot := range filter.ProtectedRelPrefixes {
			if prot != "" && (candRel == prot || strings.HasPrefix(candRel, prot+"/")) {
				return true, false
			}
		}
	}
	if !filter.ExcludeBackgroundRunDir {
		return false, false
	}
	switch dirRel {
	case "":
		if strings.HasPrefix(name, probeMarkerPrefix) || strings.HasPrefix(trimmed, probeMarkerPrefix) {
			return true, false
		}
		if isSessionFallbackRunArtifact(trimmed, filter.BackgroundRunIDs) {
			return true, false
		}
	case ".execd":
		if trimmed == "background-runs" || strings.HasPrefix(trimmed, probeMarkerPrefix) {
			return true, true
		}
	}
	return false, false
}

func isProtectedAncestorRel(candRel string, filter ArtifactFilter) bool {
	if candRel == "" {
		return len(filter.ProtectedRelPrefixes) > 0
	}
	for _, prot := range filter.ProtectedRelPrefixes {
		if prot != "" && strings.HasPrefix(prot, candRel+"/") {
			return true
		}
	}
	return false
}

func isSessionFallbackRunArtifact(name string, runIDs map[string]struct{}) bool {
	if len(runIDs) == 0 {
		return false
	}
	for _, ext := range [...]string{".log", ".code", ".sh"} {
		if runID, ok := strings.CutSuffix(name, ext); ok && runID != "" {
			if _, exists := runIDs[runID]; exists {
				return true
			}
		}
	}
	return false
}
