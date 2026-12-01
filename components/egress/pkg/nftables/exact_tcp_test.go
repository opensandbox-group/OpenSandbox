// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTCPSpansUnionMergesSortedIntervals(t *testing.T) {
	a := tcpSpans{{Lo: 1, Hi: 3}, {Lo: 8, Hi: 10}, {Lo: 14, Hi: 15}, {Lo: 65535, Hi: 65535}}
	b := tcpSpans{{Lo: 2, Hi: 2}, {Lo: 4, Hi: 6}, {Lo: 9, Hi: 12}, {Lo: 20, Hi: 20}, {Lo: 65533, Hi: 65534}}
	want := tcpSpans{{Lo: 1, Hi: 6}, {Lo: 8, Hi: 12}, {Lo: 14, Hi: 15}, {Lo: 20, Hi: 20}, {Lo: 65533, Hi: 65535}}
	beforeA, beforeB := slices.Clone(a), slices.Clone(b)
	require.Equal(t, want, a.union(b))
	require.Equal(t, want, b.union(a))
	require.Equal(t, beforeA, a)
	require.Equal(t, beforeB, b)
}

func TestTCPSpansSubtractCoverageWalksSingleWindowGaps(t *testing.T) {
	t.Run("blocker crosses gaps", func(t *testing.T) {
		window := tcpSpans{{Lo: 65520, Hi: 65535}}
		first := tcpSpans{{Lo: 65524, Hi: 65525}, {Lo: 65529, Hi: 65531}}
		second := tcpSpans{{Lo: 65522, Hi: 65527}, {Lo: 65530, Hi: 65534}}
		want := tcpSpans{{Lo: 65520, Hi: 65521}, {Lo: 65528, Hi: 65528}, {Lo: 65535, Hi: 65535}}
		require.Equal(t, want, window.subtractCoverage(first, nil, second))
		require.Equal(t, want, window.subtractCoverage(second, first, nil))
	})
	t.Run("fully covered through the last port", func(t *testing.T) {
		window := tcpSpans{{Lo: 65527, Hi: 65535}}
		first := tcpSpans{{Lo: 65527, Hi: 65529}, {Lo: 65531, Hi: 65532}, {Lo: 65535, Hi: 65535}}
		second := tcpSpans{{Lo: 65530, Hi: 65530}, {Lo: 65533, Hi: 65534}}
		require.Empty(t, window.subtractCoverage(first, nil, second))
	})
}
