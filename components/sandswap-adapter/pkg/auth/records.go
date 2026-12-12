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

package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// SandboxRecord is the subset of the server's per-sandbox record the data
// plane needs: the env the sandbox was created with.
type SandboxRecord struct {
	Env map[string]string `json:"env"`
}

// LoadSandboxRecord reads one record from the server's records directory. An
// empty dir (not configured) or a missing file yields an empty record.
func LoadSandboxRecord(recordsDir, sandboxID string) SandboxRecord {
	var record SandboxRecord
	if recordsDir == "" {
		return record
	}
	sandfsID, err := SandfsID(sandboxID)
	if err != nil {
		return record
	}
	raw, err := os.ReadFile(filepath.Join(recordsDir, SandboxIDPrefix+sandfsID+".json"))
	if err != nil {
		return record
	}
	_ = json.Unmarshal(raw, &record)
	return record
}
