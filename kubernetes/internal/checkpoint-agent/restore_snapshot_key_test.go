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
	"reflect"
	"testing"
)

func TestContainerdSnapshotKeyReaderReadsConfiguredRuntime(t *testing.T) {
	reader := ContainerdSnapshotKeyReader{Address: "/run/isolated/containerd.sock", Namespace: "isolated", Snapshotter: "devmapper"}
	reader.Runner = func(_ context.Context, binary string, args ...string) ([]byte, error) {
		want := []string{"--address", reader.Address, "-n", reader.Namespace, "containers", "info", "source-workload"}
		if binary != "ctr" || !reflect.DeepEqual(args, want) {
			t.Fatalf("command = %s %q, want ctr %q", binary, args, want)
		}
		return []byte(`{"ID":"source-workload","Snapshotter":"devmapper","SnapshotKey":"actual-rootfs-snapshot"}`), nil
	}
	got, err := reader.Read(context.Background(), "source-workload")
	if err != nil || got != "actual-rootfs-snapshot" {
		t.Fatalf("snapshot key=%q err=%v", got, err)
	}
}

func TestContainerdSnapshotKeyReaderRejectsUnavailableOrMismatchedMetadata(t *testing.T) {
	for _, raw := range []string{
		`{`, `{}`, `{"ID":"another","Snapshotter":"devmapper","SnapshotKey":"rootfs"}`,
		`{"ID":"source-workload","Snapshotter":"overlayfs","SnapshotKey":"rootfs"}`,
		`{"ID":"source-workload","Snapshotter":"devmapper","SnapshotKey":""}`,
		`{"ID":"source-workload","Snapshotter":"devmapper","SnapshotKey":"../other"}`,
	} {
		t.Run(raw, func(t *testing.T) {
			reader := ContainerdSnapshotKeyReader{Snapshotter: "devmapper", Runner: func(context.Context, string, ...string) ([]byte, error) { return []byte(raw), nil }}
			if _, err := reader.Read(context.Background(), "source-workload"); err == nil {
				t.Fatal("untrusted snapshot key accepted")
			}
		})
	}
	reader := ContainerdSnapshotKeyReader{Snapshotter: "devmapper", Runner: func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("containerd unavailable")
	}}
	if _, err := reader.Read(context.Background(), "source-workload"); err == nil {
		t.Fatal("failed metadata read accepted")
	}
	reader.Runner = func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("runtime called for invalid input")
		return nil, nil
	}
	if _, err := reader.Read(context.Background(), "--other"); err == nil {
		t.Fatal("invalid source ID accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := reader.Read(ctx, "source-workload"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
}
