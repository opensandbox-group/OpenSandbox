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

	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var quarantineTotal metric.Int64Counter
var quarantineActive atomic.Int64
var subjectQuarantineActive atomic.Int64

func registerQuarantineMetrics() error {
	quarantineTotal = nil
	profile := constants.ProfileSidecar
	active := &quarantineActive
	totalDescription := "Sidecar scan-containment quarantine transitions by trigger"
	activeDescription := "Whether sidecar scan-containment quarantine is currently enforced"
	if config.EnvGet(constants.EnvEgressProfile) == constants.ProfileFastSandbox {
		if mode := config.ScanDetectionMode(config.EnvLookup); mode != "detect" && mode != "quarantine" {
			return nil
		}
		profile = constants.ProfileFastSandbox
		active = &subjectQuarantineActive
		totalDescription = "Fast Sandbox Subject quarantine transitions by trigger"
		activeDescription = "Number of quarantined Fast Sandbox Subjects"
	}
	meter := otel.Meter("opensandbox/egress")
	var err error
	quarantineTotal, err = meter.Int64Counter(
		"egress.quarantine.total",
		metric.WithDescription(totalDescription),
	)
	if err != nil {
		return err
	}
	_, err = meter.Int64ObservableGauge(
		"egress.quarantine.active",
		metric.WithDescription(activeDescription),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(active.Load(), egressMetricOptWith(attribute.String("profile", profile)))
			return nil
		}),
	)
	return err
}

func SetQuarantineActive(active bool) {
	v := int64(0)
	if active {
		v = 1
	}
	quarantineActive.Store(v)
}

func SetSubjectQuarantineActive(n int64)     { subjectQuarantineActive.Store(n) }
func RecordSubjectQuarantine(trigger string) { recordQuarantine(constants.ProfileFastSandbox, trigger) }
func RecordQuarantine(trigger string)        { recordQuarantine(constants.ProfileSidecar, trigger) }
func recordQuarantine(profile, trigger string) {
	switch trigger {
	case "canary_cidr", "canary_port", "port_fanout", "ip_fanout":
	default:
		trigger = "unknown"
	}
	if quarantineTotal != nil {
		shared := egressSharedAttrs()
		attrs := make([]attribute.KeyValue, 0, len(shared)+2)
		attrs = append(attrs, shared...)
		attrs = append(attrs, attribute.String("profile", profile), attribute.String("trigger", trigger))
		quarantineTotal.Add(context.Background(), 1, metric.WithAttributes(attrs...))
	}
}
