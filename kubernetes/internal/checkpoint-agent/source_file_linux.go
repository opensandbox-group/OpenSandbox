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

package checkpointagent

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

func validateSourceFileTime(info os.FileInfo, created time.Time) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (!info.Mode().IsRegular() && !info.IsDir()) {
		return fmt.Errorf("source evidence requires a Linux regular file or directory")
	}
	// Filesystem timestamps can use a coarse kernel clock. Leave a full second
	// between a deployment write and source creation rather than accepting an
	// after-creation write whose ctime was rounded just before CreatedAt.
	latest := created.Add(-time.Second)
	if info.ModTime().After(latest) || time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec).After(latest) {
		return fmt.Errorf("source evidence file changed after sandbox creation")
	}
	return nil
}
