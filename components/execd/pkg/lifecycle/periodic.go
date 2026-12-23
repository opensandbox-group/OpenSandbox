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

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/robfig/cron/v3"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

type PeriodicManager struct {
	cron     *cron.Cron
	ctx      context.Context
	cancel   context.CancelFunc
	running  map[string]*atomic.Bool
	entryIDs map[string]cron.EntryID
	names    []string // configured order

	mu      sync.Mutex
	results map[string]HookStatus
}

func StartPeriodic(cfg *Config) (*PeriodicManager, error) {
	if cfg == nil || len(cfg.Periodic) == 0 {
		return nil, nil //nolint:nilnil // no manager is needed when periodic hooks are not configured
	}

	ctx, cancel := context.WithCancel(context.Background())
	manager := &PeriodicManager{
		cron:     cron.New(cron.WithChain(cron.Recover(cron.DefaultLogger))),
		ctx:      ctx,
		cancel:   cancel,
		running:  make(map[string]*atomic.Bool, len(cfg.Periodic)),
		entryIDs: make(map[string]cron.EntryID, len(cfg.Periodic)),
		names:    make([]string, 0, len(cfg.Periodic)),
		results:  make(map[string]HookStatus, len(cfg.Periodic)),
	}
	for _, configured := range cfg.Periodic {
		hook := configured
		manager.running[hook.Name] = &atomic.Bool{}
		entryID, err := manager.cron.AddFunc(hook.Schedule, func() { manager.run(hook) })
		if err != nil {
			cancel()
			return nil, fmt.Errorf("parse periodic hook %q schedule: %w", hook.Name, err)
		}
		manager.entryIDs[hook.Name] = entryID
		manager.names = append(manager.names, hook.Name)
	}
	manager.cron.Start()
	return manager, nil
}

func (m *PeriodicManager) run(periodic PeriodicHook) {
	running := m.running[periodic.Name]
	if !running.CompareAndSwap(false, true) {
		log.Warn("lifecycle: periodic hook %q skipped because its previous run is still active", periodic.Name)
		return
	}
	releaseRunning := true
	defer func() {
		if releaseRunning {
			running.Store(false)
		}
	}()

	log.Info("lifecycle: periodic hook %q started", periodic.Name)
	hook := periodic.hook()
	result := RunHook(m.ctx, hook)
	canceled := errors.Is(result.Err, context.Canceled)
	if !canceled {
		m.record(periodic.Name, result)
	}
	if result.Incomplete {
		releaseRunning = false
		m.cron.Remove(m.entryIDs[periodic.Name])
		log.Error("lifecycle: periodic hook %q did not exit after cancellation; future runs disabled", periodic.Name)
		return
	}
	if result.TimedOut {
		log.Warn("lifecycle: periodic hook %q timed out after %s", periodic.Name, hook.timeout())
		return
	}
	if canceled {
		log.Info("lifecycle: periodic hook %q canceled during shutdown", periodic.Name)
		return
	}
	if result.Err != nil {
		log.Warn("lifecycle: periodic hook %q failed exit_code=%d duration=%s: %v", periodic.Name, result.ExitCode, result.Duration, result.Err)
		return
	}
	log.Info("lifecycle: periodic hook %q completed exit_code=0 duration=%s", periodic.Name, result.Duration)
}

func (m *PeriodicManager) record(name string, result Result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := m.results[name]
	status.record(result)
	m.results[name] = status
}

// Status reports the periodic hooks in their configured order.
func (m *PeriodicManager) Status() []PeriodicHookStatus {
	if m == nil {
		return nil
	}
	statuses := make([]PeriodicHookStatus, 0, len(m.names))
	for _, name := range m.names {
		status := PeriodicHookStatus{Name: name}
		// The entry is gone once a hook that ignored cancellation is disabled.
		if next := m.cron.Entry(m.entryIDs[name]).Next; !next.IsZero() {
			next = next.UTC()
			status.NextRunAt = &next
		}
		m.mu.Lock()
		status.HookStatus = m.results[name]
		m.mu.Unlock()
		statuses = append(statuses, status)
	}
	return statuses
}

func (m *PeriodicManager) Stop() {
	if m == nil {
		return
	}
	m.cancel()
	ctx := m.cron.Stop()
	<-ctx.Done()
}
