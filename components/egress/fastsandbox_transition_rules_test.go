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
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandboxnft"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// transitionRuleModel interprets cumulative add-rule, flush-chain,
// delete-chain, add/delete-element, and delete-table effects from the real
// production Applier. This is a narrow script-order model, not a kernel/netns
// or live packet-isolation test.
type transitionRuleModel struct {
	scripts []string
	rules   []string
	maps    map[string]map[string]string
}

func (m *transitionRuleModel) run(_ context.Context, script string) ([]byte, error) {
	m.scripts = append(m.scripts, script)
	if m.maps == nil {
		m.maps = make(map[string]map[string]string)
	}
	tablePrefix := "inet " + fastsandboxnft.TableName + " "
	for _, line := range strings.Split(script, "\n") {
		fields := strings.Fields(line)
		switch {
		case line == "delete table inet "+fastsandboxnft.TableName:
			m.rules = nil
			m.maps = make(map[string]map[string]string)
		case len(fields) == 5 && (fields[0] == "flush" || fields[0] == "delete") && fields[1] == "chain":
			prefix := "add rule " + strings.Join(fields[2:], " ") + " "
			retained := m.rules[:0]
			for _, r := range m.rules {
				if !strings.HasPrefix(r, prefix) {
					retained = append(retained, r)
				}
			}
			m.rules = retained
		case strings.HasPrefix(line, "add rule "+tablePrefix):
			m.rules = append(m.rules, line)
		case strings.HasPrefix(line, "add element "+tablePrefix):
			rest := strings.TrimPrefix(line, "add element "+tablePrefix)
			name, body, ok := strings.Cut(rest, " { ")
			if ok {
				body = strings.TrimSuffix(strings.TrimSpace(body), "}")
				key, val, isMap := strings.Cut(strings.TrimSpace(body), " : ")
				if isMap {
					if m.maps[name] == nil {
						m.maps[name] = make(map[string]string)
					}
					m.maps[name][strings.TrimSpace(key)] = strings.TrimSpace(val)
				}
			}
		case strings.HasPrefix(line, "delete element "+tablePrefix):
			rest := strings.TrimPrefix(line, "delete element "+tablePrefix)
			name, body, ok := strings.Cut(rest, " { ")
			if ok && m.maps[name] != nil {
				key := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(body), "}"))
				delete(m.maps[name], key)
			}
		}
	}
	return nil, nil
}

func TestTransitionChangedIPRebuildRemovesCumulativeOldDispatch(t *testing.T) {
	for _, unknownAfterPartialInstall := range []bool{false, true} {
		name := "active-old"
		if unknownAfterPartialInstall {
			name = "unknown-old-network-after-partial-install"
		}
		t.Run(name, func(t *testing.T) {
			srv, reg, _ := fastSandboxTestServer(t)
			model := &transitionRuleModel{}
			srv.nft = fastsandboxnft.NewApplier(model.run, fastsandboxnft.Options{MitmRedirectPort: 18080})
			subj := subject.FromSandboxUID(testUID)
			if unknownAfterPartialInstall {
				failing := func(context.Context, []netip.Addr, int) error {
					return errors.New("gateway redirect failure after nft install")
				}
				srv.SetGatewayDNSRedirects(failing, failing)
			}
			initial := doAction(t, srv, bindBody(t, testUID, testIP, testFenceR, testFenceA, 1, vaultAllowPolicy()))
			if unknownAfterPartialInstall {
				require.Equal(t, http.StatusInternalServerError, initial.Code)
				// Model older failure metadata: actual nft rules exist, successful
				// attachment bookkeeping does not. Unknown must take Remove path.
				srv.mu.Lock()
				delete(srv.subjAtt, subj)
				srv.mu.Unlock()
				noop := func(context.Context, []netip.Addr, int) error { return nil }
				srv.SetGatewayDNSRedirects(noop, noop)
			} else {
				require.Equal(t, http.StatusOK, initial.Code)
				require.Equal(t, http.StatusOK, doAction(t, srv, hookBody(t, testUID, testFenceR, testFenceA, constants.HookDataPlaneReady)).Code)
				require.Equal(t, subject.StateActive, mustState(reg.Get(subj)))
			}
			unrelatedPolicy := `{"defaultAction":"allow"}`
			unrelated := setBindingAndReady(t, srv, reg, "unrelated", "10.0.0.9", &unrelatedPolicy)
			unrelatedRules := func() []string {
				var rules []string
				for _, rule := range model.rules {
					if strings.Contains(rule, "s_unrelated") {
						rules = append(rules, rule)
					}
				}
				return rules
			}
			beforeUnrelated := unrelatedRules()
			require.Contains(t, strings.Join(beforeUnrelated, "\n"), "meta mark set 0x2")
			for _, mapName := range []string{"dispatch_v4", "marking_v4", "mitm_input_v4"} {
				require.Contains(t, model.maps[mapName][testIP], "s_u_1")
				require.Contains(t, model.maps[mapName]["10.0.0.9"], "s_unrelated")
			}
			before := len(model.scripts)
			require.Equal(t, http.StatusOK, doAction(t, srv, bindBody(t, testUID, "10.0.0.6", "B", "B-att", 2, vaultAllowPolicy())).Code)
			assert.GreaterOrEqual(t, len(model.scripts)-before, 2, "Remove must precede the new deny-first install")
			assert.NotContains(t, model.scripts[before], "delete table inet "+fastsandboxnft.TableName)
			assert.Contains(t, model.scripts[before], "delete element inet "+fastsandboxnft.TableName+" dispatch_v4 { "+testIP+" }")
			if len(model.scripts) > before+1 {
				assert.Contains(t, model.scripts[before+1], "add element inet "+fastsandboxnft.TableName+" dispatch_v4 { 10.0.0.6 : jump subj_s_u_1 }")
			}
			require.ElementsMatch(t, beforeUnrelated, unrelatedRules(), "incremental remove must preserve unrelated active policy")
			for _, mapName := range []string{"dispatch_v4", "marking_v4", "mitm_input_v4"} {
				require.NotContains(t, model.maps[mapName], testIP)
				require.Contains(t, model.maps[mapName]["10.0.0.6"], "s_u_1")
				require.Contains(t, model.maps[mapName]["10.0.0.9"], "s_unrelated")
			}
			require.Equal(t, subject.StateActive, mustState(reg.Get(unrelated)))
			require.Equal(t, http.StatusOK, doAction(t, srv, bindBody(t, "successor", testIP, "C", "C-att", 1, vaultAllowPolicy())).Code)
			owner, ok := reg.Resolve(subject.SubjectKey{SourceIP: netip.MustParseAddr(testIP)})
			require.True(t, ok)
			require.Equal(t, subject.FromSandboxUID("successor"), owner)
			require.Equal(t, subject.StateDenying, mustState(reg.Get(owner)))
			require.ElementsMatch(t, beforeUnrelated, unrelatedRules())
			for _, mapName := range []string{"dispatch_v4", "marking_v4", "mitm_input_v4"} {
				verdict, exists := model.maps[mapName][testIP]
				require.True(t, exists, "reused IP must be mapped in %s", mapName)
				require.Contains(t, verdict, "s_successor")
				require.NotContains(t, verdict, "s_u_1")
			}
		})
	}
}
