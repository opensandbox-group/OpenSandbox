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

package runner

import (
	"errors"
	"regexp"
	"strconv"

	"k8s.io/client-go/util/exec"
)

// remoteExitCodePattern matches the message the v1/v2 SPDY stream protocols return for a
// non-zero exit; protocol v4 reports the code through exec.CodeExitError instead.
var remoteExitCodePattern = regexp.MustCompile(`command terminated with (?:non-zero )?exit code (\d+)`)

// RemoteExitCode reports the exit code of a process executed through pods/exec. The second
// result is false when err does not carry an exit code (transport failure, nil).
func RemoteExitCode(err error) (int, bool) {
	if err == nil {
		return 0, true
	}
	var exitErr exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitStatus(), true
	}
	match := remoteExitCodePattern.FindStringSubmatch(err.Error())
	if match == nil {
		return 0, false
	}
	code, convErr := strconv.Atoi(match[1])
	return code, convErr == nil
}
