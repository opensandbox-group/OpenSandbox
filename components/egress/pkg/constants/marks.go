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

package constants

// Centralized SO_MARK / nft meta mark bitmask allocation across all egress
// components. Keeping every mark in one place prevents bit collisions between
// DNS bypass, Fast Sandbox enforcement, forwarder, telemetry, containment, and
// denied-hostname webhook sockets.
const (
	// MarkValue is set on DNS proxy upstream sockets to bypass the OUTPUT 53 -> 15353 redirect.
	MarkValue = 0x1
	MarkHex   = "0x1"

	// FastSandboxAllowMarkValue is applied in the Fast Sandbox nft table to mark
	// policy-allowed packets distinct from the DNS proxy bypass mark.
	FastSandboxAllowMarkValue = 0x2
	FastSandboxAllowMarkHex   = "0x2"

	// ForwarderMarkValue is set on forward-mode CONNECT gateway sockets (OSEP-0030).
	ForwarderMarkValue = 0x4
	ForwarderMarkHex   = "0x4"

	// TelemetryMarkValue is set on the sidecar's own OTLP collector sockets so
	// trusted metrics bypass forward-mode capture and scan containment.
	TelemetryMarkValue = 0x8
	TelemetryMarkHex   = "0x8"

	// ContainmentMarkValue is set on scan-containment control sockets (webhook
	// delivery and control DNS) so they bypass the containment drop fence.
	ContainmentMarkValue = 0x10
	ContainmentMarkHex   = "0x10"

	// BlockedWebhookMarkValue is set on denied-hostname webhook sockets so
	// notifications bypass transparent MITM capture and reach only the configured endpoint.
	BlockedWebhookMarkValue = 0x20
	BlockedWebhookMarkHex   = "0x20"
)
