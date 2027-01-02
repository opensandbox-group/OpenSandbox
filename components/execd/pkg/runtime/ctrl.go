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
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

// kernelWaitingBackoff retries about once a second for five minutes while
// Jupyter starts. The delay is fixed because wait.Backoff stops retrying as
// soon as a growing delay reaches its Cap.
var kernelWaitingBackoff = wait.Backoff{
	Steps:    300,
	Duration: time.Second,
	Jitter:   0.1,
}

// Controller manages code execution across runtimes.
type Controller struct {
	baseURL                 string
	token                   string
	outputDir               string
	jupyterRuntimeRoot      string
	jupyterRuntimeUID       *int
	mu                      sync.RWMutex
	jupyterClientMap        sync.Map // map[sessionID]*jupyterKernel
	defaultLanguageSessions sync.Map // map[Language]string
	commandClientMap        sync.Map // map[sessionID]*commandKernel
	bashSessionClientMap    sync.Map // map[sessionID]*bashSession
	ptySessionMap           sync.Map // map[sessionID]*ptySession
	isolatedSessionMap      sync.Map // map[sessionID]*isolatedSession
	db                      *sql.DB
	dbMu                    sync.Mutex

	// defaultSessionMu keeps defaultLanguageSessions in step with jupyterClientMap.
	defaultSessionMu sync.Mutex
}

type jupyterKernelClient interface {
	IsConnected() bool
	ConnectToKernel(kernelID string) error
	DisconnectFromKernel()
	// ExecuteCodeStream sends output on resultChan, then at most one terminal
	// result (an error, or a completion with its execution time), and then
	// closes resultChan. runJupyterCode relies on the close following the
	// terminal result.
	ExecuteCodeStream(kernelID, code string, resultChan chan *execute.ExecutionResult) error
	InterruptKernel(kernelID string) error
	DeleteSession(sessionID string) error
}

type jupyterKernel struct {
	mu      sync.Mutex
	closeMu sync.Mutex
	inUse   bool
	deleted bool
	// deletedCh is closed when the context is deleted, so an execution that
	// is still running can stop waiting for a kernel that Jupyter shut down.
	deletedCh chan struct{}
	kernelID  string
	client    jupyterKernelClient
	language  Language
}

// deletedSignal returns the channel closed by markDeletedAndDisconnect.
// The caller must hold closeMu.
func (k *jupyterKernel) deletedSignal() chan struct{} {
	if k.deletedCh == nil {
		k.deletedCh = make(chan struct{})
	}
	return k.deletedCh
}

func (k *jupyterKernel) markDeletedAndDisconnect() {
	k.closeMu.Lock()
	if !k.deleted {
		k.deleted = true
		close(k.deletedSignal())
	}
	busy := k.inUse
	k.closeMu.Unlock()
	if !busy && k.client != nil {
		k.client.DisconnectFromKernel()
	}
}

type commandKernel struct {
	pid          int
	stdoutPath   string
	stderrPath   string
	startedAt    time.Time
	finishedAt   *time.Time
	exitCode     *int
	errMsg       string
	running      bool
	isBackground bool
	content      string
	// process is the started command. Only Windows sets it, so that killPid
	// can use the original handle instead of looking up the PID again.
	process *os.Process
	// managed, waitDone, and groupTracker coordinate Unix process-group
	// signaling with reap so Interrupt never targets a recycled PID/PGID while
	// still escalating against surviving descendants. Nil on Windows.
	managed      managedCommand
	waitDone     <-chan struct{}
	groupTracker *commandGroupTracker
}

// NewController captures the command output directory once, so execd must
// parse its startup flags before constructing the controller.
func NewController(baseURL, token string) *Controller {
	return &Controller{
		baseURL:   baseURL,
		token:     token,
		outputDir: flag.CommandOutputDir,
	}
}

// clientDisconnected reports whether an opt-in foreground execution is ending
// because its request context was canceled, i.e. the HTTP/SSE client went away.
func clientDisconnected(request *ExecuteCodeRequest) bool {
	return request.CancelOnDisconnect && request.RequestContext != nil &&
		errors.Is(request.RequestContext.Err(), context.Canceled)
}

// Execute dispatches a request to the correct backend.
func (c *Controller) Execute(request *ExecuteCodeRequest) error {
	parent := context.Background()
	if request.CancelOnDisconnect && request.RequestContext != nil &&
		request.Language != BackgroundCommand {
		parent = request.RequestContext
	}
	var cancel context.CancelFunc
	var ctx context.Context
	if request.Timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, request.Timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}

	switch request.Language {
	case Command:
		defer cancel()
		return c.runCommand(ctx, request)
	case BackgroundCommand:
		return c.runBackgroundCommand(ctx, cancel, request)
	case Bash, Python, Java, JavaScript, TypeScript, Go:
		defer cancel()
		return c.runJupyter(ctx, request)
	case SQL:
		defer cancel()
		return c.runSQL(ctx, request)
	default:
		defer cancel()
		return fmt.Errorf("%w: %s", ErrUnsupportedLanguage, request.Language)
	}
}
