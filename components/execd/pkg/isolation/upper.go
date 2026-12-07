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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

const cleanupRegistryName = ".execd-cleanup"

// tmpDirName is the per-session directory backing the namespace /tmp bind.
const tmpDirName = "tmp"

// usageScanInterval bounds how often allocation refreshes the cached usage
// measurement in the background. Recursive scans are expensive on network
// filesystems (virtiofs/FUSE), so they must not run inside the allocation
// critical section or on every create.
const usageScanInterval = 30 * time.Second

// UpperManager manages upper directories for overlay workspaces.
type UpperManager struct {
	root         string
	cleanupRoot  string
	maxBytes     int64
	removeAll    func(string) error
	removeRecord func(string) error
	mu           sync.Mutex
	entries      map[string]*UpperEntry
	// lastUsageScan and usageScanErr track the cached, background-refreshed
	// usage measurement used for quota admission. All fields are guarded by mu.
	lastUsageScan time.Time
	usageScanning bool
	usageScanErr  error
}

// UpperDirPair is one allocated upper + work directory pair for a single
// overlay mount.
type UpperDirPair struct {
	UpperDir string
	WorkDir  string
}

// UpperEntry tracks the directory pairs allocated to one session.
type UpperEntry struct {
	Pairs []UpperDirPair
	InUse bool
	dir   string
	// size is the byte count from the most recent successful usage scan.
	// cleaning marks an entry whose filesystem teardown is in progress
	// outside mu.
	size     int64
	cleaning bool
}

// NewUpperManager creates an upper directory manager. A durable cleanup
// registry under root records every execd-owned session outside the session
// subtree, so cleanup can resume after partial deletion or process restart.
// Unrecorded children are operator data and are never reclaimed.
func NewUpperManager(root string, maxBytes int64) (*UpperManager, error) {
	if root == "" {
		return nil, errors.New("upper: root path is required")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("upper: create root %s: %w", root, err)
	}
	cleanupRoot := filepath.Join(root, cleanupRegistryName)
	if err := ensurePrivateDir(cleanupRoot); err != nil {
		return nil, fmt.Errorf("upper: initialize cleanup registry %s: %w", cleanupRoot, err)
	}
	m := &UpperManager{
		root:          root,
		cleanupRoot:   cleanupRoot,
		maxBytes:      maxBytes,
		removeAll:     os.RemoveAll,
		removeRecord:  os.Remove,
		entries:       make(map[string]*UpperEntry),
		lastUsageScan: time.Now(),
	}
	if err := m.reclaimStale(); err != nil {
		return nil, err
	}
	return m, nil
}

// reclaimStale recovers sessions recorded by a previous execd lifetime.
// Cleanup records are outside the removable session subtree, so an
// interrupted RemoveAll can no longer erase the only proof of ownership.
func (m *UpperManager) reclaimStale() error {
	records, err := os.ReadDir(m.cleanupRoot)
	if err != nil {
		return fmt.Errorf("upper: list cleanup records under %s: %w", m.cleanupRoot, err)
	}

	var removed int
	var failed int
	var skipped int
	for _, record := range records {
		id := record.Name()
		if !validSessionID(id) {
			skipped++
			continue
		}

		recordPath := filepath.Join(m.cleanupRoot, id)
		info, err := os.Lstat(recordPath)
		if err != nil {
			failed++
			log.Warn("upper: inspect cleanup record %s: %v", recordPath, err)
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			skipped++
			continue
		}

		sessionDir := filepath.Join(m.root, id)
		entry := &UpperEntry{
			Pairs: sessionPairs(sessionDir),
			InUse: false,
			dir:   sessionDir,
		}
		m.entries[id] = entry
		if err := m.finishCleanup(upperCleanup{id: id, entry: entry, dir: sessionDir}); err != nil {
			failed++
			log.Warn("upper: reclaim recorded session dir %s: %v", sessionDir, err)
			continue
		}
		delete(m.entries, id)
		removed++
	}
	if removed > 0 || failed > 0 || skipped > 0 {
		log.Info(
			"upper: reclaimed %d recorded stale session dir(s) under %s (%d failed, %d unrecognized skipped)",
			removed, m.root, failed, skipped,
		)
	}
	return nil
}

var ErrUpperLimitExceeded = errors.New("upper: total usage exceeds configured limit")

// Allocate creates a new session directory holding a single upper + work
// pair. Returns the session ID and the directories. Returns
// ErrUpperLimitExceeded if maxBytes > 0 and current usage already meets or
// exceeds the limit.
func (m *UpperManager) Allocate() (sessionID, upperDir, workDir string, err error) {
	id, pairs, err := m.AllocateN(1)
	if err != nil {
		return "", "", "", err
	}
	return id, pairs[0].UpperDir, pairs[0].WorkDir, nil
}

// TmpDir returns the /tmp backing directory of an allocated session.
func (m *UpperManager) TmpDir(sessionID string) string {
	return filepath.Join(m.root, sessionID, tmpDirName)
}

// allocateTmpDir creates the /tmp backing dir 01777 so uid-switched
// setpriv sessions keep the old --tmpfs write semantics; the explicit
// Chmod survives a restrictive umask.
func allocateTmpDir(sessionDir string) error {
	tmpDir := filepath.Join(sessionDir, tmpDirName)
	if err := os.MkdirAll(tmpDir, 0o777); err != nil {
		return fmt.Errorf("upper: mkdir %s: %w", tmpDir, err)
	}
	if err := os.Chmod(tmpDir, 0o777|os.ModeSticky); err != nil {
		return fmt.Errorf("upper: chmod %s: %w", tmpDir, err)
	}
	return nil
}

// AllocateSessionDir creates a session directory without overlay pairs, for
// sessions whose mounts need no host uppers. The directory still carries a
// durable cleanup record and holds the session's /tmp backing directory, so
// teardown and crash recovery treat it like any allocated session.
// Returns ErrUpperLimitExceeded if maxBytes > 0 and current usage already
// meets or exceeds the limit.
func (m *UpperManager) AllocateSessionDir() (sessionID string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.maxBytes > 0 {
		m.startUsageScanLocked()
		usage, usageErr := m.cachedUsageLocked()
		if usageErr != nil {
			return "", fmt.Errorf("upper: measure usage before allocation: %w", usageErr)
		}
		if usage >= m.maxBytes {
			return "", fmt.Errorf("%w: %d >= %d bytes", ErrUpperLimitExceeded, usage, m.maxBytes)
		}
	}

	id, err := m.createCleanupRecordLocked()
	if err != nil {
		return "", err
	}
	sessionDir := filepath.Join(m.root, id)
	if err := allocateTmpDir(sessionDir); err != nil {
		if rollbackErr := m.rollbackAllocationLocked(id, sessionDir, nil); rollbackErr != nil {
			return "", errors.Join(
				fmt.Errorf("upper: allocate session dir %s: %w", sessionDir, err),
				rollbackErr,
			)
		}
		return "", fmt.Errorf("upper: allocate session dir %s: %w", sessionDir, err)
	}
	m.entries[id] = &UpperEntry{InUse: true, dir: sessionDir}
	return id, nil
}

// AllocateN creates a new session directory holding n upper + work pairs,
// one per overlay mount. Pair 0 lives at <root>/<id>/upper and
// <root>/<id>/work; pair i>0 at <root>/<id>/upper-<i> and work-<i>. The
// session directory also holds the /tmp backing directory (TmpDir).
// Returns ErrUpperLimitExceeded if maxBytes > 0 and current usage already
// meets or exceeds the limit.
func (m *UpperManager) AllocateN(n int) (sessionID string, pairs []UpperDirPair, err error) {
	if n <= 0 {
		return "", nil, fmt.Errorf("upper: pair count must be positive, got %d", n)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.maxBytes > 0 {
		m.startUsageScanLocked()
		usage, usageErr := m.cachedUsageLocked()
		if usageErr != nil {
			return "", nil, fmt.Errorf("upper: measure usage before allocation: %w", usageErr)
		}
		if usage >= m.maxBytes {
			return "", nil, fmt.Errorf("%w: %d >= %d bytes", ErrUpperLimitExceeded, usage, m.maxBytes)
		}
	}

	id, err := m.createCleanupRecordLocked()
	if err != nil {
		return "", nil, err
	}
	sessionDir := filepath.Join(m.root, id)
	pairs = make([]UpperDirPair, 0, n)
	failAllocation := func(cause error) (string, []UpperDirPair, error) {
		rollbackErr := m.rollbackAllocationLocked(id, sessionDir, pairs)
		if rollbackErr != nil {
			return "", nil, errors.Join(cause, rollbackErr)
		}
		return "", nil, cause
	}
	if err := allocateTmpDir(sessionDir); err != nil {
		return failAllocation(err)
	}
	for i := range n {
		upperName, workName := "upper", "work"
		if i > 0 {
			upperName = fmt.Sprintf("upper-%d", i)
			workName = fmt.Sprintf("work-%d", i)
		}
		upperDir := filepath.Join(sessionDir, upperName)
		workDir := filepath.Join(sessionDir, workName)

		if err := os.MkdirAll(upperDir, 0o755); err != nil {
			return failAllocation(fmt.Errorf("upper: mkdir %s: %w", upperDir, err))
		}
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return failAllocation(fmt.Errorf("upper: mkdir %s: %w", workDir, err))
		}
		pairs = append(pairs, UpperDirPair{UpperDir: upperDir, WorkDir: workDir})
	}

	m.entries[id] = &UpperEntry{Pairs: pairs, InUse: true, dir: sessionDir}
	return id, pairs, nil
}

// Release marks an upper directory as available for GC.
func (m *UpperManager) Release(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if e, ok := m.entries[sessionID]; ok {
		e.InUse = false
	}
}

// sessionDir returns the session directory holding the entry's pairs.
// Caller must hold m.mu.
func (e *UpperEntry) sessionDir() string {
	if e.dir != "" {
		return e.dir
	}
	if len(e.Pairs) == 0 {
		return ""
	}
	return filepath.Dir(e.Pairs[0].UpperDir)
}

// Remove immediately deletes a session directory and retires its cleanup
// record. Failures leave the released entry and record tracked for retry.
// Filesystem teardown runs outside m.mu so large session trees cannot stall
// concurrent allocations.
func (m *UpperManager) Remove(sessionID string) error {
	m.mu.Lock()
	e, ok := m.entries[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("upper: session %s not found", sessionID)
	}
	if e.cleaning {
		m.mu.Unlock()
		return fmt.Errorf("upper: session %s is already being removed", sessionID)
	}
	work := m.beginCleanupLocked(sessionID, e)
	m.mu.Unlock()

	cleanupErr := m.finishCleanup(work)

	m.mu.Lock()
	m.completeCleanupLocked(work, cleanupErr)
	m.mu.Unlock()
	if cleanupErr != nil {
		return fmt.Errorf("upper: remove session %s: %w", sessionID, cleanupErr)
	}
	return nil
}

// Collect runs one garbage collection pass, removing all released entries.
func (m *UpperManager) Collect() []string {
	freed, _ := m.CollectWithErrors()
	return freed
}

// CollectWithErrors runs one garbage collection pass and reports every
// released entry that could not be cleaned or retired. Failed entries remain
// tracked for a later retry. Entries are detached under m.mu, then their
// filesystem subtrees are removed without holding it.
func (m *UpperManager) CollectWithErrors() ([]string, error) {
	m.mu.Lock()
	works := make([]upperCleanup, 0, len(m.entries))
	for id, e := range m.entries {
		if e.InUse || e.cleaning {
			continue
		}
		works = append(works, m.beginCleanupLocked(id, e))
	}
	m.mu.Unlock()

	var freed []string
	var cleanupErr error
	for _, work := range works {
		err := m.finishCleanup(work)
		m.mu.Lock()
		if m.completeCleanupLocked(work, err) {
			freed = append(freed, work.id)
		} else {
			cleanupErr = errors.Join(
				cleanupErr,
				fmt.Errorf("upper: collect session %s: %w", work.id, err),
			)
		}
		m.mu.Unlock()
	}
	return freed, cleanupErr
}

// Usage returns the current total size of all upper directories in bytes.
// It performs a synchronous scan and refreshes the cached measurement.
func (m *UpperManager) Usage() (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.measureUsageLocked()
}

// measureUsageLocked scans every tracked session and refreshes the per-entry
// cached sizes. Caller must hold m.mu. Missing released upper directories are
// tolerated as cleanup residue; a missing in-use upper makes the measurement
// invalid instead of reporting false zero. The /tmp backing dir counts toward
// usage so maxBytes bounds its growth.
func (m *UpperManager) measureUsageLocked() (int64, error) {
	var total int64
	for _, e := range m.entries {
		if e.cleaning {
			continue
		}
		size, err := measureEntryUsage(e)
		if err != nil {
			return 0, err
		}
		e.size = size
		total += size
	}
	m.lastUsageScan = time.Now()
	m.usageScanErr = nil
	return total, nil
}

// cachedUsageLocked returns the last scanned usage without walking session
// trees. Only cheap existence checks run here so a session whose upper root
// vanished is still rejected instead of silently bypassing the quota.
func (m *UpperManager) cachedUsageLocked() (int64, error) {
	if m.usageScanErr != nil {
		return 0, m.usageScanErr
	}
	var total int64
	for _, e := range m.entries {
		if e.cleaning {
			continue
		}
		if err := checkEntryRoots(e); err != nil {
			return 0, err
		}
		total += e.size
	}
	return total, nil
}

func measureEntryUsage(e *UpperEntry) (int64, error) {
	var total int64
	for _, p := range e.Pairs {
		size, err := dirSize(p.UpperDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && !e.InUse {
				continue
			}
			return 0, err
		}
		total += size
	}
	if dir := e.sessionDir(); dir != "" {
		size, err := dirSize(filepath.Join(dir, tmpDirName))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) || e.InUse {
				return 0, err
			}
		} else {
			total += size
		}
	}
	return total, nil
}

func checkEntryRoots(e *UpperEntry) error {
	for _, p := range e.Pairs {
		if _, err := os.Lstat(p.UpperDir); err != nil {
			if errors.Is(err, fs.ErrNotExist) && !e.InUse {
				continue
			}
			return err
		}
	}
	if dir := e.sessionDir(); dir != "" {
		if _, err := os.Lstat(filepath.Join(dir, tmpDirName)); err != nil {
			if !errors.Is(err, fs.ErrNotExist) || e.InUse {
				return err
			}
		}
	}
	return nil
}

func (m *UpperManager) Root() string {
	return m.root
}

func (m *UpperManager) MaxBytes() int64 {
	return m.maxBytes
}

// usageScanTarget is an immutable snapshot of one session's directories so the
// background scanner can walk them without holding m.mu.
type usageScanTarget struct {
	id    string
	entry *UpperEntry
	inUse bool
	dirs  []string
}

// startUsageScanLocked launches at most one background usage scan when the
// cached measurement is stale. Caller must hold m.mu. The scan walks the
// session trees outside the lock and refreshes per-entry sizes on completion.
func (m *UpperManager) startUsageScanLocked() {
	if m.usageScanning || time.Since(m.lastUsageScan) < usageScanInterval {
		return
	}
	targets := make([]usageScanTarget, 0, len(m.entries))
	for id, e := range m.entries {
		if e.cleaning {
			continue
		}
		targets = append(targets, usageScanTarget{
			id:    id,
			entry: e,
			inUse: e.InUse,
			dirs:  entryDirs(e),
		})
	}
	m.usageScanning = true
	go m.scanUsage(targets)
}

func entryDirs(e *UpperEntry) []string {
	dirs := make([]string, 0, len(e.Pairs)+1)
	for _, p := range e.Pairs {
		dirs = append(dirs, p.UpperDir)
	}
	if dir := e.sessionDir(); dir != "" {
		dirs = append(dirs, filepath.Join(dir, tmpDirName))
	}
	return dirs
}

func (m *UpperManager) scanUsage(targets []usageScanTarget) {
	type scanResult struct {
		target usageScanTarget
		size   int64
		err    error
	}
	results := make([]scanResult, 0, len(targets))
	for _, target := range targets {
		var size int64
		var scanErr error
		for _, dir := range target.dirs {
			dirBytes, err := dirSize(dir)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) && !target.inUse {
					continue
				}
				scanErr = err
				break
			}
			size += dirBytes
		}
		results = append(results, scanResult{target: target, size: size, err: scanErr})
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.usageScanning = false
	m.lastUsageScan = time.Now()

	var scanErr error
	for _, result := range results {
		current, ok := m.entries[result.target.id]
		if !ok || current != result.target.entry || current.cleaning {
			continue
		}
		if result.err != nil {
			if errors.Is(result.err, fs.ErrNotExist) && !current.InUse {
				continue
			}
			scanErr = errors.Join(scanErr, result.err)
			continue
		}
		current.size = result.size
	}
	m.usageScanErr = scanErr
}

// upperCleanup is an entry detached for filesystem teardown outside m.mu.
type upperCleanup struct {
	id    string
	entry *UpperEntry
	dir   string
}

func (m *UpperManager) beginCleanupLocked(id string, e *UpperEntry) upperCleanup {
	// Mark the entry released before filesystem cleanup. It is only forgotten
	// after both the session subtree and its durable identity are gone.
	e.InUse = false
	e.cleaning = true
	return upperCleanup{id: id, entry: e, dir: e.sessionDir()}
}

func (m *UpperManager) finishCleanup(work upperCleanup) error {
	if work.dir != "" {
		if err := m.removeAll(work.dir); err != nil {
			return fmt.Errorf("remove session directory %s: %w", work.dir, err)
		}
	}
	return m.retireCleanupRecord(work.id)
}

// completeCleanupLocked reconciles an entry after its filesystem teardown.
// Caller must hold m.mu. It reports whether the entry was fully retired.
func (m *UpperManager) completeCleanupLocked(work upperCleanup, cleanupErr error) bool {
	work.entry.cleaning = false
	if cleanupErr != nil {
		return false
	}
	if m.entries[work.id] == work.entry {
		delete(m.entries, work.id)
	}
	return true
}

func (m *UpperManager) createCleanupRecordLocked() (string, error) {
	for range 16 {
		id := newSessionID()
		recordPath := filepath.Join(m.cleanupRoot, id)
		if err := os.Mkdir(recordPath, 0o700); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return "", fmt.Errorf("upper: create cleanup record %s: %w", recordPath, err)
		}
		return id, nil
	}
	return "", errors.New("upper: could not allocate unique session ID")
}

func (m *UpperManager) rollbackAllocationLocked(
	id string,
	sessionDir string,
	pairs []UpperDirPair,
) error {
	var cleanupErr error
	if err := m.removeAll(sessionDir); err != nil {
		cleanupErr = fmt.Errorf("remove partial session %s: %w", sessionDir, err)
	}
	if cleanupErr == nil {
		if err := m.retireCleanupRecord(id); err != nil {
			cleanupErr = err
		}
	}
	if cleanupErr == nil {
		return nil
	}

	if len(pairs) == 0 {
		pairs = sessionPairs(sessionDir)
	}
	m.entries[id] = &UpperEntry{Pairs: pairs, InUse: false, dir: sessionDir}
	return fmt.Errorf("upper: rollback session %s: %w", id, cleanupErr)
}

func (m *UpperManager) retireCleanupRecord(id string) error {
	recordPath := filepath.Join(m.cleanupRoot, id)
	if err := m.removeRecord(recordPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("retire cleanup record %s: %w", recordPath, err)
	}
	return nil
}

func sessionPairs(sessionDir string) []UpperDirPair {
	pairs := []UpperDirPair{{
		UpperDir: filepath.Join(sessionDir, "upper"),
		WorkDir:  filepath.Join(sessionDir, "work"),
	}}
	children, err := os.ReadDir(sessionDir)
	if err != nil {
		return pairs
	}
	for _, child := range children {
		name := child.Name()
		if !strings.HasPrefix(name, "upper-") {
			continue
		}
		upperDir := filepath.Join(sessionDir, name)
		if !dirExists(upperDir) {
			continue
		}
		suffix := strings.TrimPrefix(name, "upper-")
		pairs = append(pairs, UpperDirPair{
			UpperDir: upperDir,
			WorkDir:  filepath.Join(sessionDir, "work-"+suffix),
		})
	}
	return pairs
}

func ensurePrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		return validatePrivateDir(path, info)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, statErr := os.Lstat(path)
		if statErr != nil {
			return statErr
		}
		return validatePrivateDir(path, info)
	}
	return nil
}

// validatePrivateDir refuses to trust a pre-existing directory that this
// process cannot prove it owns. The cleanup registry is the sole proof of
// ownership for the session subtrees reclaimStale removes, so adopting a
// directory another user can write to would let that user plant records named
// after their targets and turn execd into a confused deputy. A registry this
// process created is always 0700 and owned by root or the effective user, so
// these checks only reject paths execd never created.
func validatePrivateDir(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("path exists and is not a real directory")
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("directory %s is writable by group or others (mode %#o); refusing to trust it", path, perm)
	}
	if uid, ok := dirOwnerUID(info); ok && uid != 0 && uid != os.Geteuid() {
		return fmt.Errorf("directory %s is owned by uid %d, which is neither root nor the effective user %d; refusing to trust it", path, uid, os.Geteuid())
	}
	return nil
}

func validSessionID(id string) bool {
	if len(id) == 32 {
		for _, c := range id {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
		return true
	}
	if !strings.HasPrefix(id, "fallback-") || len(id) == len("fallback-") {
		return false
	}
	for _, c := range id[len("fallback-"):] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func newSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Cryptographic randomness shouldn't fail. Fall back to a
		// timestamp-based name as last resort.
		return fmt.Sprintf("fallback-%d", os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func dirSize(path string) (int64, error) {
	var size int64
	err := filepath.Walk(path, func(walkedPath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return dirSizeWalkError(path, walkedPath, walkErr)
		}
		if !info.IsDir() {
			size += info.Size()
		}
		return nil
	})
	return size, err
}

// Missing descendants can disappear during a live walk; only a missing root
// invalidates the upper measurement. Other I/O failures remain fatal.
func dirSizeWalkError(root, walkedPath string, walkErr error) error {
	if errors.Is(walkErr, fs.ErrNotExist) && walkedPath != root {
		return nil
	}
	return walkErr
}
