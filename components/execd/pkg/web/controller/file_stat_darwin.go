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

//go:build darwin

package controller

import (
	"syscall"
	"time"
)

// statChangeTime is the status change time of the entry stat describes: the
// last change of its content or its metadata.
func statChangeTime(stat *syscall.Stat_t) time.Time {
	return time.Unix(stat.Ctimespec.Unix())
}

// statDevice is the ID of the device that holds the entry stat describes.
// Darwin's dev_t is a signed 32-bit integer; its bits are read as unsigned.
func statDevice(stat *syscall.Stat_t) uint64 {
	return uint64(uint32(stat.Dev))
}
