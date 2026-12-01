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
