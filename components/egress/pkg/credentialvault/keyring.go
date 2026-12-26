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

package credentialvault

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/internal/safego"
)

const (
	// VaultKeyBytes is the required raw AES-256 KEK/DEK length in bytes.
	VaultKeyBytes = 32
	// MaxVaultKeyringKeys caps the number of active + retained decrypt keys in a keyring.
	MaxVaultKeyringKeys = 32
	// DefaultVaultKeyringReloadInterval is the background polling cadence for
	// mounted Kubernetes Secret keyring updates.
	DefaultVaultKeyringReloadInterval = 15 * time.Second

	maxVaultKeyringFileBytes = 64 << 10
)

var vaultKeyIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

type keyringDocument struct {
	ActiveKid string            `json:"activeKid"`
	Keys      map[string]string `json:"keys"`
}

// Keyring is an immutable snapshot of pool-scoped AES-256 KEKs indexed by kid
// (OSEP-0040). ActiveKid selects the wrapping key for new seals; all entries in
// keys remain valid for decrypting historical ciphertexts during key rotation.
type Keyring struct {
	activeKid  string
	keys       map[string][VaultKeyBytes]byte
	sortedKids []string
}

// NewKeyring validates and constructs an immutable Keyring from raw 32-byte keys.
func NewKeyring(activeKid string, rawKeys map[string][]byte) (*Keyring, error) {
	if len(rawKeys) < 1 || len(rawKeys) > MaxVaultKeyringKeys {
		return nil, fmt.Errorf("vault keyring must contain between 1 and %d keys (got %d)", MaxVaultKeyringKeys, len(rawKeys))
	}
	if !vaultKeyIDPattern.MatchString(activeKid) {
		return nil, fmt.Errorf("vault keyring activeKid %q must match %s", activeKid, vaultKeyIDPattern.String())
	}
	keys := make(map[string][VaultKeyBytes]byte, len(rawKeys))
	kids := make([]string, 0, len(rawKeys))
	for kid, raw := range rawKeys {
		if !vaultKeyIDPattern.MatchString(kid) {
			return nil, fmt.Errorf("vault keyring kid %q must match %s", kid, vaultKeyIDPattern.String())
		}
		if len(raw) != VaultKeyBytes {
			return nil, fmt.Errorf("vault keyring key %q must be %d bytes (got %d)", kid, VaultKeyBytes, len(raw))
		}
		var fixed [VaultKeyBytes]byte
		copy(fixed[:], raw)
		keys[kid] = fixed
		kids = append(kids, kid)
	}
	if _, ok := keys[activeKid]; !ok {
		return nil, fmt.Errorf("vault keyring activeKid %q is not present in keys", activeKid)
	}
	sort.Strings(kids)
	return &Keyring{
		activeKid:  activeKid,
		keys:       keys,
		sortedKids: kids,
	}, nil
}

// ParseKeyring strictly decodes and validates a keyring JSON document.
func ParseKeyring(data []byte) (*Keyring, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("vault keyring JSON is empty")
	}
	var doc keyringDocument
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode vault keyring JSON: %w", err)
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("vault keyring JSON contains trailing data")
	}
	if len(doc.Keys) < 1 || len(doc.Keys) > MaxVaultKeyringKeys {
		return nil, fmt.Errorf("vault keyring must contain between 1 and %d keys (got %d)", MaxVaultKeyringKeys, len(doc.Keys))
	}
	rawKeys := make(map[string][]byte, len(doc.Keys))
	for kid, encoded := range doc.Keys {
		decoded, err := decodeBase64Key(encoded)
		if err != nil {
			return nil, fmt.Errorf("vault keyring key %q: %w", kid, err)
		}
		rawKeys[kid] = decoded
	}
	return NewKeyring(doc.ActiveKid, rawKeys)
}

func decodeBase64Key(encoded string) ([]byte, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return nil, fmt.Errorf("key material is empty")
	}
	if strings.ContainsRune(trimmed, '=') {
		raw, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid base64: %w", err)
		}
		return raw, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid base64: %w", err)
	}
	return raw, nil
}

// LoadKeyringFile reads and validates a keyring JSON file from disk.
func LoadKeyringFile(path string) (*Keyring, error) {
	raw, err := readKeyringFile(path)
	if err != nil {
		return nil, err
	}
	return ParseKeyring(raw)
}

func readKeyringFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open vault keyring file %q: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxVaultKeyringFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read vault keyring file %q: %w", path, err)
	}
	if len(data) > maxVaultKeyringFileBytes {
		return nil, fmt.Errorf("vault keyring file %q exceeds %d bytes", path, maxVaultKeyringFileBytes)
	}
	return data, nil
}

// ActiveKid returns the active key ID used for new seals.
func (k *Keyring) ActiveKid() string {
	if k == nil {
		return ""
	}
	return k.activeKid
}

// ActiveKey returns the active (kid, KEK) pair used for new seals.
func (k *Keyring) ActiveKey() (string, [VaultKeyBytes]byte) {
	if k == nil {
		return "", [VaultKeyBytes]byte{}
	}
	return k.activeKid, k.keys[k.activeKid]
}

// Key looks up a decrypt KEK by kid.
func (k *Keyring) Key(kid string) ([VaultKeyBytes]byte, bool) {
	if k == nil {
		return [VaultKeyBytes]byte{}, false
	}
	v, ok := k.keys[kid]
	return v, ok
}

// KeyIDs returns a sorted copy of all loaded non-sensitive key IDs.
func (k *Keyring) KeyIDs() []string {
	if k == nil || len(k.sortedKids) == 0 {
		return nil
	}
	out := make([]string, len(k.sortedKids))
	copy(out, k.sortedKids)
	return out
}

type keyringFileSig struct {
	resolvedPath string
	dataTarget   string
	info         os.FileInfo
	statErr      bool
}

func captureKeyringFileSig(path string) keyringFileSig {
	sig := keyringFileSig{}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		sig.resolvedPath = resolved
	}
	if dataTarget, err := filepath.EvalSymlinks(filepath.Join(filepath.Dir(path), "..data")); err == nil {
		sig.dataTarget = dataTarget
	}
	info, err := os.Stat(path)
	if err != nil {
		sig.statErr = true
		return sig
	}
	sig.info = info
	return sig
}

func (a keyringFileSig) equal(b keyringFileSig) bool {
	if a.statErr || b.statErr {
		return false
	}
	if a.resolvedPath != b.resolvedPath || a.dataTarget != b.dataTarget {
		return false
	}
	if a.info == nil || b.info == nil {
		return false
	}
	return os.SameFile(a.info, b.info) &&
		a.info.Size() == b.info.Size() &&
		a.info.ModTime().Equal(b.info.ModTime())
}

// KeyringWatcher maintains a live, hot-reloadable Keyring backed by a mounted
// JSON file (typically a Kubernetes Secret volume whose ..data symlink swaps
// atomically). Startup loading is fail-closed; live reload failures keep the
// last-known-good Keyring active and surface ReloadError().
type KeyringWatcher struct {
	path string

	current   atomic.Pointer[Keyring]
	reloadErr atomic.Pointer[string]

	mu                sync.Mutex
	lastSig           keyringFileSig
	lastAttemptSig    keyringFileSig
	lastHash          [sha256.Size]byte
	lastLogErr        string
	onActiveKeyChange func(*Keyring)
	onKeyringChange   func(kr *Keyring, activeKeyChanged bool)
}

// NewKeyringWatcher loads and validates the keyring file at path. Any missing,
// unreadable, or malformed file fails immediately (fail-closed startup).
func NewKeyringWatcher(path string) (*KeyringWatcher, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("vault keyring file path is empty")
	}
	// Capture the file/symlink signature before reading so a concurrent
	// kubelet ..data swap during startup leaves lastAttemptSig older than
	// the new revision rather than caching the new signature with old bytes.
	sig := captureKeyringFileSig(path)
	raw, err := readKeyringFile(path)
	if err != nil {
		return nil, err
	}
	kr, err := ParseKeyring(raw)
	if err != nil {
		return nil, fmt.Errorf("parse vault keyring file %q: %w", path, err)
	}
	w := &KeyringWatcher{
		path:           path,
		lastSig:        sig,
		lastAttemptSig: sig,
		lastHash:       sha256.Sum256(raw),
	}
	w.current.Store(kr)
	return w, nil
}

// NewStaticKeyringWatcher wraps a pre-built immutable Keyring without disk
// watching (primarily for unit tests).
func NewStaticKeyringWatcher(kr *Keyring) (*KeyringWatcher, error) {
	if kr == nil {
		return nil, fmt.Errorf("vault keyring cannot be nil")
	}
	w := &KeyringWatcher{}
	w.current.Store(kr)
	return w, nil
}

// SetOnActiveKeyChange registers a callback invoked outside internal locks
// whenever a live hot-reload switches ActiveKid to a new value.
func (w *KeyringWatcher) SetOnActiveKeyChange(fn func(*Keyring)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.onActiveKeyChange = fn
	w.mu.Unlock()
}

// SetOnKeyringChange registers a callback invoked outside internal locks
// whenever a live hot-reload parses a changed keyring (new activeKid, added/
// removed decrypt keys, or updated key material).
func (w *KeyringWatcher) SetOnKeyringChange(fn func(kr *Keyring, activeKeyChanged bool)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.onKeyringChange = fn
	w.mu.Unlock()
}

// Start launches a periodic background reload loop that runs until ctx is
// canceled so status and health endpoints observe live Secret updates even
// when no vault mutations are in flight.
func (w *KeyringWatcher) Start(ctx context.Context, interval time.Duration) {
	if w == nil || w.path == "" {
		return
	}
	if interval <= 0 {
		interval = DefaultVaultKeyringReloadInterval
	}
	safego.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.RefreshIfChanged()
			}
		}
	})
}

// Current refreshes if the backing file or ..data symlink changed and returns
// the active Keyring (always non-nil on a constructed watcher).
func (w *KeyringWatcher) Current() *Keyring {
	if w == nil {
		return nil
	}
	w.RefreshIfChanged()
	return w.current.Load()
}

// Snapshot performs at most one change-detection refresh and returns both the
// active Keyring and any cached reload error.
func (w *KeyringWatcher) Snapshot() (*Keyring, string) {
	if w == nil {
		return nil, ""
	}
	w.RefreshIfChanged()
	return w.current.Load(), w.CachedReloadError()
}

// ReloadError refreshes if the backing file changed and returns the latest
// live hot-reload validation/read error, or "" when cleanly synced.
func (w *KeyringWatcher) ReloadError() string {
	if w == nil {
		return ""
	}
	w.RefreshIfChanged()
	return w.CachedReloadError()
}

// CachedReloadError returns the latest live hot-reload error without acquiring
// locks or performing filesystem I/O (safe for lock-free /healthz probes).
func (w *KeyringWatcher) CachedReloadError() string {
	if w == nil {
		return ""
	}
	if p := w.reloadErr.Load(); p != nil {
		return *p
	}
	return ""
}

// RefreshIfChanged checks the file/symlink signature and reloads only when
// the file or symlink target changed since the last attempt (including failed
// attempts, avoiding repeated re-parsing of an unchanged malformed file).
func (w *KeyringWatcher) RefreshIfChanged() {
	if w == nil || w.path == "" {
		return
	}
	sig := captureKeyringFileSig(w.path)
	w.mu.Lock()
	if sig.equal(w.lastAttemptSig) {
		w.mu.Unlock()
		return
	}
	_, changedKR, activeChanged, activeHook, changeHook, _ := w.reloadLocked(sig)
	w.mu.Unlock()
	if changedKR != nil {
		if activeChanged && activeHook != nil {
			activeHook(changedKR)
		}
		if changeHook != nil {
			changeHook(changedKR, activeChanged)
		}
	}
}

// ReloadNow unconditionally re-reads and validates the backing keyring file,
// preserving the last-known-good Keyring on error.
func (w *KeyringWatcher) ReloadNow() (*Keyring, error) {
	if w == nil {
		return nil, nil
	}
	if w.path == "" {
		return w.current.Load(), nil
	}
	sig := captureKeyringFileSig(w.path)
	w.mu.Lock()
	kr, changedKR, activeChanged, activeHook, changeHook, err := w.reloadLocked(sig)
	w.mu.Unlock()
	if changedKR != nil {
		if activeChanged && activeHook != nil {
			activeHook(changedKR)
		}
		if changeHook != nil {
			changeHook(changedKR, activeChanged)
		}
	}
	return kr, err
}

func (w *KeyringWatcher) reloadLocked(sig keyringFileSig) (kr *Keyring, changedKR *Keyring, activeChanged bool, activeHook func(*Keyring), changeHook func(*Keyring, bool), err error) {
	raw, readErr := readKeyringFile(w.path)
	if readErr != nil {
		// Clear lastAttemptSig on I/O errors so transient failures (e.g.,
		// EACCES or ENOENT during an atomic symlink swap) are retried on the
		// next RefreshIfChanged instead of caching the failed signature.
		w.lastAttemptSig = keyringFileSig{}
		w.recordReloadErrorLocked(readErr)
		return w.current.Load(), nil, false, nil, nil, readErr
	}
	sum := sha256.Sum256(raw)
	if w.reloadErr.Load() == nil && sum == w.lastHash {
		w.lastSig = sig
		w.lastAttemptSig = sig
		return w.current.Load(), nil, false, nil, nil, nil
	}
	parsed, parseErr := ParseKeyring(raw)
	if parseErr != nil {
		parseErr = fmt.Errorf("parse vault keyring file %q: %w", w.path, parseErr)
		w.lastAttemptSig = sig
		w.recordReloadErrorLocked(parseErr)
		return w.current.Load(), nil, false, nil, nil, parseErr
	}
	prev := w.current.Load()
	hashChanged := sum != w.lastHash
	w.current.Store(parsed)
	w.lastSig = sig
	w.lastAttemptSig = sig
	w.lastHash = sum
	w.reloadErr.Store(nil)
	if w.lastLogErr != "" {
		log.Infof("vault keyring hot-reload recovered (activeKid=%s, keys=%d)", parsed.ActiveKid(), len(parsed.sortedKids))
		w.lastLogErr = ""
	} else if prev == nil || prev.ActiveKid() != parsed.ActiveKid() || len(prev.sortedKids) != len(parsed.sortedKids) {
		log.Infof("vault keyring hot-reloaded (activeKid=%s, keys=%d)", parsed.ActiveKid(), len(parsed.sortedKids))
	}
	activeChanged = prev != nil && prev.ActiveKid() != parsed.ActiveKid()
	if hashChanged || activeChanged {
		return parsed, parsed, activeChanged, w.onActiveKeyChange, w.onKeyringChange, nil
	}
	return parsed, nil, false, nil, nil, nil
}

func (w *KeyringWatcher) recordReloadErrorLocked(err error) {
	msg := err.Error()
	w.reloadErr.Store(&msg)
	if msg != w.lastLogErr {
		w.lastLogErr = msg
		log.Errorf("vault keyring hot-reload failed (keeping last-known-good activeKid=%s): %s", w.current.Load().ActiveKid(), msg)
	}
}
