// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package credentialvault

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"github.com/alibaba/opensandbox/egress/pkg/mitm/revision"
)

// ResolveAdmission identifies the request's pinned decision snapshot on the
// private addon socket. It never supplies the resolver's wire sandbox identity.
type ResolveAdmission struct {
	SubjectKey string            `json:"subjectKey"`
	Revision   revision.Identity `json:"revision"`
}

// ReadResolveAdmission returns nil only for legacy pull-mode requests. New
// addons never mix an admission with a clientIp selector; malformed admission
// must never downgrade to that older lookup path.
func ReadResolveAdmission(r *http.Request) (*ResolveAdmission, error) {
	if r == nil {
		return nil, nil
	}
	query := r.URL.Query()
	values, present := query["admission"]
	if !present {
		return nil, nil
	}
	invalid := errors.New("invalid resolve admission")
	if len(values) != 1 || query.Has("clientIp") || len(values[0]) > 4096 {
		return nil, invalid
	}
	fields, err := strictJSONObject([]byte(values[0]))
	if err != nil || len(fields) != 2 {
		return nil, invalid
	}
	var admission ResolveAdmission
	if admission.SubjectKey, err = decodeStrictStringField(fields, "subjectKey"); err != nil {
		return nil, invalid
	}
	fields, err = strictJSONObject(fields["revision"])
	if err != nil || len(fields) != 6 {
		return nil, invalid
	}
	for _, key := range []string{"controlGeneration", "subjectGeneration", "decisionEpoch", "vaultRevision", "policyEpoch", "digest"} {
		raw, ok := fields[key]
		if !ok || string(raw) == "null" {
			return nil, invalid
		}
	}
	if json.Unmarshal([]byte(values[0]), &admission) != nil {
		return nil, invalid
	}
	id := admission.Revision
	if id.ControlGeneration == "" || id.SubjectGeneration == "" || id.DecisionEpoch <= 0 || id.VaultRevision <= 0 || id.PolicyEpoch < 0 || !validResolveDigest(id.Digest) {
		return nil, invalid
	}
	return &admission, nil
}

func validResolveDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, c := range digest {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

type resolveSlots struct {
	sandbox, resolver string
}

type resolveWaiter struct {
	ctx     context.Context
	slots   resolveSlots
	ready   chan struct{}
	element *list.Element
	granted bool
}

type fastSandboxResolveAdmission struct {
	mu            sync.Mutex
	globalLimit   int
	sandboxLimit  int
	resolverLimit int
	active        int
	sandboxes     map[string]int
	resolvers     map[string]int
	waiters       list.List
}

func newFastSandboxResolveAdmission(limit int, isolateResolvers bool) *fastSandboxResolveAdmission {
	resolverLimit := 0
	if isolateResolvers {
		resolverLimit = max(1, limit-1)
	}
	return &fastSandboxResolveAdmission{
		globalLimit:   limit,
		sandboxLimit:  max(1, limit/4),
		resolverLimit: resolverLimit,
		sandboxes:     make(map[string]int),
		resolvers:     make(map[string]int),
	}
}

func (a *fastSandboxResolveAdmission) acquire(ctx context.Context, slots resolveSlots) func() {
	if ctx.Err() != nil {
		return nil
	}
	w := &resolveWaiter{ctx: ctx, slots: slots, ready: make(chan struct{})}
	a.mu.Lock()
	// Existing waiters have already been checked against the current capacity.
	if a.canGrant(slots) {
		a.grant(w)
	} else {
		w.element = a.waiters.PushBack(w)
	}
	a.mu.Unlock()

	select {
	case <-w.ready:
	case <-ctx.Done():
	}
	if ctx.Err() == nil {
		return func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.release(slots)
			a.dispatch()
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if w.element != nil {
		a.waiters.Remove(w.element)
	}
	if w.granted {
		a.release(slots)
		a.dispatch()
	}
	return nil
}

// dispatch runs under mu. A blocked waiter owns no capacity and can be
// skipped in favor of the earliest waiter that fits all three limits.
func (a *fastSandboxResolveAdmission) dispatch() {
	for element := a.waiters.Front(); element != nil && a.active < a.globalLimit; {
		w := element.Value.(*resolveWaiter)
		element = element.Next()
		if w.ctx.Err() != nil {
			a.waiters.Remove(w.element)
			w.element = nil
			continue
		}
		if !a.canGrant(w.slots) {
			continue
		}
		a.waiters.Remove(w.element)
		w.element = nil
		a.grant(w)
	}
}

func (a *fastSandboxResolveAdmission) canGrant(slots resolveSlots) bool {
	return a.active < a.globalLimit && a.sandboxes[slots.sandbox] < a.sandboxLimit &&
		(a.resolverLimit == 0 || a.resolvers[slots.resolver] < a.resolverLimit)
}

func (a *fastSandboxResolveAdmission) grant(w *resolveWaiter) {
	a.active++
	a.sandboxes[w.slots.sandbox]++
	if a.resolverLimit > 0 {
		a.resolvers[w.slots.resolver]++
	}
	w.granted = true
	close(w.ready)
}

func (a *fastSandboxResolveAdmission) release(slots resolveSlots) {
	a.active--
	a.sandboxes[slots.sandbox]--
	if a.sandboxes[slots.sandbox] == 0 {
		delete(a.sandboxes, slots.sandbox)
	}
	if a.resolverLimit > 0 {
		a.resolvers[slots.resolver]--
		if a.resolvers[slots.resolver] == 0 {
			delete(a.resolvers, slots.resolver)
		}
	}
}
