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

package config

import (
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/stretchr/testify/require"
)

func mapLookup(m map[string]string) LookupFunc {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestEnvHelpers(t *testing.T) {
	lookup := mapLookup(map[string]string{
		"STR":                       "  hello  ",
		"EMPTY":                     "   ",
		"BOOL_TRUE":                 " Yes ",
		"BOOL_FALSE":                "nope",
		"INT_OK":                    " 42 ",
		"INT_BAD":                   "xyz",
		"INT_LOW":                   "1",
		"INT_HIGH":                  "99",
		"CSV":                       " a, , b ,c ",
		constants.EnvMaxEgressRules: "250",
	})

	require.Equal(t, "hello", Get(lookup, "STR"))
	require.Equal(t, "  hello  ", Raw(lookup, "STR"))
	v, ok := Lookup(lookup, "STR")
	require.True(t, ok)
	require.Equal(t, "  hello  ", v)

	require.Equal(t, "fallback", String(lookup, "EMPTY", "fallback"))
	require.Equal(t, "hello", String(lookup, "STR", "fallback"))

	require.True(t, Bool(lookup, "BOOL_TRUE"))
	require.False(t, Bool(lookup, "BOOL_FALSE"))
	require.False(t, Bool(lookup, "MISSING"))

	for _, truthy := range []string{"1", "true", "TRUE", "yes", "y", "ON", " on "} {
		require.True(t, IsTruthy(truthy), "expected truthy for %q", truthy)
	}
	for _, falsy := range []string{"", "0", "false", "no", "off", "2"} {
		require.False(t, IsTruthy(falsy), "expected falsy for %q", falsy)
	}

	require.Equal(t, 42, Int(lookup, "INT_OK", 7))
	require.Equal(t, 7, Int(lookup, "INT_BAD", 7))
	require.Equal(t, 7, Int(lookup, "MISSING", 7))

	require.Equal(t, 42, IntRange(lookup, "INT_OK", 10, 5, 50))
	require.Equal(t, 10, IntRange(lookup, "INT_LOW", 10, 5, 50))
	require.Equal(t, 10, IntRange(lookup, "INT_HIGH", 10, 5, 50))
	require.Equal(t, 10, IntRange(lookup, "INT_BAD", 10, 5, 50))
	require.Equal(t, 10, IntRange(lookup, "MISSING", 10, 5, 50))

	require.Equal(t, []string{"a", "b", "c"}, CSV(lookup, "CSV"))
	require.Nil(t, CSV(lookup, "EMPTY"))
	require.Nil(t, CSV(lookup, "MISSING"))

	require.Equal(t, 250, MaxEgressRules(lookup))
	require.Equal(t, 0, MaxEgressRules(mapLookup(map[string]string{constants.EnvMaxEgressRules: "0"})))
	require.Equal(t, constants.DefaultMaxEgressRules, MaxEgressRules(mapLookup(map[string]string{constants.EnvMaxEgressRules: "-1"})))
	require.Equal(t, constants.DefaultMaxEgressRules, MaxEgressRules(mapLookup(map[string]string{constants.EnvMaxEgressRules: "bad"})))
	require.Equal(t, constants.DefaultMaxEgressRules, MaxEgressRules(mapLookup(map[string]string{})))

	// Verify nil lookup falls back to os.LookupEnv.
	t.Setenv("OPENSANDBOX_EGRESS_ENV_TEST_KEY", "from-os")
	require.Equal(t, "from-os", Get(nil, "OPENSANDBOX_EGRESS_ENV_TEST_KEY"))
}
