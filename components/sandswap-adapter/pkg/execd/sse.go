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

package execd

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// pingInterval matches execd: SDK SSE read timeouts are bounded, so a stream
// that has nothing to say still has to speak up regularly.
var pingInterval = 3 * time.Second

// sseWriter serializes events onto one response. Headers are committed on the
// first event so a failure before any event can still be a JSON error.
type sseWriter struct {
	w       http.ResponseWriter
	mu      sync.Mutex
	started bool
}

func newSSEWriter(w http.ResponseWriter) *sseWriter { return &sseWriter{w: w} }

func (s *sseWriter) startedStream() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func (s *sseWriter) write(ev StreamEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		header := s.w.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		header.Set("Connection", "keep-alive")
		header.Set("X-Accel-Buffering", "no")
		s.started = true
	}
	if _, err := s.w.Write(append(append([]byte("data: "), payload...), '\n', '\n')); err != nil {
		return err
	}
	if flusher, ok := s.w.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

func now() int64 { return time.Now().UnixMilli() }

func (s *sseWriter) emitInit(commandID string) error {
	return s.write(StreamEvent{Type: EventInit, Text: commandID, Timestamp: now()})
}

func (s *sseWriter) emitText(stream string, text string) error {
	if text == "" {
		return nil
	}
	return s.write(StreamEvent{Type: stream, Text: text, Timestamp: now()})
}

func (s *sseWriter) emitError(err *ErrorOutput) error {
	return s.write(StreamEvent{Type: EventError, Error: err, Timestamp: now()})
}

func (s *sseWriter) emitComplete(executionTime time.Duration, exitCode *int) error {
	return s.write(StreamEvent{Type: EventComplete, ExitCode: exitCode,
		ExecutionTime: executionTime.Milliseconds(), Timestamp: now()})
}

// keepAlive pings the stream until stop is called; stop waits for the writer
// to be released so no goroutine outlives the handler.
func (s *sseWriter) keepAlive(ctx context.Context) (stop func()) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = s.write(StreamEvent{Type: EventPing, Text: "pong", Timestamp: now()})
			}
		}
	}()
	return wg.Wait
}
