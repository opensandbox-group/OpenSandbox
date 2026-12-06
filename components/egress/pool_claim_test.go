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

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

func TestPoolEmptyTokenFailsClosed(t *testing.T) {
	for _, token := range []string{"", " ", "\t"} {
		s := &policyServer{poolMode: true, claimID: "claim-a", token: token}
		r := httptest.NewRequest(http.MethodGet, "/policy", nil)
		r.Header.Set(constants.EgressAuthTokenHeader, token)
		if s.authorize(r) {
			t.Fatal("empty credential authorized")
		}
		for _, handler := range []http.HandlerFunc{s.handlePolicy, s.handleCredentialVault} {
			response := httptest.NewRecorder()
			handler(response, r)
			if response.Code != http.StatusUnauthorized {
				t.Fatal("empty credential reached protected handler")
			}
		}
	}
}

func TestPoolClaimRotation(t *testing.T) {
	old := strings.Repeat("a", 64)
	next := strings.Repeat("b", 64)
	proxy := &stubProxy{updated: policy.DefaultDenyPolicy()}
	s := &policyServer{poolMode: true, token: old, proxy: proxy}
	call := func(token, body string) int {
		r := httptest.NewRequest(http.MethodPut, "/claim", strings.NewReader(body))
		r.Header.Set(constants.EgressAuthTokenHeader, token)
		w := httptest.NewRecorder()
		s.handleClaim(w, r)
		return w.Code
	}
	body := `{"claimID":"claim-a","token":"` + next + `","networkPolicy":{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}}`
	auth := func(token string) bool {
		r := httptest.NewRequest(http.MethodGet, "/policy", nil)
		r.Header.Set(constants.EgressAuthTokenHeader, token)
		return s.authorize(r)
	}
	if auth(old) {
		t.Fatal("bootstrap token authorized policy before claim")
	}
	if got := call("", body); got != 401 {
		t.Fatalf("unauthenticated claim: %d", got)
	}
	if got := call(old, strings.Replace(body, next, "", 1)); got != 400 {
		t.Fatalf("empty next token: %d", got)
	}
	if got := call(old, body); got != 204 {
		t.Fatalf("claim: %d", got)
	}
	if len(proxy.updated.Egress) != 1 {
		t.Fatal("claim policy not applied")
	}
	if auth(old) || !auth(next) {
		t.Fatal("rotation did not fence old token")
	}
	if got := call(old, body); got != 401 {
		t.Fatalf("old token replay: %d", got)
	}
	if got := call(next, body); got != 204 {
		t.Fatalf("lost reply reconciliation: %d", got)
	}
	if got := call(next, strings.Replace(body, "claim-a", "claim-b", 1)); got != 409 {
		t.Fatalf("different claim: %d", got)
	}
	if got := call(next, strings.Replace(body, "example.com", "other.example.com", 1)); got != 409 {
		t.Fatalf("changed retry: %d", got)
	}
}

func TestPoolClaimPolicyFailureDoesNotPublishToken(t *testing.T) {
	old := strings.Repeat("a", 64)
	next := strings.Repeat("b", 64)
	s := &policyServer{poolMode: true, token: old, proxy: &stubProxy{updated: policy.DefaultDenyPolicy()}, nft: &stubNft{err: errors.New("apply failure")}}
	req := httptest.NewRequest(http.MethodPut, "/claim", strings.NewReader(`{"claimID":"claim-a","token":"`+next+`","networkPolicy":{"defaultAction":"deny","egress":[]}}`))
	req.Header.Set(constants.EgressAuthTokenHeader, old)
	response := httptest.NewRecorder()
	s.handleClaim(response, req)
	if response.Code != 500 || s.claimID != "" || s.token != old {
		t.Fatal("failed policy published claim credential")
	}
	req.Header.Set(constants.EgressAuthTokenHeader, next)
	if s.authorize(req) {
		t.Fatal("failed claim token authorized")
	}
	s.token = ""
	req.Header.Set(constants.EgressAuthTokenHeader, old)
	if s.authorize(req) {
		t.Fatal("cleared token authorized")
	}
}
