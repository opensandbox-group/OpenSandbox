// Copyright 2025 The OpenSandbox Authors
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

package runtime

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReplayBuffer_BasicWriteRead(t *testing.T) {
	rb := newReplayBuffer()
	rb.write([]byte("hello"))
	rb.write([]byte(" world"))

	data, off := rb.ReadFrom(0)
	require.Equal(t, int64(0), off)
	require.Equal(t, []byte("hello world"), data)
	require.Equal(t, int64(11), rb.Total())
}

func requireReplayBytes(t *testing.T, want, got []byte) {
	t.Helper()
	if bytes.Equal(want, got) {
		return
	}

	// Report the first difference without dumping the entire replay window.
	first := 0
	for first < min(len(want), len(got)) && want[first] == got[first] {
		first++
	}
	t.Fatalf("replay differs at byte index %d (got %d bytes, want %d)", first, len(got), len(want))
}

func TestReplayBuffer_GrowsUntilFirstWrap(t *testing.T) {
	rb := newReplayBuffer()
	rb.write(nil)
	require.Zero(t, cap(rb.buf))

	// Use a pattern that does not repeat at the replay window boundary.
	output := bytes.Repeat([]byte("abcdefg"), replayBufferSize/7+4)
	rb.write(output[:128])
	require.LessOrEqual(t, cap(rb.buf), 4<<10)

	_, _, changed := rb.ReadFromAndSubscribe(0)
	rb.write(output[128 : 8<<10])
	select {
	case <-changed:
	default:
		t.Fatal("growth did not notify the subscriber")
	}
	require.Less(t, cap(rb.buf), replayBufferSize)
	data, off := rb.ReadFrom(0)
	require.Zero(t, off)
	require.Equal(t, output[:8<<10], data)

	rb.write(output[8<<10:])
	require.Equal(t, replayBufferSize, cap(rb.buf))
	require.Equal(t, int64(len(output)), rb.Total())
	data, off = rb.ReadFrom(0)
	oldest := len(output) - replayBufferSize
	require.Equal(t, int64(oldest), off)
	requireReplayBytes(t, output[oldest:], data)
}

func TestReplayBuffer_OversizedWriteAfterSmallWrite(t *testing.T) {
	rb := newReplayBuffer()
	rb.write([]byte("prefix"))
	output := append([]byte("skip"), bytes.Repeat([]byte("abcd"), replayBufferSize/4)...)
	rb.write(output)

	data, off := rb.ReadFrom(0)
	require.Equal(t, int64(len("prefixskip")), off)
	require.Equal(t, off+replayBufferSize, rb.Total())
	requireReplayBytes(t, output[len("skip"):], data)
}

func TestReplayBuffer_ReadFromMiddle(t *testing.T) {
	rb := newReplayBuffer()
	rb.write([]byte("abcde"))

	data, off := rb.ReadFrom(2)
	require.Equal(t, int64(2), off)
	require.Equal(t, []byte("cde"), data)
}

func TestReplayBuffer_ReadFromCurrent(t *testing.T) {
	rb := newReplayBuffer()
	rb.write([]byte("abc"))

	data, off := rb.ReadFrom(3)
	require.Nil(t, data, "should return nil when caught up")
	require.Equal(t, int64(3), off)
}

func TestReplayBuffer_ReadFromAndSubscribeBroadcastsChanges(t *testing.T) {
	rb := newReplayBuffer()

	data1, off1, changed1 := rb.ReadFromAndSubscribe(0)
	data2, off2, changed2 := rb.ReadFromAndSubscribe(0)
	require.Nil(t, data1)
	require.Nil(t, data2)
	require.Equal(t, int64(0), off1)
	require.Equal(t, int64(0), off2)
	require.Equal(t, changed1, changed2, "current subscribers should share one notification generation")

	rb.write([]byte("hello"))

	for _, changed := range []<-chan struct{}{changed1, changed2} {
		select {
		case <-changed:
		case <-time.After(time.Second):
			t.Fatal("subscriber was not notified")
		}
	}

	data, off, nextChanged := rb.ReadFromAndSubscribe(0)
	require.Equal(t, []byte("hello"), data)
	require.Equal(t, int64(0), off)
	require.NotEqual(t, changed1, nextChanged)
	select {
	case <-nextChanged:
		t.Fatal("next notification generation closed before another write")
	default:
	}
}

func TestReplayBuffer_CircularEviction(t *testing.T) {
	rb := &replayBuffer{
		buf:  make([]byte, 8),
		size: 8,
	}

	rb.write([]byte("abcdef"))
	require.Equal(t, int64(6), rb.Total())

	rb.write([]byte("ghij"))
	require.Equal(t, int64(10), rb.Total())

	data, off := rb.ReadFrom(0)
	require.Equal(t, int64(2), off)
	require.Equal(t, []byte("cdefghij"), data)

	data, off = rb.ReadFrom(5)
	require.Equal(t, int64(5), off)
	require.Equal(t, []byte("fghij"), data)
}

func TestReplayBuffer_LargeGap(t *testing.T) {
	rb := &replayBuffer{
		buf:  make([]byte, 4),
		size: 4,
	}
	rb.write([]byte("ABCDEF"))

	data, off := rb.ReadFrom(0)
	require.Equal(t, int64(2), off)
	require.Equal(t, []byte("CDEF"), data)

	data, off = rb.ReadFrom(1)
	require.Equal(t, int64(2), off)
	require.Equal(t, []byte("CDEF"), data)
}

func TestReplayBuffer_Concurrent(t *testing.T) {
	rb := newReplayBuffer()
	chunk := bytes.Repeat([]byte("x"), 1024)

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 64 {
				rb.write(chunk)
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 32 {
				rb.ReadFrom(0)
				rb.Total()
			}
		}()
	}
	wg.Wait()

	total := rb.Total()
	require.Equal(t, int64(16*64*1024), total)
}

func TestReplayBuffer_ExactlyFull(t *testing.T) {
	rb := &replayBuffer{
		buf:  make([]byte, 4),
		size: 4,
	}
	rb.write([]byte("1234"))
	require.Equal(t, int64(4), rb.Total())

	data, off := rb.ReadFrom(0)
	require.Equal(t, int64(0), off)
	require.Equal(t, []byte("1234"), data)
}

func TestReplayBuffer_WriteWrapsCorrectly(t *testing.T) {
	rb := &replayBuffer{
		buf:  make([]byte, 4),
		size: 4,
	}
	rb.write([]byte("ABCD"))
	rb.write([]byte("EF"))

	data, off := rb.ReadFrom(0)
	require.Equal(t, int64(2), off, "offset should be clamped to oldest=2")
	require.Equal(t, []byte("CDEF"), data)
}

func BenchmarkReplayBuffer(b *testing.B) {
	for _, tc := range []struct {
		name   string
		bytes  int
		writes int
	}{
		{"Idle", 0, 0},
		{"Prompt", 128, 1},
		{"4KiB", 4 << 10, 1},
		{"32x32KiB", 32 << 10, 32},
	} {
		b.Run(tc.name, func(b *testing.B) {
			chunk := make([]byte, tc.bytes)
			b.ReportAllocs()
			for b.Loop() {
				rb := newReplayBuffer()
				for range tc.writes {
					rb.write(chunk)
				}
			}
		})
	}

	b.Run("FullWindow", func(b *testing.B) {
		rb := newReplayBuffer()
		rb.write(make([]byte, replayBufferSize))
		chunk := make([]byte, 32<<10)
		b.ReportAllocs()
		for b.Loop() {
			rb.write(chunk)
		}
	})
}
