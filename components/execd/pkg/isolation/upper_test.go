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
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewUpperManager(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "isolation")

	mgr, err := NewUpperManager(root, 8<<30)
	if err != nil {
		t.Fatal(err)
	}
	if mgr.Root() != root {
		t.Errorf("Root() = %q, want %q", mgr.Root(), root)
	}
	if mgr.MaxBytes() != 8<<30 {
		t.Errorf("MaxBytes() = %d, want %d", mgr.MaxBytes(), 8<<30)
	}

	if _, err := os.Stat(root); os.IsNotExist(err) {
		t.Error("root dir not created")
	}
}

func TestNewUpperManager_EmptyRoot(t *testing.T) {
	_, err := NewUpperManager("", 0)
	if err == nil {
		t.Error("expected error for empty root")
	}
}

func TestNewUpperManager_ReclaimsRecordedSessions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	owner, err := NewUpperManager(root, 8<<30)
	if err != nil {
		t.Fatal(err)
	}

	staleID, staleUpper, staleWork, err := owner.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleUpper, "residue.bin"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleWork, "scratch.bin"), []byte("scratch"), 0o644); err != nil {
		t.Fatal(err)
	}

	multiID, multiPairs, err := owner.AllocateN(2)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range multiPairs {
		if err := os.WriteFile(filepath.Join(pair.UpperDir, "residue.bin"), []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Unrecorded children, including allocator-shaped trees, are not proof of
	// execd ownership and must survive startup.
	if err := os.WriteFile(filepath.Join(root, "junk.txt"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	sharedPayload := filepath.Join(root, "shared-data", "upper", "important.bin")
	if err := os.MkdirAll(filepath.Dir(sharedPayload), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sharedPayload, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrecordedID := "00112233445566778899aabbccddeeff"
	unrecordedPayload := filepath.Join(root, unrecordedID, "upper", "important.bin")
	if err := os.MkdirAll(filepath.Dir(unrecordedPayload), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, unrecordedID, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrecordedPayload, []byte("also unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewUpperManager(root, 8<<30)
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{staleID, multiID} {
		parent := filepath.Join(root, id)
		if _, err := os.Stat(parent); !os.IsNotExist(err) {
			t.Errorf("recorded session dir %s should be reclaimed at startup", parent)
		}
		if _, err := os.Stat(filepath.Join(root, cleanupRegistryName, id)); !os.IsNotExist(err) {
			t.Errorf("cleanup record %s should be retired at startup", id)
		}
	}

	for _, p := range []string{
		filepath.Join(root, "junk.txt"),
		sharedPayload,
		unrecordedPayload,
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("unrecorded child %s must not be touched: %v", p, err)
		}
	}

	if usage, err := mgr.Usage(); err != nil || usage != 0 {
		t.Errorf("Usage() = (%d, %v), want (0, nil) after reclamation", usage, err)
	}

	mgr.mu.Lock()
	tracked := len(mgr.entries)
	mgr.mu.Unlock()
	if tracked != 0 {
		t.Errorf("tracked entries after reclamation = %d, want 0", tracked)
	}
}

func TestUpperManager_RecordedReclaimFailureRetainedForGC(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged UID for the real permission failure")
	}

	root := filepath.Join(t.TempDir(), "isolation")
	owner, err := NewUpperManager(root, 8<<30)
	if err != nil {
		t.Fatal(err)
	}

	id, pairs, err := owner.AllocateN(3)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range pairs {
		if err := os.WriteFile(filepath.Join(pair.UpperDir, "residue.bin"), []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, pair := range pairs {
		if err := os.Chmod(pair.UpperDir, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, pair := range pairs {
			_ = os.Chmod(pair.UpperDir, 0o700)
		}
	})

	// A mount or permission error can block reclamation at startup. The
	// durable record must keep such residue released and tracked for GC.
	mgr, err := NewUpperManager(root, 8<<30)
	if err != nil {
		t.Fatal(err)
	}

	mgr.mu.Lock()
	entry := mgr.entries[id]
	mgr.mu.Unlock()
	if entry == nil {
		t.Fatal("failed reclamation must remain tracked for a GC retry")
	}
	if entry.InUse {
		t.Fatal("stale residue must be registered as released")
	}
	if len(entry.Pairs) != 3 {
		t.Fatalf("AllocateN-layout residue pairs = %d, want 3", len(entry.Pairs))
	}
	if _, err := os.Stat(filepath.Join(root, cleanupRegistryName, id)); err != nil {
		t.Fatalf("failed reclamation lost its cleanup record: %v", err)
	}
	usage, err := mgr.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if usage < 15 {
		t.Errorf("Usage() = %d, want all residue bytes counted (>= 15)", usage)
	}

	for _, pair := range pairs {
		if err := os.Chmod(pair.UpperDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	freed, err := mgr.CollectWithErrors()
	if err != nil {
		t.Fatal(err)
	}
	if len(freed) != 1 || freed[0] != id {
		t.Fatalf("CollectWithErrors freed %v, want [%s]", freed, id)
	}
	if _, err := os.Stat(filepath.Join(root, id)); !os.IsNotExist(err) {
		t.Error("retried reclamation should remove the residue")
	}
}

func TestUpperManager_UsageSkipsMissingReleasedUpper(t *testing.T) {
	mgr := newTestUpperManager(t)

	id, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a partially removed residue entry: the released upper dir is
	// gone from disk but still registered.
	mgr.Release(id)
	if err := os.RemoveAll(filepath.Dir(upper)); err != nil {
		t.Fatal(err)
	}

	usage, err := mgr.Usage()
	if err != nil {
		t.Fatalf("Usage() error = %v, want nil for missing upper dir", err)
	}
	if usage != 0 {
		t.Errorf("Usage() = %d, want 0 for missing upper dir", usage)
	}

	mgr.mu.Lock()
	_, tracked := mgr.entries[id]
	mgr.mu.Unlock()
	if !tracked {
		t.Fatal("entry should stay tracked for a GC retry")
	}
}

func TestUpperManager_UsageRejectsMissingInUseUpper(t *testing.T) {
	mgr := newTestUpperManager(t)

	_, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(upper); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.Usage(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Usage() error = %v, want missing in-use upper error", err)
	}
}

func TestDirSizeWalkErrorOnlySkipsMissingDescendants(t *testing.T) {
	root := filepath.Join(t.TempDir(), "upper")
	descendant := filepath.Join(root, "transient")
	if err := dirSizeWalkError(root, descendant, fs.ErrNotExist); err != nil {
		t.Fatalf("missing descendant error = %v, want nil", err)
	}
	if err := dirSizeWalkError(root, root, fs.ErrNotExist); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing root error = %v, want fs.ErrNotExist", err)
	}
	if err := dirSizeWalkError(root, descendant, fs.ErrPermission); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("permission error = %v, want fs.ErrPermission", err)
	}
}

func TestDirSizeStillCountsFilesAndRejectsMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "upper")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "payload"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if size, err := dirSize(root); err != nil || size != int64(len("payload")) {
		t.Fatalf("dirSize() = (%d, %v), want (7, nil)", size, err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := dirSize(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing root error = %v, want fs.ErrNotExist", err)
	}
}

func TestUpperManager_AllocateRejectsInvalidUsageWithLimit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}

	_, healthyUpper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	_, missingUpper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(healthyUpper, "full.bin"), make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(missingUpper); err != nil {
		t.Fatal(err)
	}

	// Refresh usage so the cache observes the missing in-use upper.
	if _, err := mgr.Usage(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Usage() error = %v, want missing upper directory error", err)
	}

	// Unknown usage must not let new allocations bypass an exhausted quota.
	if _, _, err := mgr.AllocateN(1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("AllocateN() error = %v, want missing upper directory error", err)
	}
	// Once measurement recovers, the intact upper still consumes the budget.
	if err := os.MkdirAll(missingUpper, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Usage(); err != nil {
		t.Fatalf("Usage() after recovery error = %v", err)
	}
	if _, _, err := mgr.AllocateN(1); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("AllocateN() error = %v, want ErrUpperLimitExceeded", err)
	}
}

func TestUpperManager_Allocate(t *testing.T) {
	mgr := newTestUpperManager(t)

	id1, upper1, work1, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if id1 == "" {
		t.Error("empty session ID")
	}
	if upper1 == "" || work1 == "" {
		t.Error("empty directories")
	}

	for _, p := range []string{upper1, work1} {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			t.Errorf("directory %s not created", p)
		}
	}

	mgr.mu.Lock()
	e := mgr.entries[id1]
	mgr.mu.Unlock()
	if e == nil {
		t.Fatal("entry not tracked")
	}
	if !e.InUse {
		t.Error("entry should be InUse after allocation")
	}
}

func TestUpperManager_AllocateN(t *testing.T) {
	mgr := newTestUpperManager(t)

	id, pairs, err := mgr.AllocateN(3)
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Error("empty session ID")
	}
	if len(pairs) != 3 {
		t.Fatalf("len(pairs) = %d, want 3", len(pairs))
	}

	// Pair 0 keeps the legacy layout (<id>/upper, <id>/work) so startup
	// reclamation still recognizes the session directory.
	wantNames := [][2]string{
		{"upper", "work"},
		{"upper-1", "work-1"},
		{"upper-2", "work-2"},
	}
	for i, p := range pairs {
		if filepath.Base(p.UpperDir) != wantNames[i][0] {
			t.Errorf("pairs[%d].UpperDir = %s, want %s", i, p.UpperDir, wantNames[i][0])
		}
		if filepath.Base(p.WorkDir) != wantNames[i][1] {
			t.Errorf("pairs[%d].WorkDir = %s, want %s", i, p.WorkDir, wantNames[i][1])
		}
		if filepath.Dir(p.UpperDir) != filepath.Dir(p.WorkDir) {
			t.Errorf("pairs[%d] dirs must share the session dir", i)
		}
		for _, dir := range []string{p.UpperDir, p.WorkDir} {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				t.Errorf("directory %s not created", dir)
			}
		}
	}

	// All pairs share one session directory...
	if filepath.Dir(pairs[0].UpperDir) != filepath.Dir(pairs[2].UpperDir) {
		t.Error("pairs must live under one session directory")
	}

	// ...so a single Remove clears every pair.
	if err := mgr.Remove(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(pairs[0].UpperDir)); !os.IsNotExist(err) {
		t.Error("session dir should be removed with all pairs")
	}
}

func TestUpperManager_AllocateN_InvalidCount(t *testing.T) {
	mgr := newTestUpperManager(t)
	if _, _, err := mgr.AllocateN(0); err == nil {
		t.Error("expected error for AllocateN(0)")
	}
	if _, _, err := mgr.AllocateN(-1); err == nil {
		t.Error("expected error for AllocateN(-1)")
	}
}

func TestUpperManager_AllocateN_UsageSumsAllPairs(t *testing.T) {
	mgr := newTestUpperManager(t)

	_, pairs, err := mgr.AllocateN(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pairs[0].UpperDir, "a.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pairs[1].UpperDir, "b.bin"), make([]byte, 50), 0o644); err != nil {
		t.Fatal(err)
	}

	usage, err := mgr.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if usage < 150 {
		t.Errorf("usage = %d, want at least 150 (both pairs counted)", usage)
	}

	// Limit accounting must see every pair: 150 bytes used of a 100-byte
	// budget already blocks the next allocation.
	root := filepath.Join(t.TempDir(), "isolation")
	limited, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}
	_, lp, err := limited.AllocateN(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lp[0].UpperDir, "big.bin"), make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := limited.Usage(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := limited.AllocateN(1); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Errorf("got %v, want ErrUpperLimitExceeded", err)
	}
}

func TestUpperManager_AllocateUnique(t *testing.T) {
	mgr := newTestUpperManager(t)

	id1, _, _, _ := mgr.Allocate()
	id2, _, _, _ := mgr.Allocate()
	if id1 == id2 {
		t.Error("session IDs should be unique")
	}
}

func TestUpperManager_Release(t *testing.T) {
	mgr := newTestUpperManager(t)
	id, upper, work, _ := mgr.Allocate()

	mgr.Release(id)

	mgr.mu.Lock()
	e := mgr.entries[id]
	mgr.mu.Unlock()
	if e.InUse {
		t.Error("entry should not be InUse after release")
	}

	// Directories should still exist (GC removes them).
	for _, p := range []string{upper, work} {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			t.Errorf("directory %s removed prematurely", p)
		}
	}
}

func TestUpperManager_Remove(t *testing.T) {
	mgr := newTestUpperManager(t)
	id, upper, _, _ := mgr.Allocate()

	if err := mgr.Remove(id); err != nil {
		t.Fatal(err)
	}

	upperParent := filepath.Dir(upper)
	if _, err := os.Stat(upperParent); !os.IsNotExist(err) {
		t.Error("upper parent should be removed")
	}

	mgr.mu.Lock()
	_, ok := mgr.entries[id]
	mgr.mu.Unlock()
	if ok {
		t.Error("entry should be removed from map")
	}
}

func TestUpperManager_RemoveMissing(t *testing.T) {
	mgr := newTestUpperManager(t)
	if err := mgr.Remove("nonexistent"); err == nil {
		t.Error("expected error for nonexistent session")
	}
}

func TestUpperManager_RemoveFailureRemainsTrackedForGC(t *testing.T) {
	mgr := newTestUpperManager(t)
	id, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	removeErr := errors.New("transient remove failure")
	mgr.removeAll = func(string) error { return removeErr }

	if err := mgr.Remove(id); !errors.Is(err, removeErr) {
		t.Fatalf("Remove error = %v, want %v", err, removeErr)
	}
	mgr.mu.Lock()
	entry := mgr.entries[id]
	mgr.mu.Unlock()
	if entry == nil {
		t.Fatal("failed removal must remain tracked")
	}
	if entry.InUse {
		t.Fatal("failed removal must be released for a later GC retry")
	}
	if _, err := os.Stat(filepath.Dir(upper)); err != nil {
		t.Fatalf("failed removal unexpectedly removed upper: %v", err)
	}

	mgr.removeAll = os.RemoveAll
	freed, err := mgr.CollectWithErrors()
	if err != nil {
		t.Fatal(err)
	}
	if len(freed) != 1 || freed[0] != id {
		t.Fatalf("CollectWithErrors freed %v, want [%s]", freed, id)
	}
}

func TestUpperManager_CollectWithErrorsRetainsFailureForRetry(t *testing.T) {
	mgr := newTestUpperManager(t)
	id, _, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	mgr.Release(id)

	removeErr := errors.New("transient collect failure")
	mgr.removeAll = func(string) error { return removeErr }
	freed, err := mgr.CollectWithErrors()
	if len(freed) != 0 {
		t.Fatalf("CollectWithErrors freed %v after removal failure", freed)
	}
	if !errors.Is(err, removeErr) {
		t.Fatalf("CollectWithErrors error = %v, want %v", err, removeErr)
	}
	mgr.mu.Lock()
	_, tracked := mgr.entries[id]
	mgr.mu.Unlock()
	if !tracked {
		t.Fatal("failed collection removed the entry from tracking")
	}

	mgr.removeAll = os.RemoveAll
	freed, err = mgr.CollectWithErrors()
	if err != nil {
		t.Fatal(err)
	}
	if len(freed) != 1 || freed[0] != id {
		t.Fatalf("retry freed %v, want [%s]", freed, id)
	}
}

func TestUpperManager_Collect(t *testing.T) {
	mgr := newTestUpperManager(t)

	id1, upper1, _, _ := mgr.Allocate()
	_, upper2, _, _ := mgr.Allocate()

	mgr.Release(id1)
	// id2 stays InUse.

	freed := mgr.Collect()
	if len(freed) != 1 {
		t.Fatalf("Collect freed %d entries, want 1", len(freed))
	}
	if freed[0] != id1 {
		t.Errorf("freed id = %q, want %q", freed[0], id1)
	}

	upperParent1 := filepath.Dir(upper1)
	if _, err := os.Stat(upperParent1); !os.IsNotExist(err) {
		t.Error("freed upper should be removed")
	}

	if _, err := os.Stat(upper2); os.IsNotExist(err) {
		t.Error("in-use upper should not be removed")
	}
}

func TestUpperManager_Usage(t *testing.T) {
	mgr := newTestUpperManager(t)

	usage, err := mgr.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if usage != 0 {
		t.Errorf("empty usage = %d, want 0", usage)
	}

	_, upper, _, _ := mgr.Allocate()
	if err := os.WriteFile(filepath.Join(upper, "test.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	usage, err = mgr.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if usage < 5 {
		t.Errorf("usage = %d, want at least 5", usage)
	}
}

func TestDirSize(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}

	size, err := dirSize(dir)
	if err != nil {
		t.Fatal(err)
	}
	if size < 10 { // 5 + 5
		t.Errorf("dirSize = %d, want at least 10", size)
	}
}

func TestNewSessionID(t *testing.T) {
	id := newSessionID()
	if len(id) != 32 {
		t.Errorf("session ID length = %d, want 32", len(id))
	}
}

func TestUpperManager_AllocateLimitExceeded(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}

	// Allocate and write enough data to exceed the 100-byte limit.
	_, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "big.bin"), make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Usage(); err != nil {
		t.Fatal(err)
	}

	_, _, _, err = mgr.Allocate()
	if err == nil {
		t.Fatal("expected error when upper limit exceeded")
	}
	if !errors.Is(err, ErrUpperLimitExceeded) {
		t.Errorf("got %v, want ErrUpperLimitExceeded", err)
	}
}

func TestUpperManager_AllocateNoLimitWhenZero(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 0)
	if err != nil {
		t.Fatal(err)
	}

	// maxBytes=0 means no limit. Allocation should always succeed.
	_, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "big.bin"), make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _, _, err = mgr.Allocate()
	if err != nil {
		t.Errorf("unexpected error with maxBytes=0: %v", err)
	}
}

func newTestUpperManager(t *testing.T) *UpperManager {
	t.Helper()
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 8<<30)
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

func TestAllocateSessionDir(t *testing.T) {
	mgr := newTestUpperManager(t)

	id, err := mgr.AllocateSessionDir()
	if err != nil {
		t.Fatal(err)
	}
	if !validSessionID(id) {
		t.Fatalf("AllocateSessionDir id = %q, want a valid session id", id)
	}

	tmpDir := mgr.TmpDir(id)
	info, err := os.Stat(tmpDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("tmp dir %s missing: %v", tmpDir, err)
	}
	sessionDir := filepath.Dir(tmpDir)
	for _, name := range []string{"upper", "work"} {
		if _, err := os.Stat(filepath.Join(sessionDir, name)); !os.IsNotExist(err) {
			t.Errorf("pair-less session dir should not hold %q: %v", name, err)
		}
	}

	// Remove tears down the whole session subtree and retires the record.
	if err := mgr.Remove(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Errorf("session dir survived Remove: %v", err)
	}
}

func TestAllocateSessionDir_ReleasedEntryCollects(t *testing.T) {
	mgr := newTestUpperManager(t)

	id, err := mgr.AllocateSessionDir()
	if err != nil {
		t.Fatal(err)
	}
	mgr.Release(id)

	// A released pair-less entry still collects cleanly.
	freed := mgr.Collect()
	if len(freed) != 1 || freed[0] != id {
		t.Fatalf("Collect freed = %v, want [%s]", freed, id)
	}
}

func TestAllocateN_CreatesTmpDir(t *testing.T) {
	mgr := newTestUpperManager(t)

	id, pairs, err := mgr.AllocateN(2)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mgr.TmpDir(id))
	if err != nil || !info.IsDir() {
		t.Fatalf("AllocateN session missing tmp dir: %v", err)
	}
	for _, pair := range pairs {
		if pair.UpperDir == mgr.TmpDir(id) || pair.WorkDir == mgr.TmpDir(id) {
			t.Fatal("tmp dir must not collide with upper/work pairs")
		}
	}
}

func TestAllocateTmpDirWorldWritableSticky(t *testing.T) {
	mgr := newTestUpperManager(t)

	for _, tc := range []struct {
		name  string
		alloc func() (string, error)
	}{
		{"allocate_session_dir", func() (string, error) { return mgr.AllocateSessionDir() }},
		{"allocate_n", func() (string, error) {
			id, _, err := mgr.AllocateN(1)
			return id, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := tc.alloc()
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(mgr.TmpDir(id))
			if err != nil {
				t.Fatal(err)
			}
			if perm := info.Mode().Perm(); perm != 0o777 {
				t.Fatalf("tmp dir perm = %#o, want 777", perm)
			}
			if info.Mode()&os.ModeSticky == 0 {
				t.Fatal("tmp dir must be sticky")
			}
		})
	}
}

func TestUsageCountsTmpDir(t *testing.T) {
	mgr := newTestUpperManager(t)

	id, err := mgr.AllocateSessionDir()
	if err != nil {
		t.Fatal(err)
	}
	before, err := mgr.Usage()
	if err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(mgr.TmpDir(id), "payload.bin")
	if err := os.WriteFile(payload, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := mgr.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if after-before < 1024 {
		t.Fatalf("usage grew by %d bytes, want >= 1024 (tmp dir must count)", after-before)
	}
}

func TestUpperManager_AllocateDoesNotBlockOnUsageWalk(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}

	var nowMu sync.Mutex
	curTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mgr.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curTime
	}

	if _, _, _, err := mgr.Allocate(); err != nil {
		t.Fatal(err)
	}

	scanStarted := make(chan struct{})
	releaseScan := make(chan struct{})
	var scanCalls atomic.Int32
	var startOnce sync.Once
	mgr.dirSizeFn = func(path string) (int64, error) {
		scanCalls.Add(1)
		startOnce.Do(func() { close(scanStarted) })
		<-releaseScan
		return 150, nil
	}

	// Expire the usage cache so the next Allocate triggers a background refresh.
	nowMu.Lock()
	curTime = curTime.Add(defaultUsageCacheTTL + time.Second)
	nowMu.Unlock()

	// Concurrent allocations must not wait for the blocked scan and must share
	// a single in-flight refresh (singleflight).
	const workers = 5
	errCh := make(chan error, workers)
	for range workers {
		go func() {
			_, _, _, allocErr := mgr.Allocate()
			errCh <- allocErr
		}()
	}
	for range workers {
		select {
		case allocErr := <-errCh:
			if allocErr != nil {
				t.Fatalf("concurrent Allocate() failed while scan blocked: %v", allocErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Allocate() blocked on in-flight usage scan")
		}
	}

	select {
	case <-scanStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected background usage refresh to start")
	}

	// Before the scan finishes, only the single in-flight scan should have
	// entered dirSizeFn (blocked on its first directory).
	if got := scanCalls.Load(); got != 1 {
		t.Fatalf("in-flight dirSizeFn calls = %d, want 1 (singleflight)", got)
	}

	close(releaseScan)
	waitUsageRefresh(mgr)

	// After the background refresh commits >= maxBytes, the next allocation is rejected.
	if _, _, _, err := mgr.Allocate(); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("Allocate() after refresh = %v, want ErrUpperLimitExceeded", err)
	}
}

func waitUsageRefresh(m *UpperManager) {
	m.mu.Lock()
	done := m.usageRefreshDone
	m.mu.Unlock()
	if done != nil {
		<-done
	}
}

func TestUpperManager_RemoveDoesNotBlockAllocate(t *testing.T) {
	mgr := newTestUpperManager(t)
	id1, _, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}

	removeEntered := make(chan struct{})
	releaseRemove := make(chan struct{})
	var removeCalls atomic.Int32
	mgr.removeAll = func(path string) error {
		removeCalls.Add(1)
		close(removeEntered)
		<-releaseRemove
		return os.RemoveAll(path)
	}

	removeDone := make(chan error, 1)
	go func() {
		removeDone <- mgr.Remove(id1)
	}()

	select {
	case <-removeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Remove() did not enter removeAll")
	}

	// Allocate, AllocateSessionDir, and CollectWithErrors must not block while
	// Remove() is executing os.RemoveAll outside m.mu.
	allocDone := make(chan error, 1)
	go func() {
		_, _, _, err := mgr.Allocate()
		if err != nil {
			allocDone <- err
			return
		}
		_, err = mgr.AllocateSessionDir()
		allocDone <- err
	}()
	select {
	case err := <-allocDone:
		if err != nil {
			t.Fatalf("allocation during Remove() failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Allocate() blocked while Remove() ran os.RemoveAll")
	}

	// Concurrent CollectWithErrors must skip the in-flight cleaning entry.
	freed, err := mgr.CollectWithErrors()
	if err != nil {
		t.Fatalf("CollectWithErrors() during Remove(): %v", err)
	}
	if len(freed) != 0 {
		t.Fatalf("CollectWithErrors() freed %v while Remove() in flight, want empty", freed)
	}

	close(releaseRemove)
	if err := <-removeDone; err != nil {
		t.Fatalf("Remove() failed: %v", err)
	}
	if got := removeCalls.Load(); got != 1 {
		t.Fatalf("removeAll calls = %d, want 1", got)
	}
}

func TestUpperManager_RemoveWaitsForConcurrentCollect(t *testing.T) {
	mgr := newTestUpperManager(t)
	id, _, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	mgr.Release(id)

	collectEntered := make(chan struct{})
	releaseCollect := make(chan struct{})
	var removeCalls atomic.Int32
	mgr.removeAll = func(path string) error {
		removeCalls.Add(1)
		close(collectEntered)
		<-releaseCollect
		return os.RemoveAll(path)
	}

	collectDone := make(chan []string, 1)
	go func() {
		collectDone <- mgr.Collect()
	}()

	select {
	case <-collectEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Collect() did not enter removeAll")
	}

	// Flip InUse as a deterministic rendezvous flag: Collect() has already
	// claimed the entry and is blocked in removeAll, while Remove() resets
	// InUse=false and grabs cleanDone in the same m.mu critical section before
	// waiting on cleanDone.
	mgr.mu.Lock()
	mgr.entries[id].InUse = true
	mgr.mu.Unlock()

	removeDone := make(chan error, 1)
	go func() {
		removeDone <- mgr.Remove(id)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		mgr.mu.Lock()
		entered := !mgr.entries[id].InUse
		mgr.mu.Unlock()
		if entered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Remove() did not enter cleanup wait")
		}
		time.Sleep(time.Millisecond)
	}

	select {
	case err := <-removeDone:
		t.Fatalf("Remove() returned prematurely before Collect() finished: %v", err)
	default:
	}

	close(releaseCollect)
	freed := <-collectDone
	if len(freed) != 1 || freed[0] != id {
		t.Fatalf("Collect() freed %v, want [%s]", freed, id)
	}
	if err := <-removeDone; err != nil {
		t.Fatalf("Remove() waiting on concurrent Collect() returned %v, want nil", err)
	}
	if got := removeCalls.Load(); got != 1 {
		t.Fatalf("removeAll calls = %d, want 1", got)
	}
}

func TestUpperManager_RemoveSubtractsCachedUsageImmediately(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}

	id1, upper1, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	_, upper2, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper1, "big.bin"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper2, "small.bin"), make([]byte, 20), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Usage(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := mgr.Allocate(); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("Allocate() before Remove = %v, want ErrUpperLimitExceeded", err)
	}

	// Removing the heavy session immediately subtracts its cached usage so the
	// next allocation succeeds without waiting for a rescan.
	if err := mgr.Remove(id1); err != nil {
		t.Fatal(err)
	}
	id3, _, _, err := mgr.Allocate()
	if err != nil {
		t.Fatalf("Allocate() immediately after Remove = %v, want nil", err)
	}
	if id3 == "" {
		t.Fatal("expected non-empty session ID")
	}
	waitUsageRefresh(mgr)
}

func TestUpperManager_InFlightUsageIgnoresRemovedEntry(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}

	id1, upper1, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	_, upper2, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper1, "big.bin"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper2, "small.bin"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}

	scanEntered := make(chan struct{})
	releaseScan := make(chan struct{})
	var enteredOnce sync.Once
	mgr.dirSizeFn = func(path string) (int64, error) {
		enteredOnce.Do(func() {
			close(scanEntered)
			<-releaseScan
		})
		return dirSize(path)
	}

	mgr.RefreshUsageAsync()
	<-scanEntered

	// Remove id1 while the background scan has already snapshotted it.
	if err := mgr.Remove(id1); err != nil {
		t.Fatal(err)
	}
	close(releaseScan)
	waitUsageRefresh(mgr)

	// The committed cache must neither report ENOENT for the removed session
	// nor re-add its deleted bytes.
	if _, _, _, err := mgr.Allocate(); err != nil {
		t.Fatalf("Allocate() after concurrent Remove during scan = %v, want nil", err)
	}
	waitUsageRefresh(mgr)
}

func TestUpperManager_InFlightCleanupRetainsQuotaUntilSuccess(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}

	id1, upper1, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper1, "big.bin"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Usage(); err != nil {
		t.Fatal(err)
	}

	removeEntered := make(chan struct{})
	releaseRemove := make(chan struct{})
	removeErr := errors.New("busy mount")
	mgr.removeAll = func(string) error {
		close(removeEntered)
		<-releaseRemove
		return removeErr
	}

	removeDone := make(chan error, 1)
	go func() {
		removeDone <- mgr.Remove(id1)
	}()
	<-removeEntered

	// While cleanup is in flight, Usage() and Allocate() must still account for
	// the entry's cached bytes instead of restoring admission prematurely.
	usage, err := mgr.Usage()
	if err != nil {
		t.Fatalf("Usage() during in-flight cleanup = %v", err)
	}
	if usage < 200 {
		t.Fatalf("Usage() during in-flight cleanup = %d, want >= 200", usage)
	}
	if _, _, _, err := mgr.Allocate(); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("Allocate() during in-flight cleanup = %v, want ErrUpperLimitExceeded", err)
	}
	waitUsageRefresh(mgr)

	// After the cleanup fails, bytes must remain accounted for and admission
	// must stay rejected until a retry actually succeeds.
	close(releaseRemove)
	if err := <-removeDone; !errors.Is(err, removeErr) {
		t.Fatalf("Remove() error = %v, want %v", err, removeErr)
	}
	if _, _, _, err := mgr.Allocate(); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("Allocate() after failed cleanup = %v, want ErrUpperLimitExceeded", err)
	}
	waitUsageRefresh(mgr)

	// Once GC retries and succeeds, admission is restored immediately.
	mgr.removeAll = os.RemoveAll
	freed, err := mgr.CollectWithErrors()
	if err != nil {
		t.Fatalf("CollectWithErrors() retry = %v", err)
	}
	if len(freed) != 1 || freed[0] != id1 {
		t.Fatalf("CollectWithErrors() freed %v, want [%s]", freed, id1)
	}
	if _, _, _, err := mgr.Allocate(); err != nil {
		t.Fatalf("Allocate() after successful cleanup retry = %v, want nil", err)
	}
}

func TestUpperManager_InFlightScanPreservesNewAllocationAndMidScanCleanupFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 1000)
	if err != nil {
		t.Fatal(err)
	}

	id1, upper1, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	_, upper2, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper1, "heavy.bin"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper2, "light.bin"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Usage(); err != nil {
		t.Fatal(err)
	}

	// Hold id1 in cleaning state so the next snapshot skips scanning id1 and
	// relies on its cached bytes.
	removeEntered := make(chan struct{})
	releaseRemove := make(chan struct{})
	removeErr := errors.New("transient remove error")
	mgr.removeAll = func(string) error {
		close(removeEntered)
		<-releaseRemove
		return removeErr
	}
	removeDone := make(chan error, 1)
	go func() {
		removeDone <- mgr.Remove(id1)
	}()
	<-removeEntered

	// Start a background scan and pause it while scanning id2.
	scanEntered := make(chan struct{})
	releaseScan := make(chan struct{})
	var scanOnce sync.Once
	mgr.dirSizeFn = func(path string) (int64, error) {
		scanOnce.Do(func() {
			close(scanEntered)
			<-releaseScan
		})
		return dirSize(path)
	}
	mgr.RefreshUsageAsync()
	<-scanEntered

	// While the scan is in flight:
	// 1. Allocate id3 after the snapshot (!wasScanned && !hasPrev branch).
	id3, _, _, err := mgr.Allocate()
	if err != nil {
		t.Fatalf("Allocate() during in-flight scan = %v", err)
	}
	if id3 == "" {
		t.Fatal("expected non-empty id3")
	}
	// 2. Fail id1's cleanup so cleaning flips back to false mid-scan
	//    (!wasScanned && hasPrev branch + markUsageStaleLocked at current seq).
	close(releaseRemove)
	if err := <-removeDone; !errors.Is(err, removeErr) {
		t.Fatalf("Remove(id1) = %v, want %v", err, removeErr)
	}

	// Let the earlier scan commit and verify it preserves id1's cached bytes
	// and does not clear the stale flag set by the mid-scan cleanup failure.
	close(releaseScan)
	waitUsageRefresh(mgr)

	mgr.mu.Lock()
	gotBytes := mgr.usageBytes
	gotStale := mgr.usageStale
	_, hasID1 := mgr.usageByEntry[id1]
	_, hasID3 := mgr.usageByEntry[id3]
	mgr.mu.Unlock()

	if gotBytes < 210 {
		t.Fatalf("cached usageBytes = %d, want >= 210 (must retain failed cleanup bytes)", gotBytes)
	}
	if !gotStale {
		t.Fatal("usageStale was cleared by an earlier-started scan after mid-scan cleanup failure")
	}
	if !hasID1 {
		t.Fatal("failed cleanup entry lost its usageByEntry record")
	}
	if !hasID3 {
		t.Fatal("newly allocated entry missing from usageByEntry after commit")
	}
}

func TestUpperManager_InFlightCleanupWithoutPriorCacheScansRemainingBytes(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 100)
	if err != nil {
		t.Fatal(err)
	}

	id1, upper1, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper1, "big.bin"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	// Do not call Usage() first: id1 has no cached entry in usageByEntry yet.

	removeEntered := make(chan struct{})
	releaseRemove := make(chan struct{})
	mgr.removeAll = func(path string) error {
		close(removeEntered)
		<-releaseRemove
		return os.RemoveAll(path)
	}

	removeDone := make(chan error, 1)
	go func() {
		removeDone <- mgr.Remove(id1)
	}()
	<-removeEntered

	// Scanning while cleaning with no prior cache must still count the
	// unremoved bytes and keep the snapshot stale until cleanup succeeds.
	usage, err := mgr.Usage()
	if err != nil {
		t.Fatalf("Usage() during uncached cleanup = %v", err)
	}
	if usage < 200 {
		t.Fatalf("Usage() during uncached cleanup = %d, want >= 200", usage)
	}
	mgr.mu.Lock()
	stale := mgr.usageStale
	mgr.mu.Unlock()
	if !stale {
		t.Fatal("usageStale should remain true while cleanup is still in flight")
	}
	if _, _, _, err := mgr.Allocate(); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("Allocate() during uncached cleanup = %v, want ErrUpperLimitExceeded", err)
	}
	waitUsageRefresh(mgr)

	close(releaseRemove)
	if err := <-removeDone; err != nil {
		t.Fatalf("Remove(id1) = %v, want nil", err)
	}
	if _, _, _, err := mgr.Allocate(); err != nil {
		t.Fatalf("Allocate() after cleanup succeeded = %v, want nil", err)
	}
}

func TestDirSize_SymlinksDeepNestingAndFileRoot(t *testing.T) {
	root := t.TempDir()

	// Regular file + nested file.
	if err := os.WriteFile(filepath.Join(root, "top.bin"), make([]byte, 12), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "nested.bin"), make([]byte, 30), 0o600); err != nil {
		t.Fatal(err)
	}

	// Symlink to a directory (including a cycle back to root) must NOT be followed.
	linkPath := filepath.Join(sub, "loop")
	if err := os.Symlink(root, linkPath); err != nil {
		t.Fatal(err)
	}
	linkInfo, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatal(err)
	}

	got, err := dirSize(root)
	if err != nil {
		t.Fatalf("dirSize(root) = %v", err)
	}
	want := int64(12 + 30 + linkInfo.Size())
	if got != want {
		t.Fatalf("dirSize(root) = %d, want %d", got, want)
	}

	// Single regular file as root.
	fileSize, err := dirSize(filepath.Join(root, "top.bin"))
	if err != nil || fileSize != 12 {
		t.Fatalf("dirSize(file) = (%d, %v), want (12, nil)", fileSize, err)
	}

	// Deep nesting exceeding dirSizeMaxOpenDepth.
	deepRoot := t.TempDir()
	cur := deepRoot
	for range 140 {
		cur = filepath.Join(cur, "d")
		if err := os.Mkdir(cur, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cur, "leaf.bin"), make([]byte, 77), 0o600); err != nil {
		t.Fatal(err)
	}
	deepGot, err := dirSize(deepRoot)
	if err != nil || deepGot != 77 {
		t.Fatalf("dirSize(deepRoot) = (%d, %v), want (77, nil)", deepGot, err)
	}
}

func TestUpperManager_CheckWriteBudget(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 1000)
	if err != nil {
		t.Fatal(err)
	}
	_, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "seed.bin"), make([]byte, 700), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Usage(); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(upper, "target.bin")
	// Fits: 700 + 250 = 950 <= 1000.
	if _, err := mgr.CheckWriteBudget(target, 250); err != nil {
		t.Fatalf("write within budget rejected: %v", err)
	}
	// Over: 700 + 400 = 1100 > 1000.
	if _, err := mgr.CheckWriteBudget(target, 400); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("got %v, want ErrUpperLimitExceeded", err)
	}
	// Replacement is counted net: 700 - 700 + 300 = 300 <= 1000.
	replaced, err := mgr.CheckWriteBudget(filepath.Join(upper, "seed.bin"), 300)
	if err != nil {
		t.Fatalf("shrinking replacement rejected: %v", err)
	}
	if replaced != 700 {
		t.Fatalf("replaced size = %d, want 700", replaced)
	}
	// Exact fit is allowed: 700 - 700 + 1000 = 1000, not > 1000.
	if _, err := mgr.CheckWriteBudget(filepath.Join(upper, "seed.bin"), 1000); err != nil {
		t.Fatalf("exact-fit write rejected: %v", err)
	}

	// maxBytes=0 disables the check entirely.
	mgr0, err := NewUpperManager(filepath.Join(t.TempDir(), "isolation"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr0.CheckWriteBudget(filepath.Join(t.TempDir(), "any"), 1<<20); err != nil {
		t.Fatalf("maxBytes=0 must disable the check: %v", err)
	}
}

func TestUpperManager_CheckWriteBudgetFailsClosedOnWalkError(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 1000)
	if err != nil {
		t.Fatal(err)
	}
	_, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	// Invalidate the empty allocation snapshot so the next check must scan.
	mgr.mu.Lock()
	mgr.usageValid = false
	mgr.mu.Unlock()

	// Replace the root with a regular file: the usage walk now fails with
	// ENOTDIR (not ErrNotExist), which must reject the mediated write.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CheckWriteBudget(filepath.Join(upper, "x.bin"), 5000); err == nil {
		t.Fatal("walk failure must fail closed")
	}
}

func TestUpperManager_CheckWriteBudgetReusesUsageSnapshot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 1000)
	if err != nil {
		t.Fatal(err)
	}
	_, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	mgr.usageValid = false
	mgr.mu.Unlock()

	scans := 0
	mgr.dirSizeFn = func(path string) (int64, error) {
		if filepath.Base(path) == "upper" {
			scans++
		}
		return dirSize(path)
	}
	target := filepath.Join(upper, "target.bin")
	if _, err := mgr.CheckWriteBudget(target, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CheckWriteBudget(target, 100); err != nil {
		t.Fatal(err)
	}
	if scans != 1 {
		t.Fatalf("usage scans = %d, want 1 for repeated checks", scans)
	}

	// Recorded writes update the snapshot without rescanning.
	mgr.RecordMediatedWrite(1000)
	if _, err := mgr.CheckWriteBudget(target, 1); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("got %v, want ErrUpperLimitExceeded after recorded write", err)
	}
	if scans != 1 {
		t.Fatalf("usage scans = %d, want 1 after recorded write", scans)
	}
}

func TestUpperManager_CheckStreamingBudget(t *testing.T) {
	root := filepath.Join(t.TempDir(), "isolation")
	mgr, err := NewUpperManager(root, 1000)
	if err != nil {
		t.Fatal(err)
	}
	_, upper, _, err := mgr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(upper, "full.bin")
	if err := os.WriteFile(full, make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Usage(); err != nil {
		t.Fatal(err)
	}

	// At the limit with nothing to replace: a streaming write must be refused.
	if _, err := mgr.CheckStreamingBudget(filepath.Join(upper, "new.bin")); !errors.Is(err, ErrUpperLimitExceeded) {
		t.Fatalf("got %v, want ErrUpperLimitExceeded", err)
	}
	// Replacing the full file frees the budget: allowed.
	if replaced, err := mgr.CheckStreamingBudget(full); err != nil {
		t.Fatalf("budget-freeing replacement rejected: %v", err)
	} else if replaced != 1000 {
		t.Fatalf("replaced size = %d, want 1000", replaced)
	}

	// maxBytes=0 disables the check entirely.
	mgr0, err := NewUpperManager(filepath.Join(t.TempDir(), "isolation"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr0.CheckStreamingBudget(filepath.Join(t.TempDir(), "any")); err != nil {
		t.Fatalf("maxBytes=0 must disable the check: %v", err)
	}
}
