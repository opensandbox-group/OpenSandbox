// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInspectDenyReadback(t *testing.T) {
	base := `{"nftables":[{"chain":{"family":"inet","table":"opensandbox","name":"egress","type":"filter","hook":"output","policy":"drop"}},{"set":{"family":"inet","table":"opensandbox","name":"allow_v4"}},{"set":{"family":"inet","table":"opensandbox","name":"allow_v6"}},{"set":{"family":"inet","table":"opensandbox","name":"dyn_allow_v4"}},{"set":{"family":"inet","table":"opensandbox","name":"dyn_allow_v6"}}]}`
	require.NoError(t, inspectDenyReadback([]byte(base)))
	for _, changed := range []string{
		`"policy":"accept"`,
		`"name":"allow_v4","elem":["203.0.113.10"]`,
		`"name":"dyn_allow_v6","elem":["2001:db8::1"]`,
		`"name":"allow_v6_missing"`,
		`"hook":"forward"`,
	} {
		original := `"policy":"drop"`
		switch changed {
		case `"name":"allow_v4","elem":["203.0.113.10"]`:
			original = `"name":"allow_v4"`
		case `"name":"dyn_allow_v6","elem":["2001:db8::1"]`:
			original = `"name":"dyn_allow_v6"`
		case `"name":"allow_v6_missing"`:
			original = `"name":"allow_v6"`
		case `"hook":"forward"`:
			original = `"hook":"output"`
		}
		require.Error(t, inspectDenyReadback([]byte(strings.Replace(base, original, changed, 1))), changed)
	}
}
