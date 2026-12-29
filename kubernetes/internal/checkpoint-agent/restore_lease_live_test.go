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
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// Opt-in read-only node check. This test never creates or deletes runtime
// resources and never logs the manifest's guest initialization tokens.
func TestSnapshotLeaseLiveOwnership(t *testing.T) {
	path := os.Getenv("OSB_TEST_LIVE_LEASE_MANIFEST")
	if path == "" {
		t.Skip("live lease ownership check requires an explicit manifest")
	}
	uid, digest := os.Getenv("OSB_TEST_LIVE_SNAPSHOT_UID"), os.Getenv("OSB_TEST_LIVE_MANIFEST_DIGEST")
	if !restoreIDRE.MatchString(uid) || !restoreDigestRE.MatchString(digest) {
		t.Fatal("explicit snapshot UID and SHA-256 manifest digest are required")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, restoreManifestMaxBytes+1))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > restoreManifestMaxBytes {
		t.Fatal("manifest exceeds size limit")
	}
	sum := sha256.Sum256(raw)
	if "sha256:"+hex.EncodeToString(sum[:]) != digest {
		t.Fatal("manifest digest mismatch")
	}
	var manifest RestoreManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal("invalid manifest JSON")
	}
	if err := validateRestoreManifest(manifest); err != nil {
		t.Fatal(err)
	}
	reader := ContainerdSnapshotLeaseReader{Address: os.Getenv("OSB_TEST_LIVE_CONTAINERD_SOCKET"), Namespace: os.Getenv("OSB_TEST_LIVE_CONTAINERD_NAMESPACE"), Snapshotter: "devmapper"}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, disk := range manifest.Disks {
		if disk.LeaseID != snapshotLeaseID(uid, disk.SnapshotKey) {
			t.Fatalf("%s disk lease does not match UID/key", disk.Role)
		}
		if err := reader.VerifyOwned(ctx, uid, disk.SnapshotKey); err != nil {
			t.Fatalf("%s disk lease verification: %v", disk.Role, err)
		}
	}
	t.Logf("validated %d source disk leases against manifest %s", len(manifest.Disks), strings.TrimPrefix(digest, "sha256:"))
}
