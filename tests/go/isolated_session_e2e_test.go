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

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Thin Go SDK transport/serialization contract tests for /v1/isolated/*.
// Exhaustive bwrap kernel isolation and overlay/bind matrices live in tests/python.
func TestIsolationSDKContract(t *testing.T) {
	config := connectionConfigForStreaming(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	sb, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
		Image:          getSandboxImage(),
		ResourceLimits: getE2eSandboxResource(),
		Extensions:     map[string]string{"bootstrap.execd.isolation": "enable"},
	})
	require.NoError(t, err)
	defer func() {
		_ = sb.Kill(context.Background())
		_ = sb.Close()
	}()

	caps, err := sb.IsolationCapabilities(ctx)
	require.NoError(t, err)
	require.True(t, caps.Available, "Isolation NOT available: %s", caps.Message)

	t.Run("LifecycleAttachAndList", func(t *testing.T) {
		created, err := sb.IsolationCreate(ctx, opensandbox.CreateIsolatedSessionRequest{
			Workspace: &opensandbox.IsolatedWorkspaceSpec{Path: "/tmp", Mode: "rw"},
		})
		require.NoError(t, err)
		sessionID := created.SessionID()
		require.NotEmpty(t, sessionID)

		_, err = created.Run(ctx, opensandbox.IsolatedRunRequest{
			Code: "printf 'attached-go' > /tmp/go-attach-marker.txt",
		}, nil)
		require.NoError(t, err)

		attached, err := sb.IsolationAttach(ctx, sessionID)
		require.NoError(t, err)
		assert.Equal(t, sessionID, attached.SessionID())
		require.NotNil(t, attached.Info())
		require.NotNil(t, attached.Info().Workspace)
		assert.Equal(t, "/tmp", attached.Info().Workspace.Path)

		listed, err := sb.IsolationListSessions(ctx)
		require.NoError(t, err)
		found := false
		for _, item := range listed {
			if item.SessionID == sessionID {
				found = true
				break
			}
		}
		assert.True(t, found, "created isolated session should appear in IsolationList")

		execRes, err := attached.Run(ctx, opensandbox.IsolatedRunRequest{
			Code: "cat /tmp/go-attach-marker.txt",
		}, nil)
		require.NoError(t, err)
		assert.Contains(t, execRes.Text(), "attached-go")

		require.NoError(t, attached.Delete(ctx))

		_, err = sb.IsolationAttach(ctx, "00000000-0000-0000-0000-000000000000")
		require.Error(t, err)
	})

	t.Run("ForegroundStreamAndBackgroundCursorLogs", func(t *testing.T) {
		session, err := sb.IsolationCreate(ctx, opensandbox.CreateIsolatedSessionRequest{
			Workspace: &opensandbox.IsolatedWorkspaceSpec{Path: "/tmp", Mode: "rw"},
		})
		require.NoError(t, err)
		defer func() { _ = session.Delete(ctx) }()

		var (
			mu    sync.Mutex
			lines []string
		)
		fgExec, err := session.Run(ctx, opensandbox.IsolatedRunRequest{
			Code: "printf 'fg-stream-ok\\n'",
			Envs: map[string]string{"GO_ISO_ENV": "ok"},
		}, &opensandbox.ExecutionHandlers{
			OnStdout: func(msg opensandbox.OutputMessage) error {
				mu.Lock()
				lines = append(lines, msg.Text)
				mu.Unlock()
				return nil
			},
		})
		require.NoError(t, err)
		assert.Contains(t, fgExec.Text(), "fg-stream-ok")
		mu.Lock()
		assert.Contains(t, strings.Join(lines, ""), "fg-stream-ok")
		mu.Unlock()

		bg, err := session.RunBackground(ctx, "printf 'bg-iso-ok\\n'")
		require.NoError(t, err)
		require.NotEmpty(t, bg.RunID)

		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			st, stErr := session.GetRunStatus(ctx, bg.RunID)
			require.NoError(t, stErr)
			if !st.Running {
				require.NotNil(t, st.ExitCode)
				assert.Equal(t, 0, *st.ExitCode)
				break
			}
			time.Sleep(150 * time.Millisecond)
		}

		logs, cursor, err := session.GetRunLogs(ctx, bg.RunID, 0)
		require.NoError(t, err)
		assert.Contains(t, logs, "bg-iso-ok")
		assert.Greater(t, cursor, int64(0))

		tail, tailCursor, err := session.GetRunLogs(ctx, bg.RunID, cursor)
		require.NoError(t, err)
		assert.Equal(t, "", tail)
		assert.Equal(t, cursor, tailCursor)
	})

	t.Run("FilesUploadDownloadAndList", func(t *testing.T) {
		session, err := sb.IsolationCreate(ctx, opensandbox.CreateIsolatedSessionRequest{
			Workspace: &opensandbox.IsolatedWorkspaceSpec{Path: "/tmp", Mode: "rw"},
		})
		require.NoError(t, err)
		defer func() { _ = session.Delete(ctx) }()

		dirPath := fmt.Sprintf("/tmp/go_iso_files_%d", time.Now().UnixMilli())
		filePath := dirPath + "/payload.txt"

		require.NoError(t, session.Files().CreateDirectory(ctx, dirPath, 755))
		require.NoError(t, session.Files().UploadFiles(ctx, []opensandbox.UploadFileEntry{{
			File:    bytes.NewReader([]byte("go-isolated-bytes")),
			Options: opensandbox.UploadFileOptions{Metadata: opensandbox.FileMetadata{Path: filePath}},
		}}))

		entries, err := session.Files().ListDirectory(ctx, dirPath)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Contains(t, entries[0].Path, "payload.txt")

		rc, err := session.Files().DownloadFile(ctx, filePath, "")
		require.NoError(t, err)
		defer rc.Close()
		body, err := io.ReadAll(rc)
		require.NoError(t, err)
		assert.Equal(t, "go-isolated-bytes", string(body))

		require.NoError(t, session.Files().DeleteFiles(ctx, []string{filePath}))
	})
}
