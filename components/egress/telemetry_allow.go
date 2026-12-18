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
	"os"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
)

const sandboxHostLocalDomain = "sandbox.host.local"

// telemetryAllowRules returns an always-allow egress rule for the OTLP
// destination the exporter will dial, so metric export works under the default
// deny-all policy without operator-provided allowlist rules. The destination
// is the endpoint env URL (OTEL_EXPORTER_OTLP_METRICS_ENDPOINT /
// OTEL_EXPORTER_OTLP_ENDPOINT, as required by the OTLP exporters) or, only when
// neither is set, the node-IP fallback (HOST_IP / /etc/hostinfo). When the
// fallback resolves from HOST_IP, sandbox.host.local is also allowed so sandbox
// processes without HOST_IP can resolve it via egress DNS. A set-but-unparseable
// endpoint never falls back, so no rule is injected. Operators can still block
// the target via deny.always, which takes precedence. Returns nil when metrics
// are explicitly disabled or no OTLP destination is configured.
func telemetryAllowRules() []policy.EgressRule {
	if inttelemetry.MetricsDisabled() {
		return nil
	}
	usedFallback := false
	host, port, ok := inttelemetry.OTLPEndpointHostPort()
	if !ok {
		if inttelemetry.OTLPEndpointEnvSet() {
			log.Warnf("telemetry: configured OTLP endpoint is not a valid URL; skipping auto egress allow")
			return nil
		}
		host, port, ok = inttelemetry.OTLPEndpointNodeFallbackHostPort()
		usedFallback = ok
	}
	if !ok {
		return nil
	}
	rule, err := policy.ParseValidatedEgressRule(policy.ActionAllow, host)
	if err != nil {
		log.Warnf("telemetry: skipping auto egress allow for OTLP endpoint host %q: %v", host, err)
		return nil
	}
	rules := []policy.EgressRule{rule}
	if usedFallback && strings.TrimSpace(os.Getenv("HOST_IP")) == host {
		if aliasRule, err := policy.ParseValidatedEgressRule(policy.ActionAllow, sandboxHostLocalDomain); err == nil {
			rules = append(rules, aliasRule)
		}
	}
	log.Infof("telemetry: auto-allowing egress to OTLP endpoint %s:%s (deny.always can override)", host, port)
	return rules
}

// withTelemetryAllow appends the auto-generated OTLP allow rule(s) to the
// always-allow list so every effective-policy merge (startup, policy updates,
// always-file reloads) keeps telemetry egress open without duplicating rules.
func withTelemetryAllow(allow []policy.EgressRule) []policy.EgressRule {
	rules := telemetryAllowRules()
	if len(rules) == 0 {
		return allow
	}
	out := make([]policy.EgressRule, 0, len(allow)+len(rules))
	out = append(out, allow...)
	for _, rule := range rules {
		key := policy.CanonicalTargetKey(rule.Target)
		exists := false
		for _, existing := range out {
			if existing.Action == policy.ActionAllow && len(existing.Ports) == 0 && policy.CanonicalTargetKey(existing.Target) == key {
				exists = true
				break
			}
		}
		if !exists {
			out = append(out, rule)
		}
	}
	return out
}
