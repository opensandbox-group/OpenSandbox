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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestClassifyIsolatedCreateError_UidModeUnavailable(t *testing.T) {
	status, code := classifyIsolatedCreateError(
		fmt.Errorf("create session: %w: userns", runtime.ErrUidModeUnavailable),
	)
	if status != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", status, http.StatusServiceUnavailable)
	}
	if code != model.ErrorCodeNotSupported {
		t.Errorf("code = %q, want %q", code, model.ErrorCodeNotSupported)
	}
}

func TestClassifyIsolatedCreateError_PrivateNetUnavailable(t *testing.T) {
	status, code := classifyIsolatedCreateError(
		fmt.Errorf(
			"create session: %w: uid mode setpriv cannot create the private network namespace",
			runtime.ErrSessionPrivateNetUnavailable,
		),
	)
	if status != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", status, http.StatusServiceUnavailable)
	}
	if code != model.ErrorCodeNotSupported {
		t.Errorf("code = %q, want %q", code, model.ErrorCodeNotSupported)
	}
}

func TestClassifyIsolatedCreateError_ServiceUnavailable(t *testing.T) {
	for _, target := range []error{
		runtime.ErrSessionNamespaceUnavailable,
		runtime.ErrIsolatedRunnerClosed,
	} {
		status, code := classifyIsolatedCreateError(
			fmt.Errorf("create session: %w", target),
		)
		if status != http.StatusServiceUnavailable {
			t.Errorf(
				"status for %v = %d, want %d",
				target,
				status,
				http.StatusServiceUnavailable,
			)
		}
		if code != model.ErrorCodeServiceUnavailable {
			t.Errorf(
				"code for %v = %q, want %q",
				target,
				code,
				model.ErrorCodeServiceUnavailable,
			)
		}
	}
}

func TestClassifyIsolatedDeleteError_NamespaceCleanup(t *testing.T) {
	status, code := classifyIsolatedDeleteError(
		fmt.Errorf(
			"delete session: %w",
			runtime.ErrSessionNamespaceCleanup,
		),
	)
	if status != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", status, http.StatusServiceUnavailable)
	}
	if code != model.ErrorCodeServiceUnavailable {
		t.Errorf(
			"code = %q, want %q",
			code,
			model.ErrorCodeServiceUnavailable,
		)
	}
}

func TestCapabilities_ReportsModeSpecificProbeResults(t *testing.T) {
	previousRunner := isolatedRunner
	previousProbe := isolatedProbeResult
	isolatedRunner = nil
	isolatedProbeResult = &isolation.ProbeResult{
		Available:        false,
		Isolator:         "bwrap",
		Version:          "0.11.0",
		Message:          "no uid mode available",
		SetprivAvailable: false,
		UsernsAvailable:  false,
	}
	t.Cleanup(func() {
		isolatedRunner = previousRunner
		isolatedProbeResult = previousProbe
	})

	ctx, recorder := newTestContext(http.MethodGet, "/v1/isolated/capabilities", nil)
	NewIsolatedSessionController(ctx).Capabilities()

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var response model.CapabilitiesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Isolator != "bwrap" || response.Version != "0.11.0" {
		t.Errorf("isolator/version = %q/%q", response.Isolator, response.Version)
	}
	if response.SetprivAvailable || response.UsernsAvailable {
		t.Errorf("uid modes should be unavailable: %+v", response)
	}
	if response.RuntimeInit == nil || response.RuntimeInit.Version != 1 || !response.RuntimeInit.CABundle {
		t.Errorf("runtimeInit capability = %+v, want version=1 caBundle=true", response.RuntimeInit)
	}

	var raw map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw response: %v", err)
	}
	for _, key := range []string{"setpriv_available", "userns_available"} {
		if value, ok := raw[key]; !ok || value != false {
			t.Errorf("%s = %#v, present=%v; want false and present", key, value, ok)
		}
	}
	for _, removed := range []string{"commit_supported", "diff_supported"} {
		if value, ok := raw[removed]; ok {
			t.Errorf("%s = %#v, want absent from capabilities response", removed, value)
		}
	}
}

func TestUnavailableAdmissionDoesNotBlockSessionCleanupRoutes(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		unavailableTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	createCtx, createRecorder := newTestContext(
		http.MethodPost,
		"/v1/isolated/session",
		nil,
	)
	NewIsolatedSessionController(createCtx).Create()
	if createRecorder.Code != http.StatusServiceUnavailable {
		t.Fatalf(
			"Create status with unavailable admission = %d, want %d",
			createRecorder.Code,
			http.StatusServiceUnavailable,
		)
	}

	deleteCtx, deleteRecorder := newTestContext(
		http.MethodDelete,
		"/v1/isolated/session/existing",
		nil,
	)
	deleteCtx.Params = gin.Params{{Key: "sessionId", Value: "existing"}}
	NewIsolatedSessionController(deleteCtx).Delete()
	if deleteRecorder.Code != http.StatusNotFound {
		t.Fatalf(
			"Delete status with unavailable admission = %d, want %d",
			deleteRecorder.Code,
			http.StatusNotFound,
		)
	}

	filesCtx, filesRecorder := newTestContext(
		http.MethodGet,
		"/v1/isolated/session/existing/files",
		nil,
	)
	filesCtx.Params = gin.Params{{Key: "sessionId", Value: "existing"}}
	_, _, _ = NewIsolatedSessionController(filesCtx).getMergedView()
	if filesRecorder.Code != http.StatusNotFound {
		t.Fatalf(
			"Files status with unavailable admission = %d, want %d",
			filesRecorder.Code,
			http.StatusNotFound,
		)
	}
}

type unavailableTestIsolator struct{}

func (unavailableTestIsolator) Name() string {
	return "unavailable-test"
}

func (unavailableTestIsolator) Available() bool {
	return false
}

func (unavailableTestIsolator) Capabilities() isolation.Capabilities {
	return isolation.Capabilities{}
}

func (unavailableTestIsolator) Wrap(*exec.Cmd, isolation.WrapOptions) error {
	return fmt.Errorf("unavailable")
}

// lifecycleTestIsolator is a happy-path isolator for tests needing real sessions.
type lifecycleTestIsolator struct{}

func (lifecycleTestIsolator) Name() string { return "lifecycle-test" }
func (lifecycleTestIsolator) Available() bool {
	return true
}
func (lifecycleTestIsolator) Capabilities() isolation.Capabilities {
	return isolation.Capabilities{
		Available:              true,
		SetprivAvailable:       true,
		SetprivSwitchAvailable: true,
		UsernsAvailable:        true,
	}
}
func (lifecycleTestIsolator) Wrap(*exec.Cmd, isolation.WrapOptions) error { return nil }
func (lifecycleTestIsolator) WrapWithLifecycle(
	cmd *exec.Cmd,
	opts isolation.WrapOptions,
) (isolation.WorkloadLifecycle, error) {
	if err := (lifecycleTestIsolator{}).Wrap(cmd, opts); err != nil {
		return nil, err
	}
	return &lifecycleTestLifecycle{done: make(chan struct{})}, nil
}

type lifecycleTestLifecycle struct {
	done chan struct{}
}

func (*lifecycleTestLifecycle) WaitForIdentity(context.Context) (isolation.WorkloadIdentity, error) {
	return isolation.WorkloadIdentity{PID: 2, SandboxPID: 1}, nil
}
func (*lifecycleTestLifecycle) MarkReady() error             { return nil }
func (l *lifecycleTestLifecycle) Abort()                     { close(l.done) }
func (l *lifecycleTestLifecycle) DrainDone() <-chan struct{} { return l.done }
func (*lifecycleTestLifecycle) DrainError() error            { return nil }
func (*lifecycleTestLifecycle) ExitCode() (int, bool)        { return 0, true }
func (l *lifecycleTestLifecycle) Close() error               { return nil }

func TestBackgroundRun_HTTPFlow(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	runCtx, runRecorder := newTestContext(
		http.MethodPost,
		"/v1/isolated/session/"+sessionID+"/run",
		[]byte(`{"code":"echo http-background","background":true}`),
	)
	runCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(runCtx).Run()

	if runRecorder.Code != http.StatusAccepted {
		t.Fatalf("run status = %d, want 202; body: %s", runRecorder.Code, runRecorder.Body.String())
	}
	var startResp model.IsolatedBackgroundRunResponse
	if err := json.Unmarshal(runRecorder.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	if startResp.SessionID != sessionID || startResp.RunID == "" {
		t.Fatalf("start response = %+v, want session %s and a run ID", startResp, sessionID)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := runner.GetIsolatedBackgroundRun(sessionID, startResp.RunID)
		if err != nil {
			t.Fatalf("GetIsolatedBackgroundRun: %v", err)
		}
		if !snapshot.Running {
			if snapshot.ExitCode == nil || *snapshot.ExitCode != 0 {
				t.Fatalf("exit code = %v, want 0", snapshot.ExitCode)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	statusCtx, statusRecorder := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/runs/"+startResp.RunID, nil)
	statusCtx.Params = gin.Params{
		{Key: "sessionId", Value: sessionID},
		{Key: "runId", Value: startResp.RunID},
	}
	NewIsolatedSessionController(statusCtx).GetRunStatus()

	if statusRecorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200; body: %s", statusRecorder.Code, statusRecorder.Body.String())
	}
	var runStatus model.IsolatedRunStatus
	if err := json.Unmarshal(statusRecorder.Body.Bytes(), &runStatus); err != nil {
		t.Fatalf("decode status response: %v", err)
	}
	if runStatus.Running || runStatus.ExitCode == nil || *runStatus.ExitCode != 0 {
		t.Errorf("run status = %+v, want finished with exit code 0", runStatus)
	}
	if runStatus.FinishedAt == nil {
		t.Error("FinishedAt missing for finished run")
	}

	logCtx, logRecorder := newTestContext(
		http.MethodGet,
		"/v1/isolated/session/"+sessionID+"/runs/"+startResp.RunID+"/logs",
		nil,
	)
	logCtx.Params = gin.Params{
		{Key: "sessionId", Value: sessionID},
		{Key: "runId", Value: startResp.RunID},
	}
	NewIsolatedSessionController(logCtx).GetRunLogs()

	if logRecorder.Code != http.StatusOK {
		t.Fatalf("logs code = %d, want 200; body: %s", logRecorder.Code, logRecorder.Body.String())
	}
	if !strings.Contains(logRecorder.Body.String(), "http-background") {
		t.Errorf("log body = %q, want to contain http-background", logRecorder.Body.String())
	}
	require.Equal(t, "text/plain; charset=utf-8", logRecorder.Header().Get("Content-Type"))
	cursorRaw := logRecorder.Header().Get("EXECD-ISOLATED-TAIL-CURSOR")
	require.Equal(t, strconv.Itoa(logRecorder.Body.Len()), cursorRaw)

	incCtx, incRecorder := newTestContext(
		http.MethodGet,
		"/v1/isolated/session/"+sessionID+"/runs/"+startResp.RunID+"/logs?cursor="+cursorRaw,
		nil,
	)
	incCtx.Params = gin.Params{
		{Key: "sessionId", Value: sessionID},
		{Key: "runId", Value: startResp.RunID},
	}
	NewIsolatedSessionController(incCtx).GetRunLogs()
	if incRecorder.Code != http.StatusOK || incRecorder.Body.Len() != 0 {
		t.Errorf("incremental logs = (code %d, body %q), want (200, empty)", incRecorder.Code, incRecorder.Body.String())
	}
	require.Equal(t, "text/plain; charset=utf-8", incRecorder.Header().Get("Content-Type"))
	require.Equal(t, cursorRaw, incRecorder.Header().Get("EXECD-ISOLATED-TAIL-CURSOR"))
}

func TestBackgroundRun_Endpoints404(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	runCtx, runRecorder := newTestContext(
		http.MethodPost,
		"/v1/isolated/session/nope/run",
		[]byte(`{"code":"echo hi","background":true}`),
	)
	runCtx.Params = gin.Params{{Key: "sessionId", Value: "nope"}}
	NewIsolatedSessionController(runCtx).Run()
	if runRecorder.Code != http.StatusNotFound {
		t.Errorf("run unknown session: status = %d, want 404", runRecorder.Code)
	}

	statusCtx, statusRecorder := newTestContext(http.MethodGet, "/v1/isolated/session/nope/runs/nope", nil)
	statusCtx.Params = gin.Params{{Key: "sessionId", Value: "nope"}, {Key: "runId", Value: "nope"}}
	NewIsolatedSessionController(statusCtx).GetRunStatus()
	if statusRecorder.Code != http.StatusNotFound {
		t.Errorf("status unknown run: status = %d, want 404", statusRecorder.Code)
	}

	logsCtx, logsRecorder := newTestContext(http.MethodGet, "/v1/isolated/session/nope/runs/nope/logs", nil)
	logsCtx.Params = gin.Params{{Key: "sessionId", Value: "nope"}, {Key: "runId", Value: "nope"}}
	NewIsolatedSessionController(logsCtx).GetRunLogs()
	if logsRecorder.Code != http.StatusNotFound {
		t.Errorf("logs unknown run: status = %d, want 404", logsRecorder.Code)
	}
}

func TestIsolatedRenameFilesRejectsMissingPaths(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	tests := []struct {
		name  string
		field string
		omit  bool
	}{
		{name: "missing_src", field: "src", omit: true},
		{name: "empty_src", field: "src"},
		{name: "missing_dest", field: "dest", omit: true},
		{name: "empty_dest", field: "dest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			firstSrc := filepath.Join(workspace, "first.txt")
			badSrc := filepath.Join(workspace, "invalid.txt")
			for _, src := range []string{firstSrc, badSrc} {
				require.NoError(t, os.WriteFile(src, []byte(src), 0o644))
			}
			sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
				WorkspacePath: workspace,
				WorkspaceMode: "rw",
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

			outputDir := filepath.Join(workspace, "renamed")
			firstDest := filepath.Join(outputDir, "first.txt")
			badDest := filepath.Join(workspace, "invalid-dest.txt")
			invalid := map[string]string{"src": badSrc, "dest": badDest}
			if tt.omit {
				delete(invalid, tt.field)
			} else {
				invalid[tt.field] = ""
			}
			payload, err := json.Marshal([]map[string]string{
				{"src": firstSrc, "dest": firstDest},
				invalid,
			})
			require.NoError(t, err)
			ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/mv", payload)
			ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

			NewIsolatedSessionController(ctx).RenameFiles()

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
			}
			for _, src := range []string{firstSrc, badSrc} {
				content, err := os.ReadFile(src)
				require.NoError(t, err, "source changed: %s", src)
				require.Equal(t, src, string(content))
			}
			for _, dest := range []string{firstDest, badDest, outputDir} {
				_, err := os.Stat(dest)
				require.ErrorIs(t, err, os.ErrNotExist, "destination created: %s", dest)
			}
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
		})
	}
}

// An existing destination is refused as on POST /files/mv, instead of being
// replaced. In overlay mode it may exist only in the lower layer.
func TestIsolatedRenameFilesRefusesExistingDestination(t *testing.T) {
	for _, mode := range []string{"rw", "overlay"} {
		t.Run(mode, func(t *testing.T) {
			// MergedView rejects symlinked path components, and t.TempDir()
			// sits under the /var symlink on macOS.
			upperRoot, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			previousRunner := isolatedRunner
			runner, err := runtime.NewIsolatedRunner(
				runtime.NewController("", ""),
				lifecycleTestIsolator{},
				isolation.Config{
					UpperRoot:     upperRoot,
					UpperMaxBytes: 8 << 30,
				},
			)
			require.NoError(t, err)
			isolatedRunner = runner
			t.Cleanup(func() {
				runner.StopGC()
				isolatedRunner = previousRunner
			})

			workspace, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			src := filepath.Join(workspace, "src.txt")
			dest := filepath.Join(workspace, "dest.txt")
			require.NoError(t, os.WriteFile(src, []byte("src"), 0o644))
			require.NoError(t, os.WriteFile(dest, []byte("destination"), 0o644))
			sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
				WorkspacePath: workspace,
				WorkspaceMode: mode,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

			payload, err := json.Marshal([]model.RenameFileItem{{Src: src, Dest: dest}})
			require.NoError(t, err)
			ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/mv", payload)
			ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
			NewIsolatedSessionController(ctx).RenameFiles()

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
			require.Contains(t, resp.Message, "destination path already exists")

			query := url.Values{"path": {src, dest}}
			infoCtx, infoRec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/files/info?"+query.Encode(), nil)
			infoCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
			NewIsolatedSessionController(infoCtx).GetFilesInfo()
			require.Equal(t, http.StatusOK, infoRec.Code, infoRec.Body.String())
			var infos map[string]model.FileInfo
			require.NoError(t, json.Unmarshal(infoRec.Body.Bytes(), &infos))
			require.Equal(t, int64(len("src")), infos[src].Size)
			require.Equal(t, int64(len("destination")), infos[dest].Size)
		})
	}
}

func TestIsolatedDownloadFile(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "data.bin"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	modtime := time.Unix(1_700_000_000, 500_000_000)
	if err := os.Chtimes(filepath.Join(workspace, "data.bin"), modtime, modtime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "empty.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	t.Run("conditional range", func(t *testing.T) {
		info, err := os.Stat(filepath.Join(workspace, "data.bin"))
		require.NoError(t, err)
		for _, tc := range []struct {
			name, header, value string
			status              int
			body                string
		}{
			{"stale", "If-Range", `"old"`, http.StatusOK, "0123456789"},
			{"not modified", "If-Modified-Since", info.ModTime().Add(time.Hour).UTC().Format(http.TimeFormat), http.StatusNotModified, ""},
			{"precondition failed", "If-Unmodified-Since", info.ModTime().Add(-time.Hour).UTC().Format(http.TimeFormat), http.StatusPreconditionFailed, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, rec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/files/download?path=data.bin", nil)
				ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
				ctx.Request.Header.Set("Range", "bytes=2-5")
				ctx.Request.Header.Set(tc.header, tc.value)
				NewIsolatedSessionController(ctx).DownloadFile()
				ctx.Writer.WriteHeaderNow()
				require.Equal(t, tc.status, rec.Code)
				require.Equal(t, tc.body, rec.Body.String())
				if tc.status == http.StatusPreconditionFailed {
					require.NotEqual(t, "10", rec.Header().Get("Content-Length"))
				}
			})
		}
	})

	tests := []struct {
		name              string
		path              string
		rangeHeader       string
		ifMatch           string
		ifRange           string
		ifModifiedSince   string
		ifNoneMatch       string
		ifUnmodifiedSince string
		wantStatus        int
		wantLength        string
		wantType          string
		wantBody          string
		wantRange         string
	}{
		{path: "empty.bin", rangeHeader: "bytes=0-", wantStatus: http.StatusOK, wantLength: "0", wantType: "application/octet-stream"},
		{path: "empty.bin", rangeHeader: "bytes=1-", wantStatus: http.StatusOK, wantLength: "0", wantType: "application/octet-stream"},
		{path: "empty.bin", rangeHeader: "bytes=99-", wantStatus: http.StatusOK, wantLength: "0", wantType: "application/octet-stream"},
		{path: "empty.bin", rangeHeader: "bytes=2-5", wantStatus: http.StatusOK, wantLength: "0", wantType: "application/octet-stream"},
		{path: "empty.bin", rangeHeader: "bytes=-5", wantStatus: http.StatusOK, wantLength: "0", wantType: "application/octet-stream"},
		{path: "empty.bin", rangeHeader: "bytes=-0", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantType: "application/json; charset=utf-8", wantRange: "bytes */0"},
		{name: "201 ranges ignored", rangeHeader: "bytes=" + strings.Repeat("99-,", 200) + "99-", wantStatus: http.StatusOK, wantLength: "10", wantType: "application/octet-stream", wantBody: "0123456789"},
		{rangeHeader: "bytes=2-5", wantStatus: http.StatusPartialContent, wantLength: "4", wantType: "application/octet-stream", wantBody: "2345", wantRange: "bytes 2-5/10"},
		{rangeHeader: "bytes=0-1,5-6", wantStatus: http.StatusOK, wantLength: "10", wantType: "application/octet-stream", wantBody: "0123456789"},
		{rangeHeader: "bytes=99-", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantType: "application/json; charset=utf-8", wantRange: "bytes */10"},
		{name: "past end If-Match etag", rangeHeader: "bytes=99-", ifMatch: `"etag"`, wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-Match before If-None-Match", rangeHeader: "bytes=99-", ifMatch: `"e"`, ifNoneMatch: "*", wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-Match wildcard before old If-Unmodified-Since", rangeHeader: "bytes=99-", ifMatch: "*", ifUnmodifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable, wantType: "application/json; charset=utf-8", wantRange: "bytes */10"},
		{name: "past end If-None-Match wildcard", rangeHeader: "bytes=99-", ifNoneMatch: " * ", wantStatus: http.StatusNotModified},
		{name: "past end old If-Unmodified-Since", rangeHeader: "bytes=99-", ifUnmodifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-Unmodified-Since before If-None-Match", rangeHeader: "bytes=99-", ifUnmodifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), ifNoneMatch: "*", wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-None-Match before stale If-Modified-Since", rangeHeader: "bytes=99-", ifNoneMatch: "*", ifModifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusNotModified},
		{name: "past end If-None-Match suppresses If-Modified-Since", rangeHeader: "bytes=99-", ifNoneMatch: `"etag"`, ifModifiedSince: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable, wantType: "application/json; charset=utf-8", wantRange: "bytes */10"},
		{name: "past end stale If-Range", rangeHeader: "bytes=99-", ifRange: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusOK, wantLength: "10", wantType: "application/octet-stream", wantBody: "0123456789"},
		{name: "past end If-Modified-Since", rangeHeader: "bytes=99-", ifModifiedSince: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusNotModified},
		{name: "past end matching If-Range", rangeHeader: "bytes=99-", ifRange: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable, wantType: "application/json; charset=utf-8", wantRange: "bytes */10"},
		{name: "past end future If-Range", rangeHeader: "bytes=99-", ifRange: modtime.Add(time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusOK, wantLength: "10", wantType: "application/octet-stream", wantBody: "0123456789"},
		{name: "past end If-Modified-Since before If-Range", rangeHeader: "bytes=99-", ifModifiedSince: modtime.UTC().Format(http.TimeFormat), ifRange: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusNotModified},
		{name: "past end strong If-Range", rangeHeader: "bytes=99-", ifRange: `"etag"`, wantStatus: http.StatusOK, wantLength: "10", wantType: "application/octet-stream", wantBody: "0123456789"},
		{name: "past end weak If-Range", rangeHeader: "bytes=99-", ifRange: `W/"etag"`, wantStatus: http.StatusOK, wantLength: "10", wantType: "application/octet-stream", wantBody: "0123456789"},
		{name: "past end invalid If-Range", rangeHeader: "bytes=99-", ifRange: "invalid", wantStatus: http.StatusOK, wantLength: "10", wantType: "application/octet-stream", wantBody: "0123456789"},
		{rangeHeader: "bytes=-0", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantType: "application/json; charset=utf-8", wantRange: "bytes */10"},
		{rangeHeader: "bytes=99-,0-1", wantStatus: http.StatusPartialContent, wantLength: "2", wantType: "application/octet-stream", wantBody: "01", wantRange: "bytes 0-1/10"},
		// A malformed Range gets a JSON 416 without the file's Content-Length.
		{rangeHeader: "bytes=abc", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantLength: "", wantType: "application/json; charset=utf-8"},
		{rangeHeader: "2-5", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantLength: "", wantType: "application/json; charset=utf-8"},
		{rangeHeader: "bytes=5-2", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantLength: "", wantType: "application/json; charset=utf-8"},
		{rangeHeader: "bytes=a-b", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantLength: "", wantType: "application/json; charset=utf-8"},
	}
	for _, tt := range tests {
		name := tt.name
		if name == "" {
			name = tt.rangeHeader
		}
		t.Run(name, func(t *testing.T) {
			path := tt.path
			if path == "" {
				path = "data.bin"
			}
			ctx, rec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/files/download?path="+path, nil)
			ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
			ctx.Request.Header.Set("Range", tt.rangeHeader)
			if tt.ifMatch != "" {
				ctx.Request.Header.Set("If-Match", tt.ifMatch)
			}
			if tt.ifRange != "" {
				ctx.Request.Header.Set("If-Range", tt.ifRange)
			}
			if tt.ifModifiedSince != "" {
				ctx.Request.Header.Set("If-Modified-Since", tt.ifModifiedSince)
			}
			if tt.ifNoneMatch != "" {
				ctx.Request.Header.Set("If-None-Match", tt.ifNoneMatch)
			}
			if tt.ifUnmodifiedSince != "" {
				ctx.Request.Header.Set("If-Unmodified-Since", tt.ifUnmodifiedSince)
			}
			NewIsolatedSessionController(ctx).DownloadFile()

			if rec.Code != tt.wantStatus {
				t.Fatalf("Range %q: status = %d, want %d; body: %s", tt.rangeHeader, rec.Code, tt.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Length"); got != tt.wantLength {
				t.Errorf("Range %q: Content-Length = %q, want %q", tt.rangeHeader, got, tt.wantLength)
			}
			if got := rec.Header().Get("Content-Type"); got != tt.wantType {
				t.Errorf("Range %q: Content-Type = %q, want %q", tt.rangeHeader, got, tt.wantType)
			}
			if got := rec.Header().Get("Content-Range"); got != tt.wantRange {
				t.Errorf("Content-Range = %q, want %q", got, tt.wantRange)
			}
			if got := ctx.Request.Header.Get("Range"); got != tt.rangeHeader {
				t.Errorf("request Range = %q, want %q", got, tt.rangeHeader)
			}
			if tt.wantStatus == http.StatusNotModified {
				require.Equal(t, modtime.UTC().Format(http.TimeFormat), rec.Header().Get("Last-Modified"))
				if got := rec.Header().Get("Content-Disposition"); got != "" {
					t.Errorf("Content-Disposition = %q, want empty", got)
				}
			}
			if tt.wantStatus == http.StatusRequestedRangeNotSatisfiable {
				var resp model.ErrorResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				message := "invalid Range header: " + tt.rangeHeader
				if tt.wantRange != "" {
					message = "requested range not satisfiable: " + tt.rangeHeader
				}
				if resp.Code != model.ErrorCodeUnknown || resp.Message != message {
					t.Errorf("Range %q: error = %+v", tt.rangeHeader, resp)
				}
				if got := rec.Header().Get("Content-Disposition"); got != "" {
					t.Errorf("Content-Disposition = %q, want empty", got)
				}
			} else {
				if got := rec.Body.String(); got != tt.wantBody {
					t.Errorf("body = %q, want %q", got, tt.wantBody)
				}
			}
		})
	}

	for _, tt := range []struct{ name, path, query, rangeHeader string }{
		{name: "directory plain", path: "docs"},
		{name: "directory range", path: "docs", rangeHeader: "bytes=0-3"},
		{name: "directory lines", path: "docs", query: "&offset=1&limit=2"},
		{name: "directory offset", path: "docs", query: "&offset=1"},
		{name: "directory limit", path: "docs", query: "&limit=2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, rec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/files/download?path="+tt.path+tt.query, nil)
			ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
			if tt.rangeHeader != "" {
				ctx.Request.Header.Set("Range", tt.rangeHeader)
			}
			NewIsolatedSessionController(ctx).DownloadFile()
			requireDirectoryRejected(t, rec, tt.path)
		})
	}

	for _, tt := range []struct{ name, query string }{
		{name: "file plain"},
		{name: "file lines", query: "&offset=1&limit=1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, rec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/files/download?path=data.bin"+tt.query, nil)
			ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
			NewIsolatedSessionController(ctx).DownloadFile()
			if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
				t.Fatalf("file download: status = %d, body = %q", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestGetRunLogs_RejectsMalformedCursor verifies non-integer and negative
// cursor values are rejected with 400 instead of silently reading from 0.
func TestGetRunLogs_RejectsMalformedCursor(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })
	runID, _, err := runner.RunInIsolatedSessionBackground(sessionID, "echo hi", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, cursor := range []string{"abc", "-1"} {
		logsCtx, logsRecorder := newTestContext(
			http.MethodGet,
			"/v1/isolated/session/"+sessionID+"/runs/"+runID+"/logs?cursor="+cursor,
			nil,
		)
		logsCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}, {Key: "runId", Value: runID}}
		NewIsolatedSessionController(logsCtx).GetRunLogs()
		if logsRecorder.Code != http.StatusBadRequest {
			t.Errorf("cursor=%q: status = %d, want 400", cursor, logsRecorder.Code)
		}
	}
}

// TestIsolatedRun_ForegroundStreamSendsPings verifies the foreground run
// streams SSE with periodic ping keepalives: a command that produces no
// stdout for a while must still emit bytes so gateway idle timeouts cannot
// reap the connection, and the stream must end with the complete event.
func TestIsolatedRun_ForegroundStreamSendsPings(t *testing.T) {
	previousRunner := isolatedRunner
	previousInterval := ssePingInterval
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	ssePingInterval = 30 * time.Millisecond
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
		ssePingInterval = previousInterval
	})

	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	runCtx, runRecorder := newTestContext(
		http.MethodPost,
		"/v1/isolated/session/"+sessionID+"/run",
		[]byte(`{"code":"sleep 0.4","timeout_seconds":10}`),
	)
	runCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(runCtx).Run()

	if runRecorder.Code != http.StatusOK {
		t.Fatalf("run status = %d, want 200; body: %s", runRecorder.Code, runRecorder.Body.String())
	}
	if got := runRecorder.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content type = %q, want text/event-stream", got)
	}

	body := runRecorder.Body.String()
	pings := strings.Count(body, `"type":"ping"`)
	if pings == 0 {
		t.Fatalf("expected at least one ping event during silent command, body:\n%s", body)
	}
	if !strings.Contains(body, `"type":"execution_complete"`) {
		t.Fatalf("stream must end with execution_complete, body:\n%s", body)
	}
}

// TestIsolatedRun_UnknownSessionReturnsJSON verifies that a run on a missing
// session still returns the structured 404 JSON error, not an SSE stream
// (headers are not committed before the session check).
func TestIsolatedRun_UnknownSessionReturnsJSON(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	runCtx, runRecorder := newTestContext(
		http.MethodPost,
		"/v1/isolated/session/nope/run",
		[]byte(`{"code":"echo hi"}`),
	)
	runCtx.Params = gin.Params{{Key: "sessionId", Value: "nope"}}
	NewIsolatedSessionController(runCtx).Run()

	if runRecorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", runRecorder.Code, runRecorder.Body.String())
	}
	if got := runRecorder.Header().Get("Content-Type"); got == "text/event-stream" {
		t.Fatal("unknown-session run must return JSON, not an SSE stream")
	}
	if !strings.Contains(runRecorder.Body.String(), "session not found") {
		t.Fatalf("body = %s, want session-not-found error", runRecorder.Body.String())
	}
}

func TestIsolatedSearchRejectsBadGlob(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	ctx, rec := newTestContext(
		http.MethodGet,
		"/v1/isolated/session/"+sessionID+"/files/search?path=.&pattern=%5B",
		nil,
	)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(ctx).SearchFiles()

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "invalid pattern") {
		t.Fatalf("body = %s, want invalid pattern", rec.Body.String())
	}
}

// A missing search root is a 404, as on GET /files/search, not an empty result.
func TestIsolatedSearchMissingPathReturnsNotFound(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "rw",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	query := url.Values{"path": {filepath.Join(workspace, "missing")}}
	ctx, rec := newTestContext(
		http.MethodGet,
		"/v1/isolated/session/"+sessionID+"/files/search?"+query.Encode(),
		nil,
	)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(ctx).SearchFiles()

	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeFileNotFound, resp.Code)
}

// TestIsolatedRun_NonZeroExitIsAnExitError pins the terminal event for a run
// whose code exits non-zero: an ExitError carrying just the exit status.
func TestIsolatedRun_NonZeroExitIsAnExitError(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	runCtx, runRecorder := newTestContext(
		http.MethodPost,
		"/v1/isolated/session/"+sessionID+"/run",
		[]byte(`{"code":"(exit 13)","timeout_seconds":10}`),
	)
	runCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(runCtx).Run()

	body := runRecorder.Body.String()
	if !strings.Contains(body, `"error":{"ename":"ExitError","evalue":"13"`) {
		t.Fatalf("expected an ExitError with evalue 13, body:\n%s", body)
	}
}

// A directory at the upload path is the caller's mistake, not a server fault.
func TestIsolatedUploadFileReturnsBadRequestForDirectory(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	target := filepath.Join(workspace, "target")
	require.NoError(t, os.Mkdir(target, 0o755))
	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "rw",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadata, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadata.Write([]byte(`{"path":"` + filepath.ToSlash(target) + `"}`))
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", "target")
	require.NoError(t, err)
	_, err = filePart.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/upload", body.Bytes())
	ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

	NewIsolatedSessionController(ctx).UploadFile()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidFileMetadata, resp.Code)
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.True(t, info.IsDir(), "directory replaced")
}

// In overlay mode a directory that exists only in the workspace (lower) is
// refused too, instead of being hidden by a file written to upper.
func TestIsolatedUploadFileReturnsBadRequestForLowerDirectoryInOverlay(t *testing.T) {
	// MergedView rejects symlinked path components, and t.TempDir() sits
	// under the /var symlink on macOS.
	upperRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     upperRoot,
			UpperMaxBytes: 8 << 30,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	target := filepath.Join(workspace, "target")
	require.NoError(t, os.Mkdir(target, 0o755))
	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "overlay",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadata, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadata.Write([]byte(`{"path":"` + filepath.ToSlash(target) + `"}`))
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", "target")
	require.NoError(t, err)
	_, err = filePart.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/upload", body.Bytes())
	ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

	NewIsolatedSessionController(ctx).UploadFile()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidFileMetadata, resp.Code)
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.True(t, info.IsDir(), "directory replaced")

	statCtx, statRec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/files/info?path="+target, nil)
	statCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(statCtx).GetFilesInfo()
	require.Equal(t, http.StatusOK, statRec.Code, statRec.Body.String())
	require.Contains(t, statRec.Body.String(), `"type":"directory"`)
}

// The path to list must be a directory, as on GET /directories/list: a file
// or a symlink is refused instead of being listed, and a path below a file
// does not exist.
func TestIsolatedListDirectoryChecksPath(t *testing.T) {
	cases := []struct {
		name    string
		path    func(workspace string) string
		code    int
		message string
	}{
		{"file", func(ws string) string { return filepath.Join(ws, "file.txt") },
			http.StatusBadRequest, "path is not a directory"},
		{"symlink to directory", func(ws string) string { return filepath.Join(ws, "link") },
			http.StatusBadRequest, "path is a symbolic link, refusing to traverse"},
		{"below a file", func(ws string) string { return filepath.Join(ws, "file.txt", "child") },
			http.StatusNotFound, ""},
	}
	for _, mode := range []string{"rw", "overlay"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				workspace := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(workspace, "file.txt"), []byte("x"), 0o644))
				require.NoError(t, os.Mkdir(filepath.Join(workspace, "dir"), 0o755))
				require.NoError(t, os.Symlink(filepath.Join(workspace, "dir"), filepath.Join(workspace, "link")))
				sessionID := newListDirectoryTestSession(t, workspace, mode)

				rec := listIsolatedDirectory(sessionID, tc.path(workspace))

				require.Equal(t, tc.code, rec.Code, rec.Body.String())
				var resp model.ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				if tc.code == http.StatusNotFound {
					require.Equal(t, model.ErrorCodeFileNotFound, resp.Code)
				} else {
					require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
					require.Contains(t, resp.Message, tc.message)
				}
			})
		}
	}
}

// A symlink above the workspace is not the session's doing, so listing the
// workspace still works.
func TestIsolatedListDirectoryUnderSymlinkedAncestor(t *testing.T) {
	for _, mode := range []string{"rw", "overlay"} {
		t.Run(mode, func(t *testing.T) {
			target, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, os.Mkdir(filepath.Join(target, "workspace"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(target, "workspace", "file.txt"), []byte("x"), 0o644))
			link := filepath.Join(t.TempDir(), "link")
			require.NoError(t, os.Symlink(target, link))
			workspace := filepath.Join(link, "workspace")
			sessionID := newListDirectoryTestSession(t, workspace, mode)

			rec := listIsolatedDirectory(sessionID, workspace)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var entries []model.FileInfo
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))
			require.Len(t, entries, 1)
			require.Equal(t, filepath.Join(workspace, "file.txt"), entries[0].Path)
		})
	}
}

func newListDirectoryTestSession(t *testing.T, workspace, mode string) string {
	t.Helper()
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: mode,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })
	return sessionID
}

func listIsolatedDirectory(sessionID, path string) *httptest.ResponseRecorder {
	query := url.Values{"path": {path}}
	ctx, rec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/directories/list?"+query.Encode(), nil)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(ctx).ListDirectory()
	return rec
}

// Options the caller got wrong are a bad request, not a server fault, even
// when their message matches none of the strings classifyIsolatedCreateError
// knows.
func TestCreateIsolatedSession_InvalidOptionsAreBadRequest(t *testing.T) {
	allowed, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	srcA := filepath.Join(allowed, "a")
	srcB := filepath.Join(allowed, "b")
	require.NoError(t, os.Mkdir(srcA, 0o755))
	require.NoError(t, os.Mkdir(srcB, 0o755))
	file := filepath.Join(allowed, "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))

	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:       t.TempDir(),
			UpperMaxBytes:   8 << 30,
			AllowedWritable: []string{allowed},
		},
	)
	require.NoError(t, err)
	t.Cleanup(runner.StopGC)

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	tests := []struct {
		name string
		opts runtime.IsolatedSessionOptions
	}{
		{
			name: "duplicate_bind_destination",
			opts: runtime.IsolatedSessionOptions{
				Overlays: []runtime.IsolatedOverlayOptions{{Path: workspace, Mode: "rw"}},
				Binds: []isolation.BindMount{
					{Source: srcA, Dest: "/mnt/x"},
					{Source: srcB, Dest: "/mnt/x"},
				},
			},
		},
		{
			name: "workspace_is_a_file",
			opts: runtime.IsolatedSessionOptions{
				Overlays: []runtime.IsolatedOverlayOptions{{Path: filepath.Join(file, "ws"), Mode: "rw"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := tt.opts
			_, err := runner.CreateIsolatedSession(&opts)
			require.Error(t, err)
			status, _ := classifyIsolatedCreateError(err)
			require.Equal(t, http.StatusBadRequest, status, err.Error())
		})
	}
}

// A workspace the server fails to create for its own reasons (here a parent it
// may not write; a full disk or EIO goes the same way) stays a server error,
// since the same request can succeed once the filesystem recovers.
func TestCreateIsolatedSession_WorkspaceCreateFailureIsServerError(t *testing.T) {
	if os.Geteuid() <= 0 { // root ignores the mode; Windows reports -1
		t.Skip("needs a non-root Unix user for the permission failure")
	}
	parent := t.TempDir()
	require.NoError(t, os.Chmod(parent, 0o555))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{UpperRoot: t.TempDir(), UpperMaxBytes: 8 << 30},
	)
	require.NoError(t, err)
	t.Cleanup(runner.StopGC)

	_, err = runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		Overlays: []runtime.IsolatedOverlayOptions{{Path: filepath.Join(parent, "ws"), Mode: "rw"}},
	})
	require.Error(t, err)
	require.NotErrorIs(t, err, runtime.ErrInvalidIsolatedSessionOptions)
	status, _ := classifyIsolatedCreateError(err)
	require.Equal(t, http.StatusInternalServerError, status, err.Error())
}

func TestIsolatedCreate_RejectsExtraWritableOverlayCollisionWith400(t *testing.T) {
	previousRunner := isolatedRunner
	previousProbe := isolatedProbeResult
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wsRO := filepath.Join(base, "ws-ro")
	wsNested := filepath.Join(wsRO, "secrets")
	wsExtra := filepath.Join(base, "extra")
	for _, dir := range []string{wsRO, wsNested, wsExtra} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:       t.TempDir(),
			UpperMaxBytes:   8 << 30,
			AllowedWritable: []string{base},
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	isolatedProbeResult = &isolation.ProbeResult{Available: true}
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
		isolatedProbeResult = previousProbe
	})

	postCreate := func(payload string) (int, string) {
		ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session", []byte(payload))
		NewIsolatedSessionController(ctx).Create()
		return rec.Code, rec.Body.String()
	}

	t.Run("equal_ro_rejected_400", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsRO) + `,"mode":"ro"}],"extra_writable":[` + strconv.Quote(wsRO) + `]}`)
		require.Equal(t, http.StatusBadRequest, code, body)
	})

	t.Run("equal_overlay_rejected_400", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsRO) + `,"mode":"overlay"}],"extra_writable":[` + strconv.Quote(wsRO) + `]}`)
		require.Equal(t, http.StatusBadRequest, code, body)
	})

	t.Run("ancestor_shadows_nested_ro_rejected_400", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsNested) + `,"mode":"ro"}],"extra_writable":[` + strconv.Quote(wsRO) + `]}`)
		require.Equal(t, http.StatusBadRequest, code, body)
	})

	t.Run("disjoint_extra_writable_allowed_201", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsRO) + `,"mode":"ro"}],"extra_writable":[` + strconv.Quote(wsExtra) + `]}`)
		require.Equal(t, http.StatusCreated, code, body)
		var resp model.IsolatedCreateSessionResponse
		require.NoError(t, json.Unmarshal([]byte(body), &resp))
		if resp.SessionID != "" {
			_ = runner.DeleteIsolatedSession(resp.SessionID)
		}
	})
}

func TestIsolatedCreate_RejectsExtraWritableUpperRootConflictWith400(t *testing.T) {
	previousRunner := isolatedRunner
	previousProbe := isolatedProbeResult
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wsRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wsDir := filepath.Join(wsRoot, "ws")
	upperRoot := filepath.Join(base, "isolation")
	upperSub := filepath.Join(upperRoot, "sub")
	sibling := filepath.Join(base, "isolation-other")
	for _, dir := range []string{wsDir, upperSub, sibling} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:       upperRoot,
			UpperMaxBytes:   8 << 30,
			AllowedWritable: []string{base},
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	isolatedProbeResult = &isolation.ProbeResult{Available: true}
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
		isolatedProbeResult = previousProbe
	})

	postCreate := func(payload string) (int, string) {
		ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session", []byte(payload))
		NewIsolatedSessionController(ctx).Create()
		return rec.Code, rec.Body.String()
	}

	t.Run("persistent_overlay_ancestor_rejected_400", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsDir) + `,"mode":"overlay","persist":true}],"extra_writable":[` + strconv.Quote(base) + `]}`)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.Contains(t, body, "upper-root tmpfs")
	})

	t.Run("persistent_overlay_equal_upper_root_rejected_400", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsDir) + `,"mode":"overlay","persist":true}],"extra_writable":[` + strconv.Quote(upperRoot) + `]}`)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.Contains(t, body, "upper-root tmpfs")
	})

	t.Run("persistent_overlay_child_upper_root_rejected_400", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsDir) + `,"mode":"overlay","persist":true}],"extra_writable":[` + strconv.Quote(upperSub) + `]}`)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.Contains(t, body, "upper-root tmpfs")
	})

	t.Run("strict_hosted_tmp_ancestor_rejected_400", func(t *testing.T) {
		code, body := postCreate(`{"profile":"strict","overlays":[{"path":` +
			strconv.Quote(wsDir) + `,"mode":"ro"}],"extra_writable":[` + strconv.Quote(base) + `]}`)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.Contains(t, body, "upper-root tmpfs")
	})

	t.Run("sibling_prefix_allowed_201", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsDir) + `,"mode":"overlay","persist":true}],"extra_writable":[` + strconv.Quote(sibling) + `]}`)
		require.Equal(t, http.StatusCreated, code, body)
		var resp model.IsolatedCreateSessionResponse
		require.NoError(t, json.Unmarshal([]byte(body), &resp))
		if resp.SessionID != "" {
			_ = runner.DeleteIsolatedSession(resp.SessionID)
		}
	})

	t.Run("no_upper_allocation_session_allowed_201", func(t *testing.T) {
		code, body := postCreate(`{"profile":"balanced","overlays":[{"path":` +
			strconv.Quote(wsDir) + `,"mode":"ro"}],"extra_writable":[` + strconv.Quote(base) + `]}`)
		require.Equal(t, http.StatusCreated, code, body)
		var resp model.IsolatedCreateSessionResponse
		require.NoError(t, json.Unmarshal([]byte(body), &resp))
		if resp.SessionID != "" {
			_ = runner.DeleteIsolatedSession(resp.SessionID)
		}
	})

	t.Run("classify_bwrap_upper_root_error_400", func(t *testing.T) {
		status, code := classifyIsolatedCreateError(
			fmt.Errorf(`start bwrap: isolation: extra_writable "/data" conflicts with upper-root tmpfs at /data/isolation`),
		)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, model.ErrorCodeRuntimeError, code)
	})
}
