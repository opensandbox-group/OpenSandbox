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

package config

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

// ScanDetectionMode resolves the active scan mode from EnvScanConfig (JSON,
// authoritative when non-empty) with fallback to legacy EnvScanDetection.
// Malformed JSON yields "" rather than falling back; startup validation fails closed.
func ScanDetectionMode(lookup LookupFunc) string {
	lookup = defaultLookup(lookup)
	if raw, ok := lookup(constants.EnvScanConfig); ok {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			var cfg struct {
				Mode string `json:"mode"`
			}
			if err := json.Unmarshal([]byte(trimmed), &cfg); err != nil {
				return ""
			}
			return strings.TrimSpace(cfg.Mode)
		}
	}
	if raw, ok := lookup(constants.EnvScanDetection); ok {
		return strings.TrimSpace(raw)
	}
	return ""
}

// ScanControlMarks resolves the nft control mark set enabled by the active scan
// detection configuration.
func ScanControlMarks(lookup LookupFunc) []string {
	lookup = defaultLookup(lookup)
	switch ScanDetectionMode(lookup) {
	case "quarantine":
		return []string{constants.TelemetryMarkHex, constants.ContainmentMarkHex}
	case "detect":
		// Ordinary detect mode preserves NET_RAW compatibility; its workload
		// therefore cannot be trusted not to forge a control mark. Forward
		// mode already excludes both NET_ADMIN and NET_RAW.
		if IsForwardMode(Raw(lookup, constants.EnvEgressMode)) {
			return []string{constants.TelemetryMarkHex, constants.ContainmentMarkHex}
		}
		return nil
	default:
		return nil
	}
}

// ScanControlMarksFromEnv resolves scan control marks from os.LookupEnv.
func ScanControlMarksFromEnv() []string {
	return ScanControlMarks(os.LookupEnv)
}
