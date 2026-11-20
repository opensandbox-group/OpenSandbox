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
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial shim socket %s: %w", socketPath, err)
	}
	rpc := ttrpc.NewClient(conn)
	return &ShimClient{
		task:  taskv2.NewTaskClient(rpc),
		close: rpc.Close,
	}, nil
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
			if _, err := c.task.Resume(resumeCtx, &taskv2.ResumeRequest{ID: request.ID}); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("resume checkpoint workload %s: %w", request.ID, err))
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
	return nil
}
