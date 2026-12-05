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

package state

import (
	"fmt"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
)

const benchmarkRetainedStreams = 2000

func seedBenchmarkStreams(tb testing.TB, db *DB, startIdx, count int) {
	tb.Helper()
	boundary := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	finalizedAt := boundary.Add(time.Minute)
	for i := startIdx; i < startIdx+count; i++ {
		podUID := fmt.Sprintf("pod-%06d", i)
		streamID := fmt.Sprintf("container-logs/%s/sandbox", podUID)
		ref := api.StreamRef{ID: streamID, Kind: api.RecordKindContainerLog}
		if err := db.BindStreamKind(ref); err != nil {
			tb.Fatal(err)
		}
		stream := SourceStream{
			StreamRef:           streamID,
			Resource:            validFrozenResource(podUID),
			CoverageStartedAt:   boundary,
			InitialScanComplete: true,
			MonitoringEpoch:     "bench-epoch",
			Revision:            1,
		}
		checkpoints := []FileCheckpoint{
			{
				StreamRef:    streamID,
				FileID:       "file-0",
				Path:         fmt.Sprintf("/var/log/pods/%s/sandbox/0.log", podUID),
				Offset:       1024,
				ObservedSize: 1024,
				Revision:     1,
			},
			{
				StreamRef:    streamID,
				FileID:       "file-1",
				Path:         fmt.Sprintf("/var/log/pods/%s/sandbox/1.log", podUID),
				Offset:       2048,
				ObservedSize: 2048,
				Revision:     1,
			},
		}
		if err := db.CommitSource(checkpoints, stream); err != nil {
			tb.Fatal(err)
		}
		if err := db.PutSinkStream("oss", SinkStream{
			SinkName:   "oss",
			StreamRef:  streamID,
			Generation: 1,
			Position:   3072,
			ObjectKey:  fmt.Sprintf("logs/%s/0001.log", podUID),
		}); err != nil {
			tb.Fatal(err)
		}
		if err := db.PutFinalizeIntent(FinalizeIntent{
			FinalizeID:        fmt.Sprintf("fin-%06d", i),
			TargetID:          "bench-target",
			StreamRef:         streamID,
			Revision:          1,
			CoverageStartedAt: boundary,
			FinalizedAt:       finalizedAt,
			SinkDone:          true,
		}); err != nil {
			tb.Fatal(err)
		}
	}
}

func openBenchmarkDB(b *testing.B, streamCount int) *DB {
	b.Helper()
	db, err := Open(b.TempDir(), "bench-target", 256<<20)
	if err != nil {
		b.Fatal(err)
	}
	db.db.NoSync = true
	seedBenchmarkStreams(b, db, 0, streamCount)
	if err := db.db.Sync(); err != nil {
		_ = db.Close()
		b.Fatal(err)
	}
	db.db.NoSync = false
	b.Cleanup(func() { _ = db.Close() })
	return db
}

func BenchmarkListFileCheckpoints2000Streams(b *testing.B) {
	db := openBenchmarkDB(b, benchmarkRetainedStreams)
	target := fmt.Sprintf("container-logs/pod-%06d/sandbox", benchmarkRetainedStreams/2)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := db.ListFileCheckpoints(target)
		if err != nil || len(got) != 2 {
			b.Fatalf("ListFileCheckpoints() len=%d err=%v", len(got), err)
		}
	}
}

func BenchmarkDeleteStream2000Streams(b *testing.B) {
	benchmarkDeleteStream(b, false)
}

func BenchmarkDeleteStreamNoSync2000Streams(b *testing.B) {
	benchmarkDeleteStream(b, true)
}

func benchmarkDeleteStream(b *testing.B, noSync bool) {
	const batchSize = 128
	db := openBenchmarkDB(b, benchmarkRetainedStreams)
	db.db.NoSync = noSync
	nextSeed := benchmarkRetainedStreams
	availStart := nextSeed
	availEnd := nextSeed

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if availStart == availEnd {
			b.StopTimer()
			db.db.NoSync = true
			seedBenchmarkStreams(b, db, nextSeed, batchSize)
			if !noSync {
				if err := db.db.Sync(); err != nil {
					b.Fatal(err)
				}
			}
			db.db.NoSync = noSync
			availStart = nextSeed
			availEnd = nextSeed + batchSize
			nextSeed += batchSize
			b.StartTimer()
		}
		target := fmt.Sprintf("container-logs/pod-%06d/sandbox", availStart)
		availStart++
		if err := db.DeleteStream(target); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBindStreamKind2000Streams(b *testing.B) {
	db := openBenchmarkDB(b, benchmarkRetainedStreams)
	ref := api.StreamRef{
		ID:   fmt.Sprintf("container-logs/pod-%06d/sandbox", benchmarkRetainedStreams/2),
		Kind: api.RecordKindContainerLog,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := db.BindStreamKind(ref); err != nil {
			b.Fatal(err)
		}
	}
}
