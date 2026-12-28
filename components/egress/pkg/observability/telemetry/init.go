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

package telemetry

import (
	"context"
	"net"
	"syscall"

	"go.opentelemetry.io/otel/attribute"

	"github.com/alibaba/opensandbox/egress/pkg/config"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	inttelemetry "github.com/alibaba/opensandbox/internal/telemetry"
	"github.com/alibaba/opensandbox/internal/version"
)

const serviceName = "opensandbox-egress"

func Init(ctx context.Context) (shutdown func(context.Context) error, err error) {
	return initWithOptions(ctx, nil, false)
}

// InitWithTracing enables OTLP trace export alongside metrics (used by the
// fast-sandbox Action Handler profile; sidecar profiles have no span producers).
func InitWithTracing(ctx context.Context) (shutdown func(context.Context) error, err error) {
	return initWithOptions(ctx, nil, true)
}

func InitWithDialControl(ctx context.Context, dialControl func(network, address string, c syscall.RawConn) error, custom ...func(context.Context, string, string) (net.Conn, error)) (shutdown func(context.Context) error, err error) {
	return initWithOptions(ctx, dialControl, false, custom...)
}

func initWithOptions(ctx context.Context, dialControl func(network, address string, c syscall.RawConn) error, enableTracing bool, custom ...func(context.Context, string, string) (net.Conn, error)) (shutdown func(context.Context) error, err error) {
	var attrs []attribute.KeyValue
	if id := config.EnvGet(constants.EnvSandboxID); id != "" {
		attrs = append(attrs, attribute.String("sandbox_id", id))
	}
	var dialContext func(context.Context, string, string) (net.Conn, error)
	if len(custom) > 0 {
		dialContext = custom[0]
	}
	return inttelemetry.Init(ctx, inttelemetry.Config{
		ServiceName:        serviceName + "-" + version.Version,
		ResourceAttributes: attrs,
		RegisterMetrics:    registerEgressMetrics,
		DisableDNSFallback: true,
		EnableTracing:      enableTracing,
		DialControl:        dialControl,
		DialContext:        dialContext,
	})
}
