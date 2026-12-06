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
	"fmt"
	"os"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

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
	// idempotencyKeys maps an Idempotency-Key to its command. Guarded by mu.
	idempotencyKeys map[string]*idempotencyRecord
}

type jupyterKernelClient interface {
	IsConnected() bool
	ConnectToKernel(kernelID string) error
	DisconnectFromKernel()
	ExecuteCodeStream(kernelID, code string, resultChan chan *execute.ExecutionResult) error
	InterruptKernel(kernelID string) error
	DeleteSession(sessionID string) error
}

type jupyterKernel struct {
	mu       sync.Mutex
	closeMu  sync.Mutex
	inUse    bool
	deleted  bool
	kernelID string
	client   jupyterKernelClient
	language Language
}

func (k *jupyterKernel) markDeletedAndDisconnect() {
	k.closeMu.Lock()
	k.deleted = true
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
}

func NewController(baseURL, token string) *Controller {
	return &Controller{
		baseURL: baseURL,
		token:   token,
	}
}

// Execute dispatches a request to the correct backend.
func (c *Controller) Execute(request *ExecuteCodeRequest) error {
	if request.IdempotencyKey != "" {
		if request.Language != BackgroundCommand {
			return ErrIdempotencyKeyUnsupported
		}
		// Claim the key before any side effect. This shared path covers the
		// background command implementations of every platform.
		finish, err := c.claimIdempotencyKey(request)
		if err != nil {
			return err
		}
		// A new command checks its working directory here, after the key
		// lookup, so that a replay does not depend on the directory.
		if err := ValidateCommandWorkingDir(request.Cwd, request.Envs); err != nil {
			finish(err)
			return &InvalidWorkingDirError{Err: err}
		}
		err = c.execute(request)
		finish(err)
		return err
	}
	return c.execute(request)
}

func (c *Controller) execute(request *ExecuteCodeRequest) error {
	var cancel context.CancelFunc
	var ctx context.Context
	if request.Timeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), request.Timeout)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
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
		return fmt.Errorf("unknown language: %s", request.Language)
	}
}
