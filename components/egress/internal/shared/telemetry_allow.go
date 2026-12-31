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
	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
)

func TelemetryAllowRules() []policy.EgressRule {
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
	if usedFallback && config.EnvGet(constants.EnvHostIP) == host {
		if aliasRule, err := policy.ParseValidatedEgressRule(policy.ActionAllow, constants.SandboxHostLocalDomain); err == nil {
			rules = append(rules, aliasRule)
		}
	}
	log.Infof("telemetry: auto-allowing egress to OTLP endpoint %s:%s (deny.always can override)", host, port)
	return rules
}

// withTelemetryAllow appends the auto-generated OTLP allow rule(s) to the
// always-allow list so every effective-policy merge (startup, policy updates,
// always-file reloads) keeps telemetry egress open without duplicating rules.
func WithTelemetryAllow(allow []policy.EgressRule) []policy.EgressRule {
	rules := TelemetryAllowRules()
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
