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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

func validateClosedDNSPolicy(pol *policy.NetworkPolicy, enforcementMode string) error {
	if pol == nil || pol.DNSMode != policy.DNSModeClosed {
		return nil
	}
	if pol.DefaultAction != policy.ActionDeny {
		return fmt.Errorf("dnsMode closed requires defaultAction deny")
	}
	if enforcementMode != constants.PolicyDnsNft || !constants.IsTruthy(os.Getenv(constants.EnvMitmproxyTransparent)) {
		return fmt.Errorf("dnsMode closed requires dns+nft and transparent mitmproxy")
	}
	// Destination exemptions bypass port-53 interception for all processes in
	// the shared netns, including the workload, so they void this guarantee.
	if strings.TrimSpace(os.Getenv(constants.EnvNameserverExempt)) != "" {
		return fmt.Errorf("dnsMode closed does not support %s", constants.EnvNameserverExempt)
	}
	return nil
}

// This route is mounted only on the mitmproxy-owned Unix socket. The socket
// directory permissions keep workload processes in the shared netns out.
func (s *policyServer) handleClosedDNSResolve(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 512)
	defer r.Body.Close()
	var request struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid closed DNS request", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "invalid closed DNS request", http.StatusBadRequest)
		return
	}
	if request.Port < 1 || request.Port > 65535 {
		http.Error(w, "invalid closed DNS port", http.StatusBadRequest)
		return
	}
	// The reserved marker can also be a real forward-mode destination. Return
	// the active mode so mitmproxy preserves that destination without rewriting.
	if pol := s.proxy.CurrentPolicy(); pol == nil || pol.DNSMode != policy.DNSModeClosed {
		writeJSON(w, http.StatusOK, struct {
			Mode string `json:"mode"`
		}{Mode: policy.DNSModeForward})
		return
	}
	resolver, ok := s.proxy.(interface {
		ResolveClosedDomain(context.Context, string, int) (string, error)
	})
	if !ok {
		http.Error(w, "closed DNS resolver unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	address, err := resolver.ResolveClosedDomain(ctx, request.Host, request.Port)
	if err != nil {
		http.Error(w, "closed DNS host denied or unavailable", http.StatusForbidden)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Address string `json:"address"`
	}{Address: address})
}
