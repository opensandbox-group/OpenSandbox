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

//go:build unix

package controller

import (
	"errors"
	"os"
	"syscall"
)

// nonBlockingOpenFlag keeps a FIFO or device swapped into a path after a
// caller's stat from blocking open. It has no effect on regular files.
const nonBlockingOpenFlag = syscall.O_NONBLOCK

func openFileNonBlocking(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|nonBlockingOpenFlag, perm)
}

// isNonRegularOpenError reports an open failure that means the path is not a
// regular file rather than a missing or inaccessible target.
func isNonRegularOpenError(err error) bool {
	return errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EISDIR)
}
