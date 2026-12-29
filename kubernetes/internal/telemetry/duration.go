// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package telemetry

import (
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

var controllerDurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// NewControllerDuration degrades to a no-op instrument on failure: telemetry must never
// take down controller startup.
func NewControllerDuration(name, description string) metric.Float64Histogram {
	histogram, err := otel.Meter("opensandbox/controller").Float64Histogram(
		name,
		metric.WithDescription(description),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(controllerDurationBuckets...),
	)
	if err != nil {
		logf.Log.Error(err, "telemetry: failed to create histogram, using no-op", "name", name)
		noopp, _ := noop.NewMeterProvider().Meter("noop").Float64Histogram(name)
		return noopp
	}
	return histogram
}
