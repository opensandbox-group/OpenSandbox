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

package fastsandbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/revision"
)

type exitEvent = shared.ExitEvent
type mitmLaunchDependencies = shared.MitmLaunchDependencies

func defaultMitmLaunchDependencies() mitmLaunchDependencies {
	return shared.DefaultMitmLaunchDependencies()
}

type subjectLaunchResult struct {
	running    *mitmproxy.Running
	generation uint64
}

type mitmTransparent struct {
	mu           sync.RWMutex
	running      *mitmproxy.Running
	currentGen   uint64
	stopping     bool
	port         int
	uid          uint32
	cfg          mitmproxy.Config
	subjectOwner *fastSandboxSubjectLaunchOwner
	nextGen      uint64
	launchGen    uint64
	launchExited bool
	pending      *subjectLaunchResult
	shutdownOnce sync.Once
	restartCh    chan exitEvent
	shutdownCh   chan struct{}
	watchDone    chan struct{}
}

func (m *mitmTransparent) publishRunning(r *mitmproxy.Running, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping || (m.launchGen != 0 && (m.launchExited || m.launchGen != gen)) {
		return false
	}
	m.running = r
	m.currentGen = gen
	m.launchGen, m.pending = 0, nil
	m.subjectOwner.published(r)
	return true
}

func (m *mitmTransparent) claimForShutdown() *mitmproxy.Running {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopping = true
	running := m.running
	m.running = nil
	return running
}

func (m *mitmTransparent) signalShutdown() {
	m.shutdownOnce.Do(func() {
		if m.shutdownCh != nil {
			close(m.shutdownCh)
		}
	})
}

func (m *mitmTransparent) stopChild(running *mitmproxy.Running, timeout time.Duration) {
	if running == nil {
		return
	}
	if m.subjectOwner != nil && m.subjectOwner.stop != nil {
		m.subjectOwner.stop(running)
	} else {
		mitmproxy.GracefulShutdown(running, timeout)
	}
}

func (m *mitmTransparent) shutdown(timeout time.Duration) {
	running := m.claimForShutdown()
	m.signalShutdown()
	m.subjectOwner.stopDrain()
	m.stopChild(running, timeout)
	if err := m.subjectOwner.close(running); err != nil {
		log.Errorf("[mitmproxy] subject session cleanup failed: %v", err)
	}
	shared.WaitWatchDone(m.watchDone, timeout)
}

func (m *mitmTransparent) closeSubjectSession(gen uint64) {
	m.mu.Lock()
	if m.currentGen != gen {
		m.mu.Unlock()
		return
	}
	running := m.running
	m.running = nil
	m.mu.Unlock()
	if err := m.subjectOwner.close(running); err != nil {
		log.Errorf("[mitmproxy] subject session cleanup failed: %v", err)
	}
}

func (m *mitmTransparent) getCurrentGen() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.currentGen
}

func (m *mitmTransparent) recordExit(gen uint64) {
	m.mu.Lock()
	if m.launchGen == gen {
		m.launchExited = true
	}
	m.mu.Unlock()
}

func (m *mitmTransparent) launchTaggedWithSubject(
	ctx context.Context,
	launchProcess func(mitmproxy.Config) (*mitmproxy.Running, error),
) (*subjectLaunchResult, error) {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil, revision.ErrClosed
	}
	if m.launchGen != 0 {
		m.mu.Unlock()
		return nil, revision.ErrBusy
	}
	m.nextGen++
	gen := m.nextGen
	m.launchGen, m.launchExited = gen, false
	m.mu.Unlock()

	cfg := m.cfg
	cfg.OnExit = func(err error) {
		m.recordExit(gen)
		select {
		case m.restartCh <- exitEvent{Gen: gen, Err: err}:
		case <-m.shutdownCh:
		}
	}

	var running *mitmproxy.Running
	var err error
	if m.subjectOwner != nil {
		running, err = m.subjectOwner.launch(ctx, cfg, launchProcess)
	} else {
		running, err = launchProcess(cfg)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.launchGen = 0
		return nil, err
	}
	result := &subjectLaunchResult{running: running, generation: gen}
	m.pending = result
	return result, nil
}

func (m *mitmTransparent) cleanupLaunch(result *subjectLaunchResult) {
	m.stopChild(result.running, time.Second)
	if err := m.subjectOwner.close(result.running); err != nil {
		log.Errorf("[mitmproxy] subject session cleanup failed: %v", err)
	}
	m.mu.Lock()
	if m.pending == result {
		m.pending, m.launchGen = nil, 0
	}
	m.mu.Unlock()
}

func (m *mitmTransparent) launchAndListen(ctx context.Context, deps mitmLaunchDependencies) (*subjectLaunchResult, error) {
	launchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	result, err := m.launchTaggedWithSubject(launchCtx, deps.Launch)
	if err != nil {
		return nil, err
	}
	waitAddr := fmt.Sprintf("127.0.0.1:%d", m.cfg.ListenPort)
	if err := deps.Listen(launchCtx, waitAddr, 15*time.Second); err != nil {
		m.cleanupLaunch(result)
		return nil, fmt.Errorf("wait listen %s: %w", waitAddr, err)
	}
	return result, nil
}

func (m *mitmTransparent) startInitial(ctx context.Context, deps mitmLaunchDependencies, prepare func() error) error {
	result, err := m.launchAndListen(ctx, deps)
	if err != nil {
		return err
	}
	if err := prepare(); err != nil {
		m.cleanupLaunch(result)
		return err
	}
	if !m.publishRunning(result.running, result.generation) {
		m.cleanupLaunch(result)
		return revision.ErrClosed
	}
	return nil
}

func (m *mitmTransparent) watchMitmproxy(ctx context.Context, gate *mitmproxy.HealthGate) {
	shared.WatchMitmLoop(ctx, m.shutdownCh, m.signalShutdown, m.restartCh, m.watchDone, m.getCurrentGen, func(ev exitEvent) {
		gate.SetReady(false)
		m.closeSubjectSession(ev.Gen)
		m.restartWithBackoff(ctx, gate)
	})
}

func (m *mitmTransparent) restartWithBackoff(ctx context.Context, gate *mitmproxy.HealthGate) {
	m.restartWithBackoffUsing(ctx, gate, defaultMitmLaunchDependencies())
}

func (m *mitmTransparent) restartWithBackoffUsing(ctx context.Context, gate *mitmproxy.HealthGate, deps mitmLaunchDependencies) {
	shared.RestartWithBackoff(ctx, m.shutdownCh, deps.Retry, func(attempt int) (bool, error) {
		result, err := m.launchAndListen(ctx, deps)
		if err == nil {
			if !m.publishRunning(result.running, result.generation) {
				err = revision.ErrTransportUnavailable
				m.mu.RLock()
				if m.stopping {
					err = revision.ErrClosed
				}
				m.mu.RUnlock()
			} else {
				gate.SetReady(true)
			}
			if err == nil {
				log.Infof("[mitmproxy] mitmdump restarted (gen %d, attempt %d)", result.generation, attempt)
				return true, nil
			}
			m.cleanupLaunch(result)
		}
		if errors.Is(err, revision.ErrClosed) || ctx.Err() != nil {
			return true, err
		}
		return false, err
	})
}
