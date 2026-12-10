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

package controller

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/telemetry"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
)

// Allocator-path metrics; see docs/telemetry.md for the signal specification.
const (
	allocatorScheduleDurationMetricName          = "controller.allocator.schedule.duration"
	allocatorPersistAllocStateDurationMetricName = "controller.allocator.persist_alloc_state.duration"
	allocatorSyncAllocResultDurationMetricName   = "controller.allocator.sync_alloc_result.duration"
	allocatorSyncSingleAllocResultDurationName   = "controller.allocator.sync_single_alloc_result.duration"

	allocatorSuccessAttribute = "success"
)

var (
	allocatorScheduleDurationHistogram          metric.Float64Histogram
	allocatorPersistAllocStateDurationHistogram metric.Float64Histogram
	allocatorSyncAllocResultDurationHistogram   metric.Float64Histogram
	allocatorSyncSingleAllocResultHistogram     metric.Float64Histogram
)

func init() {
	allocatorScheduleDurationHistogram = telemetry.NewControllerDuration(allocatorScheduleDurationMetricName,
		"Duration of allocator schedule decisions")
	allocatorPersistAllocStateDurationHistogram = telemetry.NewControllerDuration(allocatorPersistAllocStateDurationMetricName,
		"Duration of persisting sandbox allocation state to the BatchSandbox annotation")
	allocatorSyncAllocResultDurationHistogram = telemetry.NewControllerDuration(allocatorSyncAllocResultDurationMetricName,
		"Duration of syncing the batch allocation result to all sandboxes")
	allocatorSyncSingleAllocResultHistogram = telemetry.NewControllerDuration(allocatorSyncSingleAllocResultDurationName,
		"Duration of syncing the allocation result for a single sandbox")
}

func recordAllocatorScheduleDuration(ctx context.Context, pool *sandboxv1alpha1.Pool, duration time.Duration, err error) {
	allocatorScheduleDurationHistogram.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("namespace", pool.Namespace),
		attribute.String("pool_name", pool.Name),
		attribute.Bool(allocatorSuccessAttribute, err == nil),
	))
}

func recordAllocatorPersistAllocStateDuration(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, duration time.Duration, err error) {
	allocatorPersistAllocStateDurationHistogram.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("namespace", sandbox.Namespace),
		attribute.String("pool_name", utils.EffectivePoolRef(sandbox)),
		attribute.Bool(allocatorSuccessAttribute, err == nil),
	))
}

func recordAllocatorSyncAllocResultDuration(ctx context.Context, pool *sandboxv1alpha1.Pool, duration time.Duration, err error) {
	allocatorSyncAllocResultDurationHistogram.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("namespace", pool.Namespace),
		attribute.String("pool_name", pool.Name),
		attribute.Bool(allocatorSuccessAttribute, err == nil),
	))
}

func recordAllocatorSyncSingleAllocResultDuration(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, duration time.Duration, err error) {
	allocatorSyncSingleAllocResultHistogram.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("namespace", sandbox.Namespace),
		attribute.String("pool_name", utils.EffectivePoolRef(sandbox)),
		attribute.Bool(allocatorSuccessAttribute, err == nil),
	))
}
