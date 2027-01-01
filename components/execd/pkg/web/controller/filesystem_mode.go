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

package controller

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// errInvalidMode marks a permission mode that is not written in octal digits.
var errInvalidMode = errors.New("invalid permission mode")

// parseMode reads a mode as the octal digits it is written in (755 is 0o755).
func parseMode(mode int) (os.FileMode, error) {
	parsed, err := strconv.ParseUint(strconv.Itoa(mode), 8, 32)
	if err != nil {
		return 0, fmt.Errorf("%w %d: must be octal digits", errInvalidMode, mode)
	}
	return os.FileMode(parsed), nil
}

// validateModes checks every mode in a request before any path is touched, so a
// 400 always means nothing changed.
func validateModes(request map[string]model.Permission) error {
	for path, perm := range request {
		if _, err := parseMode(perm.Mode); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}
