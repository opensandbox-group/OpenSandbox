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

package telemetry

import (
	"context"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// RecordTLSAdmission counts closed admission outcomes received from the system
// addon. Validation bounds labels; the log channel does not authenticate sources.
func RecordTLSAdmission(decision, reason string) {
	valid := false
	switch decision {
	case "decrypt":
		valid = reason == "binding_host"
	case "passthrough":
		switch reason {
		case "ech", "no_sni", "static_ignore", "no_binding_host":
			valid = true
		}
	case "deny":
		switch reason {
		case "unknown_identity", "invalid_sni", "snapshot_missing", "generation_mismatch",
			"invalid_input", "non_canonical_port", "registry_exhausted", "admission_disabled", "ssl_insecure", "malformed_extensions":
			valid = true
		}
	}
	if !valid || tlsAdmissionConnections == nil {
		return
	}
	shared := egressSharedAttrs()
	attrs := make([]attribute.KeyValue, 0, len(shared)+3)
	attrs = append(attrs, shared...)
	attrs = append(attrs, attribute.String("mode", "credential-bound"),
		attribute.String("decision", decision), attribute.String("reason", reason))
	tlsAdmissionConnections.Add(context.Background(), 1, metric.WithAttributes(attrs...))
}

// RecordTLSBudget observes current slots without retaining subject identities.
// Histograms are event observations, not time-weighted occupancy or RSS.
func RecordTLSBudget(scope string, occupied, budget int64) {
	RecordTLSBudgetForProfile("fast-sandbox", scope, occupied, budget)
}

// RecordTLSBudgetForProfile observes current slots tagged with the owning egress
// profile ("fast-sandbox" or "sidecar"). Sidecar only admits process-scoped observations.
func RecordTLSBudgetForProfile(profile, scope string, occupied, budget int64) {
	validScope := scope == "process" || (profile == "fast-sandbox" && scope == "subject")
	if (profile != "fast-sandbox" && profile != "sidecar") || !validScope ||
		budget < 1 || budget > 1<<20 || occupied < 0 || occupied > budget ||
		tlsRegistryOccupancy == nil || tlsRegistryBudget == nil {
		return
	}
	shared := egressSharedAttrs()
	attrs := make([]attribute.KeyValue, 0, len(shared)+2)
	attrs = append(attrs, shared...)
	attrs = append(attrs, attribute.String("profile", profile), attribute.String("scope", scope))
	opts := metric.WithAttributes(attrs...)
	tlsRegistryOccupancy.Record(context.Background(), occupied, opts)
	tlsRegistryBudget.Record(context.Background(), budget, opts)
}

// TLSConnectionSampler belongs to one credential-bound mitmdump incarnation.
type TLSConnectionSampler struct {
	profile string
	budget  int64
	latest  atomic.Pointer[tlsConnectionCounts]
}

type tlsConnectionCounts struct{ active, draining int64 }

var currentTLSConnectionSampler atomic.Pointer[TLSConnectionSampler]

func StartTLSConnectionSampler(budget int64) *TLSConnectionSampler {
	return StartTLSConnectionSamplerForProfile("fast-sandbox", budget)
}

func StartTLSConnectionSamplerForProfile(profile string, budget int64) *TLSConnectionSampler {
	if profile != "sidecar" {
		profile = "fast-sandbox"
	}
	sampler := &TLSConnectionSampler{profile: profile, budget: budget}
	currentTLSConnectionSampler.Store(sampler)
	return sampler
}

func (s *TLSConnectionSampler) Profile() string {
	if s == nil || s.profile == "" {
		return "fast-sandbox"
	}
	return s.profile
}

func (s *TLSConnectionSampler) Record(active, draining int64) {
	if s == nil || active < 0 || draining < 0 || draining > s.budget || active > s.budget-draining {
		return
	}
	s.latest.Store(&tlsConnectionCounts{active: active, draining: draining})
}

func (s *TLSConnectionSampler) Stop() {
	if s != nil {
		// Keep exporting zero until a new child owns the sample. Late log
		// lines and shutdown from older incarnations cannot replace its data.
		currentTLSConnectionSampler.CompareAndSwap(s, &TLSConnectionSampler{profile: s.Profile()})
	}
}

func observeTLSConnections(_ context.Context, observer metric.Int64Observer) error {
	sampler := currentTLSConnectionSampler.Load()
	if sampler == nil {
		return nil
	}
	var counts tlsConnectionCounts
	if sample := sampler.latest.Load(); sample != nil {
		counts = *sample
	}
	profile := sampler.Profile()
	// attribute.NewSet sorts its input slice in place, so each observation must
	// own a dedicated backing array; sharing spare capacity corrupts attributes.
	shared := egressSharedAttrs()
	activeAttrs := make([]attribute.KeyValue, 0, len(shared)+2)
	activeAttrs = append(activeAttrs, shared...)
	activeAttrs = append(activeAttrs, attribute.String("profile", profile), attribute.String("state", "active"))
	drainingAttrs := make([]attribute.KeyValue, 0, len(shared)+2)
	drainingAttrs = append(drainingAttrs, shared...)
	drainingAttrs = append(drainingAttrs, attribute.String("profile", profile), attribute.String("state", "draining"))
	observer.Observe(counts.active, metric.WithAttributes(activeAttrs...))
	observer.Observe(counts.draining, metric.WithAttributes(drainingAttrs...))
	return nil
}
