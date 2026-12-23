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
	"context"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/mitm/mitmproxy"
	"github.com/alibaba/opensandbox/internal/safego"
)

// ExitEvent carries an OnExit notification tagged with the mitmdump generation
// that produced it, so watchers can distinguish the live process dying from
// a killed half-launched attempt being reaped.
type ExitEvent struct {
	Gen uint64
	Err error
}

// MitmLaunchDependencies are the process and listener boundaries used by both
// startup and restart supervisors.
type MitmLaunchDependencies struct {
	Launch func(mitmproxy.Config) (*mitmproxy.Running, error)
	Listen func(context.Context, string, time.Duration) error
	Retry  func(context.Context, <-chan struct{}, time.Duration) bool
}

func DefaultMitmLaunchDependencies() MitmLaunchDependencies {
	return MitmLaunchDependencies{
		Launch: mitmproxy.Launch,
		Listen: mitmproxy.WaitListenPortContext,
		Retry:  WaitMitmRetry,
	}
}

func WaitMitmRetry(ctx context.Context, shutdown <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-shutdown:
		return false
	case <-timer.C:
		return true
	}
}

// LaunchTagged starts mitmdump with an OnExit closure that publishes the death
// of this specific process (identified by gen) into restartCh.
func LaunchTagged(cfg mitmproxy.Config, restartCh chan<- ExitEvent, shutdownCh <-chan struct{}, gen uint64) (*mitmproxy.Running, error) {
	cfg.OnExit = func(err error) {
		select {
		case restartCh <- ExitEvent{Gen: gen, Err: err}:
		case <-shutdownCh:
			log.Warnf("[mitmproxy] dropping exit event during shutdown (gen=%d): %v", gen, err)
		}
	}
	return mitmproxy.Launch(cfg)
}

// WaitWatchDone waits for a supervisor watcher goroutine to close watchDone,
// logging an error if timeout elapses first.
func WaitWatchDone(watchDone <-chan struct{}, timeout time.Duration) {
	if watchDone == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-watchDone:
	case <-timer.C:
		log.Errorf("[mitmproxy] restart watcher did not stop within %s", timeout)
	}
}

// WatchMitmLoop bridges ctx cancellation to shutdown and dispatches live
// mitmdump exit events (filtering out stale generations) to onLiveExit.
func WatchMitmLoop(
	ctx context.Context,
	shutdownCh <-chan struct{},
	signalShutdown func(),
	restartCh <-chan ExitEvent,
	watchDone chan struct{},
	getCurrentGen func() uint64,
	onLiveExit func(ExitEvent),
) {
	// Closing shutdownCh on ctx cancel unblocks any OnExit closures that are
	// parked on the (now-unread) restartCh send so they don't leak past
	// shutdown.
	safego.Go(func() {
		select {
		case <-ctx.Done():
			signalShutdown()
		case <-shutdownCh:
		}
	})
	safego.Go(func() {
		defer close(watchDone)
		for {
			select {
			case ev := <-restartCh:
				select {
				case <-ctx.Done():
					return
				default:
				}
				cur := getCurrentGen()
				if ev.Gen != cur {
					log.Infof("[mitmproxy] ignoring stale exit event (gen=%d, current=%d): %v", ev.Gen, cur, ev.Err)
					continue
				}
				log.Errorf("[mitmproxy] mitmdump exited (gen=%d): %v; restarting...", ev.Gen, ev.Err)
				onLiveExit(ev)

			case <-ctx.Done():
				return
			case <-shutdownCh:
				return
			}
		}
	})
}

// RestartWithBackoff retries attempt with exponential backoff (1s..30s) until
// attempt returns done=true, ctx is cancelled, or retry returns false.
func RestartWithBackoff(
	ctx context.Context,
	shutdownCh <-chan struct{},
	retry func(context.Context, <-chan struct{}, time.Duration) bool,
	attempt func(int) (done bool, err error),
) {
	const maxBackoff = 30 * time.Second
	if retry == nil {
		retry = WaitMitmRetry
	}
	backoff := time.Second
	for n := 1; ; n++ {
		if ctx.Err() != nil {
			return
		}
		done, err := attempt(n)
		if done || ctx.Err() != nil {
			return
		}
		log.Warnf("[mitmproxy] restart attempt %d failed: %v; retrying in %s", n, err, backoff)
		if !retry(ctx, shutdownCh, backoff) {
			return
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func ParseScriptPaths(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}
