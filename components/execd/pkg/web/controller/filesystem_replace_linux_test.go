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

//go:build linux

package controller

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestReplaceContentPartialWriteKeepsOriginal(t *testing.T) {
	// Isolate the process-wide file size limit and signal disposition.
	if os.Getenv("EXECD_TEST_REPLACE_FSIZE") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReplaceContentPartialWriteKeepsOriginal$")
		cmd.Env = append(os.Environ(), "EXECD_TEST_REPLACE_FSIZE=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "notes")
	const original = "the original text"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o640))
	payload, err := json.Marshal(map[string]model.ReplaceFileContentItem{
		path: {Old: "original", New: strings.Repeat("replacement", 8)},
	})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", payload)
	signal.Ignore(syscall.SIGXFSZ)
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 32, Max: 32}))

	ctrl.ReplaceContent()

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(got))
	requireNoUploadStaging(t, dir)
}
