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

// defaultUsageCacheTTL bounds how long a cached usage sample is reused before
// Allocate triggers a non-blocking singleflight background rescan.
const defaultUsageCacheTTL = 5 * time.Second

// UpperManager manages upper directories for overlay workspaces.
type UpperManager struct {
	root         string
	cleanupRoot  string
	maxBytes     int64
	usageTTL     time.Duration
	now          func() time.Time
	removeAll    func(string) error
	removeRecord func(string) error
	dirSizeFn    func(string) (int64, error)

	mu                sync.Mutex
	entries           map[string]*UpperEntry
	usageBytes        int64
	usageErr          error
	usageErrEntry     string
	usageByEntry      map[string]int64
	usageUpdatedAt    time.Time
	usageValid        bool
	usageStale        bool
	usageStaleSeq     uint64
	usageRefreshing   bool
	usageRefreshDone  chan struct{}
	usageScanSeq      uint64
	usageCommittedSeq uint64
}

// UpperDirPair is one allocated upper + work directory pair for a single
// overlay mount.
type UpperDirPair struct {
	UpperDir string
	WorkDir  string
}

// UpperEntry tracks the directory pairs allocated to one session.
type UpperEntry struct {
	Pairs     []UpperDirPair
	InUse     bool
	dir       string
	cleaning  bool
	cleanDone chan struct{}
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
		root:         root,
		cleanupRoot:  cleanupRoot,
		maxBytes:     maxBytes,
		usageTTL:     defaultUsageCacheTTL,
		now:          time.Now,
		removeAll:    os.RemoveAll,
		removeRecord: os.Remove,
		dirSizeFn:    dirSize,
		entries:      make(map[string]*UpperEntry),
		usageByEntry: make(map[string]int64),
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
		if err := m.cleanupEntryLocked(id, entry); err != nil {
			failed++
			log.Warn("upper: reclaim recorded session dir %s: %v", sessionDir, err)
			continue
		}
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
// Returns ErrUpperLimitExceeded if maxBytes > 0 and cached usage already meets
// or exceeds the limit.
func (m *UpperManager) AllocateSessionDir() (sessionID string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkAdmissionLocked(); err != nil {
		return "", err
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
// Returns ErrUpperLimitExceeded if maxBytes > 0 and cached usage already meets
// or exceeds the limit.
func (m *UpperManager) AllocateN(n int) (sessionID string, pairs []UpperDirPair, err error) {
	if n <= 0 {
		return "", nil, fmt.Errorf("upper: pair count must be positive, got %d", n)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkAdmissionLocked(); err != nil {
		return "", nil, err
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
// record outside m.mu so large directory removals do not stall concurrent
// allocations. Failures leave the released entry and record tracked for retry.
func (m *UpperManager) Remove(sessionID string) error {
	m.mu.Lock()
	e, ok := m.entries[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("upper: session %s not found", sessionID)
	}
	// Mark the entry released before filesystem cleanup. If a concurrent GC
	// pass is already deleting this entry, wait for it instead of running two
	// RemoveAll calls against the same subtree.
	e.InUse = false
	for e.cleaning {
		done := e.cleanDone
		m.mu.Unlock()
		if done != nil {
			<-done
		}
		m.mu.Lock()
		e, ok = m.entries[sessionID]
		if !ok {
			m.mu.Unlock()
			return nil
		}
		e.InUse = false
	}
	e.cleaning = true
	e.cleanDone = make(chan struct{})
	sessionDir := e.sessionDir()
	removeAll := m.removeAll
	removeRecord := m.removeRecord
	m.mu.Unlock()

	err := m.cleanupSessionFiles(sessionID, sessionDir, removeAll, removeRecord)

	m.mu.Lock()
	done := e.cleanDone
	e.cleaning = false
	e.cleanDone = nil
	if err == nil {
		m.retireEntryLocked(sessionID)
	} else {
		m.markUsageStaleLocked()
	}
	m.mu.Unlock()
	if done != nil {
		close(done)
	}
	if err != nil {
		return fmt.Errorf("upper: remove session %s: %w", sessionID, err)
	}
	return nil
}

// Collect runs one garbage collection pass, removing all released entries.
func (m *UpperManager) Collect() []string {
	freed, _ := m.CollectWithErrors()
	return freed
}

// CollectWithErrors runs one garbage collection pass and reports every
// released entry that could not be cleaned or retired. Filesystem removal runs
// outside m.mu; failed entries remain tracked for a later retry.
func (m *UpperManager) CollectWithErrors() ([]string, error) {
	type cleanupCandidate struct {
		id         string
		entry      *UpperEntry
		sessionDir string
	}

	m.mu.Lock()
	removeAll := m.removeAll
	removeRecord := m.removeRecord
	var candidates []cleanupCandidate
	for id, e := range m.entries {
		if e.InUse || e.cleaning {
			continue
		}
		e.cleaning = true
		e.cleanDone = make(chan struct{})
		candidates = append(candidates, cleanupCandidate{
			id:         id,
			entry:      e,
			sessionDir: e.sessionDir(),
		})
	}
	m.mu.Unlock()

	var freed []string
	var cleanupErr error
	for _, c := range candidates {
		err := m.cleanupSessionFiles(c.id, c.sessionDir, removeAll, removeRecord)

		m.mu.Lock()
		done := c.entry.cleanDone
		c.entry.cleaning = false
		c.entry.cleanDone = nil
		if err == nil {
			m.retireEntryLocked(c.id)
		} else {
			m.markUsageStaleLocked()
		}
		m.mu.Unlock()
		if done != nil {
			close(done)
		}

		if err != nil {
			cleanupErr = errors.Join(
				cleanupErr,
				fmt.Errorf("upper: collect session %s: %w", c.id, err),
			)
			continue
		}
		freed = append(freed, c.id)
	}
	return freed, cleanupErr
}

// Usage returns the current total size of all tracked upper and /tmp
// directories in bytes, scanning outside m.mu and updating the cached snapshot
// consulted during allocation admission.
func (m *UpperManager) Usage() (int64, error) {
	return m.measureAndCommitUsage()
}

// RefreshUsageAsync triggers a non-blocking singleflight background usage scan
// when maxBytes > 0 and tracked sessions exist.
func (m *UpperManager) RefreshUsageAsync() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maxBytes <= 0 || len(m.entries) == 0 {
		return
	}
	m.triggerUsageRefreshLocked()
}

type usageTarget struct {
	id    string
	inUse bool
	dirs  []string
}

type entryScanResult struct {
	bytes    int64
	err      error
	notExist bool
}

// checkAdmissionLocked evaluates cached usage against maxBytes without doing
// filesystem walks under m.mu. When the cached sample is absent or expired, it
// triggers a non-blocking singleflight refresh.
func (m *UpperManager) checkAdmissionLocked() error {
	if m.maxBytes <= 0 {
		return nil
	}
	if len(m.entries) == 0 {
		m.resetEmptyUsageLocked(m.now())
		return nil
	}

	if m.needsUsageRefreshLocked(m.now()) {
		m.triggerUsageRefreshLocked()
	}

	if m.usageErr != nil {
		return fmt.Errorf("upper: measure usage before allocation: %w", m.usageErr)
	}
	if m.usageBytes >= m.maxBytes {
		return fmt.Errorf("%w: %d >= %d bytes", ErrUpperLimitExceeded, m.usageBytes, m.maxBytes)
	}
	return nil
}

func (m *UpperManager) needsUsageRefreshLocked(now time.Time) bool {
	if !m.usageValid || m.usageStale {
		return true
	}
	return m.usageTTL <= 0 || now.Sub(m.usageUpdatedAt) >= m.usageTTL
}

func (m *UpperManager) triggerUsageRefreshLocked() {
	if m.usageRefreshing || len(m.entries) == 0 {
		return
	}
	m.usageRefreshing = true
	done := make(chan struct{})
	m.usageRefreshDone = done
	go func() {
		defer func() {
			m.mu.Lock()
			m.usageRefreshing = false
			m.usageRefreshDone = nil
			m.mu.Unlock()
			close(done)
		}()
		_, _ = m.measureAndCommitUsage()
	}()
}

func (m *UpperManager) markUsageStaleLocked() {
	m.usageStale = true
	m.usageStaleSeq = m.usageScanSeq
}

func (m *UpperManager) resetEmptyUsageLocked(now time.Time) {
	m.usageBytes = 0
	m.usageErr = nil
	m.usageErrEntry = ""
	clear(m.usageByEntry)
	m.usageUpdatedAt = now
	m.usageValid = true
	m.usageStale = false
	m.usageStaleSeq = 0
	m.usageCommittedSeq = m.usageScanSeq
}

// measureAndCommitUsage snapshots tracked directories under m.mu, measures
// their sizes lock-free, and reconciles the result back against the live entry
// map. Missing released upper directories are tolerated as cleanup residue; a
// missing in-use upper that is still live on commit invalidates the result.
func (m *UpperManager) measureAndCommitUsage() (int64, error) {
	seq, scanStart, dirSizeFn, targets, hasEntries := m.snapshotUsageTargets()
	if !hasEntries {
		return 0, nil
	}
	scanned := scanUsageTargets(targets, dirSizeFn)
	return m.commitUsageScan(seq, scanStart, scanned)
}

func (m *UpperManager) snapshotUsageTargets() (
	seq uint64,
	scanStart time.Time,
	dirSizeFn func(string) (int64, error),
	targets []usageTarget,
	hasEntries bool,
) {
	m.mu.Lock()
	defer m.mu.Unlock()

	scanStart = m.now()
	dirSizeFn = m.dirSizeFn
	if len(m.entries) == 0 {
		m.resetEmptyUsageLocked(scanStart)
		return 0, scanStart, dirSizeFn, nil, false
	}

	m.usageScanSeq++
	seq = m.usageScanSeq
	targets = make([]usageTarget, 0, len(m.entries))
	for id, e := range m.entries {
		if e.cleaning {
			// Avoid walking a subtree being unlinked when we already have a
			// cached size to preserve until cleanup succeeds.
			if _, hasCached := m.usageByEntry[id]; hasCached {
				continue
			}
		}
		targets = append(targets, buildUsageTarget(id, e))
	}
	return seq, scanStart, dirSizeFn, targets, true
}

func buildUsageTarget(id string, e *UpperEntry) usageTarget {
	dirs := make([]string, 0, len(e.Pairs)+1)
	for _, p := range e.Pairs {
		dirs = append(dirs, p.UpperDir)
	}
	if dir := e.sessionDir(); dir != "" {
		dirs = append(dirs, filepath.Join(dir, tmpDirName))
	}
	return usageTarget{
		id:    id,
		inUse: e.InUse,
		dirs:  dirs,
	}
}

func scanUsageTargets(
	targets []usageTarget,
	dirSizeFn func(string) (int64, error),
) map[string]entryScanResult {
	scanned := make(map[string]entryScanResult, len(targets))
	for _, t := range targets {
		scanned[t.id] = scanSingleTarget(t, dirSizeFn)
	}
	return scanned
}

func scanSingleTarget(
	t usageTarget,
	dirSizeFn func(string) (int64, error),
) entryScanResult {
	var entryBytes int64
	for _, d := range t.dirs {
		size, err := dirSizeFn(d)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if !t.inUse {
					continue
				}
				return entryScanResult{err: err, notExist: true}
			}
			return entryScanResult{err: err}
		}
		entryBytes += size
	}
	return entryScanResult{bytes: entryBytes}
}

func (m *UpperManager) commitUsageScan(
	seq uint64,
	scanStart time.Time,
	scanned map[string]entryScanResult,
) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	newByEntry := make(map[string]int64, len(m.entries))
	var total int64
	var scanErr error
	var scanErrEntry string
	keepStale := false

	for id, e := range m.entries {
		entryBytes, entryErr, stale := m.reconcileEntryUsageLocked(id, e, scanned)
		if stale {
			keepStale = true
		}
		if entryErr != nil {
			if scanErr == nil {
				scanErr = entryErr
				scanErrEntry = id
			}
			continue
		}
		newByEntry[id] = entryBytes
		total += entryBytes
	}

	if seq >= m.usageCommittedSeq {
		m.usageCommittedSeq = seq
		m.usageBytes = total
		m.usageByEntry = newByEntry
		m.usageErr = scanErr
		m.usageErrEntry = scanErrEntry
		m.usageUpdatedAt = scanStart
		m.usageValid = true
		m.usageStale = keepStale || (m.usageStale && m.usageStaleSeq >= seq)
	}
	if scanErr != nil {
		return 0, scanErr
	}
	return total, nil
}

// reconcileEntryUsageLocked resolves one live entry's byte contribution during
// scan commit. Entries with an in-flight cleanup retain their last known bytes
// (and keep the cache stale) until cleanup succeeds and retires the entry.
func (m *UpperManager) reconcileEntryUsageLocked(
	id string,
	e *UpperEntry,
	scanned map[string]entryScanResult,
) (bytes int64, err error, stale bool) {
	prev, hasPrev := m.usageByEntry[id]
	res, wasScanned := scanned[id]

	if e.cleaning {
		if hasPrev {
			if wasScanned && res.err == nil && res.bytes > prev {
				return res.bytes, nil, true
			}
			return prev, nil, true
		}
		if wasScanned && res.err == nil {
			return res.bytes, nil, true
		}
		return 0, nil, true
	}

	if !wasScanned {
		// Either newly allocated during the scan (no previous bytes) or an
		// entry whose cleanup failed mid-scan (retain prior bytes and rescan).
		if hasPrev {
			return prev, nil, true
		}
		return 0, nil, false
	}
	if res.err != nil {
		if res.notExist && !e.InUse {
			return 0, nil, false
		}
		return 0, res.err, false
	}
	return res.bytes, nil, false
}

func (m *UpperManager) Root() string {
	return m.root
}

func (m *UpperManager) MaxBytes() int64 {
	return m.maxBytes
}

// usageForMediatedWrite returns the cached usage snapshot, rescanning only
// when the cache is absent or expired/stale. A scan failure fails closed so
// upper_max_bytes cannot be bypassed while accounting is unavailable.
func (m *UpperManager) usageForMediatedWrite() (int64, error) {
	m.mu.Lock()
	if len(m.entries) == 0 {
		m.resetEmptyUsageLocked(m.now())
		m.mu.Unlock()
		return 0, nil
	}
	fresh := m.usageValid && !m.usageStale &&
		m.usageTTL > 0 && m.now().Sub(m.usageUpdatedAt) < m.usageTTL
	usage, usageErr := m.usageBytes, m.usageErr
	m.mu.Unlock()

	if fresh {
		if usageErr != nil {
			return 0, fmt.Errorf("upper: measure usage before mediated write: %w", usageErr)
		}
		return usage, nil
	}
	usage, err := m.Usage()
	if err != nil {
		return 0, fmt.Errorf("upper: measure usage before mediated write: %w", err)
	}
	return usage, nil
}

// RecordMediatedWrite applies a completed mediated write's byte delta to the
// cached usage so subsequent admissions avoid a full directory rescan.
func (m *UpperManager) RecordMediatedWrite(delta int64) {
	if m == nil || m.maxBytes <= 0 || delta == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.usageValid {
		return
	}
	m.usageBytes += delta
	if m.usageBytes < 0 {
		m.usageBytes = 0
	}
	if m.usageRefreshing {
		// The in-flight scan may have missed this write; rescan next time.
		m.markUsageStaleLocked()
	}
}

func (m *UpperManager) invalidateUsage() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.markUsageStaleLocked()
}

func existingFilePathSize(path string) int64 {
	if st, err := os.Stat(path); err == nil && !st.IsDir() {
		return st.Size()
	}
	return 0
}

// CheckWriteBudget reports whether writing incoming bytes to a mediated path
// (net of the file currently at path, if any) would keep total upper usage
// within maxBytes, and returns the replaced file size for RecordMediatedWrite.
// No check runs when maxBytes is unset. Usage accounting is amortized through
// the cached snapshot; admission is best-effort, so concurrent writes can
// jointly cross the limit, and in-session kernel overlay writes are not visible
// to execd at all.
func (m *UpperManager) CheckWriteBudget(path string, incoming int64) (int64, error) {
	if m.maxBytes <= 0 {
		return 0, nil
	}
	usage, err := m.usageForMediatedWrite()
	if err != nil {
		return 0, err
	}
	existing := existingFilePathSize(path)
	if projected := usage - existing + incoming; projected > m.maxBytes {
		return existing, fmt.Errorf(
			"%w: mediated write of %d byte(s) (replacing %d) would reach %d of %d bytes",
			ErrUpperLimitExceeded, incoming, existing, projected, m.maxBytes,
		)
	}
	return existing, nil
}

// CheckStreamingBudget reports whether a mediated write of unknown length may
// start at path, and returns the replaced file size for RecordMediatedWrite.
// Because the length is unknown before the copy, it requires the budget net of
// the file being replaced to be strictly below maxBytes, mirroring Allocate's
// admission semantics. Accounting caveats are the same as CheckWriteBudget's.
func (m *UpperManager) CheckStreamingBudget(path string) (int64, error) {
	if m.maxBytes <= 0 {
		return 0, nil
	}
	usage, err := m.usageForMediatedWrite()
	if err != nil {
		return 0, err
	}
	existing := existingFilePathSize(path)
	if usage-existing >= m.maxBytes {
		return existing, fmt.Errorf(
			"%w: mediated streaming write would start at %d of %d bytes (incoming size unknown)",
			ErrUpperLimitExceeded, usage-existing, m.maxBytes,
		)
	}
	return existing, nil
}

func (m *UpperManager) cleanupSessionFiles(
	id string,
	sessionDir string,
	removeAll func(string) error,
	removeRecord func(string) error,
) error {
	if sessionDir != "" {
		if err := removeAll(sessionDir); err != nil {
			return fmt.Errorf("remove session directory %s: %w", sessionDir, err)
		}
	}
	recordPath := filepath.Join(m.cleanupRoot, id)
	if err := removeRecord(recordPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("retire cleanup record %s: %w", recordPath, err)
	}
	return nil
}

func (m *UpperManager) retireEntryLocked(id string) {
	delete(m.entries, id)
	if prev, ok := m.usageByEntry[id]; ok {
		delete(m.usageByEntry, id)
		m.usageBytes -= prev
		if m.usageBytes < 0 {
			m.usageBytes = 0
		}
	}
	if len(m.entries) == 0 {
		m.resetEmptyUsageLocked(m.now())
		return
	}
	if m.usageErrEntry == id || m.usageErrEntry == "" {
		m.usageErr = nil
		m.usageErrEntry = ""
	}
	m.markUsageStaleLocked()
}

func (m *UpperManager) cleanupEntryLocked(id string, e *UpperEntry) error {
	// Mark the entry released before filesystem cleanup. It is only forgotten
	// after both the session subtree and its durable identity are gone.
	e.InUse = false
	if err := m.cleanupSessionFiles(id, e.sessionDir(), m.removeAll, m.removeRecord); err != nil {
		return err
	}
	m.retireEntryLocked(id)
	return nil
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

// Missing descendants can disappear during a live walk; only a missing root
// invalidates the upper measurement. Other I/O failures remain fatal.
func dirSizeWalkError(root, walkedPath string, walkErr error) error {
	if errors.Is(walkErr, fs.ErrNotExist) && walkedPath != root {
		return nil
	}
	return walkErr
}
