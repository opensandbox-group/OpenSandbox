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

package shared

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	slogger "github.com/alibaba/opensandbox/internal/logger"
)

// ReadBodyWithLimit reads at most limit bytes and fails when the body is
// longer, instead of silently dropping the rest.
func ReadBodyWithLimit(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("body exceeds %d bytes", limit)
	}
	return data, nil
}

func ReadPolicyRequestBody(r *http.Request) (string, error) {
	body, err := ReadBodyWithLimit(r.Body, constants.MaxPolicyBodyBytes)
	if err != nil {
		return "", err
	}
	raw := strings.TrimSpace(string(body))
	log.Infof("policy API: request body (%s %s): %s", r.Method, r.URL.Path, raw)
	return raw, nil
}

func AuthorizeToken(r *http.Request, token string) bool {
	if token == "" {
		return true
	}
	provided := r.Header.Get(constants.EgressAuthTokenHeader)
	if provided == "" {
		return false
	}
	if len(provided) != len(token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}

func FingerprintRules(deny, allow []policy.EgressRule) uint64 {
	h := fnv.New64a()
	writeSet := func(rs []policy.EgressRule) {
		keys := make([]string, len(rs))
		for i, r := range rs {
			var b strings.Builder
			b.WriteString(r.Action)
			b.WriteByte('|')
			b.WriteString(r.Target)
			if len(r.Ports) > 0 {
				b.WriteString("|ports=")
				ports := append([]int(nil), r.Ports...)
				sort.Ints(ports)
				for j, p := range ports {
					if j > 0 {
						b.WriteByte(',')
					}
					fmt.Fprintf(&b, "%d", p)
				}
			}
			if len(r.PortRanges) > 0 {
				b.WriteString("|ranges=")
				for j, pr := range r.PortRanges {
					if j > 0 {
						b.WriteByte(',')
					}
					fmt.Fprintf(&b, "%d-%d", pr.Lo, pr.Hi)
				}
			}
			keys[i] = b.String()
		}
		sort.Strings(keys)
		for _, k := range keys {
			_, _ = h.Write([]byte(k))
			_, _ = h.Write([]byte{0})
		}
	}
	writeSet(deny)
	_, _ = h.Write([]byte{0xff})
	writeSet(allow)
	return h.Sum64()
}

func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func ModeFromPolicy(p *policy.NetworkPolicy) string {
	if p == nil {
		return "deny_all"
	}
	if p.DefaultAction == policy.ActionAllow && len(p.Egress) == 0 {
		return "allow_all"
	} else if p.DefaultAction == policy.ActionDeny && len(p.Egress) == 0 {
		return "deny_all"
	}
	return "enforcing"
}

func policyRuleSummary(p *policy.NetworkPolicy) []map[string]string {
	if p == nil {
		return nil
	}
	return egressRulesSummary(p.Egress)
}

func egressRulesSummary(egress []policy.EgressRule) []map[string]string {
	out := make([]map[string]string, 0, len(egress))
	for _, r := range egress {
		out = append(out, map[string]string{
			"action": r.Action,
			"target": r.Target,
		})
	}
	return out
}

func LogEgressLoaded(pol *policy.NetworkPolicy) {
	if pol == nil {
		pol = policy.DefaultDenyPolicy()
	}
	fields := []slogger.Field{
		{Key: "opensandbox.event", Value: "egress.loaded"},
		{Key: "egress.default", Value: pol.DefaultAction},
		{Key: "rules", Value: policyRuleSummary(pol)},
	}
	log.Logger.With(fields...).Infof("egress policy loaded")
}

func LogEgressUpdated(defaultAction string, deltaEgress []policy.EgressRule) {
	fields := []slogger.Field{
		{Key: "opensandbox.event", Value: "egress.updated"},
		{Key: "egress.default", Value: defaultAction},
		{Key: "rules", Value: egressRulesSummary(deltaEgress)},
	}
	log.Logger.With(fields...).Infof("egress policy updated")
}

func LogEgressUpdateFailedWarn(msg string) {
	fields := []slogger.Field{
		{Key: "opensandbox.event", Value: "egress.update_failed"},
		{Key: "error", Value: msg},
	}
	log.Logger.With(fields...).Warnf("egress policy update failed")
}

func LogEgressUpdateFailedError(msg string) {
	fields := []slogger.Field{
		{Key: "opensandbox.event", Value: "egress.update_failed"},
		{Key: "error", Value: msg},
	}
	log.Logger.With(fields...).Errorf("egress policy update failed")
}
