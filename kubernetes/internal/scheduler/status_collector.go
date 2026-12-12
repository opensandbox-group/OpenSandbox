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

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

const defaultMaxConcurrentCollects = 32

type taskClientCreator func(ip string) taskClient

func newTaskStatusCollector(creator taskClientCreator, logger logr.Logger) taskStatusCollector {
	return &defaultTaskStatusCollector{
		creator:        creator,
		logger:         logger,
		maxConcurrency: defaultMaxConcurrentCollects,
		timeout:        defaultTimeout,
	}
}

type taskStatusCollector interface {
	Collect(ctx context.Context, ipList []string) (map[string]*api.Task, error) /*ip<->task*/
}

// TODO maybe cache
type defaultTaskStatusCollector struct {
	creator        taskClientCreator
	logger         logr.Logger
	maxConcurrency int
	timeout        time.Duration
}

func (s *defaultTaskStatusCollector) Collect(ctx context.Context, ipList []string) (map[string]*api.Task, error) {
	if len(ipList) == 0 {
		return make(map[string]*api.Task), nil
	}
	if err := ctx.Err(); err != nil {
		return make(map[string]*api.Task), err
	}

	uniqueIPs := make([]string, 0, len(ipList))
	seen := make(map[string]struct{}, len(ipList))
	for _, ip := range ipList {
		if _, exists := seen[ip]; exists {
			continue
		}
		seen[ip] = struct{}{}
		uniqueIPs = append(uniqueIPs, ip)
	}

	workers := s.maxConcurrency
	if workers <= 0 {
		workers = defaultMaxConcurrentCollects
	}
	if workers > len(uniqueIPs) {
		workers = len(uniqueIPs)
	}

	collectCtx := ctx
	var cancel context.CancelFunc
	timeout := s.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if timeout > 0 {
		collectCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	ret := make(map[string]*api.Task, len(uniqueIPs))
	var (
		mu      sync.Mutex
		errs    []error
		nextIdx atomic.Int64
		wg      sync.WaitGroup
	)

	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if collectCtx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(uniqueIPs) {
					return
				}
				if collectCtx.Err() != nil {
					return
				}
				ip := uniqueIPs[idx]
				task, err := s.collectOne(collectCtx, ip)
				if err != nil {
					s.logger.Error(err, "failed to GetTask", "ip", ip)
					mu.Lock()
					errs = append(errs, fmt.Errorf("get task status for pod IP %s: %w", ip, err))
					mu.Unlock()
					continue
				}
				// Keep an explicit nil entry when task == nil so callers can
				// distinguish a confirmed empty task list from a failed or canceled query.
				mu.Lock()
				ret[ip] = task
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if err := collectCtx.Err(); err != nil && len(ret)+len(errs) < len(uniqueIPs) {
		errs = append(errs, err)
	}

	verboseLog := s.logger.V(3)
	if verboseLog.Enabled() {
		verboseLog.Info("Collect task status", "result", utils.DumpJSON(ret))
	}
	return ret, errors.Join(errs...)
}

func (s *defaultTaskStatusCollector) collectOne(ctx context.Context, ip string) (*api.Task, error) {
	client := s.creator(ip)
	return client.Get(ctx)
}
