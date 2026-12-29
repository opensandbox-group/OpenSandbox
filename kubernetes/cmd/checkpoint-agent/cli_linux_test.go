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

package main

import (
	"context"
	"encoding/json"
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	checkpointagent "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/checkpoint-agent"
	taskv2 "github.com/containerd/containerd/api/runtime/task/v2"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/ttrpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestCheckpointCommandSeparateSandboxAndWorkload(t *testing.T) {
	for _, tc := range []struct{ name, sandboxID string }{{"pod", "pod-sandbox"}, {"standalone", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep the full Unix socket name within sockaddr_un's size limit.
			stateDir, err := os.MkdirTemp("", "osb-cli-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(stateDir)
			identity := tc.sandboxID
			if identity == "" {
				identity = "workload"
			}
			socket, err := checkpointagent.ShimSocketPath("/run/containerd/containerd.sock", "k8s.io", identity, stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			server, err := ttrpc.NewServer()
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			taskv2.RegisterTaskService(server, &checkpointTask{})
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			go server.Serve(ctx, listener)
			args := []string{"-test.run=^TestCheckpointCommandHelper$", "--", "--diagnostic", "--task-id=workload", "--checkpoint-dir=/checkpoint", "--state-dir=" + stateDir}
			if tc.sandboxID != "" {
				args = append(args, "--sandbox-id="+tc.sandboxID)
			}
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Env = append(os.Environ(), "OSB_CHECKPOINT_CLI_HELPER=1")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("checkpoint command failed: %v\n%s", err, out)
			}
			var got result
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("invalid result: %v: %s", err, out)
			}
			if got.TaskID != "workload" || got.ShimSocket != socket {
				t.Fatalf("wrong checkpoint identity: %+v", got)
			}
		})
	}
}

func TestCheckpointCommandHelper(t *testing.T) {
	if os.Getenv("OSB_CHECKPOINT_CLI_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			break
		}
	}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	main()
	os.Exit(0)
}

// Reject wrong IDs at the wire boundary; the command must use the workload
// identity for State/Pause/Checkpoint/Resume after locating the sandbox shim.
type checkpointTask struct{ taskv2.TaskService }

func (*checkpointTask) State(_ context.Context, r *taskv2.StateRequest) (*taskv2.StateResponse, error) {
	if r.ID != "workload" {
		return nil, os.ErrNotExist
	}
	return &taskv2.StateResponse{Status: tasktypes.Status_RUNNING}, nil
}
func (*checkpointTask) Pause(_ context.Context, r *taskv2.PauseRequest) (*emptypb.Empty, error) {
	if r.ID != "workload" {
		return nil, os.ErrNotExist
	}
	return &emptypb.Empty{}, nil
}
func (*checkpointTask) Checkpoint(_ context.Context, r *taskv2.CheckpointTaskRequest) (*emptypb.Empty, error) {
	if r.ID != "workload" || r.Path != "/checkpoint" {
		return nil, os.ErrInvalid
	}
	return &emptypb.Empty{}, nil
}
func (*checkpointTask) Resume(_ context.Context, r *taskv2.ResumeRequest) (*emptypb.Empty, error) {
	if r.ID != "workload" {
		return nil, os.ErrNotExist
	}
	return &emptypb.Empty{}, nil
}
