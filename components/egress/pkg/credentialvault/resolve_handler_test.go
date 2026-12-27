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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

// fakeResolveClient is an in-process ResolverClient: records inputs, blocks
// each call until release, answers with a fixed decision or error.
type fakeResolveClient struct {
	mu       sync.Mutex
	inputs   []ResolveInput
	decision *ResolverDecision
	err      error
	release  chan struct{}
}

func newFakeResolveClient() *fakeResolveClient {
	return &fakeResolveClient{release: make(chan struct{})}
}

func (f *fakeResolveClient) Resolve(_ context.Context, input ResolveInput) (*ResolverDecision, error) {
	f.mu.Lock()
	f.inputs = append(f.inputs, input)
	f.mu.Unlock()
	<-f.release
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.decision, f.err
}

func (f *fakeResolveClient) recorded() []ResolveInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ResolveInput(nil), f.inputs...)
}

func (f *fakeResolveClient) unblock() { close(f.release) }

// resolveHarness wires a handler around one store and one fake client.
type resolveHarness struct {
	store    *Store
	client   *fakeResolveClient
	handler  *ResolveHandler
	access   ResolveAccess
	audits   []ResolveAuditEvent
	newCalls int
}

func newResolveHarness(t *testing.T) *resolveHarness {
	t.Helper()
	store := testResolverReadyStore()
	_, createErr := store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.NoError(t, createErr)
	harness := &resolveHarness{
		store:   store,
		client:  newFakeResolveClient(),
		access:  ResolveAccess{SandboxID: "sbx_01HZYEXAMPLE", Store: store},
		audits:  nil,
		handler: nil,
	}
	harness.handler = NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
		return harness.access, nil
	})
	harness.handler.newClient = func(string) (ResolverClient, error) {
		harness.newCalls++
		return harness.client, nil
	}
	harness.handler.audit = func(event ResolveAuditEvent) { harness.audits = append(harness.audits, event) }
	return harness
}

// postResolve issues one resolve RPC against the harness handler.
func (h *resolveHarness) postResolve(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func validResolveBody() string {
	return `{"binding":"internal-api","sni":"api.internal.example.com",` +
		`"request":{"scheme":"https","host":"api.internal.example.com","port":443,"method":"GET","path":"/v1/foo"}}`
}

func TestResolveGroupSendsBodyDigestOnlyToOptedInBindings(t *testing.T) {
	store := testResolverReadyStore()
	create := testExchangeVaultRequest()
	legacy := create.Bindings[0]
	legacy.Name = "legacy"
	create.Bindings[0].Auth.BodyDigest = "sha256"
	create.Bindings = append(create.Bindings, legacy)
	state, err := store.Create(create, testExchangePolicy(t))
	require.NoError(t, err)
	require.Equal(t, "sha256", state.Bindings[0].Auth.BodyDigest)
	snapshot, err := store.ActiveSnapshot()
	require.NoError(t, err)
	require.Equal(t, &ExchangeRef{Credential: "spi-signer", BodyDigest: "sha256"}, snapshot.Bindings[0].Exchange)

	handler := NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
		return ResolveAccess{SandboxID: "sbx_digest", Store: store}, nil
	})
	handler.audit = func(ResolveAuditEvent) {}
	frames := map[string]ResolveInput{}
	var framesMu sync.Mutex
	handler.newClient = func(string) (ResolverClient, error) {
		return testResolverClientFunc(func(_ context.Context, input ResolveInput) (*ResolverDecision, error) {
			framesMu.Lock()
			frames[input.Binding] = input
			framesMu.Unlock()
			header := "x-" + input.Binding
			return &ResolverDecision{
				Headers:  map[string]string{header: "signed"},
				Suppress: map[string]struct{}{header: {}},
			}, nil
		}), nil
	}
	body := strings.Replace(validResolveBody(), `"binding":"internal-api"`, `"bindings":["legacy","internal-api"]`, 1)
	post := func(body string) *httptest.ResponseRecorder {
		return (&resolveHarness{handler: handler}).postResolve(body)
	}
	require.Equal(t, http.StatusBadRequest, post(body).Code)
	require.Empty(t, frames)
	requireResolverCache(t, handler, 1, 0)

	digest := strings.Repeat("12ab", 16)
	withDigest := func(value string) string {
		return strings.Replace(body, `"request":{`, `"request":{"bodySha256":"`+value+`",`, 1)
	}
	require.Equal(t, http.StatusBadRequest, post(withDigest(strings.ToUpper(digest))).Code)
	require.Empty(t, frames)

	response := post(withDigest(digest))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Len(t, frames, 2)
	optedIn, err := marshalResolveInput(frames["internal-api"])
	require.NoError(t, err)
	require.Contains(t, string(optedIn), `"bodySha256":"`+digest+`"`)
	unchanged, err := marshalResolveInput(frames["legacy"])
	require.NoError(t, err)
	require.NotContains(t, string(unchanged), "bodySha256")
}

func TestResolveHandlerHappyPath(t *testing.T) {
	h := newResolveHarness(t)
	h.client.decision = &ResolverDecision{
		Headers:  map[string]string{"authorization": "Bearer secret-value", "x-signature": "sig"},
		Suppress: map[string]struct{}{"authorization": {}, "x-signature": {}},
		Redactions: []string{
			"Bearer secret-value",
			"secret-value",
			"sig",
		},
	}

	h.client.unblock()
	rec := h.postResolve(validResolveBody())
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var document resolveEndpointResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &document))
	require.Equal(t, int64(1), document.Revision)
	require.Equal(t, "internal-api", document.Binding)
	require.Equal(t, []resolveResponseHeader{
		{Name: "authorization", Value: "Bearer secret-value"},
		{Name: "x-signature", Value: "sig"},
	}, document.Headers)
	require.Equal(t, []string{"authorization", "x-signature"}, document.SuppressHeaders)
	require.Equal(t, []string{"Bearer secret-value", "secret-value", "sig"}, document.Redactions)

	// Wire subject is the resolved sandboxId; authority carries the default
	// port; frame headers serialize as an empty object.
	recorded := h.client.recorded()
	require.Len(t, recorded, 1)
	require.Equal(t, "sbx_01HZYEXAMPLE", recorded[0].Subject)
	require.Equal(t, "spi-signer", recorded[0].Credential)
	require.Equal(t, "internal-api", recorded[0].Binding)
	require.Equal(t, ResolveDestination{
		Scheme:    "https",
		Authority: "api.internal.example.com:443",
		SNI:       "api.internal.example.com",
	}, recorded[0].Destination)
	require.Equal(t, ResolveRequestFrame{
		Method:  "GET",
		Host:    "api.internal.example.com",
		Path:    "/v1/foo",
		Headers: map[string]string{},
	}, recorded[0].Request)

	require.Equal(t, 1, h.newCalls)
	require.Len(t, h.audits, 1)
	require.Equal(t, "resolved", h.audits[0].Resolution)
	require.Equal(t, "spi-signer", h.audits[0].Credential)
	require.Equal(t, "internal-api", h.audits[0].Binding)
	require.Equal(t, "api.internal.example.com", h.audits[0].TargetHost)
	require.Equal(t, "sbx_01HZYEXAMPLE", h.audits[0].Subject)
}

func TestResolveHandlerPortAuthorityNormalization(t *testing.T) {
	h := newResolveHarness(t)
	h.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	h.client.unblock()

	body := `{"binding":"internal-api","sni":"api.internal.example.com",` +
		`"request":{"scheme":"http","host":"api.internal.example.com","method":"get","path":"/x"}}`
	rec := h.postResolve(body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "api.internal.example.com:80", h.client.recorded()[0].Destination.Authority)
	require.Equal(t, "GET", h.client.recorded()[0].Request.Method)

	body = `{"binding":"internal-api","sni":"api.internal.example.com",` +
		`"request":{"scheme":"https","host":"API.internal.example.com.","port":8443,"method":"GET","path":"/x"}}`
	rec = h.postResolve(body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "api.internal.example.com:8443", h.client.recorded()[1].Destination.Authority)
	require.Equal(t, "api.internal.example.com", h.client.recorded()[1].Destination.SNI)
}

func TestResolveHandlerForwardsRequestHeaders(t *testing.T) {
	h := newResolveHarness(t)
	h.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	h.client.unblock()

	body := `{"binding":"internal-api","sni":"api.internal.example.com",` +
		`"request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/v1/foo",` +
		`"headers":{"X-ACS-Action":"CreateDeployment","content-type":"application/json","content-md5":"abc="}}}`
	rec := h.postResolve(body)
	require.Equal(t, http.StatusOK, rec.Code)

	// Lowercase canonical form; values keep their exact bytes.
	recorded := h.client.recorded()
	require.Len(t, recorded, 1)
	require.Equal(t, map[string]string{
		"x-acs-action": "CreateDeployment",
		"content-type": "application/json",
		"content-md5":  "abc=",
	}, recorded[0].Request.Headers)
}

func TestResolveHandlerRequestHeadersDiscipline(t *testing.T) {
	h := newResolveHarness(t)
	// Unblock up front: an unexpectedly-decoding case fails its assertion
	// instead of blocking the fake client forever.
	h.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	h.client.unblock()
	headerObject := func(entries string) string {
		return `{"binding":"internal-api","sni":"api.internal.example.com",` +
			`"request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/x","headers":` + entries + `}}`
	}
	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"null headers", headerObject(`null`), http.StatusBadRequest},
		{"array headers", headerObject(`[]`), http.StatusBadRequest},
		{"non-string value", headerObject(`{"x-a":1}`), http.StatusBadRequest},
		{"empty value", headerObject(`{"x-a":""}`), http.StatusBadRequest},
		{"empty name", headerObject(`{"":"v"}`), http.StatusBadRequest},
		{"invalid name", headerObject(`{"x a":"v"}`), http.StatusBadRequest},
		{"invalid value", headerObject(`{"x-a":"v\nwer"}`), http.StatusBadRequest},
		{"case variant duplicate", headerObject(`{"X-A":"v1","x-a":"v2"}`), http.StatusBadRequest},
		{"too many headers", headerObject(`{` + manyResolveHeaderEntries(maxResolveRequestHeaderCount+1) + `}`), http.StatusBadRequest},
		{"value too long", headerObject(`{"x-a":"` + strings.Repeat("v", maxResolverValueBytes+1) + `"}`), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.postResolve(tc.body)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, "malformed request", strings.TrimSpace(rec.Body.String()))
		})
	}
	// The cap admits exactly maxResolveRequestHeaderCount entries.
	rec := h.postResolve(headerObject(`{` + manyResolveHeaderEntries(maxResolveRequestHeaderCount) + `}`))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, h.client.recorded()[0].Request.Headers, maxResolveRequestHeaderCount)
}

// manyResolveHeaderEntries builds a header object with count distinct
// lowercase names.
func manyResolveHeaderEntries(count int) string {
	entries := make([]string, 0, count)
	for i := 0; i < count; i++ {
		entries = append(entries, fmt.Sprintf(`"x-h%d":"v"`, i))
	}
	return strings.Join(entries, ",")
}

func TestResolveHandlerRequestDiscipline(t *testing.T) {
	h := newResolveHarness(t)
	cases := []struct {
		name    string
		method  string
		typeCT  string
		body    string
		status  int
		message string
	}{
		{"wrong method", http.MethodGet, "application/json", validResolveBody(), http.StatusMethodNotAllowed, "method not allowed"},
		{"wrong content type", http.MethodPost, "text/plain", validResolveBody(), http.StatusBadRequest, "malformed request"},
		{"charset content type", http.MethodPost, "application/json; charset=utf-8", validResolveBody(), http.StatusBadRequest, "malformed request"},
		{"missing content type", http.MethodPost, "", validResolveBody(), http.StatusBadRequest, "malformed request"},
		{"not json", http.MethodPost, "application/json", `nope`, http.StatusBadRequest, "malformed request"},
		{"duplicate key", http.MethodPost, "application/json",
			`{"binding":"a","binding":"a","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"duplicate request key", http.MethodPost, "application/json",
			`{"binding":"a","sni":"api.internal.example.com","request":{"scheme":"https","scheme":"http","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"unknown field", http.MethodPost, "application/json",
			`{"binding":"a","sni":"api.internal.example.com","extra":1,"request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"unknown request field", http.MethodPost, "application/json",
			`{"binding":"a","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/","body":"{}"}}`,
			http.StatusBadRequest, "malformed request"},
		{"missing request", http.MethodPost, "application/json", `{"binding":"a","sni":"api.internal.example.com"}`, http.StatusBadRequest, "malformed request"},
		{"null binding", http.MethodPost, "application/json",
			`{"binding":null,"sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"blank binding", http.MethodPost, "application/json",
			`{"binding":"  ","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"bad scheme", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"api.internal.example.com","request":{"scheme":"ftp","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"float port", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","port":443.5,"method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"null port", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","port":null,"method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"explicit zero port", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","port":0,"method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"negative port", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","port":-443,"method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"out-of-range port", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","port":65536,"method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"ip host", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"10.0.0.5","request":{"scheme":"https","host":"10.0.0.5","method":"GET","path":"/"}}`,
			http.StatusBadRequest, "malformed request"},
		{"path without slash", http.MethodPost, "application/json",
			`{"binding":"internal-api","sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"v1"}}`,
			http.StatusBadRequest, "malformed request"},
		{"trailing data", http.MethodPost, "application/json", validResolveBody() + " {}", http.StatusBadRequest, "malformed request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/credential-vault/_resolve", strings.NewReader(tc.body))
			if tc.typeCT != "" {
				req.Header.Set("Content-Type", tc.typeCT)
			}
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, tc.message, strings.TrimSpace(rec.Body.String()))
		})
	}

	// Over-limit bodies stay within the closed status table (400).
	req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve",
		strings.NewReader(`{"binding":"`+strings.Repeat("x", maxResolveRequestBytes)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "request too large", strings.TrimSpace(rec.Body.String()))

	// Nothing reached the resolver.
	require.Empty(t, h.client.recorded())
}

func TestResolveHandlerSNIGate(t *testing.T) {
	h := newResolveHarness(t)
	h.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	h.client.unblock()

	body := `{"binding":"internal-api","sni":"other.internal.example.com",` +
		`"request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/v1/foo"}}`
	rec := h.postResolve(body)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, "forbidden", strings.TrimSpace(rec.Body.String()))
	require.Empty(t, h.client.recorded())
	// The SNI-gate denial is a resolution decision: it carries the R10 audit
	// and the closed-set outcome, unlike malformed requests.
	require.Len(t, h.audits, 1)
	require.Equal(t, "denied", h.audits[0].Resolution)
	require.Equal(t, "internal-api", h.audits[0].Binding)
	require.Equal(t, "api.internal.example.com", h.audits[0].TargetHost)

	// Case and trailing-dot differences normalize to equality.
	body = `{"binding":"internal-api","sni":"API.internal.example.com.",` +
		`"request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/v1/foo"}}`
	rec = h.postResolve(body)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestResolveHandlerUnknownSubjectsAndBindings(t *testing.T) {
	h := newResolveHarness(t)
	h.client.unblock()

	rec := h.postResolve(`{"binding":"missing","sni":"api.internal.example.com",` +
		`"request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, "binding not found", strings.TrimSpace(rec.Body.String()))

	// A static (non-exchange) binding is not resolvable through the RPC.
	staticStore := testResolverReadyStore()
	_, err := staticStore.Create(CreateRequest{
		Credentials: []Credential{{
			Name:   "inline-cred",
			Source: mustMarshal(map[string]string{"type": "inline", "value": "v"}),
		}},
		Bindings: []Binding{{
			Name:  "static-api",
			Match: Match{Hosts: []string{"api.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/*"}},
			Auth:  Auth{Type: "bearer", Credential: "inline-cred"},
		}},
	}, testExchangePolicy(t))
	require.NoError(t, err)
	hStatic := newResolveHarness(t)
	hStatic.access = ResolveAccess{SandboxID: "sbx-static", Store: staticStore}
	hStatic.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	hStatic.client.unblock()
	rec = hStatic.postResolve(validResolveBody())
	require.Equal(t, http.StatusNotFound, rec.Code)

	// Access failures propagate their own fixed status.
	h.handler = NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
		return ResolveAccess{}, &ResolveAccessError{Status: http.StatusServiceUnavailable, Reason: "sandbox identity unavailable"}
	})
	rec = h.postResolve(validResolveBody())
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "sandbox identity unavailable", strings.TrimSpace(rec.Body.String()))

	// A vault that does not exist is a binding-level 404.
	empty := testResolverReadyStore()
	h2 := newResolveHarness(t)
	h2.access = ResolveAccess{SandboxID: "sbx-x", Store: empty}
	h2.client.unblock()
	rec = h2.postResolve(validResolveBody())
	require.Equal(t, http.StatusNotFound, rec.Code)
}

// startDelayedResolve launches one resolve RPC whose resolver call blocks
// until the returned release func, then returns the recorded input snapshot.
func startDelayedResolve(t *testing.T, h *resolveHarness) (release func(), recorded func() []ResolveInput, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	h.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	completed := make(chan *httptest.ResponseRecorder, 1)
	go func() { completed <- h.postResolve(validResolveBody()) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.client.recorded()) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.Len(t, h.client.recorded(), 1, "resolver call must start before mutations")
	return h.client.unblock, func() []ResolveInput { return h.client.recorded() }, completed
}

func TestResolveHandlerScopedInvalidationUnrelatedMutationSucceeds(t *testing.T) {
	h := newResolveHarness(t)
	release, _, done := startDelayedResolve(t, h)

	// Revision advances (new unrelated credential+binding) while the captured
	// binding is untouched: the in-flight resolution must still succeed.
	_, err := h.store.Patch(MutationRequest{
		Credentials: &CredentialMutationSet{Add: []Credential{{
			Name:   "inline-2",
			Source: mustMarshal(map[string]string{"type": "inline", "value": "v2"}),
		}}},
		Bindings: &BindingMutationSet{Add: []Binding{{
			Name:  "other-api",
			Match: Match{Hosts: []string{"other.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/*"}},
			Auth:  Auth{Type: "bearer", Credential: "inline-2"},
		}}},
	}, testCredentialPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"api.internal.example.com"},
		{"action":"allow","target":"other.internal.example.com"}]}`))
	require.NoError(t, err)

	release()
	select {
	case rec := <-done:
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), `"revision":1`, "captured revision is reported")
	case <-time.After(5 * time.Second):
		t.Fatal("resolve did not complete")
	}
}

// Pull-mode D12 permits unrelated mutations; live admission pins the whole
// snapshot, including when the selected binding's fingerprint is unchanged.
func TestResolveHandlerPinnedRevisionInvalidatesUnrelatedMutation(t *testing.T) {
	h := newResolveHarness(t)
	expected := int64(1)
	h.access.ExpectedRevision = &expected
	release, _, done := startDelayedResolve(t, h)
	_, err := h.store.Patch(MutationRequest{Credentials: &CredentialMutationSet{Add: []Credential{{
		Name: "unused", Source: mustMarshal(map[string]string{"type": "inline", "value": "unused-value"}),
	}}}}, testExchangePolicy(t))
	require.NoError(t, err)
	release()
	rec := <-done
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "resolution invalidated")
	// The same pinned request must also fail before making another resolver call.
	rec = h.postResolve(validResolveBody())
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Len(t, h.client.recorded(), 1)
}

func TestResolveHandlerScopedInvalidationBindingTouchedFails(t *testing.T) {
	original := testExchangeVaultRequest()
	cases := []struct {
		name string
		// mutate runs while the resolve call is in flight.
		mutate func(t *testing.T, store *Store)
	}{
		{"binding replaced", func(t *testing.T, store *Store) {
			replaced := original.Bindings[0]
			replaced.Match.Paths = []string{"/v2/*"}
			_, err := store.Patch(MutationRequest{Bindings: &BindingMutationSet{Replace: []Binding{replaced}}}, testExchangePolicy(t))
			require.NoError(t, err)
		}},
		{"binding replaced same revision content identical", func(t *testing.T, store *Store) {
			// A content-identical replacement does not invalidate.
			replaced := original.Bindings[0]
			_, err := store.Patch(MutationRequest{Bindings: &BindingMutationSet{Replace: []Binding{replaced}}}, testExchangePolicy(t))
			require.NoError(t, err)
		}},
		{"binding deleted then recreated different content", func(t *testing.T, store *Store) {
			_, err := store.Patch(MutationRequest{Bindings: &BindingMutationSet{Delete: []string{"internal-api"}}}, testExchangePolicy(t))
			require.NoError(t, err)
			recreated := original.Bindings[0]
			recreated.Match.Methods = []string{"GET", "POST"}
			_, err = store.Patch(MutationRequest{Bindings: &BindingMutationSet{Add: []Binding{recreated}}}, testExchangePolicy(t))
			require.NoError(t, err)
		}},
		{"credential replaced", func(t *testing.T, store *Store) {
			_, err := store.Patch(MutationRequest{Credentials: &CredentialMutationSet{Replace: []Credential{{
				Name:   "spi-signer",
				Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": "unix:///run/spi/other.sock"}),
			}}}}, testExchangePolicy(t))
			require.NoError(t, err)
		}},
		{"vault deleted", func(t *testing.T, store *Store) {
			require.NoError(t, store.Delete())
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newResolveHarness(t)
			release, _, done := startDelayedResolve(t, h)
			tc.mutate(t, h.store)
			release()
			select {
			case rec := <-done:
				switch tc.name {
				case "binding replaced same revision content identical":
					require.Equal(t, http.StatusOK, rec.Code, "identical content is not a replacement")
				default:
					require.Equal(t, http.StatusConflict, rec.Code)
					require.Equal(t, "resolution invalidated", strings.TrimSpace(rec.Body.String()))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("resolve did not complete")
			}
		})
	}
}

func TestResolveHandlerSubjectReplacementInvalidates(t *testing.T) {
	t.Setenv(constants.EnvCredentialResolverMaxConcurrency, "8")
	storeA := testResolverReadyStore()
	_, createErrA := storeA.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.NoError(t, createErrA)
	storeB := testResolverReadyStore()
	_, createErrB := storeB.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.NoError(t, createErrB)

	mu := sync.Mutex{}
	current := ResolveAccess{SandboxID: "sbx-original", Store: storeA}
	handler := NewFastSandboxResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
		mu.Lock()
		defer mu.Unlock()
		return current, nil
	})
	client := newFakeResolveClient()
	handler.newClient = func(string) (ResolverClient, error) { return client, nil }
	client.decision = &ResolverDecision{Headers: map[string]string{}, Redactions: []string{}}

	resolve := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", strings.NewReader(validResolveBody()))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	completed := make(chan *httptest.ResponseRecorder, 1)
	go func() { completed <- resolve() }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(client.recorded()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	require.Len(t, client.recorded(), 1)

	// Takeover: the identity re-derivation now yields a different sandbox /
	// store — the resolved headers must be discarded.
	mu.Lock()
	current = ResolveAccess{SandboxID: "sbx-successor", Store: storeB}
	mu.Unlock()
	client.unblock()

	select {
	case rec := <-completed:
		require.Equal(t, http.StatusConflict, rec.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("resolve did not complete")
	}
	require.Empty(t, handler.sandboxSlots)
	require.Empty(t, handler.semaphore)
	require.Equal(t, http.StatusOK, resolve().Code)
	require.Empty(t, handler.sandboxSlots)
	require.Empty(t, handler.semaphore)
}

func TestResolveHandlerFailureMapping(t *testing.T) {
	cases := []struct {
		kind    ResolverErrorKind
		status  int
		message string
		outcome string
	}{
		{ResolverTimeout, http.StatusGatewayTimeout, "resolver timeout", "timeout"},
		{ResolverDenied, http.StatusForbidden, "forbidden", "denied"},
		{ResolverInvalidResponse, http.StatusBadRequest, "invalid resolver response", "denied"},
		{ResolverRejected, http.StatusServiceUnavailable, "resolver unavailable", "denied"},
		{ResolverUnavailable, http.StatusServiceUnavailable, "resolver unavailable", "denied"},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			h := newResolveHarness(t)
			h.client.err = &ResolverError{Kind: tc.kind}
			h.client.unblock()
			rec := h.postResolve(validResolveBody())
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, tc.message, strings.TrimSpace(rec.Body.String()))
			require.Len(t, h.audits, 1)
			require.Equal(t, tc.outcome, h.audits[0].Resolution)
		})
	}

	// A non-typed error is an operational 503.
	h := newResolveHarness(t)
	h.client.err = errors.New("boom")
	h.client.unblock()
	rec := h.postResolve(validResolveBody())
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestResolveHandlerAuditNeverCarriesValues(t *testing.T) {
	secret := "super-secret-bearer-value"
	h := newResolveHarness(t)
	h.client.decision = &ResolverDecision{
		Headers:    map[string]string{"authorization": "Bearer " + secret},
		Suppress:   map[string]struct{}{"authorization": {}},
		Redactions: []string{secret},
	}
	h.client.unblock()

	rec := h.postResolve(validResolveBody())
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, h.audits, 1)
	event := h.audits[0]
	require.Equal(t, "resolved", event.Resolution)
	encoded, err := json.Marshal(event)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), secret)
	require.NotContains(t, string(encoded), "Bearer")

	// Denied outcomes carry no values either.
	h2 := newResolveHarness(t)
	h2.client.err = &ResolverError{Kind: ResolverTimeout}
	h2.client.unblock()
	rec = h2.postResolve(validResolveBody())
	require.Equal(t, http.StatusGatewayTimeout, rec.Code)
	encoded, _ = json.Marshal(h2.audits[0])
	require.NotContains(t, string(encoded), "Bearer")
}

func TestResolveHandlerClientCachedPerEndpoint(t *testing.T) {
	h := newResolveHarness(t)
	h.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	h.client.unblock()
	require.Equal(t, http.StatusOK, h.postResolve(validResolveBody()).Code)
	require.Equal(t, http.StatusOK, h.postResolve(validResolveBody()).Code)
	require.Equal(t, 1, h.newCalls, "one endpoint must produce one client")
	require.Len(t, h.client.recorded(), 2)
	requireResolverCache(t, h.handler, 1, 0)
}

func replaceResolveTestEndpoint(t *testing.T, store *Store, endpoint string) {
	t.Helper()
	_, err := store.Patch(MutationRequest{Credentials: &CredentialMutationSet{Replace: []Credential{{
		Name:   "spi-signer",
		Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": endpoint}),
	}}}}, testExchangePolicy(t))
	require.NoError(t, err)
}

func fillResolverClientCache(t *testing.T, h *ResolveHandler) []string {
	t.Helper()
	endpoints := make([]string, maxCachedResolverClients)
	for i := range endpoints {
		endpoints[i] = fmt.Sprintf("unix:///run/spi/%d.sock", i)
		_, release, err := h.borrowClient(endpoints[i])
		require.NoError(t, err)
		release()
	}
	requireResolverCache(t, h, maxCachedResolverClients, 0)
	return endpoints
}

func requireResolverCache(t *testing.T, h *ResolveHandler, size, borrowers int) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.Len(t, h.clients, size)
	for endpoint, entry := range h.clients {
		require.Equal(t, borrowers, entry.borrowers, "outstanding borrows for %s", endpoint)
	}
}

func TestResolveHandlerClientCacheBounded(t *testing.T) {
	h := newResolveHarness(t)
	h.client.decision = &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}
	h.client.unblock()
	endpoints := fillResolverClientCache(t, h.handler)
	overflow := "unix:///run/spi/overflow.sock"
	replaceResolveTestEndpoint(t, h.store, overflow)
	for range 2 {
		require.Equal(t, http.StatusOK, h.postResolve(validResolveBody()).Code)
	}
	requireResolverCache(t, h.handler, maxCachedResolverClients, 0)
	require.NotContains(t, h.handler.clients, overflow)
	require.Equal(t, maxCachedResolverClients+2, h.newCalls)

	replaceResolveTestEndpoint(t, h.store, endpoints[0])
	require.Equal(t, http.StatusOK, h.postResolve(validResolveBody()).Code)
	require.Equal(t, maxCachedResolverClients+2, h.newCalls, "cached endpoint must not rebuild")
}

func TestResolveHandlerClientCacheConstructionFailure(t *testing.T) {
	h := newResolveHarness(t)
	endpoints := fillResolverClientCache(t, h.handler)
	victim := h.handler.clients[endpoints[0]]
	victim.idleSince = time.Now().Add(-2 * resolverIdleConnTimeout)
	h.handler.newClient = func(string) (ResolverClient, error) {
		return nil, errors.New("resolver client construction failed")
	}

	rec := h.postResolve(validResolveBody())
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Empty(t, h.client.recorded())
	requireResolverCache(t, h.handler, maxCachedResolverClients, 0)
	require.Same(t, victim, h.handler.clients[endpoints[0]])
}

func TestResolveHandlerClientCacheHTTPSHotspotMigration(t *testing.T) {
	const newEndpoints, callsPerEndpoint = 4, 10
	type connectionStats struct {
		opened, closed, authenticated atomic.Int64
	}
	var oldStats, newStats connectionStats
	servers := make([]*httptest.Server, 0, maxCachedResolverClients+newEndpoints)
	startServer := func(stats *connectionStats) {
		server := startResolverTLSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if r.Header.Get(EgressCredentialHeader) == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			stats.authenticated.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"headers":{"x-signature":"signed"}}`)
		}, func(_ net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				stats.opened.Add(1)
			case http.StateClosed:
				stats.closed.Add(1)
			}
		})
		servers = append(servers, server)
	}
	for range maxCachedResolverClients {
		startServer(&oldStats)
	}
	for range newEndpoints {
		startServer(&newStats)
	}

	h := newResolveHarness(t)
	provider := testPoolCredentialProvider(t)
	tlsConfig := servers[0].Client().Transport.(*http.Transport).TLSClientConfig
	h.handler.newClient = func(endpoint string) (ResolverClient, error) {
		return NewResolverClient(ResolverClientOptions{
			Endpoint: endpoint, TLSClientConfig: tlsConfig, CredentialProvider: provider,
		})
	}
	resolveAt := func(endpoint string) {
		t.Helper()
		replaceResolveTestEndpoint(t, h.store, endpoint)
		rec := h.postResolve(validResolveBody())
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	for _, server := range servers[:maxCachedResolverClients] {
		resolveAt(server.URL)
	}
	requireResolverCache(t, h.handler, maxCachedResolverClients, 0)

	// A full, warm cache falls back to a client whose connection closes on return.
	firstNew := servers[maxCachedResolverClients].URL
	resolveAt(firstNew)
	require.NotContains(t, h.handler.clients, firstNew)
	require.Eventually(t, func() bool { return newStats.closed.Load() == 1 }, 3*time.Second, time.Millisecond)
	connsBefore, authBefore := newStats.opened.Load(), newStats.authenticated.Load()

	// Age cache entries without expiring the real transport connections.
	oldest := time.Now().Add(-2 * resolverIdleConnTimeout)
	for i, server := range servers[:maxCachedResolverClients] {
		h.handler.clients[server.URL].idleSince = oldest.Add(time.Duration(i) * time.Second)
	}
	for range callsPerEndpoint {
		for _, server := range servers[maxCachedResolverClients:] {
			resolveAt(server.URL)
			require.Len(t, h.handler.clients, maxCachedResolverClients)
		}
	}

	requireResolverCache(t, h.handler, maxCachedResolverClients, 0)
	require.EqualValues(t, newEndpoints*callsPerEndpoint, newStats.authenticated.Load()-authBefore)
	switchConns := newStats.opened.Load() - connsBefore
	t.Logf("opened %d HTTPS connections for %d authenticated exchanges after migration", switchConns, newEndpoints*callsPerEndpoint)
	require.LessOrEqual(t, switchConns, int64(8))
	for _, server := range servers[:newEndpoints] {
		require.NotContains(t, h.handler.clients, server.URL, "the oldest entries must be evicted first")
	}
	for _, server := range servers[maxCachedResolverClients:] {
		require.Contains(t, h.handler.clients, server.URL)
	}
	require.Eventually(t, func() bool { return oldStats.closed.Load() == newEndpoints }, 3*time.Second, time.Millisecond)
}

func TestResolveHandlerClientCacheConcurrentBorrow(t *testing.T) {
	bodyStarted := make(chan struct{}, 2)
	finishBody := make(chan struct{}, 1)
	server := startResolverTLSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"headers":{`)
		w.(http.Flusher).Flush()
		bodyStarted <- struct{}{}
		select {
		case <-finishBody:
			_, _ = io.WriteString(w, `"x-signature":"signed"}}`)
		case <-r.Context().Done():
		}
	}, nil)

	h := newResolveHarness(t)
	handler := h.handler
	handler.audit = func(ResolveAuditEvent) {}
	handler.timeout = 10 * time.Second
	handler.semaphore = make(chan struct{}, 1)
	endpoints := fillResolverClientCache(t, handler)
	handler.clients[endpoints[0]].idleSince = time.Now().Add(-2 * resolverIdleConnTimeout)
	replaceResolveTestEndpoint(t, h.store, server.URL)

	provider := testPoolCredentialProvider(t)
	var builds atomic.Int32
	handler.newClient = func(endpoint string) (ResolverClient, error) {
		if endpoint != server.URL {
			return h.client, nil
		}
		builds.Add(1)
		return NewResolverClient(ResolverClientOptions{
			Endpoint: endpoint, TLSClientConfig: server.Client().Transport.(*http.Transport).TLSClientConfig,
			CredentialProvider: provider, Timeout: handler.timeout,
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), handler.timeout)
	defer cancel()
	releaseAdmission := handler.acquireResolve(ctx, h.access.SandboxID)
	require.NotNil(t, releaseAdmission)
	start := make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			done <- postLimitedResolve(ctx, handler, h.access.SandboxID, validResolveBody())
		}()
	}
	close(start)
	require.Eventually(t, func() bool {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		entry := handler.clients[server.URL]
		return entry != nil && entry.borrowers == 2
	}, 3*time.Second, time.Millisecond)
	require.EqualValues(t, 1, builds.Load())
	entry := handler.clients[server.URL]
	require.NotContains(t, handler.clients, endpoints[0])

	checkFallback := func(borrowers int) {
		t.Helper()
		overflow := "unix:///run/spi/overflow.sock"
		_, release, err := handler.borrowClient(overflow)
		require.NoError(t, err)
		release()
		handler.mu.Lock()
		defer handler.mu.Unlock()
		require.Len(t, handler.clients, maxCachedResolverClients)
		require.NotContains(t, handler.clients, overflow)
		require.Same(t, entry, handler.clients[server.URL])
		require.Equal(t, borrowers, entry.borrowers)
		require.True(t, entry.idleSince.IsZero(), "the idle window starts at the final return")
	}
	checkFallback(2)
	releaseAdmission()
	select {
	case <-bodyStarted:
	case <-ctx.Done():
		t.Fatal("resolver did not start writing its response")
	}
	checkFallback(2)
	finishBody <- struct{}{}
	select {
	case rec := <-done:
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	case <-ctx.Done():
		t.Fatal("first resolve did not finish")
	}
	select {
	case <-bodyStarted:
	case <-ctx.Done():
		t.Fatal("second resolver call did not start writing its response")
	}
	checkFallback(1)
	close(finishBody)
	select {
	case rec := <-done:
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	case <-ctx.Done():
		t.Fatal("second resolve did not finish")
	}
	requireResolverCache(t, handler, maxCachedResolverClients, 0)
	require.False(t, entry.idleSince.IsZero())
}

func TestResolveHandlerSemaphoreBoundedPastClientCache(t *testing.T) {
	// Past the client-cache cap every request builds its own client, so only
	// the handler semaphore keeps the process-wide concurrency bound.
	t.Setenv(constants.EnvCredentialResolverMaxConcurrency, "1")
	store := testResolverReadyStore()
	_, createErr := store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.NoError(t, createErr)

	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	slow := &slowCountingClient{mu: &mu, inFlight: &inFlight, max: &maxInFlight, delay: 150 * time.Millisecond}
	handler := NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
		return ResolveAccess{SandboxID: "sbx-bounded", Store: store}, nil
	})
	handler.audit = func(ResolveAuditEvent) {}
	var builds int
	handler.newClient = func(string) (ResolverClient, error) {
		builds++
		client := *slow
		return &client, nil
	}
	fillResolverClientCache(t, handler)

	done := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", strings.NewReader(validResolveBody()))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			done <- rec.Code
		}()
	}
	require.Equal(t, http.StatusOK, <-done)
	require.Equal(t, http.StatusOK, <-done)
	require.Equal(t, maxCachedResolverClients+2, builds, "both requests must use separate overflow clients")
	requireResolverCache(t, handler, maxCachedResolverClients, 0)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, *slow.max, "handler semaphore must serialize resolves across client instances")
}

// slowCountingClient tracks concurrent Resolve calls and answers after delay.
type slowCountingClient struct {
	mu       *sync.Mutex
	inFlight *int
	max      *int
	delay    time.Duration
}

func (c *slowCountingClient) Resolve(_ context.Context, _ ResolveInput) (*ResolverDecision, error) {
	c.mu.Lock()
	*c.inFlight++
	if *c.inFlight > *c.max {
		*c.max = *c.inFlight
	}
	c.mu.Unlock()
	time.Sleep(c.delay)
	c.mu.Lock()
	*c.inFlight--
	c.mu.Unlock()
	return &ResolverDecision{Headers: map[string]string{}, Suppress: map[string]struct{}{}, Redactions: []string{}}, nil
}

func TestDefaultResolveAuditEmitsStructuredFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	captured := slogger.MustNew(slogger.Config{Level: "info", OutputPaths: []string{path}})
	previous := log.Logger
	log.Logger = captured
	t.Cleanup(func() {
		log.Logger = previous
		_ = captured.Sync()
	})

	defaultResolveAudit(ResolveAuditEvent{
		Resolution: "resolved",
		Credential: "spi-signer",
		Binding:    "internal-api",
		TargetHost: "api.internal.example.com",
		Subject:    "sbx-audit",
		Duration:   3 * time.Millisecond,
	})
	require.NoError(t, captured.Sync())
	encoded, err := os.ReadFile(path)
	require.NoError(t, err)

	var line map[string]any
	require.NoError(t, json.Unmarshal(encoded, &line))
	require.Equal(t, "egress.credential.resolve", line["opensandbox.event"])
	require.Equal(t, "resolved", line["resolution"])
	require.Equal(t, "spi-signer", line["credential"])
	require.Equal(t, "internal-api", line["binding"])
	require.Equal(t, "api.internal.example.com", line["target.host"])
	require.Equal(t, "sbx-audit", line["subject"])
	require.Contains(t, line, "duration_ms")
	require.NotContains(t, string(encoded), "Bearer", "audit never carries values")
}

func TestResolverConfigFromEnvWiring(t *testing.T) {
	t.Setenv(constants.EnvCredentialResolverTimeout, "5")
	config, diag := ResolverConfigFromEnv()
	require.NoError(t, diag)
	require.True(t, config.Ready())

	t.Setenv(constants.EnvCredentialResolverTimeout, "nope")
	config, diag = ResolverConfigFromEnv()
	require.Error(t, diag)
	require.False(t, config.TimeoutConfigured)

	// Absent values keep defaults and count as ready.
	t.Setenv(constants.EnvCredentialResolverTimeout, "")
	config, diag = ResolverConfigFromEnv()
	require.NoError(t, diag)
	require.True(t, config.Ready())
}

func TestNewSubjectStoreAdmitsExchangeOnlyWithReadyEnv(t *testing.T) {
	t.Setenv(constants.EnvCredentialResolverTimeout, "0") // malformed: outside [1,120]
	store := NewSubjectStore()
	_, err := store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.ErrorContains(t, err, "exchange credentials are not supported until the credential resolver operator configuration is ready")

	t.Setenv(constants.EnvCredentialResolverTimeout, "")
	store = NewSubjectStore()
	_, err = store.Create(testExchangeVaultRequest(), testExchangePolicy(t))
	require.NoError(t, err)
}

// Stub-backed end-to-end (tests/resolver/resolver.py): the wire subject, the
// deterministic signature, and timeout classification.

func TestResolveHandlerStubEndToEnd(t *testing.T) {
	socketPath := fmt.Sprintf("%s/r.sock", shortTempDir(t))
	stub := startStubResolver(t, nil, "--uds", socketPath)

	store := testResolverReadyStore()
	request := testExchangeVaultRequest()
	request.Credentials = []Credential{{
		Name:   "spi-signer",
		Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": strings.Replace(stub.endpoint, "uds://", "unix://", 1)}),
	}}
	_, createErr := store.Create(request, testExchangePolicy(t))
	require.NoError(t, createErr)

	handler := NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
		return ResolveAccess{SandboxID: "sbx_01HZYEXAMPLE", Store: store}, nil
	})
	body := validResolveBody()
	req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var document resolveEndpointResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &document))
	headers := map[string]string{}
	for _, header := range document.Headers {
		headers[header.Name] = header.Value
	}
	expected := stubSignature("sbx_01HZYEXAMPLE", "spi-signer", "internal-api", "api.internal.example.com:443", "/v1/foo")
	require.Equal(t, expected, headers["x-test-signature"])
	require.Equal(t, "sbx_01HZYEXAMPLE", headers["x-test-subject"], "wire subject must be the sandboxId (D11)")
	require.Contains(t, headers, "authorization")
	require.Contains(t, document.Redactions, headers["authorization"])
	require.Contains(t, document.SuppressHeaders, "authorization")
}

func TestResolveHandlerStubTimeout(t *testing.T) {
	t.Setenv(constants.EnvCredentialResolverTimeout, "1")
	socketPath := fmt.Sprintf("%s/r.sock", shortTempDir(t))
	stub := startStubResolver(t, nil, "--uds", socketPath, "--delay", "2000")

	store := testResolverReadyStore()
	request := testExchangeVaultRequest()
	request.Credentials = []Credential{{
		Name:   "spi-signer",
		Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": strings.Replace(stub.endpoint, "uds://", "unix://", 1)}),
	}}
	_, createErr := store.Create(request, testExchangePolicy(t))
	require.NoError(t, createErr)
	handler := NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
		return ResolveAccess{SandboxID: "sbx_01HZYEXAMPLE", Store: store}, nil
	})

	started := time.Now()
	rec := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", strings.NewReader(validResolveBody()))
		req.Header.Set("Content-Type", "application/json")
		r := httptest.NewRecorder()
		handler.ServeHTTP(r, req)
		return r
	}()
	require.Equal(t, http.StatusGatewayTimeout, rec.Code)
	require.Less(t, time.Since(started), 2*time.Second)
}

type testResolverClientFunc func(context.Context, ResolveInput) (*ResolverDecision, error)

func (f testResolverClientFunc) Resolve(ctx context.Context, input ResolveInput) (*ResolverDecision, error) {
	return f(ctx, input)
}

func TestFastSandboxResolveHandlerConcurrencyConfig(t *testing.T) {
	key := constants.EnvCredentialResolverMaxConcurrency
	for _, tc := range []struct {
		name, global string
		want         int
	}{
		{name: "default", want: 8},
		{name: "global one", global: "1", want: 0},
		{name: "global two", global: "2", want: 1},
		{name: "global three", global: "3", want: 1},
		{name: "global four", global: "4", want: 1},
		{name: "global seven", global: "7", want: 1},
		{name: "global eight", global: "8", want: 2},
		{name: "global thirty two", global: "32", want: 8},
		{name: "global max", global: "1024", want: 256},
		{name: "malformed falls back to default", global: "2.5", want: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.global)
			if tc.name == "default" {
				require.NoError(t, os.Unsetenv(key))
			}

			fast := NewFastSandboxResolveHandler(nil)
			require.Equal(t, tc.want, fast.sandboxLimit)
			if tc.want == 0 {
				require.Nil(t, fast.sandboxSlots)
			} else {
				require.NotNil(t, fast.sandboxSlots)
			}
			sidecar := NewResolveHandler(nil)
			require.Equal(t, ResolverMaxConcurrencyFromEnv(), cap(fast.semaphore))
			require.Equal(t, cap(fast.semaphore), cap(sidecar.semaphore))
			require.Zero(t, sidecar.sandboxLimit)
			require.Nil(t, sidecar.sandboxSlots)
		})
	}
}

func newLimitedResolveHandler(t *testing.T, resolver testResolverClientFunc) *ResolveHandler {
	t.Helper()
	t.Setenv(constants.EnvCredentialResolverMaxConcurrency, "8")
	t.Setenv(constants.EnvCredentialResolverTimeout, "2")

	vault := testExchangeVaultRequest()
	extra := vault.Bindings[0]
	extra.Name = "extra-api"
	extra.Match.Paths = []string{"/v1/*"}
	third := extra
	third.Name = "third-api"
	sibling := extra
	sibling.Name = "static-api"
	sibling.Auth = Auth{Type: "apiKey", Name: "X-Static", Credential: "static"}
	vault.Credentials = append(vault.Credentials, Credential{
		Name: "static", Source: mustMarshal(map[string]string{"type": "inline", "value": "example"}),
	})
	vault.Bindings = append(vault.Bindings, extra, third, sibling)
	store := testResolverReadyStore()
	_, err := store.Create(vault, testExchangePolicy(t))
	require.NoError(t, err)

	h := NewFastSandboxResolveHandler(func(r *http.Request) (ResolveAccess, *ResolveAccessError) {
		return ResolveAccess{SandboxID: r.URL.Query().Get("sandbox"), Store: store}, nil
	})
	h.newClient = func(string) (ResolverClient, error) { return resolver, nil }
	h.audit = func(ResolveAuditEvent) {}
	return h
}

func limitedResolveGroupBody(bindings ...string) string {
	return strings.Replace(validResolveBody(), `"binding":"internal-api"`,
		`"bindings":["`+strings.Join(bindings, `","`)+`"],"siblingBindings":["static-api"]`, 1)
}

func postLimitedResolve(ctx context.Context, h *ResolveHandler, sandbox, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/credential-vault/_resolve?sandbox="+sandbox, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type blockingResolveWriter struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	unblock <-chan struct{}
}

func (w *blockingResolveWriter) Write(p []byte) (int, error) {
	close(w.writing)
	<-w.unblock
	return w.ResponseRecorder.Write(p)
}

func TestResolveHandlerClientCacheGroupReturnsBorrowsBeforeResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		finishSibling := make(chan struct{}, 1)
		defer close(finishSibling)
		h := newLimitedResolveHandler(t, func(_ context.Context, input ResolveInput) (*ResolverDecision, error) {
			if input.Binding == "extra-api" {
				<-finishSibling
			}
			return &ResolverDecision{}, nil
		})
		unblockWrite := make(chan struct{}, 1)
		defer close(unblockWrite)
		writer := &blockingResolveWriter{
			ResponseRecorder: httptest.NewRecorder(),
			writing:          make(chan struct{}),
			unblock:          unblockWrite,
		}
		body := limitedResolveGroupBody("internal-api", "extra-api")
		req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve?sandbox=a", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(writer, req)
		}()
		synctest.Wait()
		requireResolverCache(t, h, 1, 1)

		finishSibling <- struct{}{}
		synctest.Wait()
		select {
		case <-writer.writing:
		default:
			t.Fatal("group did not reach the response write")
		}
		requireResolverCache(t, h, 1, 0)
		select {
		case <-done:
			t.Fatal("group finished before the response write was unblocked")
		default:
		}
		unblockWrite <- struct{}{}
		<-done
		require.Equal(t, http.StatusOK, writer.Code)
	})
}

func TestResolveHandlerSharesSandboxLimitAcrossSingleAndGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		singlePermit := make(chan struct{}, 1)
		groupPermits := make(chan struct{}, 2)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		entered := make(chan ResolveInput, 4)
		h := newLimitedResolveHandler(t, func(ctx context.Context, input ResolveInput) (*ResolverDecision, error) {
			entered <- input
			if input.Subject == "a" {
				permit := singlePermit
				if input.Request.Path == "/v1/group" {
					permit = groupPermits
				}
				select {
				case <-permit:
				case <-ctx.Done():
					return nil, &ResolverError{Kind: ResolverTimeout}
				}
			}
			return &ResolverDecision{}, nil
		})
		singleDone := make(chan *httptest.ResponseRecorder, 1)
		go func() { singleDone <- postLimitedResolve(ctx, h, "a", validResolveBody()) }()
		synctest.Wait()
		require.Len(t, entered, 1)
		require.Equal(t, "a", (<-entered).Subject)
		entry := h.sandboxSlots["a"]
		require.NotNil(t, entry)

		groupBody := strings.Replace(limitedResolveGroupBody("internal-api", "extra-api", "third-api"), "/v1/foo", "/v1/group", 1)
		groupDone := make(chan *httptest.ResponseRecorder, 1)
		go func() { groupDone <- postLimitedResolve(ctx, h, "a", groupBody) }()
		synctest.Wait()
		require.Len(t, entered, 1, "only one grouped exchange fits beside the single resolve")
		first := <-entered
		require.Equal(t, "a", first.Subject)
		require.Equal(t, 4, entry.refs)
		require.Len(t, h.semaphore, 2)

		rec := postLimitedResolve(ctx, h, "b", validResolveBody())
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "b", (<-entered).Subject)
		require.Len(t, singleDone, 0)
		require.Len(t, groupDone, 0)

		singlePermit <- struct{}{}
		require.Equal(t, http.StatusOK, (<-singleDone).Code)
		synctest.Wait()
		require.Len(t, entered, 1)
		second := <-entered
		require.Same(t, entry, h.sandboxSlots["a"])
		require.Equal(t, 3, entry.refs)
		require.Len(t, h.semaphore, 2)

		groupPermits <- struct{}{}
		synctest.Wait()
		require.Len(t, entered, 1)
		third := <-entered
		require.ElementsMatch(t, []string{"internal-api", "extra-api", "third-api"}, []string{first.Binding, second.Binding, third.Binding})
		require.Len(t, h.semaphore, 2)

		groupPermits <- struct{}{}
		groupPermits <- struct{}{}
		rec = <-groupDone
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Empty(t, h.sandboxSlots)
		require.Empty(t, h.semaphore)
	})
}

func TestResolveHandlerClearsAdmissionWaiters(t *testing.T) {
	for _, tc := range []struct {
		name, sandbox string
		wantRefs      int
		wantSlots     int
		cancel        bool
	}{
		{"cancel at sandbox limit", "a", 3, 2, true},
		{"deadline at sandbox limit", "a", 3, 2, false},
		{"cancel at global limit", "c", 1, 1, true},
		{"deadline at global limit", "c", 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{}, 1)
				entered := make(chan string, 9)
				h := newLimitedResolveHandler(t, func(ctx context.Context, input ResolveInput) (*ResolverDecision, error) {
					entered <- input.Subject
					select {
					case <-release:
						return &ResolverDecision{}, nil
					case <-ctx.Done():
						return nil, &ResolverError{Kind: ResolverTimeout}
					}
				})
				holders, cancelHolders := context.WithCancel(context.Background())
				defer cancelHolders()
				for _, sandbox := range []string{"a", "a", "b", "b", "d", "d", "e", "e"} {
					go postLimitedResolve(holders, h, sandbox, validResolveBody())
				}
				synctest.Wait()
				require.Len(t, entered, 8)
				require.Len(t, h.semaphore, 8)

				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				waiter := make(chan *httptest.ResponseRecorder, 1)
				go func() { waiter <- postLimitedResolve(ctx, h, tc.sandbox, validResolveBody()) }()
				synctest.Wait()
				require.Len(t, entered, 8)
				require.Len(t, waiter, 0)
				h.sandboxMu.Lock()
				entry := h.sandboxSlots[tc.sandbox]
				var refs, slots int
				if entry != nil {
					refs = entry.refs
					slots = len(entry.semaphore)
				}
				h.sandboxMu.Unlock()
				require.NotNil(t, entry)
				require.Equal(t, tc.wantRefs, refs)
				require.Equal(t, tc.wantSlots, slots)

				if tc.cancel {
					cancel()
				}
				rec := <-waiter
				require.Equal(t, http.StatusGatewayTimeout, rec.Code)
				require.Equal(t, "resolver timeout", strings.TrimSpace(rec.Body.String()))
				synctest.Wait()
				require.Len(t, h.semaphore, 8)
				require.Equal(t, tc.wantRefs-1, entry.refs)
				require.Len(t, h.sandboxSlots, 4)

				cancelHolders()
				synctest.Wait()
				require.Empty(t, h.sandboxSlots)
				require.Empty(t, h.semaphore)
				release <- struct{}{}
				rec = postLimitedResolve(context.Background(), h, tc.sandbox, validResolveBody())
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Len(t, entered, 9, "the retry reached the resolver")
				require.Empty(t, h.sandboxSlots)
				require.Empty(t, h.semaphore)
			})
		})
	}
}

func TestResolveHandlerGroupFailureCause(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bindings    []string
		failureKind ResolverErrorKind
		siblingKind ResolverErrorKind
		status      int
		reason      string
	}{
		{"denied first", []string{"internal-api", "extra-api"}, ResolverDenied, "", http.StatusForbidden, "forbidden"},
		{"denied last", []string{"extra-api", "internal-api"}, ResolverDenied, "", http.StatusForbidden, "forbidden"},
		{"unavailable first", []string{"internal-api", "extra-api"}, ResolverUnavailable, "", http.StatusServiceUnavailable, "resolver unavailable"},
		{"unavailable last", []string{"extra-api", "internal-api"}, ResolverUnavailable, "", http.StatusServiceUnavailable, "resolver unavailable"},
		{"independent failures in binding order", []string{"extra-api", "internal-api"}, ResolverDenied, ResolverUnavailable, http.StatusServiceUnavailable, "resolver unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				siblingEntered := make(chan struct{})
				h := newLimitedResolveHandler(t, func(ctx context.Context, input ResolveInput) (*ResolverDecision, error) {
					if input.Binding == "internal-api" {
						<-siblingEntered
						return nil, &ResolverError{Kind: tc.failureKind}
					}
					close(siblingEntered)
					<-ctx.Done()
					if tc.siblingKind != "" {
						return nil, &ResolverError{Kind: tc.siblingKind}
					}
					return nil, &ResolverError{Kind: ResolverTimeout, err: ctx.Err()}
				})
				var outcomes []string
				h.audit = func(event ResolveAuditEvent) { outcomes = append(outcomes, event.Resolution) }

				rec := postLimitedResolve(context.Background(), h, "a", limitedResolveGroupBody(tc.bindings...))
				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				require.Equal(t, tc.reason, strings.TrimSpace(rec.Body.String()))
				require.Equal(t, []string{"denied", "denied"}, outcomes)
			})
		})
	}

	for _, tc := range []struct {
		name    string
		status  int
		reason  string
		outcome string
	}{
		{"failure with queued binding", http.StatusForbidden, "forbidden", "denied"},
		{"deadline with queued binding", http.StatusGatewayTimeout, "resolver timeout", "timeout"},
		{"parent cancellation with queued binding", http.StatusGatewayTimeout, "resolver timeout", "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fail := make(chan struct{}, 1)
				entered := make(chan struct{}, 3)
				h := newLimitedResolveHandler(t, func(ctx context.Context, input ResolveInput) (*ResolverDecision, error) {
					entered <- struct{}{}
					if input.Request.Path == "/v1/retry" {
						return &ResolverDecision{}, nil
					}
					select {
					case <-fail:
						return nil, &ResolverError{Kind: ResolverDenied}
					case <-ctx.Done():
						return nil, &ResolverError{Kind: ResolverTimeout, err: ctx.Err()}
					}
				})
				var outcomes []string
				h.audit = func(event ResolveAuditEvent) { outcomes = append(outcomes, event.Resolution) }

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				body := limitedResolveGroupBody("internal-api", "extra-api", "third-api")
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- postLimitedResolve(ctx, h, "a", body) }()
				synctest.Wait()
				require.Len(t, entered, 2)
				require.Empty(t, done)
				requireResolverCache(t, h, 1, 3)

				switch tc.name {
				case "failure with queued binding":
					fail <- struct{}{}
				case "deadline with queued binding":
					time.Sleep(h.timeout)
				case "parent cancellation with queued binding":
					cancel()
				}
				synctest.Wait()
				require.Len(t, done, 1, "the group finished at the current virtual time")
				rec := <-done
				require.Len(t, entered, 2, "the queued binding never reached the resolver")
				require.Empty(t, h.sandboxSlots)
				require.Empty(t, h.semaphore)
				requireResolverCache(t, h, 1, 0)
				retry := strings.Replace(validResolveBody(), "/v1/foo", "/v1/retry", 1)
				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				require.Equal(t, tc.reason, strings.TrimSpace(rec.Body.String()))
				require.Equal(t, []string{tc.outcome, tc.outcome, tc.outcome}, outcomes)
				require.Equal(t, http.StatusOK, postLimitedResolve(context.Background(), h, "a", retry).Code)
				require.Len(t, entered, 3, "the retry reached the resolver")
			})
		})
	}
}

func TestResolveHandlerClearsSandboxSlotsAfterResolverFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		siblingEntered := make(chan struct{})
		siblingCanceled := make(chan struct{})
		h := newLimitedResolveHandler(t, func(ctx context.Context, input ResolveInput) (*ResolverDecision, error) {
			switch input.Request.Path {
			case "/v1/timeout":
				<-ctx.Done()
				return nil, &ResolverError{Kind: ResolverTimeout}
			case "/v1/denied":
				return nil, &ResolverError{Kind: ResolverDenied}
			case "/v1/group":
				if input.Binding == "extra-api" {
					close(siblingEntered)
					<-ctx.Done()
					close(siblingCanceled)
					return nil, &ResolverError{Kind: ResolverTimeout}
				}
				<-siblingEntered
				return nil, &ResolverError{Kind: ResolverDenied}
			default:
				return &ResolverDecision{}, nil
			}
		})
		ctx := context.Background()
		for _, tc := range []struct {
			body   string
			status int
			reason string
		}{
			{strings.Replace(validResolveBody(), "/v1/foo", "/v1/timeout", 1), http.StatusGatewayTimeout, "resolver timeout"},
			{strings.Replace(validResolveBody(), "/v1/foo", "/v1/denied", 1), http.StatusForbidden, "forbidden"},
			{strings.Replace(limitedResolveGroupBody("internal-api", "extra-api"), "/v1/foo", "/v1/group", 1), http.StatusForbidden, "forbidden"},
		} {
			rec := postLimitedResolve(ctx, h, "a", tc.body)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, tc.reason, strings.TrimSpace(rec.Body.String()))
			require.Empty(t, h.sandboxSlots)
			require.Empty(t, h.semaphore)
			rec = postLimitedResolve(ctx, h, "a", validResolveBody())
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Empty(t, h.sandboxSlots)
			require.Empty(t, h.semaphore)
		}
		select {
		case <-siblingCanceled:
		default:
			t.Fatal("the failed group did not cancel the in-flight sibling")
		}
	})
}

func TestResolveHandlerGroupRecheckInvalidationAndUnrelatedMutation(t *testing.T) {
	pol := testCredentialPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"*.internal.example.com"}]}`)
	baseReq := func() CreateRequest {
		return CreateRequest{
			Credentials: []Credential{
				{Name: "ex-1", Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": "https://r1.internal.example.com"})},
				{Name: "ex-2", Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": "https://r2.internal.example.com"})},
				{Name: "static-1", Source: mustMarshal(map[string]string{"type": "inline", "value": "static-v1"})},
				{Name: "unrelated-cred", Source: mustMarshal(map[string]string{"type": "inline", "value": "u-v1"})},
			},
			Bindings: []Binding{
				{
					Name:  "b1",
					Match: Match{Schemes: []string{"https"}, Hosts: []string{"*.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/*"}},
					Auth:  Auth{Credential: "ex-1"},
				},
				{
					Name:  "b2",
					Match: Match{Schemes: []string{"https"}, Hosts: []string{"api.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/v1/*"}},
					Auth:  Auth{Credential: "ex-2"},
				},
				{
					Name:  "s1",
					Match: Match{Schemes: []string{"https"}, Hosts: []string{"api.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/v1/*"}},
					Auth:  Auth{Type: "apiKey", Name: "X-Static", Credential: "static-1"},
				},
				{
					Name:  "unrelated",
					Match: Match{Schemes: []string{"https"}, Hosts: []string{"other.internal.example.com"}, Methods: []string{"GET"}, Paths: []string{"/*"}},
					Auth:  Auth{Type: "apiKey", Name: "X-Other", Credential: "unrelated-cred"},
				},
			},
		}
	}
	groupBody := func(bindings, siblings []string) string {
		payload := map[string]any{
			"bindings": bindings,
			"sni":      "api.internal.example.com",
			"request": map[string]any{
				"scheme": "https",
				"host":   "api.internal.example.com",
				"port":   443,
				"method": "GET",
				"path":   "/v1/data",
			},
		}
		if len(siblings) > 0 {
			payload["siblingBindings"] = siblings
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		return string(raw)
	}

	rev1 := int64(1)
	type mutationCase struct {
		name         string
		siblings     []string
		mutate       func(t *testing.T, store *Store)
		wantStatus   int
		wantResolved bool
	}
	cases := []mutationCase{
		{
			name: "delete completed first exchange binding while second pending fails closed",
			mutate: func(t *testing.T, store *Store) {
				_, err := store.Patch(MutationRequest{
					ExpectedRevision: &rev1,
					Bindings:         &BindingMutationSet{Delete: []string{"b1"}},
				}, pol)
				require.NoError(t, err)
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "replace completed first exchange credential endpoint while second pending fails closed",
			mutate: func(t *testing.T, store *Store) {
				_, err := store.Patch(MutationRequest{
					ExpectedRevision: &rev1,
					Credentials: &CredentialMutationSet{Replace: []Credential{{
						Name:   "ex-1",
						Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": "https://r1-new.internal.example.com"}),
					}}},
				}, pol)
				require.NoError(t, err)
			},
			wantStatus: http.StatusConflict,
		},
		{
			name:     "rotate sibling static credential while exchange pending fails closed",
			siblings: []string{"s1"},
			mutate: func(t *testing.T, store *Store) {
				_, err := store.Patch(MutationRequest{
					ExpectedRevision: &rev1,
					Credentials: &CredentialMutationSet{Replace: []Credential{{
						Name:   "static-1",
						Source: mustMarshal(map[string]string{"type": "inline", "value": "static-v2"}),
					}}},
				}, pol)
				require.NoError(t, err)
			},
			wantStatus: http.StatusConflict,
		},
		{
			name:     "unrelated mutation does not invalidate group",
			siblings: []string{"s1"},
			mutate: func(t *testing.T, store *Store) {
				_, err := store.Patch(MutationRequest{
					ExpectedRevision: &rev1,
					Credentials: &CredentialMutationSet{Replace: []Credential{{
						Name:   "unrelated-cred",
						Source: mustMarshal(map[string]string{"type": "inline", "value": "u-v2"}),
					}}},
				}, pol)
				require.NoError(t, err)
			},
			wantStatus:   http.StatusOK,
			wantResolved: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := testResolverReadyStore()
			_, err := store.Create(baseReq(), pol)
			require.NoError(t, err)

			b1Done := make(chan struct{})
			b2Started := make(chan struct{})
			releaseB2 := make(chan struct{})
			var auditMu sync.Mutex
			var audits []ResolveAuditEvent

			handler := NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
				return ResolveAccess{SandboxID: "sbx_group", Store: store}, nil
			})
			handler.audit = func(ev ResolveAuditEvent) {
				auditMu.Lock()
				audits = append(audits, ev)
				auditMu.Unlock()
			}
			handler.newClient = func(endpoint string) (ResolverClient, error) {
				return testResolverClientFunc(func(ctx context.Context, input ResolveInput) (*ResolverDecision, error) {
					if input.Binding == "b1" {
						defer close(b1Done)
						return &ResolverDecision{
							Headers:    map[string]string{"x-b1": "tok-1"},
							Redactions: []string{"tok-1"},
							Suppress:   map[string]struct{}{"x-b1": {}},
						}, nil
					}
					close(b2Started)
					select {
					case <-releaseB2:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return &ResolverDecision{
						Headers:    map[string]string{"x-b2": "tok-2"},
						Redactions: []string{"tok-2"},
						Suppress:   map[string]struct{}{"x-b2": {}},
					}, nil
				}), nil
			}

			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				req := httptest.NewRequest(
					http.MethodPost,
					"/credential-vault/_resolve",
					strings.NewReader(groupBody([]string{"b1", "b2"}, tc.siblings)),
				)
				req.Header.Set("Content-Type", "application/json")
				handler.ServeHTTP(rec, req)
			}()

			// Wait until b1 has already resolved and b2 is still pending.
			<-b1Done
			<-b2Started
			tc.mutate(t, store)
			close(releaseB2)
			<-done

			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			require.Len(t, audits, 2)
			if tc.wantResolved {
				var resp resolveGroupEndpointResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				require.Len(t, resp.Decisions, 2)
				require.Equal(t, "b1", resp.Decisions[0].Binding)
				require.Equal(t, "b2", resp.Decisions[1].Binding)
				for _, ev := range audits {
					require.Equal(t, "resolved", ev.Resolution)
				}
			} else {
				for _, ev := range audits {
					require.Equal(t, "denied", ev.Resolution)
				}
			}
		})
	}

	t.Run("semaphore capacity 1 does not deadlock group resolve", func(t *testing.T) {
		store := testResolverReadyStore()
		_, err := store.Create(baseReq(), pol)
		require.NoError(t, err)
		handler := NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
			return ResolveAccess{SandboxID: "sbx_group", Store: store}, nil
		})
		handler.semaphore = make(chan struct{}, 1)
		handler.audit = func(ResolveAuditEvent) {}
		handler.newClient = func(string) (ResolverClient, error) {
			return testResolverClientFunc(func(_ context.Context, input ResolveInput) (*ResolverDecision, error) {
				hdr := "x-" + input.Binding
				return &ResolverDecision{
					Headers:    map[string]string{hdr: "val-" + input.Binding},
					Redactions: []string{"val-" + input.Binding},
					Suppress:   map[string]struct{}{hdr: {}},
				}, nil
			}), nil
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(
			http.MethodPost,
			"/credential-vault/_resolve",
			strings.NewReader(groupBody([]string{"b1", "b2"}, []string{"s1"})),
		)
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp resolveGroupEndpointResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Decisions, 2)
	})

	t.Run("strict group decode rejects malformed payloads", func(t *testing.T) {
		handler := NewResolveHandler(func(*http.Request) (ResolveAccess, *ResolveAccessError) {
			return ResolveAccess{}, nil
		})
		handler.audit = func(ResolveAuditEvent) {}
		malformed := []string{
			`{"binding":"b1","bindings":["b1"],"sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			`{"bindings":[],"sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			`{"bindings":["b1","b1"],"sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			`{"bindings":["b1"],"siblingBindings":["b1"],"sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
			`{"binding":"b1","siblingBindings":["s1"],"sni":"api.internal.example.com","request":{"scheme":"https","host":"api.internal.example.com","method":"GET","path":"/"}}`,
		}
		for _, body := range malformed {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, body)
		}
	})
}
