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

// Package resourcecheck validates host reserves that cannot be expressed by
// the Helm schema.
package resourcecheck

import "github.com/alibaba/opensandbox/nodeagent/pkg/config"

// Validate reports whether the host can satisfy the configured resource
// reserves: file-descriptor and inotify limits, free disk space for the state
// and file targets, and the cgroup memory ceiling. It returns all violations
// joined.
func Validate(cfg config.Config) error {
	_, err := validateHost(cfg)
	return err
}

func ValidateWithMemoryLimit(cfg config.Config) (int64, error) {
	return validateHost(cfg)
}
