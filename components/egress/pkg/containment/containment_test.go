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

package containment

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestRulesAndReadback(t *testing.T) {
	var fence *Fence
	var script string
	var applyErr error
	var missing, drift, readFailure bool
	run := func(_ context.Context, input string, args ...string) ([]byte, error) {
		if input != "" {
			script = input
			return nil, applyErr
		}
		if readFailure {
			return nil, errors.New("observation unavailable")
		}
		if args[0] == "-j" {
			if missing {
				return []byte(`{"nftables":[]}`), nil
			}
			return []byte(`{"nftables":[{"table":{"family":"inet","name":"opensandbox_containment"}}]}`), nil
		}
		text := fence.text
		if drift {
			text = strings.Replace(text, "policy drop", "policy accept", 1)
		}
		text = strings.NewReplacer("0x10", "0x00000010", "ct direction original", "ct direction 0", "ct direction reply", "ct direction 1", "meta l4proto tcp", "meta l4proto 6").Replace(text)
		return []byte(text), nil
	}
	var err error
	fence, err = New([]uint16{18080, 8080, 18080}, run)
	require.NoError(t, err)
	require.NoError(t, fence.Ensure(context.Background()))
	require.Equal(t, 3, strings.Count(script, "priority -150; policy drop"))
	require.Contains(t, script, "ct direction reply ct original proto-dst 18080")
	for _, forbidden := range []string{"ct state established", "tcp sport", "mark 0x1 ", "skuid"} {
		require.NotContains(t, script, forbidden)
	}
	require.Less(t, strings.Index(script, "dport 8080"), strings.Index(script, "dport 18080"))
	applyErr = errors.New("ambiguous transaction")
	require.NoError(t, fence.Ensure(context.Background()), "successful readback resolves ambiguous application")
	for _, failure := range []*bool{&missing, &drift, &readFailure} {
		*failure = true
		require.Error(t, fence.Ensure(context.Background()))
		*failure = false
	}
	missing = true
	present, err := fence.Present(context.Background())
	require.NoError(t, err)
	require.False(t, present)
}

func TestInvalidReadbackAndPorts(t *testing.T) {
	for _, ports := range [][]uint16{{0}, make([]uint16, 65)} {
		_, err := New(ports, nil)
		require.Error(t, err)
	}
	for _, data := range []string{"", `{}`, `null`, `{"nftables":null}`, `{"nftables":[{}]}`, `{"nftables":[{"table":{}}]}`} {
		f, err := New(nil, func(context.Context, string, ...string) ([]byte, error) { return []byte(data), nil })
		require.NoError(t, err)
		_, err = f.Present(context.Background())
		require.Error(t, err)
	}
}

func TestReadbackPreservesRuleBoundaries(t *testing.T) {
	const rule = "tcp dport 8080 counter drop"
	const expected = "table inet " + Table + " {\nchain forward {\ntype filter hook forward priority -150; policy drop;\n" + rule + "\n}\n}\n"
	applyErr := errors.New("ambiguous transaction")
	for _, tc := range []struct {
		name     string
		readback string
		matches  bool
	}{
		{"nft formatting", strings.ReplaceAll(expected, "; policy drop;", ";\n\tpolicy drop;\n"), true},
		{"rule split by newline", strings.Replace(expected, rule, "tcp dport 8080\ncounter drop", 1), false},
		{"rule split by semicolon", strings.Replace(expected, rule, "tcp dport 8080; counter drop", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &Fence{text: expected, run: func(_ context.Context, input string, args ...string) ([]byte, error) {
				if input != "" {
					return nil, applyErr
				}
				if args[0] == "-j" {
					return []byte(`{"nftables":[{"table":{"family":"inet","name":"opensandbox_containment"}}]}`), nil
				}
				return []byte(tc.readback), nil
			}}
			present, err := f.Present(context.Background())
			require.Equal(t, tc.matches, present)
			if tc.matches {
				require.NoError(t, err)
				require.NoError(t, f.Ensure(context.Background()))
			} else {
				require.ErrorContains(t, err, "containment readback mismatch")
				require.ErrorIs(t, f.Ensure(context.Background()), applyErr)
			}
		})
	}
}
