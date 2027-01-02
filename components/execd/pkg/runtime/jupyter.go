// Copyright 2025 The OpenSandbox Authors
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

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter"
	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
)

const maxJupyterRuntimeFileSize = 64 * 1024

var errJupyterNotConfigured = errors.New("language runtime server not configured, please check your image runtime")

type jupyterRuntimeServerInfo struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
}

// runJupyter executes code through a Jupyter kernel.
func (c *Controller) runJupyter(ctx context.Context, request *ExecuteCodeRequest) error {
	if c.baseURL == "" {
		return errJupyterNotConfigured
	}
	if request.Context == "" {
		if c.getDefaultLanguageSession(request.Language) == "" {
			if err := c.createDefaultLanguageJupyterContext(ctx, request.Language); err != nil {
				return err
			}
		}
	}

	var targetSessionID string
	if request.Context == "" {
		targetSessionID = c.getDefaultLanguageSession(request.Language)
	} else {
		targetSessionID = request.Context
	}

	kernel := c.getJupyterKernel(targetSessionID)
	if kernel == nil {
		if c.jupyterToken() == "" {
			return errJupyterNotConfigured
		}
		return ErrContextNotFound
	}

	request.SetDefaultHooks()
	request.Hooks.OnExecuteInit(targetSessionID)

	return c.runJupyterCode(ctx, kernel, request)
}

// contextDeletedGrace bounds how long an execution keeps waiting for its
// kernel after the context was deleted. Jupyter has already shut the kernel
// down by then, so this only lets messages still in flight arrive; a reply
// that does arrive ends the execution normally, as before.
var contextDeletedGrace = 5 * time.Second

// startContextDeletedGrace starts the grace period. Tests replace it to fire
// the grace period on demand.
var startContextDeletedGrace = func() (<-chan time.Time, func() bool) {
	timer := time.NewTimer(contextDeletedGrace)
	return timer.C, timer.Stop
}

// runJupyterCode streams execution results for a single kernel, reusing the
// context's persistent kernel websocket across requests.
//
//nolint:gocognit // complex due to hook handling; refactor later
func (c *Controller) runJupyterCode(ctx context.Context, kernel *jupyterKernel, request *ExecuteCodeRequest) error {
	if !kernel.mu.TryLock() {
		return errors.New("session is busy")
	}
	defer kernel.mu.Unlock()

	kernel.closeMu.Lock()
	if kernel.deleted {
		kernel.closeMu.Unlock()
		return ErrContextNotFound
	}
	kernel.inUse = true
	deleted := kernel.deletedSignal()
	kernel.closeMu.Unlock()

	disconnect := false
	defer func() {
		kernel.closeMu.Lock()
		shouldDisconnect := disconnect || kernel.deleted
		kernel.inUse = false
		kernel.closeMu.Unlock()
		if shouldDisconnect {
			kernel.client.DisconnectFromKernel()
		}
	}()

	results, err := c.startJupyterExecution(ctx, kernel, request.Code)
	if err != nil {
		disconnect = true
		return err
	}

	// Each execution ends with exactly one terminal event: complete or error.
	// The kernel's own outcome (a terminal result on results) wins over the
	// errors this loop makes up when no reply comes in time (ContextDeleted
	// after a delete, ContextCancelled on timeout). Those are only sent when
	// no terminal result is queued at that point: whatever is queued is
	// delivered first, so the order in which select picks ready cases does
	// not change the outcome. Nothing is sent after the terminal event.
	// The one exception is results closing without a terminal result, which
	// ends the execution without one; that only happens if the kernel client
	// is disconnected while the execution runs, and nothing does that.
	//
	// Deleting the context shuts its kernel down, so no reply may ever
	// arrive. Output that is already on its way is still delivered for a
	// short grace period; then the execution ends with ContextDeleted
	// instead of keeping the stream open forever.
	endWithoutReply := func(graceExpired bool) error {
		if deliverQueuedResults(request, results) {
			return nil
		}
		disconnect = true
		if graceExpired {
			request.Hooks.OnExecuteError(&execute.ErrorOutput{
				EName:  "ContextDeleted",
				EValue: "the code context was deleted while this execution was running",
			})
			return ErrContextNotFound
		}

		log.Warn("jupyter: context cancelled; interrupting kernel")
		if err := kernel.client.InterruptKernel(kernel.kernelID); err != nil {
			log.Error("jupyter: interrupt kernel: %v", err)
		}
		request.Hooks.OnExecuteError(&execute.ErrorOutput{
			EName:  "ContextCancelled",
			EValue: "Interrupt kernel",
		})
		return errors.New("context cancelled, interrupt kernel")
	}

	var deletedGrace <-chan time.Time
	for {
		select {
		case result := <-results:
			if result == nil {
				return nil
			}
			if dispatchExecutionResultHooks(request, result) {
				waitForResultsClosed(results)
				return nil
			}

		case <-deleted:
			deleted = nil
			grace, stop := startContextDeletedGrace()
			defer stop()
			deletedGrace = grace

		case <-deletedGrace:
			return endWithoutReply(true)

		case <-ctx.Done():
			// When the grace period has run out too, report the delete: the
			// kernel is gone, so there is nothing left to interrupt.
			select {
			case <-deletedGrace:
				return endWithoutReply(true)
			default:
				return endWithoutReply(false)
			}
		}
	}
}

// deliverQueuedResults dispatches the results already queued on results,
// without waiting for more, and reports whether the execution ended among
// them (a terminal result, or results closed). It takes at most
// cap(results)+1 results (a full buffer plus one blocked send), so a kernel
// that keeps printing cannot hold the caller here; a terminal result that
// only becomes ready after that is not waited for.
func deliverQueuedResults(request *ExecuteCodeRequest, results chan *execute.ExecutionResult) bool {
	for range cap(results) + 1 {
		select {
		case result := <-results:
			if result == nil {
				return true
			}
			if dispatchExecutionResultHooks(request, result) {
				waitForResultsClosed(results)
				return true
			}
		default:
			return false
		}
	}
	return false
}

// waitForResultsClosed waits for the stream to close after its terminal
// result, so the next execution does not start before this one is detached
// from the client. The stream sends nothing else after the terminal result;
// anything that did arrive would be dropped, keeping the terminal event last.
func waitForResultsClosed(results chan *execute.ExecutionResult) {
	for range results {
	}
}

// startJupyterExecution reuses the context's persistent websocket when open,
// dialing on first use or reconnecting once if an idle socket dropped before
// the request was sent. Ambiguous write failures are returned without replaying
// the code; runJupyterCode disconnects so the next call dials a fresh socket.
// Creating the kernel and dialing can take long enough for ctx to end, so it is
// checked again before the execution request is submitted.
func (c *Controller) startJupyterExecution(ctx context.Context, kernel *jupyterKernel, code string) (chan *execute.ExecutionResult, error) {
	reused := kernel.client.IsConnected()
	if !reused {
		if err := kernel.client.ConnectToKernel(kernel.kernelID); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make(chan *execute.ExecutionResult, 10)
	err := kernel.client.ExecuteCodeStream(kernel.kernelID, code, results)
	if err == nil {
		return results, nil
	}
	if !reused || !errors.Is(err, execute.ErrNotConnected) {
		return nil, err
	}

	kernel.client.DisconnectFromKernel()
	if err := kernel.client.ConnectToKernel(kernel.kernelID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results = make(chan *execute.ExecutionResult, 10)
	if err := kernel.client.ExecuteCodeStream(kernel.kernelID, code, results); err != nil {
		return nil, err
	}
	return results, nil
}

// dispatchExecutionResultHooks forwards one result to the hooks and reports
// whether it was terminal, that is, whether it sent the error or complete
// event that ends the execution.
func dispatchExecutionResultHooks(request *ExecuteCodeRequest, result *execute.ExecutionResult) bool {
	if result.ExecutionCount > 0 || len(result.ExecutionData) > 0 {
		request.Hooks.OnExecuteResult(result.ExecutionData, result.ExecutionCount)
	}

	if result.Status != "" {
		request.Hooks.OnExecuteStatus(result.Status)
	}

	for _, stream := range result.Stream {
		switch stream.Name {
		case execute.StreamStdout:
			request.Hooks.OnExecuteStdout(stream.Text)
		case execute.StreamStderr:
			request.Hooks.OnExecuteStderr(stream.Text)
		}
	}

	if result.Error != nil {
		request.Hooks.OnExecuteError(result.Error)
		return true
	}

	// Treat completion as success-only terminal signal, after all output. For failed
	// executions, error should be the terminal event to avoid losing error delivery.
	if result.ExecutionTime > 0 {
		request.Hooks.OnExecuteComplete(result.ExecutionTime)
		return true
	}
	return false
}

func (c *Controller) getJupyterKernel(sessionID string) *jupyterKernel {
	if v, ok := c.jupyterClientMap.Load(sessionID); ok {
		if kernel, ok := v.(*jupyterKernel); ok {
			return kernel
		}
	}
	return nil
}

// searchKernel finds a kernel spec name for the given language.
func (c *Controller) searchKernel(client *jupyter.Client, language Language) (string, error) {
	specs, err := client.GetKernelSpecs()
	if err != nil {
		return "", err
	}

	if len(specs.Kernelspecs) == 0 {
		return "", errors.New("no kernel specs found")
	}

	var kernelName string
	for name, spec := range specs.Kernelspecs {
		if name == "python3" {
			continue
		}

		if spec.Spec.Language == language.String() {
			kernelName = name
		}
	}
	if kernelName == "" {
		return "", fmt.Errorf("%w: no kernel spec for %q", ErrUnsupportedLanguage, language)
	}

	return kernelName, nil
}

func (c *Controller) jupyterToken() string {
	tokens := c.jupyterTokens()
	if len(tokens) == 0 {
		return ""
	}
	return tokens[0]
}

func (c *Controller) jupyterTokens() []string {
	if c.token != "" {
		return []string{c.token}
	}
	return c.discoverJupyterTokens()
}

func (c *Controller) expectedJupyterRuntimeUID() int {
	if c.jupyterRuntimeUID != nil {
		return *c.jupyterRuntimeUID
	}
	return os.Geteuid()
}

type discoveredJupyterToken struct {
	token   string
	modTime time.Time
}

// discoverJupyterTokens reads candidate tokens written by a standalone
// code-interpreter entrypoint in /tmp/opensandbox-jupyter.*/jpserver-*.json
// when execd is launched without bootstrap.sh (for example via fast-sandbox
// infraComponents), ordered from newest to oldest.
func (c *Controller) discoverJupyterTokens() []string {
	targetPort := jupyterPortFromBaseURL(c.baseURL)
	if targetPort <= 0 {
		return nil
	}
	root := c.jupyterRuntimeRoot
	if root == "" {
		root = "/tmp"
	}
	matches, err := filepath.Glob(filepath.Join(root, "opensandbox-jupyter.*", "jpserver-*.json"))
	if err != nil {
		return nil
	}

	expectedUID := c.expectedJupyterRuntimeUID()
	candidates := make([]discoveredJupyterToken, 0, len(matches))
	for _, match := range matches {
		token, modTime, ok := readJupyterRuntimeToken(match, targetPort, expectedUID)
		if !ok {
			continue
		}
		candidates = append(candidates, discoveredJupyterToken{
			token:   token,
			modTime: modTime,
		})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})

	tokens := make([]string, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if _, exists := seen[candidate.token]; exists {
			continue
		}
		seen[candidate.token] = struct{}{}
		tokens = append(tokens, candidate.token)
	}
	return tokens
}

func readJupyterRuntimeToken(filePath string, targetPort int, expectedUID int) (string, time.Time, bool) {
	dirInfo, err := os.Lstat(filepath.Dir(filePath))
	if err != nil || !dirInfo.Mode().IsDir() || dirInfo.Mode().Perm()&0o077 != 0 {
		return "", time.Time{}, false
	}
	if uid, ok := runtimeFileOwnerUID(dirInfo); ok && uid != expectedUID {
		return "", time.Time{}, false
	}

	file, err := openRuntimeFileNoFollow(filePath)
	if err != nil {
		return "", time.Time{}, false
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Mode().Perm()&0o022 != 0 {
		return "", time.Time{}, false
	}
	if fileInfo.Size() <= 0 || fileInfo.Size() > maxJupyterRuntimeFileSize {
		return "", time.Time{}, false
	}
	if uid, ok := runtimeFileOwnerUID(fileInfo); ok && uid != expectedUID {
		return "", time.Time{}, false
	}

	data, err := io.ReadAll(io.LimitReader(file, maxJupyterRuntimeFileSize+1))
	if err != nil || int64(len(data)) > maxJupyterRuntimeFileSize {
		return "", time.Time{}, false
	}

	var info jupyterRuntimeServerInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return "", time.Time{}, false
	}
	token := strings.TrimSpace(info.Token)
	if token == "" || info.Port != targetPort {
		return "", time.Time{}, false
	}
	return token, fileInfo.ModTime(), true
}

func jupyterPortFromBaseURL(baseURL string) int {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return 0
	}
	if portStr := parsed.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 {
			return 0
		}
		return port
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		return 80
	case "https":
		return 443
	default:
		return 0
	}
}
