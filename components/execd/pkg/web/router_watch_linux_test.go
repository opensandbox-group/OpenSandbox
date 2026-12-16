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

package web

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
)

func TestFilesWatchRouteEndsWhenAccessChanges(t *testing.T) {
	t.Cleanup(controller.InitFileWatches)
	for setting, value := range map[*int]int{
		&flag.WatchMaxStreams:          1,
		&flag.WatchMaxDirectories:      16,
		&flag.WatchMaxTotalDirectories: 16,
		&flag.WatchQueueSize:           64,
	} {
		saved := *setting
		*setting = value
		t.Cleanup(func() { *setting = saved })
	}
	controller.InitFileWatches()
	withTestBinding(t, &binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1})
	server := httptest.NewServer(NewRouter(""))
	t.Cleanup(server.Close)
	root := t.TempDir()

	resp, err := server.Client().Get(server.URL + "/files/watch?path=" + url.QueryEscape(root))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	lines := bufio.NewScanner(resp.Body)
	nextEvent := func() string {
		for lines.Scan() {
			if line := lines.Text(); line != "" && !strings.Contains(line, `"type":"ping"`) {
				return line
			}
		}
		return ""
	}
	require.Contains(t, nextEvent(), `"type":"init"`)

	// The stream runs under the binding it was admitted with...
	require.NoError(t, os.WriteFile(filepath.Join(root, "a"), nil, 0o644))
	require.Contains(t, nextEvent(), `"type":"create"`)

	// ...and ends once another allocation takes over.
	binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1})
	require.Contains(t, nextEvent(), `"type":"error"`)
	require.Empty(t, nextEvent())

	// An identity watch is admitted under the binding of its own request.
	// Its worker then starts as root only if this process may switch to it.
	identity, err := server.Client().Get(server.URL + "/v1/filesystem/0/0/files/watch?path=" + url.QueryEscape(root))
	require.NoError(t, err)
	_ = identity.Body.Close()
	require.Contains(t, []int{http.StatusOK, http.StatusServiceUnavailable}, identity.StatusCode)
}
