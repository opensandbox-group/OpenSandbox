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
