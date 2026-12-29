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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"path"
	"strings"
	"time"

	taskv2 "github.com/containerd/containerd/api/runtime/task/v2"
	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/ttrpc"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// DefaultContainerdSocket is the socket address used by the Kubernetes CRI
// runtime on Linux nodes. It remains configurable for k3s and test runtimes.
const DefaultContainerdSocket = "/run/containerd/containerd.sock"

// DefaultContainerdStateDir contains the per-shim socket directory created by
// containerd's runtime/v2 shim manager.
const DefaultContainerdStateDir = "/run/containerd"

// ShimSocketPath computes the path used by containerd's runtime/v2 shim
// manager. The hash input is the configured containerd socket followed by the
// namespace and task identity; this matches pkg/shim.SocketAddress without
// importing containerd's private implementation package.
func ShimSocketPath(containerdSocket, namespace, taskID, stateDir string) (string, error) {
	for field, value := range map[string]string{
		"containerd socket": containerdSocket,
		"namespace":         namespace,
		"task ID":           taskID,
		"state directory":   stateDir,
	} {
		if strings.TrimSpace(value) == "" {
			return "", fmt.Errorf("%s is required", field)
		}
	}
	if !path.IsAbs(containerdSocket) || !path.IsAbs(stateDir) {
		return "", fmt.Errorf("containerd socket and state directory must be absolute")
	}
	input := path.Join(containerdSocket, namespace, taskID)
	digest := sha256.Sum256([]byte(input))
	return path.Join(stateDir, "s", hex.EncodeToString(digest[:])), nil
}

// ShimCheckpointRequest is the provider-neutral request translated to the
// containerd runtime/task/v2 wire contract by ShimClient.
type ShimCheckpointRequest struct {
	ID        string
	Path      string
	ImagePath string
	WorkPath  string
}

type checkpointRPC interface {
	State(context.Context, *taskv2.StateRequest) (*taskv2.StateResponse, error)
	Pause(context.Context, *taskv2.PauseRequest) (*emptypb.Empty, error)
	Checkpoint(context.Context, *taskv2.CheckpointTaskRequest) (*emptypb.Empty, error)
	Resume(context.Context, *taskv2.ResumeRequest) (*emptypb.Empty, error)
}

// ShimClient calls a single containerd runtime/v2 shim over TTRPC. The
// containerd daemon is intentionally bypassed: its gRPC Tasks.Checkpoint
// binding is known to be incompatible on the current 221 deployment.
type ShimClient struct {
	task  checkpointRPC
	close func() error
	// redial reconnects to the same runtime/v2 shim when the checkpoint RPC
	// closes the original TTRPC connection before the source task is resumed.
	// It is only populated for live socket clients; injected test clients keep
	// the field nil unless a test explicitly exercises reconnect behavior.
	redial func(context.Context) (checkpointRPC, func() error, error)
}

// NewShimClientForRPC injects a narrow fake/runtime implementation for unit
// tests and for alternate transports that already own a TTRPC connection.
func NewShimClientForRPC(task checkpointRPC) *ShimClient {
	return &ShimClient{task: task}
}

// DialTTRPCShim connects to a filesystem Unix socket exposed by a runtime/v2
// shim. The returned client owns the connection and must be closed.
func DialTTRPCShim(ctx context.Context, socketPath string) (*ShimClient, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, errors.New("shim socket path is required")
	}
	if strings.HasPrefix(socketPath, "unix://") {
		socketPath = strings.TrimPrefix(socketPath, "unix://")
	}
	return dialTTRPCShim(ctx, socketPath)
}

func dialTTRPCShim(ctx context.Context, socketPath string) (*ShimClient, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial shim socket %s: %w", socketPath, err)
	}
	rpc := ttrpc.NewClient(conn)
	client := &ShimClient{
		task:  taskv2.NewTaskClient(rpc),
		close: rpc.Close,
	}
	client.redial = func(redialCtx context.Context) (checkpointRPC, func() error, error) {
		replacement, err := dialTTRPCShim(redialCtx, socketPath)
		if err != nil {
			return nil, nil, err
		}
		return replacement.task, replacement.close, nil
	}
	return client, nil
}

// Close releases the TTRPC connection. Test clients without an owned
// connection are safe to close.
func (c *ShimClient) Close() error {
	if c == nil || c.close == nil {
		return nil
	}
	return c.close()
}

// Checkpoint invokes the Kata shim checkpoint method and encodes distinct
// image/work paths in the existing containerd runc CheckpointOptions Any.
func (c *ShimClient) Checkpoint(ctx context.Context, request ShimCheckpointRequest) (retErr error) {
	if c == nil || c.task == nil {
		return errors.New("shim client is not initialized")
	}
	if strings.TrimSpace(request.ID) == "" {
		return errors.New("checkpoint task ID is required")
	}
	if strings.TrimSpace(request.Path) == "" {
		return errors.New("checkpoint path is required")
	}
	wire := &taskv2.CheckpointTaskRequest{ID: request.ID, Path: request.Path}
	if request.ImagePath != "" || request.WorkPath != "" {
		options, err := anypb.New(&runcoptions.CheckpointOptions{
			ImagePath: request.ImagePath,
			WorkPath:  request.WorkPath,
		})
		if err != nil {
			return fmt.Errorf("encode checkpoint options: %w", err)
		}
		wire.Options = options
	}
	checkpointCompleted := false
	state, err := c.task.State(ctx, &taskv2.StateRequest{ID: request.ID})
	if err != nil {
		return fmt.Errorf("inspect checkpoint workload %s: %w", request.ID, err)
	}
	switch state.GetStatus() {
	case tasktypes.Status_RUNNING:
		if _, err := c.task.Pause(ctx, &taskv2.PauseRequest{ID: request.ID}); err != nil {
			return fmt.Errorf("pause checkpoint workload %s: %w", request.ID, err)
		}
		defer func() {
			// The shim can finish capture after the caller cancels. Source
			// recovery must retain namespace values without that cancellation.
			resumeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if err := c.resumeWithReconnect(resumeCtx, request.ID); err != nil {
				resumeErr := fmt.Errorf("resume checkpoint workload %s: %w", request.ID, err)
				if checkpointCompleted {
					retErr = &checkpointCompletedResumeError{cause: resumeErr}
				} else {
					retErr = errors.Join(retErr, resumeErr)
				}
			}
		}()
	case tasktypes.Status_PAUSED:
		// Preserve a pause owned by another caller.
	default:
		return fmt.Errorf("checkpoint workload %s must be running or paused; got %s", request.ID, state.GetStatus())
	}
	if _, err := c.task.Checkpoint(ctx, wire); err != nil {
		return err
	}
	checkpointCompleted = true
	return nil
}

// This receipt is only created after a successful checkpoint RPC reply. A
// transport failure or a runtime log is not proof that the writer stopped.
type checkpointCompletedResumeError struct{ cause error }

func (e *checkpointCompletedResumeError) Error() string { return e.cause.Error() }
func (e *checkpointCompletedResumeError) Unwrap() error { return e.cause }

// resumeWithReconnect restores the source task even when a successful
// checkpoint closes the original runtime/v2 TTRPC connection. Kata's
// checkpoint path may tear down that connection while the shim remains
// reachable at the same socket; treating the first closed-connection error as
// terminal leaves the source Pod dead after an otherwise valid checkpoint.
func isReconnectableResumeError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"ttrpc: closed",
		"use of closed network connection",
		"connection reset by peer",
		"broken pipe",
		"eof",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (c *ShimClient) resumeWithReconnect(ctx context.Context, id string) error {
	if c == nil || c.task == nil {
		return errors.New("shim client is not initialized")
	}
	_, err := c.task.Resume(ctx, &taskv2.ResumeRequest{ID: id})
	if err == nil || c.redial == nil || !isReconnectableResumeError(err) {
		return err
	}
	if c.close != nil {
		_ = c.close()
	}
	replacement, closeReplacement, redialErr := c.redialForResume(ctx)
	if redialErr != nil {
		return errors.Join(err, redialErr)
	}
	if closeReplacement != nil {
		defer closeReplacement()
	}
	if _, retryErr := replacement.Resume(ctx, &taskv2.ResumeRequest{ID: id}); retryErr != nil {
		return errors.Join(err, fmt.Errorf("retry resume after shim reconnect: %w", retryErr))
	}
	return nil
}

const resumeRedialAttempts = 3

var resumeRedialBackoff = [...]time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
}

func (c *ShimClient) redialForResume(ctx context.Context) (checkpointRPC, func() error, error) {
	var lastErr error
	for attempt := 0; attempt < resumeRedialAttempts; attempt++ {
		replacement, closeReplacement, err := c.redial(ctx)
		if err == nil && replacement != nil {
			return replacement, closeReplacement, nil
		}
		if err == nil {
			err = errors.New("reconnect shim for resume returned an empty client")
		}
		lastErr = err
		if attempt == resumeRedialAttempts-1 {
			break
		}
		timer := time.NewTimer(resumeRedialBackoff[attempt])
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, nil, fmt.Errorf("reconnect shim for resume after %d attempts: %w", attempt+1, ctx.Err())
		case <-timer.C:
		}
	}
	return nil, nil, fmt.Errorf("reconnect shim for resume after %d attempts: %w", resumeRedialAttempts, lastErr)
}
