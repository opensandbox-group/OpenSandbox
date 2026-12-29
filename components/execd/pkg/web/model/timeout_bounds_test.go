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

package model

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A timeout is converted with time.Duration(n) * unit, which wraps past
// math.MaxInt64 nanoseconds; 18446744073710 ms wraps to about 0.45 ms.
func TestTimeoutsRejectValuesThatOverflowDuration(t *testing.T) {
	const maxMs = math.MaxInt64 / int64(time.Millisecond)
	const maxSeconds = math.MaxInt64 / int64(time.Second)

	command := func(ms int64) error {
		return (&RunCommandRequest{Command: "true", TimeoutMs: ms}).Validate()
	}
	require.NoError(t, command(maxMs))
	require.Error(t, command(maxMs+1))
	require.Error(t, command(18446744073710))

	session := func(ms int64) error {
		return (&RunInSessionRequest{Command: "true", Timeout: ms}).Validate()
	}
	require.NoError(t, session(maxMs))
	require.Error(t, session(maxMs+1))

	isolated := func(s int) error {
		return (&IsolatedRunRequest{Code: "true", TimeoutSeconds: s}).Validate()
	}
	require.NoError(t, isolated(int(maxSeconds)))
	require.Error(t, isolated(int(maxSeconds+1)))

	require.Positive(t, time.Duration(maxMs)*time.Millisecond)
	require.Positive(t, time.Duration(maxSeconds)*time.Second)
}

// The idle GC converts idle_timeout_seconds the same way; 18446744074 s wraps
// to about 290 ms, so a session asked to idle for centuries is reaped at the
// next sweep. Zero and negative values keep meaning "no idle timeout".
func TestIdleTimeoutRejectsValuesThatOverflowDuration(t *testing.T) {
	const maxSeconds = math.MaxInt64 / int64(time.Second)

	create := func(s int) error {
		return (&CreateIsolatedSessionRequest{
			Workspace:          &WorkspaceSpec{Path: "/workspace"},
			IdleTimeoutSeconds: s,
		}).Validate()
	}
	require.NoError(t, create(0))
	require.NoError(t, create(-1))
	require.NoError(t, create(int(maxSeconds)))
	require.Error(t, create(int(maxSeconds+1)))
	wraps := 18446744074
	require.Error(t, create(wraps))

	require.Positive(t, time.Duration(maxSeconds)*time.Second)
	require.Equal(t, 290448384*time.Nanosecond, time.Duration(wraps)*time.Second)
}
