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

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/mitmproxy"
)

func TestClassicSignerCAFailureNeverPublishesStartup(t *testing.T) {
	for _, failure := range []string{"different-signer", "missing-verifier", "child-exit"} {
		t.Run(failure, func(t *testing.T) {
			m := &mitmTransparent{
				cfg:       mitmproxy.Config{ListenPort: 18081, RequireSignerCA: true},
				restartCh: make(chan exitEvent, 64), shutdownCh: make(chan struct{}),
			}
			var exited func(error)
			deps := mitmLaunchDependencies{
				launch: func(cfg mitmproxy.Config) (*mitmproxy.Running, error) {
					exited = cfg.OnExit
					return &mitmproxy.Running{}, nil
				},
				listen: func(context.Context, string, time.Duration) error { return nil },
			}
			if failure != "missing-verifier" {
				deps.ca = func(context.Context, *mitmproxy.Running, string, []byte) (mitmCAPreparation, error) {
					if failure == "different-signer" {
						return mitmCAPreparation{}, fmt.Errorf("private CA does not match running mitmproxy signer")
					}
					exited(nil)
					return mitmCAPreparation{signer: []byte("reported signer snapshot")}, nil
				}
			}
			err := m.startInitial(context.Background(), deps, func() error {
				return nil
			})
			require.Error(t, err)
			require.Nil(t, m.running, "unverified or exited children must not become available")
			require.Nil(t, m.pending, "the unpublished child attempt must be disposed")
		})
	}
}

func TestClassicSignerCAExitBeforePublicationRetryPolicy(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown=%v", shutdown), func(t *testing.T) {
			t.Setenv(constants.EnvMitmproxyTransparent, "true")
			gate := mitmproxy.NewHealthGate()
			gate.SetReady(false)
			sameCA := []byte("same previously initialized CA")
			m := &mitmTransparent{
				cfg:      mitmproxy.Config{ListenPort: 18081, RequireSignerCA: true},
				signerCA: sameCA, nextGen: 1, currentGen: 1,
				restartCh: make(chan exitEvent, 64), shutdownCh: make(chan struct{}),
			}
			launches, retries := 0, 0
			var onExit func(error)
			var accepted *mitmproxy.Running
			deps := mitmLaunchDependencies{
				launch: func(cfg mitmproxy.Config) (*mitmproxy.Running, error) {
					launches++
					onExit = cfg.OnExit
					child := &mitmproxy.Running{}
					if launches == 2 {
						accepted = child
					}
					return child, nil
				},
				listen: func(context.Context, string, time.Duration) error { return nil },
				ca: func(context.Context, *mitmproxy.Running, string, []byte) (mitmCAPreparation, error) {
					if launches == 1 {
						onExit(nil)
						if shutdown {
							m.mu.Lock()
							m.stopping = true
							m.mu.Unlock()
						}
					}
					return mitmCAPreparation{signer: sameCA}, nil
				},
				retry: func(context.Context, <-chan struct{}, time.Duration) bool {
					retries++
					return retries == 1
				},
			}
			m.restartWithBackoffUsing(context.Background(), gate, deps)
			if shutdown {
				require.Equal(t, 1, launches)
				require.Zero(t, retries)
				require.True(t, gate.MitmPending())
				require.Nil(t, m.running)
				return
			}
			require.Equal(t, 2, launches, "the temporary child exit must allow a replacement attempt")
			require.Equal(t, 1, retries)
			require.Same(t, accepted, m.running)
			require.False(t, gate.MitmPending(), "the successful replacement must restore readiness")
			require.Equal(t, uint64(3), m.currentGen)
		})
	}
}

func TestClassicSharedCAIsPublishedOnlyAfterPreparation(t *testing.T) {
	for _, failure := range []string{"trust", "redirect", "canceled", "none"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			shared := filepath.Join(t.TempDir(), "mitmproxy-ca-cert.pem")
			signer := []byte("validated public CA artifact")
			trusted, redirected := false, false
			m := &mitmTransparent{
				cfg:       mitmproxy.Config{ListenPort: 18081, RequireSignerCA: true},
				restartCh: make(chan exitEvent, 64), shutdownCh: make(chan struct{}),
			}
			deps := mitmLaunchDependencies{
				launch: func(mitmproxy.Config) (*mitmproxy.Running, error) { return &mitmproxy.Running{}, nil },
				listen: func(context.Context, string, time.Duration) error { return nil },
				ca: func(caCtx context.Context, _ *mitmproxy.Running, _ string, _ []byte) (mitmCAPreparation, error) {
					_, err := os.Lstat(shared)
					require.ErrorIs(t, err, os.ErrNotExist)
					require.True(t, redirected, "do not update trust if redirect setup fails")
					_, hasDeadline := caCtx.Deadline()
					require.False(t, hasDeadline, "waiting for the CA lock must not use the listener deadline")
					if failure == "canceled" {
						cancel()
						require.ErrorIs(t, caCtx.Err(), context.Canceled, "shutdown must cancel the CA wait")
						return mitmCAPreparation{}, caCtx.Err()
					}
					if failure == "trust" {
						return mitmCAPreparation{}, os.ErrPermission
					}
					trusted = true
					return mitmCAPreparation{signer: signer, publish: func() error {
						require.True(t, trusted && redirected, "bootstrap must stay blocked until both preparations succeed")
						return os.WriteFile(shared, signer, 0o644)
					}}, nil
				},
			}
			err := m.startInitial(ctx, deps, func() error {
				_, err := os.Lstat(shared)
				require.ErrorIs(t, err, os.ErrNotExist, "redirect setup must not observe an already released CA latch")
				require.False(t, trusted, "redirect setup must precede the trust update")
				if failure == "redirect" {
					return os.ErrPermission
				}
				redirected = true
				return nil
			})
			if failure != "none" {
				want := os.ErrPermission
				if failure == "canceled" {
					want = context.Canceled
				}
				require.ErrorIs(t, err, want)
				_, err := os.Lstat(shared)
				require.ErrorIs(t, err, os.ErrNotExist)
				require.Nil(t, m.running)
				require.Nil(t, m.pending)
				return
			}
			require.NoError(t, err)
			published, err := os.ReadFile(shared)
			require.NoError(t, err)
			require.Equal(t, signer, published)
			require.NotNil(t, m.running)
		})
	}
}

func TestClassicUnpublishedExitsCannotFillWatcherQueue(t *testing.T) {
	t.Setenv(constants.EnvMitmproxyTransparent, "true")
	gate := mitmproxy.NewHealthGate()
	gate.SetReady(false)
	signer := []byte("initialized signer")
	m := &mitmTransparent{
		cfg:      mitmproxy.Config{ListenPort: 18081, RequireSignerCA: true},
		signerCA: signer, nextGen: 1, currentGen: 1, running: &mitmproxy.Running{},
		restartCh: make(chan exitEvent, 64), shutdownCh: make(chan struct{}),
	}
	t.Cleanup(m.signalShutdown)
	failures := cap(m.restartCh) + 2
	launches, retries := 0, 0
	blocked := false
	var onExit func(error)
	completeExit := func(callback func(error)) bool {
		done := make(chan struct{})
		go func() { callback(nil); close(done) }()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-done:
			return true
		case <-timer.C:
			m.signalShutdown()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("exit callback did not stop after manager shutdown")
			}
			return false
		}
	}
	deps := mitmLaunchDependencies{
		launch: func(cfg mitmproxy.Config) (*mitmproxy.Running, error) {
			launches++
			onExit = cfg.OnExit
			return &mitmproxy.Running{}, nil
		},
		listen: func(context.Context, string, time.Duration) error { return nil },
		ca: func(context.Context, *mitmproxy.Running, string, []byte) (mitmCAPreparation, error) {
			if launches <= failures && !completeExit(onExit) {
				blocked = true
				return mitmCAPreparation{}, fmt.Errorf("unpublished callback blocked")
			}
			return mitmCAPreparation{signer: signer}, nil
		},
		retry: func(context.Context, <-chan struct{}, time.Duration) bool {
			retries++
			return !blocked
		},
	}
	m.restartWithBackoffUsing(context.Background(), gate, deps)
	require.False(t, blocked)
	require.Equal(t, failures+1, launches)
	require.Equal(t, failures, retries)
	require.False(t, gate.MitmPending())
	require.Empty(t, m.restartCh, "unpublished exits have no asynchronous consumer")
	require.True(t, completeExit(onExit))
	select {
	case event := <-m.restartCh:
		require.Equal(t, m.currentGen, event.gen, "a published child must still notify the watcher")
	default:
		t.Fatal("published child exit was dropped")
	}
}

func TestClassicSignerChangeStopsAutomaticReplacement(t *testing.T) {
	t.Setenv(constants.EnvMitmproxyTransparent, "true")
	gate := mitmproxy.NewHealthGate()
	gate.SetReady(false)
	m := &mitmTransparent{
		cfg:       mitmproxy.Config{ListenPort: 18081, RequireSignerCA: true},
		signerCA:  []byte("initialized signer"),
		restartCh: make(chan exitEvent, 64), shutdownCh: make(chan struct{}),
	}
	launches, retries := 0, 0
	deps := mitmLaunchDependencies{
		launch: func(mitmproxy.Config) (*mitmproxy.Running, error) { launches++; return &mitmproxy.Running{}, nil },
		listen: func(context.Context, string, time.Duration) error { return nil },
		ca: func(context.Context, *mitmproxy.Running, string, []byte) (mitmCAPreparation, error) {
			return mitmCAPreparation{}, fmt.Errorf("reported identity: %w", errMitmSignerChanged)
		},
		retry: func(context.Context, <-chan struct{}, time.Duration) bool { retries++; return false },
	}
	m.restartWithBackoffUsing(context.Background(), gate, deps)
	require.Equal(t, 1, launches)
	require.Zero(t, retries)
	require.True(t, gate.MitmPending())
	require.Nil(t, m.running)
}

func TestFastSandboxAllModeRejectsExitedOrSupersededReplacement(t *testing.T) {
	for _, fault := range []string{"exit", "generation"} {
		t.Run(fault, func(t *testing.T) {
			t.Setenv(constants.EnvMitmproxyTransparent, "true")
			gate := mitmproxy.NewHealthGate()
			gate.SetReady(false)
			// Explicit all has neither a signer-CA requirement nor a subject owner.
			m := &mitmTransparent{
				cfg:       mitmproxy.Config{ListenPort: 18081},
				restartCh: make(chan exitEvent, 64), shutdownCh: make(chan struct{}),
			}
			var onExit func(error)
			var accepted *mitmproxy.Running
			launches, retries := 0, 0
			deps := mitmLaunchDependencies{
				launch: func(cfg mitmproxy.Config) (*mitmproxy.Running, error) {
					launches++
					onExit = cfg.OnExit
					child := &mitmproxy.Running{}
					if launches == 2 {
						accepted = child
					}
					return child, nil
				},
				listen: func(context.Context, string, time.Duration) error {
					if launches == 1 {
						if fault == "exit" {
							onExit(nil)
						} else {
							m.mu.Lock()
							m.launchGen++
							m.mu.Unlock()
						}
					}
					return nil
				},
				retry: func(context.Context, <-chan struct{}, time.Duration) bool {
					retries++
					require.True(t, gate.MitmPending())
					require.Nil(t, m.running, "an exited or superseded child must never become current")
					require.Empty(t, m.restartCh)
					return retries == 1
				},
			}
			m.restartWithBackoffUsing(context.Background(), gate, deps)
			require.Equal(t, 2, launches)
			require.Equal(t, 1, retries)
			require.Same(t, accepted, m.running)
			require.False(t, gate.MitmPending())
			require.Empty(t, m.restartCh)
			onExit(nil)
			select {
			case event := <-m.restartCh:
				require.Equal(t, m.currentGen, event.gen)
			default:
				t.Fatal("the live replacement's later exit must still notify the watcher")
			}
		})
	}
}
