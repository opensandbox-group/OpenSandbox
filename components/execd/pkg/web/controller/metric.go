// Copyright 2025 The OpenSandbox Authors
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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/resources"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

const metricSnapshotWaitTimeout = 250 * time.Millisecond

var errMetricsUnavailable = errors.New("resource snapshot unavailable")

type MetricController struct {
	*basicController
	revision     *binding.Snapshot
	readSnapshot func() (resources.Snapshot, bool)
	waitSnapshot func(context.Context) error
}

func NewMetricController(ctx *gin.Context, revision *binding.Snapshot) *MetricController {
	return &MetricController{
		basicController: newBasicController(ctx),
		revision:        revision,
		readSnapshot:    resources.Latest,
		waitSnapshot:    resources.WaitForSnapshot,
	}
}

func (c *MetricController) GetMetrics() {
	metrics, err := c.readMetricsWithWait()
	if err != nil {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error reading runtime metrics. %v", err),
		)
		return
	}

	c.RespondSuccess(metrics)
}

func (c *MetricController) readMetricsWithWait() (*model.Metrics, error) {
	metrics, err := c.readMetrics()
	if !errors.Is(err, errMetricsUnavailable) || c.waitSnapshot == nil {
		return metrics, err
	}
	// Do not wait or trigger sampling for a request whose admission already ended.
	if !c.revision.SameAccess(binding.CurrentSnapshot()) {
		return nil, errMetricsUnavailable
	}
	ctx, cancel := context.WithTimeout(c.ctx.Request.Context(), metricSnapshotWaitTimeout)
	defer cancel()
	if waitErr := c.waitSnapshot(ctx); waitErr != nil {
		return nil, errMetricsUnavailable
	}
	return c.readMetrics()
}

func (c *MetricController) WatchMetrics() {
	c.setupSSEResponse()

	ctx := c.ctx.Request.Context()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			metrics, err := c.readMetrics()
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errMetricsUnavailable) {
				continue
			}
			var frame any = metrics
			if err != nil {
				frame = map[string]string{"error": err.Error()}
			}
			msg, _ := json.Marshal(frame) //nolint:errchkjson
			if _, err := c.ctx.Writer.Write(append(msg, '\n')); err != nil {
				log.Error("metrics: write %s: %v", string(msg), err)
				return
			}
			if flusher, ok := c.ctx.Writer.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}
}

func (c *MetricController) readMetrics() (*model.Metrics, error) {
	sample, ok := c.readSnapshot()
	revision := binding.CurrentSnapshot()
	if !ok || !sample.Revision.SameAllocation(revision) || !c.revision.SameAccess(revision) {
		return nil, errMetricsUnavailable
	}
	if sample.CPUErr != nil {
		return nil, fmt.Errorf("failed to get CPU percent: %w", sample.CPUErr)
	}
	if sample.MemoryErr != nil {
		return nil, fmt.Errorf("failed to get memory info: %w", sample.MemoryErr)
	}
	return &model.Metrics{
		CpuCount:                 sample.CPUCount,
		CpuUsedPct:               sample.CPUPercent,
		MemTotalMiB:              float64(sample.Memory.TotalBytes) / 1024 / 1024,
		MemUsedMiB:               float64(sample.Memory.UsedBytes) / 1024 / 1024,
		Timestamp:                sample.Timestamp.UnixMilli(),
		CPUNrThrottled:           sample.CPUThrottling.CPUNrThrottled,
		CPUThrottledUsec:         sample.CPUThrottling.CPUThrottledUsec,
		WorkloadCPUNrThrottled:   sample.CPUThrottling.WorkloadCPUNrThrottled,
		WorkloadCPUThrottledUsec: sample.CPUThrottling.WorkloadCPUThrottledUsec,
		CPUSomePressureAvg10:     sample.Pressure.CPUSomeAvg10,
		MemFullPressureAvg10:     sample.Pressure.MemFullAvg10,
		IOFullPressureAvg10:      sample.Pressure.IOFullAvg10,
	}, nil
}
