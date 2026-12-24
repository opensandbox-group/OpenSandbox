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

//go:build !windows
// +build !windows

package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

type commandStatus struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
	Error   string `json:"error"`
}

func newDisconnectTestClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
}

// startForegroundCommand opens POST /command, reads until the init event and
// waits for the shell to record its pid (and process group id).
func startForegroundCommand(t *testing.T, client *http.Client, srv *httptest.Server, pidFile string, cancelOnDisconnect bool) (*http.Response, string) {
	t.Helper()
	script := fmt.Sprintf("echo $$ > '%s'; exec sleep 30", strings.ReplaceAll(pidFile, "'", `'\''`))
	body, err := json.Marshal(map[string]any{
		"argv":                 []string{"/bin/sh", "-c", script},
		"cancel_on_disconnect": cancelOnDisconnect,
	})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/command", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	reader := bufio.NewReader(resp.Body)
	var session string
	for session == "" {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event model.ServerStreamEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event.Type == model.StreamEventTypeInit {
			session = event.Text
		}
	}
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile)
		return err == nil && strings.TrimSpace(string(data)) != ""
	}, 5*time.Second, 10*time.Millisecond)
	return resp, session
}

func readRecordedPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	require.Positive(t, pid)
	return pid
}

func fetchCommandStatus(t *testing.T, srv *httptest.Server, session string) (commandStatus, int) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/command/status/" + session)
	require.NoError(t, err)
	defer resp.Body.Close()
	var status commandStatus
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&status))
	}
	return status, resp.StatusCode
}

func TestRunCommandCancelOnDisconnectKillsProcessGroup(t *testing.T) {
	previousTimeout := flag.ApiGracefulShutdownTimeout
	flag.ApiGracefulShutdownTimeout = 0
	controller.InitCodeRunner()
	t.Cleanup(func() { flag.ApiGracefulShutdownTimeout = previousTimeout })

	srv := httptest.NewServer(NewRouter(""))
	t.Cleanup(srv.Close)
	client := newDisconnectTestClient()
	t.Cleanup(client.CloseIdleConnections)

	pidFile := filepath.Join(t.TempDir(), "pid")
	resp, session := startForegroundCommand(t, client, srv, pidFile, true)
	pid := readRecordedPID(t, pidFile)
	require.NoError(t, resp.Body.Close())

	require.Eventually(t, func() bool {
		return syscall.Kill(-pid, 0) == syscall.ESRCH
	}, 5*time.Second, 10*time.Millisecond, "process group should be killed after disconnect")

	var status commandStatus
	require.Eventually(t, func() bool {
		var code int
		status, code = fetchCommandStatus(t, srv, session)
		return code == http.StatusOK && !status.Running
	}, 5*time.Second, 10*time.Millisecond)
	require.Contains(t, status.Error, "client disconnected")
	require.Contains(t, status.Error, "signal: killed")
}

func TestRunCommandDefaultSurvivesDisconnect(t *testing.T) {
	previousTimeout := flag.ApiGracefulShutdownTimeout
	flag.ApiGracefulShutdownTimeout = 0
	controller.InitCodeRunner()
	t.Cleanup(func() { flag.ApiGracefulShutdownTimeout = previousTimeout })

	srv := httptest.NewServer(NewRouter(""))
	t.Cleanup(srv.Close)
	client := newDisconnectTestClient()
	t.Cleanup(client.CloseIdleConnections)

	pidFile := filepath.Join(t.TempDir(), "pid")
	resp, session := startForegroundCommand(t, client, srv, pidFile, false)
	pid := readRecordedPID(t, pidFile)
	require.NoError(t, resp.Body.Close())

	require.Never(t, func() bool {
		return syscall.Kill(-pid, 0) == syscall.ESRCH
	}, 300*time.Millisecond, 20*time.Millisecond, "foreground command should survive a disconnect by default")

	status, code := fetchCommandStatus(t, srv, session)
	require.Equal(t, http.StatusOK, code)
	require.True(t, status.Running)

	require.NoError(t, syscall.Kill(-pid, syscall.SIGKILL))
	require.Eventually(t, func() bool {
		return syscall.Kill(-pid, 0) == syscall.ESRCH
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		status, code = fetchCommandStatus(t, srv, session)
		return code == http.StatusOK && !status.Running
	}, 5*time.Second, 10*time.Millisecond)
}
