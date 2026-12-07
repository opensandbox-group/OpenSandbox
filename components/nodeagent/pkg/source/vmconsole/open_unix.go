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

//go:build linux || darwin

package vmconsole

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func openRegularNonblocking(name string) (*os.File, error) {
	var fd int
	for {
		var err error
		fd, err = unix.Open(name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			if isUnixIrregularOpenError(err) {
				return nil, &os.PathError{Op: "open", Path: name, Err: errIrregularFile}
			}
			return nil, &os.PathError{Op: "open", Path: name, Err: err}
		}
		break
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "fstat", Path: name, Err: err}
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "open", Path: name, Err: errIrregularFile}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "setnonblock", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func isUnixIrregularOpenError(err error) bool {
	return errors.Is(err, unix.ELOOP) ||
		errors.Is(err, unix.EISDIR) ||
		errors.Is(err, unix.ENXIO) ||
		errors.Is(err, unix.EOPNOTSUPP)
}
