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

package iptables

import (
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestScanControlBypassIsOptIn(t *testing.T) {
	for _, policyMode := range []string{"dns+nft", "forward"} {
		t.Setenv(constants.EnvEgressMode, policyMode)
		for _, mode := range []string{"off", "detect", "quarantine"} {
			t.Setenv(constants.EnvScanDetection, mode)
			scripts := []string{dnsRedirectNftScript(15353, nil), transparentNftScript(8080, 10042, "80,443"), forwardRedirectNftScript(15001), meshCompatNftScript(MeshCompatConfig{DNSPort: 15353, MeshProxyUID: 1337, MitmPort: 8080, MitmUID: 10042, MitmDports: "80,443"})}
			for _, script := range scripts {
				require.Equal(t, (mode == "quarantine" || mode == "detect" && policyMode == "forward"), strings.Contains(script, "mark 0x10 return"))
			}
			for _, rules := range [][][]string{dnsRedirectRules(15353, nil, "-A"), transparentHTTPRules(8080, 10042, "80,443", "-A")} {
				var text strings.Builder
				for _, rule := range rules {
					text.WriteString(strings.Join(rule, " ") + "\n")
				}
				require.Equal(t, (mode == "quarantine" || mode == "detect" && policyMode == "forward"), strings.Contains(text.String(), "--mark 0x10 -j RETURN"))
				if mode == "quarantine" || mode == "detect" && policyMode == "forward" {
					require.Less(t, strings.Index(text.String(), "--mark 0x10"), strings.Index(text.String(), "-j REDIRECT"))
				}
			}
		}
	}

}

func TestScanControlRemovalAfterModeChange(t *testing.T) {
	t.Setenv(constants.EnvScanDetection, "quarantine")
	installed := append(dnsRedirectRules(15353, nil, "-A"), transparentHTTPRules(8080, 10042, "80,443", "-A")...)
	for _, mode := range []string{"off", "detect"} {
		t.Setenv(constants.EnvScanDetection, mode)
		t.Setenv(constants.EnvEgressMode, "dns+nft")
		removed := append(dnsRedirectRules(15353, nil, "-D"), transparentHTTPRules(8080, 10042, "80,443", "-D")...)
		for _, rule := range installed {
			if !strings.Contains(strings.Join(rule, " "), "--mark 0x") {
				continue
			}
			expected := append([]string(nil), rule...)
			expected[3] = "-D"
			require.Contains(t, removed, expected)
		}
		for _, rule := range removed {
			require.Equal(t, "-D", rule[3])
			require.Equal(t, "OUTPUT", rule[4])
		}
	}
	for _, mode := range []string{"off", "quarantine"} {
		t.Setenv(constants.EnvScanDetection, mode)
		require.Equal(t, 1, strings.Count(forwardRedirectNftScript(15001), "mark 0x8 return"))
	}
}
