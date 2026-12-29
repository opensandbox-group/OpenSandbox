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

package checkpointagent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// This opt-in test reads existing disposable source metadata without invoking
// checkpoint, restore, or any containerd mutation.
func TestContainerdSnapshotKeyReaderLiveNode(t *testing.T) {
	ids := strings.TrimSpace(os.Getenv("OSEP0015_LIVE_SOURCE_CONTAINERS"))
	if ids == "" {
		t.Skip("explicit disposable source IDs required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reader := ContainerdSnapshotKeyReader{Address: os.Getenv("OSEP0015_LIVE_CONTAINERD_SOCKET"), Namespace: "k8s.io", Snapshotter: "devmapper"}
	for _, id := range strings.Split(ids, ",") {
		key, err := reader.Read(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if key == "drive_0" || key == "drive_1" {
			t.Fatalf("drive slot returned as snapshot key: %s", key)
		}
		t.Logf("source=%s snapshotter=devmapper snapshotKey=%s", id, key)
	}
}
