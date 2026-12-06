//go:build windows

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

package isolation

import (
	"context"
	"errors"
	"io"
	"os"
)

var errOverlayUnsupportedOnWindows = errors.New("isolation: overlay diff/commit is unavailable on Windows")

func fileInfoUIDGID(_ os.FileInfo) (int, int, bool) {
	return 0, 0, false
}

type DiffPlan struct {
	TotalBytes int64
}

func PrepareUpperDiff(_ string, _ int64, _ ArtifactFilter) (*DiffPlan, error) {
	return nil, errOverlayUnsupportedOnWindows
}

func (p *DiffPlan) WriteTarGz(_ context.Context, _ io.Writer) error {
	return errOverlayUnsupportedOnWindows
}

func ValidateCommitSource(_ string, _ ArtifactFilter, _ ...string) error {
	return errOverlayUnsupportedOnWindows
}

func OpenDescendantDirNoFollow(_, _ string) (int, error) {
	return -1, errOverlayUnsupportedOnWindows
}

func CommitUpper(_, _ string, _ ArtifactFilter) (CommitStats, error) {
	return CommitStats{}, errOverlayUnsupportedOnWindows
}

func CommitUpperToFD(_ string, _ int, _ ArtifactFilter) (CommitStats, error) {
	return CommitStats{}, errOverlayUnsupportedOnWindows
}

func ClearDirContents(_ string) error {
	return errOverlayUnsupportedOnWindows
}
