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

// Package native implements the HTTP client boundary for OpenSandbox's /v1
// lifecycle API with verbatim native states, explicit outcome classification,
// and credential/routing-header redaction.
package native

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"
)

const redacted = "[REDACTED]"

type State string

const (
	StatePending    State = "Pending"
	StateRunning    State = "Running"
	StatePausing    State = "Pausing"
	StatePaused     State = "Paused"
	StateResuming   State = "Resuming"
	StateStopping   State = "Stopping"
	StateTerminated State = "Terminated"
	StateFailed     State = "Failed"
	StateUnknown    State = "Unknown"
)

func ParseState(raw string) State {
	switch State(raw) {
	case StatePending, StateRunning, StatePausing, StatePaused,
		StateResuming, StateStopping, StateTerminated, StateFailed:
		return State(raw)
	default:
		return StateUnknown
	}
}

type SandboxStatus struct {
	State            State
	RawState         string
	Reason, Message  string
	LastTransitionAt *time.Time
}

type CreateTemplateSandboxRequest struct {
	TemplateID     string
	TimeoutSeconds int64
	Metadata       map[string]string
}

type CreateSandboxResult Sandbox

type Sandbox struct {
	ID                   string
	Status               SandboxStatus
	Metadata, Extensions map[string]string
	ExpiresAt            *time.Time
	CreatedAt            time.Time
	Entrypoint           []string
}

type Endpoint struct {
	URL     string
	Headers map[string]string
}

// Both the URI path and the headers can carry a signed Fast Sandbox route.
// Only the caller that uses the endpoint should read the original fields.
func (e Endpoint) String() string               { return redacted }
func (e Endpoint) GoString() string             { return redacted }
func (e Endpoint) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, redacted) }
func (e Endpoint) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (e Endpoint) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
func (e Endpoint) LogValue() slog.Value         { return slog.StringValue(redacted) }

// MetadataPatch follows JSON Merge Patch. A nil value removes a key.
type MetadataPatch map[string]*string

type Lifecycle interface {
	CreateTemplateSandbox(ctx context.Context, req CreateTemplateSandboxRequest) (*CreateSandboxResult, error)
	GetSandbox(ctx context.Context, sandboxID string) (*Sandbox, error)
	DeleteSandbox(ctx context.Context, sandboxID string) error
	GetEndpoint(ctx context.Context, sandboxID string, port int) (*Endpoint, error)
	PatchMetadata(ctx context.Context, sandboxID string, patch MetadataPatch) (*Sandbox, error)
}
