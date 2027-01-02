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

//go:build linux

package droptelemetry

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestSamplerTransientOverflowDuringProbe(t *testing.T) {
	reader := dropMetricReader(t)
	prior := log.Logger
	capture := &dropWarningCapture{Logger: prior}
	log.Logger = capture
	t.Cleanup(func() { log.Logger = prior })

	cfg := DefaultConfig()
	cfg.Mode, cfg.Poll = Sample, time.Hour
	r := New(cfg, "test")
	var packet func(Packet)
	var failure func(error)
	closed, delivered := 0, 0
	stop := r.Start(t.Context(), func(_ context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "log group") {
			failure(fmt.Errorf("receive: %w", syscall.ENOBUFS))
		}
		return nil, nil
	}, func(_ context.Context, _ Config, hook func(Packet), errfn func(error)) (func(), error) {
		packet, failure = hook, errfn
		return func() { closed++ }, nil
	}, func(Packet) { delivered++ })
	defer stop()

	require.Zero(t, closed)
	requireSampler(t, reader, 1, "")
	require.Contains(t, strings.Join(capture.warnings, "\n"), "drop telemetry receiver:")
	packet(Packet{})
	require.Equal(t, 1, delivered)
}
