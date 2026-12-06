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

package opensandbox

import (
	"context"
	"fmt"
)

// CreatePTYSession creates a new interactive PTY or pipe shell session on the sandbox.
func (s *Sandbox) CreatePTYSession(ctx context.Context, opts ...CreatePTYSessionRequest) (*CreatePTYSessionResponse, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.CreatePTYSession(ctx, opts...)
}

// GetPTYSessionStatus retrieves the running state and replay byte offset of an interactive PTY session.
func (s *Sandbox) GetPTYSessionStatus(ctx context.Context, sessionID string) (*PTYSessionStatusResponse, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.GetPTYSessionStatus(ctx, sessionID)
}

// DeletePTYSession terminates and deletes an interactive PTY session on the sandbox.
func (s *Sandbox) DeletePTYSession(ctx context.Context, sessionID string) error {
	if s.execd == nil {
		return fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.DeletePTYSession(ctx, sessionID)
}

// ConnectPTYSession attaches to an interactive PTY session over WebSocket (`GET /pty/{sessionId}/ws`).
func (s *Sandbox) ConnectPTYSession(ctx context.Context, sessionID string, opts *PTYConnectOptions) (*PTYConn, error) {
	if s.execd == nil {
		return nil, fmt.Errorf("opensandbox: execd client not initialized")
	}
	return s.execd.ConnectPTYSession(ctx, sessionID, opts)
}
