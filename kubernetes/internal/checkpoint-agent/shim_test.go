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
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	taskv2 "github.com/containerd/containerd/api/runtime/task/v2"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"google.golang.org/protobuf/types/known/emptypb"
)

type fakeShimTask struct {
	request *taskv2.CheckpointTaskRequest
	err     error
}

func (f *fakeShimTask) Checkpoint(_ context.Context, request *taskv2.CheckpointTaskRequest) (*emptypb.Empty, error) {
	f.request = request
	return &emptypb.Empty{}, f.err
}

func (*fakeShimTask) State(context.Context, *taskv2.StateRequest) (*taskv2.StateResponse, error) {
	return &taskv2.StateResponse{Status: tasktypes.Status_RUNNING}, nil
}
func (*fakeShimTask) Pause(context.Context, *taskv2.PauseRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (*fakeShimTask) Resume(context.Context, *taskv2.ResumeRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

type lifecycleShimTask struct {
	fakeShimTask
	status              tasktypes.Status
	calls               []string
	pauseErr, resumeErr error
	cancel              context.CancelFunc
	resumeContextErr    error
	resumeDeadline      bool
}

func (f *lifecycleShimTask) State(_ context.Context, r *taskv2.StateRequest) (*taskv2.StateResponse, error) {
	f.calls = append(f.calls, "state:"+r.ID)
	return &taskv2.StateResponse{Status: f.status}, nil
}
func (f *lifecycleShimTask) Pause(_ context.Context, r *taskv2.PauseRequest) (*emptypb.Empty, error) {
	f.calls = append(f.calls, "pause:"+r.ID)
	return &emptypb.Empty{}, f.pauseErr
}
func (f *lifecycleShimTask) Checkpoint(ctx context.Context, r *taskv2.CheckpointTaskRequest) (*emptypb.Empty, error) {
	f.calls = append(f.calls, "checkpoint:"+r.ID)
	if f.cancel != nil {
		f.cancel()
	}
	return f.fakeShimTask.Checkpoint(ctx, r)
}
func (f *lifecycleShimTask) Resume(ctx context.Context, r *taskv2.ResumeRequest) (*emptypb.Empty, error) {
	f.calls = append(f.calls, "resume:"+r.ID)
	f.resumeContextErr = ctx.Err()
	deadline, ok := ctx.Deadline()
	f.resumeDeadline = ok && time.Until(deadline) > 0 && time.Until(deadline) <= time.Minute
	return &emptypb.Empty{}, f.resumeErr
}

func TestShimCheckpointPreservesGuestPauseContract(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   tasktypes.Status
		pauseErr error
		want     []string
		wantErr  bool
	}{
		{"running", tasktypes.Status_RUNNING, nil, []string{"state:workload", "pause:workload", "checkpoint:workload", "resume:workload"}, false},
		{"already-paused", tasktypes.Status_PAUSED, nil, []string{"state:workload", "checkpoint:workload"}, false},
		{"pause-rejected", tasktypes.Status_RUNNING, errors.New("pause rejected"), []string{"state:workload", "pause:workload"}, true},
		{"stopped", tasktypes.Status_STOPPED, nil, []string{"state:workload"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &lifecycleShimTask{status: tc.status, pauseErr: tc.pauseErr}
			err := NewShimClientForRPC(fake).Checkpoint(context.Background(), ShimCheckpointRequest{ID: "workload", Path: "/checkpoint"})
			if (err != nil) != tc.wantErr || !reflect.DeepEqual(fake.calls, tc.want) {
				t.Fatalf("calls=%v error=%v, want calls=%v error=%v", fake.calls, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestShimCheckpointReconnectsWhenResumeConnectionCloses(t *testing.T) {
	initial := &lifecycleShimTask{
		status:    tasktypes.Status_RUNNING,
		resumeErr: errors.New("ttrpc: closed"),
	}
	replacement := &lifecycleShimTask{status: tasktypes.Status_PAUSED}
	client := NewShimClientForRPC(initial)
	client.redial = func(context.Context) (checkpointRPC, func() error, error) {
		return replacement, func() error { return nil }, nil
	}

	if err := client.Checkpoint(context.Background(), ShimCheckpointRequest{ID: "workload", Path: "/checkpoint"}); err != nil {
		t.Fatalf("Checkpoint returned error after successful reconnect: %v", err)
	}
	if !reflect.DeepEqual(initial.calls, []string{"state:workload", "pause:workload", "checkpoint:workload", "resume:workload"}) {
		t.Fatalf("initial calls=%v", initial.calls)
	}
	if !reflect.DeepEqual(replacement.calls, []string{"resume:workload"}) {
		t.Fatalf("replacement calls=%v, want resume retry", replacement.calls)
	}
}
func TestShimCheckpointRetriesTransientShimRedial(t *testing.T) {
	initial := &lifecycleShimTask{
		status:    tasktypes.Status_RUNNING,
		resumeErr: errors.New("ttrpc: closed"),
	}
	replacement := &lifecycleShimTask{status: tasktypes.Status_PAUSED}
	client := NewShimClientForRPC(initial)
	redials := 0
	client.redial = func(context.Context) (checkpointRPC, func() error, error) {
		redials++
		if redials == 1 {
			return nil, nil, errors.New("dial unix: connection refused")
		}
		return replacement, func() error { return nil }, nil
	}

	if err := client.Checkpoint(context.Background(), ShimCheckpointRequest{ID: "workload", Path: "/checkpoint"}); err != nil {
		t.Fatalf("Checkpoint returned error after transient redial failure: %v", err)
	}
	if redials != 2 {
		t.Fatalf("redial attempts=%d, want 2", redials)
	}
	if !reflect.DeepEqual(replacement.calls, []string{"resume:workload"}) {
		t.Fatalf("replacement calls=%v, want resume retry", replacement.calls)
	}
}
func TestShimCheckpointDoesNotReconnectOnSemanticResumeFailure(t *testing.T) {
	resumeErr := errors.New("task is not paused")
	initial := &lifecycleShimTask{status: tasktypes.Status_RUNNING, resumeErr: resumeErr}
	client := NewShimClientForRPC(initial)
	redialled := false
	client.redial = func(context.Context) (checkpointRPC, func() error, error) {
		redialled = true
		return &lifecycleShimTask{status: tasktypes.Status_PAUSED}, nil, nil
	}

	err := client.Checkpoint(context.Background(), ShimCheckpointRequest{ID: "workload", Path: "/checkpoint"})
	if !errors.Is(err, resumeErr) {
		t.Fatalf("Checkpoint error=%v, want semantic resume error", err)
	}
	if redialled {
		t.Fatal("semantic resume failure unexpectedly triggered shim reconnect")
	}
}

func TestShimCheckpointResumesWithFreshDeadlineAfterCancellationAndJoinsErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	checkpointErr, resumeErr := errors.New("checkpoint timed out"), errors.New("resume failed")
	fake := &lifecycleShimTask{fakeShimTask: fakeShimTask{err: checkpointErr}, status: tasktypes.Status_RUNNING, cancel: cancel, resumeErr: resumeErr}
	err := NewShimClientForRPC(fake).Checkpoint(ctx, ShimCheckpointRequest{ID: "workload", Path: "/checkpoint"})
	if !errors.Is(err, checkpointErr) || !errors.Is(err, resumeErr) || fake.resumeContextErr != nil || !fake.resumeDeadline {
		t.Fatalf("error=%v, resume context error=%v, bounded fresh deadline=%v, calls=%v", err, fake.resumeContextErr, fake.resumeDeadline, fake.calls)
	}
}

func TestShimSocketPathUsesContainerdNamespaceAndTaskIdentity(t *testing.T) {
	got, err := ShimSocketPath("/run/containerd/containerd.sock", "k8s.io", "task-001", "/run/containerd")
	if err != nil {
		t.Fatalf("ShimSocketPath returned error: %v", err)
	}
	want := filepath.Join("/run/containerd", "s", "2336d1aa901b86b59a01cf92c8885fd1ff522b15b14d0b1763440aae17045c0f")
	if filepath.ToSlash(got) != filepath.ToSlash(want) {
		t.Fatalf("ShimSocketPath = %q, want %q", got, want)
	}
}

func TestShimSocketPathRejectsIncompleteIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, socket, namespace, task, state string
	}{
		{"missing socket", "", "k8s.io", "task", "/run/containerd"},
		{"missing namespace", "/run/containerd/containerd.sock", "", "task", "/run/containerd"},
		{"missing task", "/run/containerd/containerd.sock", "k8s.io", "", "/run/containerd"},
		{"missing state", "/run/containerd/containerd.sock", "k8s.io", "task", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ShimSocketPath(tc.socket, tc.namespace, tc.task, tc.state); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestShimCheckpointBuildsPathAndOptions(t *testing.T) {
	fake := &fakeShimTask{}
	client := NewShimClientForRPC(fake)
	err := client.Checkpoint(context.Background(), ShimCheckpointRequest{
		ID:        "task-001",
		Path:      "/var/lib/opensandbox/checkpoints/task-001",
		ImagePath: "/var/lib/opensandbox/checkpoints/task-001/image",
		WorkPath:  "/var/lib/opensandbox/checkpoints/task-001/work",
	})
	if err != nil {
		t.Fatalf("Checkpoint returned error: %v", err)
	}
	if fake.request == nil || fake.request.ID != "task-001" || fake.request.Path == "" {
		t.Fatalf("unexpected request: %+v", fake.request)
	}
	if fake.request.Options == nil {
		t.Fatal("checkpoint options were not encoded")
	}
}

func TestShimCheckpointPropagatesRuntimeError(t *testing.T) {
	want := errors.New("runtime rejected checkpoint")
	client := NewShimClientForRPC(&fakeShimTask{err: want})
	err := client.Checkpoint(context.Background(), ShimCheckpointRequest{ID: "task", Path: "/tmp/checkpoint"})
	if !errors.Is(err, want) {
		t.Fatalf("Checkpoint error = %v, want %v", err, want)
	}
}
