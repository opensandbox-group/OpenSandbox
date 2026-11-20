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
