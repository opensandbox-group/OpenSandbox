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
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/mitmproxy"
	"github.com/stretchr/testify/require"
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
				deps.ca = func(context.Context, *mitmproxy.Running, string, []byte) ([]byte, error) {
					if failure == "different-signer" {
						return nil, fmt.Errorf("private CA does not match running mitmproxy signer")
					}
					exited(nil)
					return []byte("reported signer snapshot"), nil
				}
			}
			prepared := false
			err := m.startInitial(context.Background(), deps, func() error {
				prepared = true
				return nil
			})
			require.Error(t, err)
			require.False(t, prepared, "unverified children must not prepare redirects")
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
				ca: func(context.Context, *mitmproxy.Running, string, []byte) ([]byte, error) {
					if launches == 1 {
						onExit(nil)
						if shutdown {
							m.mu.Lock()
							m.stopping = true
							m.mu.Unlock()
						}
					}
					return sameCA, nil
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
