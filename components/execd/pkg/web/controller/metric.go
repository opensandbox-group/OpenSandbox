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

var errMetricsUnavailable = errors.New("resource snapshot unavailable")

type MetricController struct {
	*basicController
	revision     *binding.Snapshot
	readSnapshot func() (resources.Snapshot, bool)
}

func NewMetricController(ctx *gin.Context, revision *binding.Snapshot) *MetricController {
	return &MetricController{
		basicController: newBasicController(ctx),
		revision:        revision,
		readSnapshot:    resources.Latest,
	}
}

func (c *MetricController) GetMetrics() {
	metrics, err := c.readMetrics(c.revision)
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
			revision := binding.CurrentSnapshot()
			metrics, err := c.readMetrics(revision)
			if ctx.Err() != nil {
				return
			}
			if err == errMetricsUnavailable || revision != binding.CurrentSnapshot() || !c.canWatchBinding(revision) {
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

func (c *MetricController) canWatchBinding(revision *binding.Snapshot) bool {
	if c.revision == revision {
		return true
	}
	// A renewal can keep the stream when sandbox identity and credentials
	// are unchanged. A stream authorized for another allocation stays idle.
	initial, current := c.revision.Binding(), revision.Binding()
	return initial != nil && current != nil && initial.SandboxID == current.SandboxID &&
		initial.HasAccessToken == current.HasAccessToken && initial.AccessTokenHash == current.AccessTokenHash
}

func (c *MetricController) readMetrics(revision *binding.Snapshot) (*model.Metrics, error) {
	sample, ok := c.readSnapshot()
	if !ok || revision != binding.CurrentSnapshot() {
		return nil, errMetricsUnavailable
	}
	if sample.CPUErr != nil {
		return nil, fmt.Errorf("failed to get CPU percent: %w", sample.CPUErr)
	}
	if sample.MemoryErr != nil {
		return nil, fmt.Errorf("failed to get memory info: %w", sample.MemoryErr)
	}
	return &model.Metrics{
		CpuCount:    sample.CPUCount,
		CpuUsedPct:  sample.CPUPercent,
		MemTotalMiB: float64(sample.Memory.TotalBytes) / 1024 / 1024,
		MemUsedMiB:  float64(sample.Memory.UsedBytes) / 1024 / 1024,
		Timestamp:   sample.Timestamp.UnixMilli(),
	}, nil
}
