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

//go:build windows

package controller

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileBasicInfo is FILE_BASIC_INFO, which golang.org/x/sys/windows does not
// define.
type fileBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
	_              uint32 // padding to 8-byte alignment
}

// fileIdentity reads the identity of the entry at path: its file index and
// the serial number of its volume, which os.SameFile compares, and its change
// time, zero where the file system keeps none (FAT). A reparse point is opened
// itself, not followed, as os.Lstat describes it.
func fileIdentity(path string) (inode uint64, device uint64, changedAt time.Time, err error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, time.Time{}, err
	}
	handle, err := windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, 0, time.Time{}, err
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	var id windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &id); err != nil {
		return 0, 0, time.Time{}, err
	}
	var basic fileBasicInfo
	if err := windows.GetFileInformationByHandleEx(handle, windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return 0, 0, time.Time{}, err
	}

	inode = uint64(id.FileIndexHigh)<<32 | uint64(id.FileIndexLow)
	device = uint64(id.VolumeSerialNumber)
	if basic.ChangeTime != 0 {
		changed := windows.Filetime{LowDateTime: uint32(basic.ChangeTime), HighDateTime: uint32(basic.ChangeTime >> 32)}
		changedAt = time.Unix(0, changed.Nanoseconds())
	}
	return inode, device, changedAt, nil
}
