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
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

func (s *policyServer) withClaimRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.claimMu.RLock()
		defer s.claimMu.RUnlock()
		next(w, r)
	}
}

// A pool pod serves one claim and is destroyed on release. The startup token
// belongs only to the controller; it never authorizes the policy or vault APIs.
func (s *policyServer) handleClaim(w http.ResponseWriter, r *http.Request) {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	if !s.poolMode {
		http.NotFound(w, r)
		return
	}
	provided := r.Header.Get(constants.EgressAuthTokenHeader)
	if strings.TrimSpace(s.token) == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(s.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPut {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ClaimID       string          `json:"claimID"`
		Token         string          `json:"token"`
		NetworkPolicy json.RawMessage `json:"networkPolicy"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.ClaimID == "" || len(req.Token) < 32 || strings.TrimSpace(req.Token) != req.Token || len(req.NetworkPolicy) == 0 {
		http.Error(w, "invalid claim", http.StatusBadRequest)
		return
	}
	if s.claimID != "" {
		if s.claimID == req.ClaimID && s.token == req.Token && s.claimPolicy == string(req.NetworkPolicy) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "pod already claimed", http.StatusConflict)
		return
	}
	if req.Token == s.token {
		http.Error(w, "claim requires a new token", http.StatusBadRequest)
		return
	}
	pol, err := policy.ParsePolicy(string(req.NetworkPolicy))
	if err != nil {
		http.Error(w, "invalid policy", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkRevisionPolicyAvailableLocked(r.Context()); err != nil {
		writeRevisionPolicyError(w, err)
		return
	}
	if !s.enforceEgressRuleLimit(w, len(pol.Egress)) {
		return
	}
	if err := s.validateCredentialVaultPolicyUpdate(pol); err != nil {
		http.Error(w, "invalid policy", http.StatusBadRequest)
		return
	}
	if ok, _ := s.commitPolicy(r.Context(), w, pol, "pool-claim", false); !ok {
		return
	}
	s.token = req.Token
	s.claimID = req.ClaimID
	s.claimPolicy = string(req.NetworkPolicy)
	w.WriteHeader(http.StatusNoContent)
}
