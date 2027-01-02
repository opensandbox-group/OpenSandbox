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

package fastsandbox

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// vaultFileStore is the storage seam for one subject's persisted state file
// (policy or vault); the real store is policy.AtomicPolicyFile, and tests
// substitute outcomes here. Callers serialize operations across a transaction.
type vaultFileStore interface {
	Snapshot() (*policy.PolicyFileSnapshot, error)
	SaveRaw(data []byte) (policy.FileMutationState, error)
	SaveRawNonDurable(data []byte) (policy.FileMutationState, error)
	Restore(*policy.PolicyFileSnapshot) (policy.FileMutationState, error)
	Delete() (policy.FileMutationState, error)
}

// snapshotAwareFileStore is an optional extension implemented by
// policy.AtomicPolicyFile that reuses an already-captured pre-commit snapshot
// instead of re-reading the file from disk during SaveRaw.
type snapshotAwareFileStore interface {
	SaveRawWithSnapshot(data []byte, current *policy.PolicyFileSnapshot) (policy.FileMutationState, error)
}

type snapshotReuseFileStore struct {
	vaultFileStore
	before *policy.PolicyFileSnapshot
}

func (s snapshotReuseFileStore) SaveRaw(data []byte) (policy.FileMutationState, error) {
	if aware, ok := s.vaultFileStore.(snapshotAwareFileStore); ok {
		return aware.SaveRawWithSnapshot(data, s.before)
	}
	return s.vaultFileStore.SaveRaw(data)
}

func wrapSnapshotReuse(fs vaultFileStore, before *policy.PolicyFileSnapshot) vaultFileStore {
	if _, ok := fs.(snapshotAwareFileStore); !ok || before == nil {
		return fs
	}
	return snapshotReuseFileStore{vaultFileStore: fs, before: before}
}

// nonDurableDeleteFileStore is an optional extension implemented by
// policy.AtomicPolicyFile for terminal cleanup where recorded fences already
// prevent cross-incarnation resurrection after power loss.
type nonDurableDeleteFileStore interface {
	DeleteNonDurable() (policy.FileMutationState, error)
}

func deleteFileNonDurable(fs vaultFileStore) (policy.FileMutationState, error) {
	if nd, ok := fs.(nonDurableDeleteFileStore); ok {
		return nd.DeleteNonDurable()
	}
	return fs.Delete()
}

func newFileFuncPtr(fn func(path string) (vaultFileStore, error)) uintptr {
	if fn == nil {
		return 0
	}
	return reflect.ValueOf(fn).Pointer()
}

// subjectStateDir implements the shared per-subject atomic file store, seal
// markers, bundle helpers, and path reservation checks for both policy and
// vault persistence directories.
type subjectStateDir struct {
	noun              string
	dir               string
	newFile           func(path string) (vaultFileStore, error)
	defaultNewFilePtr uintptr

	mu    sync.Mutex
	files map[subject.Subject]vaultFileStore
}

func (p *subjectStateDir) init(dir, noun string) error {
	if err := prepareStateDir(dir, noun); err != nil {
		return err
	}
	defaultFactory := func(path string) (vaultFileStore, error) { return policy.NewAtomicPolicyFile(path) }
	p.noun = noun
	p.dir = dir
	p.newFile = defaultFactory
	p.defaultNewFilePtr = newFileFuncPtr(defaultFactory)
	p.files = make(map[subject.Subject]vaultFileStore)
	return nil
}

func (p *subjectStateDir) isDefaultNewFile() bool {
	return p != nil && p.defaultNewFilePtr != 0 && newFileFuncPtr(p.newFile) == p.defaultNewFilePtr
}

func (p *subjectStateDir) openBundleForWrite(target string) (vaultFileStore, error) {
	if p.isDefaultNewFile() {
		return policy.NewAtomicBundleFile(target)
	}
	return p.newFile(target)
}

func (p *subjectStateDir) removeBundleIfPresent(target string) (policy.FileMutationState, error) {
	if p.isDefaultNewFile() {
		return policy.DeleteAtomicBundleIfPresent(target)
	}
	bundle, err := p.newFile(target)
	if err != nil {
		return policy.FileUnchanged, err
	}
	return bundle.Delete()
}

func (p *subjectStateDir) pathFor(subj subject.Subject) (string, error) {
	uid := vaultFileUID(subj)
	if !validVaultSubjectID(uid) {
		return "", fmt.Errorf("subject uid %q cannot name a %s file", uid, p.noun)
	}
	return filepath.Join(p.dir, uid+".json"), nil
}

func (p *subjectStateDir) storeFor(subj subject.Subject) (vaultFileStore, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if store, ok := p.files[subj]; ok {
		return store, nil
	}
	path, err := p.pathFor(subj)
	if err != nil {
		return nil, err
	}
	store, err := p.newFile(path)
	if err != nil {
		return nil, err
	}
	p.files[subj] = store
	return store, nil
}

func (p *subjectStateDir) purgeWithMode(subj subject.Subject, durable bool) error {
	store, err := p.storeFor(subj)
	if err != nil {
		return err
	}
	var state policy.FileMutationState
	if durable {
		state, err = store.Delete()
	} else {
		state, err = deleteFileNonDurable(store)
	}
	if err == nil || state == policy.FileUnchanged {
		p.mu.Lock()
		delete(p.files, subj)
		p.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if state == policy.FileUnknown {
		return fmt.Errorf("%s file unlink outcome uncertain", p.noun)
	}
	return p.unseal(subj)
}

func (p *subjectStateDir) markerFor(subj subject.Subject) (string, error) {
	path, err := p.pathFor(subj)
	if err != nil {
		return "", err
	}
	return path + ".sealed", nil
}

func (p *subjectStateDir) seal(subj subject.Subject) error {
	path, err := p.markerFor(subj)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte("sealed"), 0o600)
}

func (p *subjectStateDir) unseal(subj subject.Subject) error {
	path, err := p.markerFor(subj)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (p *subjectStateDir) isSealed(subj subject.Subject) bool {
	path, err := p.markerFor(subj)
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

func (p *subjectStateDir) reservesPath(path string) bool {
	return reservesPathUnder(p.dir, path)
}

// reservesPathUnder checks whether path resolves inside dir; uncomparable
// paths fail closed.
func reservesPathUnder(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// readBoundedBundle reads a driver-staged snapshot bundle up to maxBytes.
func readBoundedBundle(path string, maxBytes int64, tooLargeErr error) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, tooLargeErr
	}
	return data, nil
}

// prepareStateDir validates and prepares one per-subject state directory
// (0700, no symlink, no traversal) for the atomic file machinery.
func prepareStateDir(dir, noun string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("%s persistence directory is empty", noun)
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("%s persistence directory %q must be absolute", noun, dir)
	}
	for _, part := range strings.Split(dir, string(os.PathSeparator)) {
		if part == ".." {
			return fmt.Errorf("%s persistence directory %q must not traverse parents", noun, dir)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare %s directory %s: %w", noun, dir, err)
	}
	if info, err := os.Lstat(dir); err != nil {
		return fmt.Errorf("inspect %s directory %s: %w", noun, dir, err)
	} else if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s persistence directory %q must not be a symlink", noun, dir)
	} else if !info.IsDir() {
		return fmt.Errorf("%s persistence directory %q is not a directory", noun, dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("restrict %s directory %s: %w", noun, dir, err)
	}
	if err := restrictVolumeRoot(dir, noun); err != nil {
		return err
	}
	if err := sweepStateTempFiles(dir, noun); err != nil {
		return fmt.Errorf("sweep staged %s leftovers in %s: %w", noun, dir, err)
	}
	return nil
}

func sweepStateTempFiles(dir, noun string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, policy.AtomicTempPrefix) || !strings.HasSuffix(name, policy.AtomicTempSuffix) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("discard staged leftover %s: %w", name, err)
		}
		log.Infof("%s persistence: discarded staged leftover %s", noun, name)
	}
	return nil
}

var stateDirNames = map[string]bool{
	"vault":  true,
	"policy": true,
}

// Register both siblings before preparing either directory, including during
// early quarantine recovery. Policy and vault files share the same UID names.
func registerStateDirs(policyDir, vaultDir string) error {
	if vaultDir != "" && sameStateDir(policyDir, vaultDir) {
		return fmt.Errorf("%s must differ from %s (both resolve to %s)", constants.EnvEgressPolicyDir, constants.EnvEgressVaultDir, policyDir)
	}
	registerStateDirName(policyDir)
	registerStateDirName(vaultDir)
	return nil
}

func registerStateDirName(dir string) {
	stateDirNames[filepath.Base(filepath.Clean(dir))] = true
}

func restrictVolumeRoot(dir, noun string) error {
	parent := filepath.Dir(dir)
	info, err := os.Stat(parent)
	if err != nil {
		return fmt.Errorf("inspect %s volume root %s: %w", noun, parent, err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o022 == 0 {
		return nil
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != 0 && st.Uid != uint32(os.Geteuid()) {
		return nil
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return fmt.Errorf("list %s volume root %s: %w", noun, parent, err)
	}
	base := filepath.Base(dir)
	for _, entry := range entries {
		if entry.Name() == base || (entry.IsDir() && stateDirNames[entry.Name()]) {
			continue
		}
		log.Infof("%s persistence: volume root %s holds foreign entry %q; not restricting (fix permissions in the manifest)", noun, parent, entry.Name())
		return nil
	}
	if err := os.Chmod(parent, info.Mode().Perm()&^0o022); err != nil {
		return fmt.Errorf("restrict %s volume root %s: %w", noun, parent, err)
	}
	log.Infof("%s persistence: restricted group/world-writable volume root %s (kubelet emptyDir default)", noun, parent)
	return nil
}

// vaultFileUID strips the internal "s-" prefix: files are named <sandboxUid>.json.
func vaultFileUID(subj subject.Subject) string {
	return strings.TrimPrefix(string(subj), "s-")
}
