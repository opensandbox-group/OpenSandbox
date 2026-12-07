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

//go:build !windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/sessionresource"
)

type resolvedPersistedOverlay struct {
	index    int
	path     string
	upperDir string
	workDir  string
}

// PrepareIsolatedSessionDiff validates the session and target persisted overlay,
// pre-scans upper while holding exclusive guards against all session upper
// writers (Run, RunBackground, files mutations, and Commit), enforces
// DiffMaxBytes before HTTP headers are sent, and returns a streaming writer
// plus an idempotent release callback that holds those writer guards until the
// archive stream finishes.
func (r *IsolatedRunner) PrepareIsolatedSessionDiff(
	id string,
	targetPath string,
) (func(context.Context, io.Writer) error, func(), error) {
	s := r.lookup(id)
	if s == nil {
		return nil, nil, ErrContextNotFound
	}
	if !r.Capabilities().DiffSupported {
		return nil, nil, ErrDiffUnsupported
	}

	// Strict lock order: s.runMu -> s.artifactMu -> s.mu -> s.operationMu.
	// Holding both runMu and artifactMu exclusively through release() prevents
	// foreground runs, new detached background runs, files-API writes, and
	// commits from mutating upper between pre-scan and WriteTarGz completion.
	s.runMu.Lock()
	s.artifactMu.Lock()
	released := false
	releaseOnce := sync.Once{}
	var opAdmitted bool
	release := func() {
		releaseOnce.Do(func() {
			if opAdmitted {
				// Release the operation lease BEFORE acquiring s.mu so a concurrent
				// DeleteIsolatedSession (which holds s.mu while waiting in
				// waitForOperations) never stalls on this Diff release.
				s.endOperation()
				if !s.stopping.Load() {
					s.mu.Lock()
					s.lastRunAt = time.Now()
					s.mu.Unlock()
				}
			}
			s.artifactMu.Unlock()
			s.runMu.Unlock()
		})
	}
	defer func() {
		if !released {
			release()
		}
	}()

	s.mu.Lock()
	dead := s.dead()
	var overlays []sessionOverlay
	var procRoots sessionProcessRoots
	if !dead {
		overlays = append([]sessionOverlay(nil), s.overlays...)
		procRoots = s.snapshotProcessRootsLocked()
		s.lastRunAt = time.Now()
	}
	s.mu.Unlock()

	if dead {
		return nil, nil, ErrSessionNotActive
	}
	if err := s.beginOperation(); err != nil {
		return nil, nil, err
	}
	opAdmitted = true

	if s.activeBackgroundRuns.Load() > 0 {
		return nil, nil, ErrSessionBusy
	}
	if err := s.ensureNoSurvivingWorkloadProcesses(procRoots); err != nil {
		return nil, nil, err
	}

	target, err := selectDiffOverlay(overlays, targetPath)
	if err != nil {
		return nil, nil, err
	}

	filter := r.buildArtifactFilter(s, target)
	plan, err := isolation.PrepareUpperDiff(target.upperDir, r.diffMaxBytes, filter)
	if err != nil {
		return nil, nil, err
	}

	released = true
	streamFn := func(ctx context.Context, w io.Writer) error {
		return plan.WriteTarGz(ctx, w)
	}
	return streamFn, release, nil
}

// DiffUpper streams the single persisted overlay's .tar.gz diff to w.
func (r *IsolatedRunner) DiffUpper(id string, w io.Writer) error {
	streamFn, release, err := r.PrepareIsolatedSessionDiff(id, "")
	if err != nil {
		return err
	}
	defer release()
	return streamFn(context.Background(), w)
}

// CommitIsolatedSession merges persisted overlay upper directories into their
// lower mounts in shallow-to-deep mount order. Each regular file and symlink is
// staged and renamed atomically; if a mid-merge filesystem error interrupts the
// commit, earlier entries remain applied in lower while all upper directories
// stay intact (upper_reset never runs on error) so callers can retry idempotently.
// When ResetUpperAfter is true, any live bwrap generation is cleanly stopped
// before merging, committed upper/work directories are cleared only after all
// selected overlays finish merging, and a fresh bwrap generation is started
// over the newly committed lower mounts.
func (r *IsolatedRunner) CommitIsolatedSession(
	id string,
	opts IsolatedCommitOptions,
) (*IsolatedCommitResult, error) {
	s := r.lookup(id)
	if s == nil {
		return nil, ErrContextNotFound
	}
	if !r.Capabilities().CommitSupported {
		return nil, ErrCommitUnsupported
	}

	s.runMu.Lock()
	defer s.runMu.Unlock()

	s.artifactMu.Lock()
	defer s.artifactMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if current := r.lookup(id); current != s {
		return nil, ErrContextNotFound
	}
	if s.dead() {
		return nil, ErrSessionNotActive
	}
	if s.activeBackgroundRuns.Load() > 0 {
		return nil, ErrSessionBusy
	}
	if err := s.ensureNoSurvivingWorkloadProcesses(s.snapshotProcessRootsLocked()); err != nil {
		return nil, err
	}
	if err := s.waitForOperations(isolatedSessionStopTimeout); err != nil {
		return nil, err
	}

	targets, err := selectCommitOverlays(s.overlays, opts.Paths)
	if err != nil {
		return nil, err
	}

	filters := make([]isolation.ArtifactFilter, len(targets))
	for i, target := range targets {
		if err := r.rejectProtectedTargetMount(target.path); err != nil {
			return nil, err
		}
		filters[i] = r.buildArtifactFilter(s, target)
		submountRels := collectNestedOverlayRels(target.path, s.overlays)
		if err := isolation.ValidateCommitSource(target.upperDir, filters[i], submountRels...); err != nil {
			return nil, fmt.Errorf("validate overlay upper %s: %w", target.path, err)
		}
		ancRoot := shallowestSessionAncestorPath(target.path, s.overlays)
		checkFD, openErr := isolation.OpenDescendantDirNoFollow(ancRoot, target.path)
		if openErr != nil {
			return nil, fmt.Errorf("validate lower mount %s: %w", target.path, openErr)
		}
		_ = closeRawFD(checkFD)
	}

	if opts.ResetUpperAfter {
		if s.exitWatcherSuppressed != nil {
			s.exitWatcherSuppressed.Store(true)
		}
		if stopErr := s.stop(); stopErr != nil {
			return nil, fmt.Errorf("stop session before upper reset: %w", stopErr)
		}
	}

	committedPaths := make([]string, 0, len(targets))
	totalWritten := 0
	totalDeleted := 0
	for i, target := range targets {
		ancRoot := shallowestSessionAncestorPath(target.path, s.overlays)
		lowerFD, openErr := isolation.OpenDescendantDirNoFollow(ancRoot, target.path)
		if openErr != nil {
			if opts.ResetUpperAfter {
				r.restartSessionAfterFailedResetCommit(id, s, openErr)
			}
			return nil, fmt.Errorf("open lower overlay %s: %w", target.path, openErr)
		}
		stats, commitErr := isolation.CommitUpperToFD(target.upperDir, lowerFD, filters[i])
		_ = closeRawFD(lowerFD)
		totalWritten += stats.FilesWritten
		totalDeleted += stats.EntriesDeleted
		if commitErr != nil {
			if opts.ResetUpperAfter {
				r.restartSessionAfterFailedResetCommit(id, s, commitErr)
			}
			return nil, fmt.Errorf("commit overlay %s: %w", target.path, commitErr)
		}
		committedPaths = append(committedPaths, target.path)
	}

	upperReset := false
	if opts.ResetUpperAfter {
		var clearErr error
		for _, target := range targets {
			if err := isolation.ClearDirContents(target.upperDir); err != nil {
				clearErr = errors.Join(clearErr, fmt.Errorf("clear upper %s: %w", target.path, err))
			}
		}
		// Clear all persisted workdirs while unmounted so kernel overlayfs
		// remounts against a clean work/work directory.
		for _, ov := range s.overlays {
			if ov.mode == isolation.WorkspaceOverlay && ov.persist && ov.workDir != "" {
				if err := isolation.ClearDirContents(ov.workDir); err != nil {
					clearErr = errors.Join(clearErr, fmt.Errorf("clear workdir %s: %w", ov.path, err))
				}
			}
		}
		if clearErr != nil {
			return nil, clearErr
		}
		upperReset = true

		suppressed := s.prepareForRestartAfterReset()
		if startErr := s.start(); startErr != nil {
			return nil, fmt.Errorf("restart isolated session after upper reset: %w", startErr)
		}
		doneCh := s.doneCh
		go r.cleanupExitedSession(id, s, doneCh, suppressed)
	}

	s.lastRunAt = time.Now()
	return &IsolatedCommitResult{
		CommittedPaths: committedPaths,
		FilesWritten:   totalWritten,
		EntriesDeleted: totalDeleted,
		UpperReset:     upperReset,
	}, nil
}

// CommitUpper commits all persisted overlays of session id without resetting upper.
func (r *IsolatedRunner) CommitUpper(id string) error {
	_, err := r.CommitIsolatedSession(id, IsolatedCommitOptions{})
	return err
}

// restartSessionAfterFailedResetCommit restarts bwrap with upper/work untouched
// when a commit with ResetUpperAfter=true fails before clearing upper, keeping
// the session active so the caller can remediate the error and retry commit.
func (r *IsolatedRunner) restartSessionAfterFailedResetCommit(id string, s *isolatedSession, cause error) {
	suppressed := s.prepareForRestartAfterReset()
	if startErr := s.start(); startErr != nil {
		log.Error("isolated session: commit %s failed (%v) and session restart failed: %v", id, cause, startErr)
		return
	}
	doneCh := s.doneCh
	go r.cleanupExitedSession(id, s, doneCh, suppressed)
}

func pathVariants(p string) []string {
	if p == "" {
		return nil
	}
	clean := filepath.Clean(p)
	if clean == "." {
		return nil
	}
	if resolved := resolveSymlinks(clean); resolved != "" {
		resClean := filepath.Clean(resolved)
		if resClean != "" && resClean != "." && resClean != clean {
			return []string{clean, resClean}
		}
	}
	return []string{clean}
}

func (r *IsolatedRunner) protectedHostPaths(target resolvedPersistedOverlay) []string {
	raw := []string{
		"/proc",
		"/sys",
		"/dev",
		"/run",
		sessionresource.DefaultNamespaceRoot,
	}
	if r.upperMgr != nil {
		if root := r.upperMgr.RootDir(); root != "" {
			raw = append(raw, filepath.Clean(root))
		}
	}
	if target.upperDir != "" {
		derived := filepath.Clean(filepath.Dir(filepath.Dir(target.upperDir)))
		if derived != "/" && derived != "." {
			raw = append(raw, derived)
		}
	}
	seen := make(map[string]struct{}, len(raw)*2)
	protected := make([]string, 0, len(raw)*2)
	for _, p := range raw {
		for _, v := range pathVariants(p) {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				protected = append(protected, v)
			}
		}
	}
	return protected
}

func (r *IsolatedRunner) rejectProtectedTargetMount(mountPath string) error {
	mountVars := pathVariants(mountPath)
	for _, protClean := range r.protectedHostPaths(resolvedPersistedOverlay{path: filepath.Clean(mountPath)}) {
		for _, mountClean := range mountVars {
			if mountClean == protClean || strings.HasPrefix(mountClean, protClean+"/") {
				return fmt.Errorf("%w: overlay path %q overlaps protected host storage %q", ErrInvalidCommitPaths, mountPath, protClean)
			}
		}
	}
	return nil
}

func (r *IsolatedRunner) buildArtifactFilter(
	s *isolatedSession,
	target resolvedPersistedOverlay,
) isolation.ArtifactFilter {
	filter := isolation.ArtifactFilter{
		ExcludeBackgroundRunDir: target.index == 0,
	}
	if target.index == 0 {
		runIDs := make(map[string]struct{})
		r.bgRuns.Range(func(_, value any) bool {
			run, ok := value.(*IsolatedBackgroundRun)
			if ok && run.SessionID == s.id {
				runIDs[run.ID] = struct{}{}
			}
			return true
		})
		if len(runIDs) > 0 {
			filter.BackgroundRunIDs = runIDs
		}
	}
	mountVars := pathVariants(target.path)
	seenProt := make(map[string]struct{})
	for _, protClean := range r.protectedHostPaths(target) {
		for _, mountClean := range mountVars {
			var rel string
			switch {
			case mountClean == "/":
				rel = strings.TrimPrefix(protClean, "/")
			case strings.HasPrefix(protClean, mountClean+"/"):
				rel = strings.TrimPrefix(protClean, mountClean+"/")
			}
			if rel != "" && rel != "." {
				if _, exists := seenProt[rel]; !exists {
					seenProt[rel] = struct{}{}
					filter.ProtectedRelPrefixes = append(filter.ProtectedRelPrefixes, rel)
				}
			}
		}
	}
	return filter
}

func collectNestedOverlayRels(ancPath string, overlays []sessionOverlay) []string {
	ancClean := filepath.Clean(ancPath)
	var rels []string
	for _, ov := range overlays {
		descClean := filepath.Clean(ov.path)
		if descClean == ancClean {
			continue
		}
		if ancClean == "/" {
			rels = append(rels, strings.TrimPrefix(descClean, "/"))
		} else if strings.HasPrefix(descClean, ancClean+"/") {
			rels = append(rels, strings.TrimPrefix(descClean, ancClean+"/"))
		}
	}
	return rels
}

func shallowestSessionAncestorPath(targetPath string, overlays []sessionOverlay) string {
	best := filepath.Clean(targetPath)
	bestDepth := isolation.OverlayPathDepth(best)
	for _, ov := range overlays {
		cand := filepath.Clean(ov.path)
		if cand == best {
			continue
		}
		isAnc := cand == "/" || strings.HasPrefix(best, cand+"/")
		if isAnc {
			if d := isolation.OverlayPathDepth(cand); d < bestDepth {
				best = cand
				bestDepth = d
			}
		}
	}
	return best
}

func closeRawFD(fd int) error {
	return syscall.Close(fd)
}

func collectPersistedOverlaysShallowFirst(overlays []sessionOverlay) []resolvedPersistedOverlay {
	persisted := make([]resolvedPersistedOverlay, 0, len(overlays))
	for i, ov := range overlays {
		if ov.mode == isolation.WorkspaceOverlay && ov.persist && ov.upperDir != "" {
			persisted = append(persisted, resolvedPersistedOverlay{
				index:    i,
				path:     ov.path,
				upperDir: ov.upperDir,
				workDir:  ov.workDir,
			})
		}
	}
	sort.SliceStable(persisted, func(i, j int) bool {
		return isolation.OverlayPathDepth(persisted[i].path) < isolation.OverlayPathDepth(persisted[j].path)
	})
	return persisted
}

func formatPersistedPaths(persisted []resolvedPersistedOverlay) string {
	paths := make([]string, 0, len(persisted))
	for _, ov := range persisted {
		paths = append(paths, ov.path)
	}
	return strings.Join(paths, ", ")
}

func selectDiffOverlay(overlays []sessionOverlay, targetPath string) (resolvedPersistedOverlay, error) {
	persisted := collectPersistedOverlaysShallowFirst(overlays)
	if len(persisted) == 0 {
		return resolvedPersistedOverlay{}, fmt.Errorf(
			"%w: session has no persisted overlay mounts (requires mode=%q with persist=true)",
			ErrInvalidDiffTarget,
			isolation.WorkspaceOverlay,
		)
	}
	if targetPath == "" {
		if len(persisted) > 1 {
			return resolvedPersistedOverlay{}, fmt.Errorf(
				"%w: session has %d persisted overlays (%s); specify query parameter path",
				ErrInvalidDiffTarget,
				len(persisted),
				formatPersistedPaths(persisted),
			)
		}
		return persisted[0], nil
	}
	if !strings.HasPrefix(targetPath, "/") || filepath.Clean(targetPath) != targetPath {
		return resolvedPersistedOverlay{}, fmt.Errorf(
			"%w: diff path %q must be a clean absolute mount path (available: %s)",
			ErrInvalidDiffTarget,
			targetPath,
			formatPersistedPaths(persisted),
		)
	}
	for _, ov := range persisted {
		if ov.path == targetPath {
			return ov, nil
		}
	}
	return resolvedPersistedOverlay{}, fmt.Errorf(
		"%w: path %q is not a persisted overlay mount (available: %s)",
		ErrInvalidDiffTarget,
		targetPath,
		formatPersistedPaths(persisted),
	)
}

func selectCommitOverlays(overlays []sessionOverlay, requestedPaths []string) ([]resolvedPersistedOverlay, error) {
	persisted := collectPersistedOverlaysShallowFirst(overlays)
	if len(persisted) == 0 {
		return nil, fmt.Errorf(
			"%w: session has no persisted overlay mounts (requires mode=%q with persist=true)",
			ErrInvalidCommitPaths,
			isolation.WorkspaceOverlay,
		)
	}
	if len(requestedPaths) == 0 {
		return persisted, nil
	}

	byPath := make(map[string]resolvedPersistedOverlay, len(persisted))
	for _, ov := range persisted {
		byPath[ov.path] = ov
	}

	seen := make(map[string]struct{}, len(requestedPaths))
	for _, p := range requestedPaths {
		if !strings.HasPrefix(p, "/") || filepath.Clean(p) != p {
			return nil, fmt.Errorf(
				"%w: commit path %q must be a clean absolute mount path (available: %s)",
				ErrInvalidCommitPaths,
				p,
				formatPersistedPaths(persisted),
			)
		}
		if _, dup := seen[p]; dup {
			return nil, fmt.Errorf("%w: duplicate commit path %q", ErrInvalidCommitPaths, p)
		}
		seen[p] = struct{}{}
		if _, ok := byPath[p]; !ok {
			return nil, fmt.Errorf(
				"%w: path %q is not a persisted overlay mount (available: %s)",
				ErrInvalidCommitPaths,
				p,
				formatPersistedPaths(persisted),
			)
		}
	}

	selected := make([]resolvedPersistedOverlay, 0, len(requestedPaths))
	for _, ov := range persisted {
		if _, ok := seen[ov.path]; ok {
			selected = append(selected, ov)
		}
	}
	return selected, nil
}
