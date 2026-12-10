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
	"fmt"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"golang.org/x/sync/singleflight"
)

// resolverCredentialManager lazily mints ES512 JWTs per (subject, audience),
// caches them in a bounded hashicorp/golang-lru/v2 LRU, triggers singleflight
// background refresh at 12m (80% of the 15m TTL, leaving 3m overlap), and
// immediately evicts all entries for a subject on teardown.
type resolverCredentialManager struct {
	mint func(subject, audience string, now time.Time) (string, error)
	now  func() time.Time

	mu           sync.Mutex
	lru          *simplelru.LRU[credentialCacheKey, *cachedCredentialEntry]
	bySubject    map[string]map[credentialCacheKey]struct{}
	evictEpoch   map[string]uint64
	refreshGroup singleflight.Group
	refreshDone  chan struct{} // optional test hook signaled when async refresh finishes
}

const credentialCacheMaxEntries = 4096

// credentialSyncRefreshAge is the point where a cached token is too close to
// expiry (within leeway) to serve while refreshing asynchronously.
const credentialSyncRefreshAge = CredentialTTLMax - CredentialLeeway

type credentialCacheKey struct {
	subject  string
	audience string
}

type cachedCredentialEntry struct {
	jwt      string
	mintedAt time.Time
}

var _ CredentialProvider = (*resolverCredentialManager)(nil)

func newResolverCredentialManager(signer *ResolverCredentialSigner) *resolverCredentialManager {
	return newResolverCredentialManagerWithCap(signer, credentialCacheMaxEntries)
}

func newResolverCredentialManagerWithCap(signer *ResolverCredentialSigner, maxEntries int) *resolverCredentialManager {
	if maxEntries <= 0 {
		maxEntries = 1
	}
	m := &resolverCredentialManager{
		mint:       signer.Mint,
		now:        time.Now,
		bySubject:  make(map[string]map[credentialCacheKey]struct{}),
		evictEpoch: make(map[string]uint64),
	}
	// Caller always holds m.mu when mutating m.lru, so onEvict runs under m.mu.
	cache, err := simplelru.NewLRU[credentialCacheKey, *cachedCredentialEntry](maxEntries, func(key credentialCacheKey, _ *cachedCredentialEntry) {
		if subSet := m.bySubject[key.subject]; subSet != nil {
			delete(subSet, key)
			if len(subSet) == 0 {
				delete(m.bySubject, key.subject)
			}
		}
	})
	if err != nil {
		panic(fmt.Sprintf("resolver credential LRU init: %v", err))
	}
	m.lru = cache
	return m
}

// Credential returns a valid ES512 JWT for (subject, audience).
func (m *resolverCredentialManager) Credential(subject, audience string) (string, error) {
	if subject == "" || audience == "" {
		return "", fmt.Errorf("resolver credential: subject and audience must be non-empty")
	}
	now := m.now()
	key := credentialCacheKey{subject: subject, audience: audience}

	m.mu.Lock()
	if entry, ok := m.lru.Get(key); ok {
		age := now.Sub(entry.mintedAt)
		if age < credentialSyncRefreshAge {
			jwt := entry.jwt
			if age >= CredentialRefreshAge {
				epoch := m.evictEpoch[subject]
				go m.refreshAsync(key, epoch)
			}
			m.mu.Unlock()
			return jwt, nil
		}
	}
	epoch := m.evictEpoch[subject]
	m.mu.Unlock()

	// Mint outside the lock so concurrent callers for other subjects are never blocked.
	jwt, err := m.mint(subject, audience, now)
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.evictEpoch[subject] == epoch {
		m.upsertLocked(key, jwt, now)
	}
	return jwt, nil
}

func (m *resolverCredentialManager) refreshAsync(key credentialCacheKey, epoch uint64) {
	sfKey := key.subject + "\x00" + key.audience
	_, _, _ = m.refreshGroup.Do(sfKey, func() (any, error) {
		defer func() {
			if m.refreshDone != nil {
				select {
				case m.refreshDone <- struct{}{}:
				default:
				}
			}
		}()
		now := m.now()
		jwt, err := m.mint(key.subject, key.audience, now)
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.evictEpoch[key.subject] == epoch && m.lru.Contains(key) {
			m.upsertLocked(key, jwt, now)
		}
		return nil, nil
	})
}

func (m *resolverCredentialManager) upsertLocked(key credentialCacheKey, jwt string, mintedAt time.Time) {
	m.lru.Add(key, &cachedCredentialEntry{jwt: jwt, mintedAt: mintedAt})
	subSet := m.bySubject[key.subject]
	if subSet == nil {
		subSet = make(map[credentialCacheKey]struct{})
		m.bySubject[key.subject] = subSet
	}
	subSet[key] = struct{}{}
}

// EvictSubject removes every cached JWT for subject immediately (O(k) in the
// number of audiences cached for that subject).
func (m *resolverCredentialManager) EvictSubject(subject string) {
	if subject == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictEpoch[subject]++
	subSet := m.bySubject[subject]
	if len(subSet) == 0 {
		return
	}
	keys := make([]credentialCacheKey, 0, len(subSet))
	for key := range subSet {
		keys = append(keys, key)
	}
	for _, key := range keys {
		m.lru.Remove(key)
	}
}

func (m *resolverCredentialManager) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lru.Len()
}

// lazyDefaultCredentialProvider loads the process signer lazily on first TCP
// dial and swaps its memoized manager automatically if the mounted signing key
// rotates on disk or in env.
type lazyDefaultCredentialProvider struct {
	mu          sync.Mutex
	fingerprint string
	manager     *resolverCredentialManager
}

var processDefaultCredentialProvider = &lazyDefaultCredentialProvider{}

func defaultResolverCredentialProvider() CredentialProvider {
	return processDefaultCredentialProvider
}

func (p *lazyDefaultCredentialProvider) Credential(subject, audience string) (string, error) {
	signer, err := LoadResolverCredentialSigner()
	if err != nil {
		return "", err
	}
	if signer == nil {
		return "", fmt.Errorf("resolver caller-auth signing key is not configured")
	}
	fp := signer.fingerprint()
	p.mu.Lock()
	if p.manager == nil || p.fingerprint != fp {
		p.manager = newResolverCredentialManager(signer)
		p.fingerprint = fp
	}
	mgr := p.manager
	p.mu.Unlock()
	return mgr.Credential(subject, audience)
}

// EvictDefaultResolverCredentialSubject immediately drops cached JWTs for
// subject in the process-wide default credential manager (Fast Sandbox teardown).
func EvictDefaultResolverCredentialSubject(subject string) {
	processDefaultCredentialProvider.mu.Lock()
	mgr := processDefaultCredentialProvider.manager
	processDefaultCredentialProvider.mu.Unlock()
	if mgr != nil {
		mgr.EvictSubject(subject)
	}
}

// resetDefaultResolverCredentialProvider clears the memoized default manager (tests).
func resetDefaultResolverCredentialProvider() {
	processDefaultCredentialProvider.mu.Lock()
	processDefaultCredentialProvider.manager = nil
	processDefaultCredentialProvider.fingerprint = ""
	processDefaultCredentialProvider.mu.Unlock()
}
