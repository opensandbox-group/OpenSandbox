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

package fastsandbox

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/stretchr/testify/require"
)

func TestSubjectScanPersistenceRestart(t *testing.T) {
	dir := t.TempDir()
	q, records, err := newSubjectQuarantineStore(dir, "")
	require.NoError(t, err)
	require.Empty(t, records)
	for _, entry := range []struct {
		s  subject.Subject
		ip string
	}{{"s-one", "198.18.1.2"}, {"s-six", "fd33:1::2"}} {
		require.NoError(t, q.save(entry.s, netip.MustParseAddr(entry.ip)))
	}
	_, records, err = newSubjectQuarantineStore(dir, "")
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, netip.MustParseAddr("fd33:1::2"), records["s-six"])
	require.NoError(t, q.save("s-one", netip.MustParseAddr("198.18.2.2")))
	require.NoError(t, q.remove("s-six"))
	require.NoError(t, q.remove("s-six"))
	_, records, err = newSubjectQuarantineStore(dir, "")
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, netip.MustParseAddr("198.18.2.2"), records["s-one"])
	require.Error(t, q.save("s-../escape", netip.MustParseAddr("198.18.1.2")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.quarantine"), []byte("partial"), 0600))
	_, _, err = newSubjectQuarantineStore(dir, "")
	require.Error(t, err)
}
func TestSubjectScanDetachedMarkerRestart(t *testing.T) {
	s, q, _, _ := subjectScanHarness(t, "quarantine")
	dir := t.TempDir()
	store, _, err := newSubjectQuarantineStore(dir, "")
	require.NoError(t, err)
	require.NoError(t, store.save("s-a", netip.MustParseAddr(testIP)))
	restored, err := store.load()
	require.NoError(t, err)
	s.scan = newSubjectScan(q.cfg, store, restored)
	scanBind(t, s, "b", testIP, testFenceR)
	require.True(t, s.scan.isIsolated("s-a"))
	require.False(t, s.scan.isIsolated("s-b"))

	// Restart again after the successor claims the slot, before A replays.
	for i := 1; i < fastSandboxRevisionMaxSubjects; i++ {
		path := filepath.Join(dir, fmt.Sprintf("detached-%d.quarantine", i))
		require.NoError(t, os.WriteFile(path, []byte(`{"version":2,"detached":true}`), 0600))
	}
	store, restored, err = newSubjectQuarantineStore(dir, "")
	require.NoError(t, err)
	require.Contains(t, restored, subject.Subject("s-a"))
	require.False(t, restored["s-a"].IsValid())
	next, _, _, _ := subjectScanHarness(t, "quarantine")
	next.scan = newSubjectScan(q.cfg, store, restored)
	require.Empty(t, next.scan.restoredSlots())
	scanBind(t, next, "b", testIP, testFenceR)
	require.Nil(t, next.scan.bindings["s-b"], "detached markers must reserve scan capacity")
	scanBind(t, next, "a", "10.0.0.9", "runtime-2")
	require.NotNil(t, next.scan.bindings["s-a"])
	require.True(t, next.scan.isIsolated("s-a"))
	require.False(t, next.scan.isIsolated("s-b"))
	restored, err = store.load()
	require.NoError(t, err)
	require.Equal(t, netip.MustParseAddr("10.0.0.9"), restored["s-a"])
	require.Equal(t, 200, doAction(t, next, removeBody(t, "a", "runtime-2", testFenceA)).Code)
	restored, err = store.load()
	require.NoError(t, err)
	require.Len(t, restored, fastSandboxRevisionMaxSubjects-1)
	require.NotContains(t, restored, subject.Subject("s-a"))
	scanBind(t, next, "b", testIP, testFenceR)
	require.NotNil(t, next.scan.bindings["s-b"])
}

func TestSubjectScanPersistenceRejectsAmbiguityAndSymlinks(t *testing.T) {
	for _, kind := range []string{"symlink", "duplicate", "huge", "loopback", "missing-address", "missing-detached", "mixed"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			q, _, err := newSubjectQuarantineStore(dir, "")
			require.NoError(t, err)
			require.NoError(t, q.save("s-one", netip.MustParseAddr("198.18.1.2")))
			switch kind {
			case "duplicate":
				require.NoError(t, q.save("s-two", netip.MustParseAddr("198.18.1.2")))
			case "symlink":
				require.NoError(t, os.Symlink(filepath.Join(dir, "one.quarantine"), filepath.Join(dir, "two.quarantine")))
			case "huge":
				require.NoError(t, os.WriteFile(filepath.Join(dir, "two.quarantine"), make([]byte, 513), 0600))
			case "loopback":
				require.NoError(t, q.save("s-two", netip.MustParseAddr("127.0.0.1")))
			case "missing-address":
				require.NoError(t, q.write("s-two", subjectQuarantineRecord{Version: 1}))
			case "missing-detached":
				require.NoError(t, q.write("s-two", subjectQuarantineRecord{Version: 2}))
			case "mixed":
				require.NoError(t, q.write("s-two", subjectQuarantineRecord{Version: 2, Detached: true, Address: netip.MustParseAddr("198.18.1.3")}))
			}
			_, _, err = newSubjectQuarantineStore(dir, "")
			require.Error(t, err)
		})
	}
}

func TestSubjectScanPersistenceCustomVolumeSiblings(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Chmod(root, 0777))
	policyDir, vaultDir := filepath.Join(root, "custom-policies"), filepath.Join(root, "custom-vaults")
	require.NoError(t, os.MkdirAll(vaultDir, 0700))
	store, _, err := newSubjectQuarantineStore(policyDir, vaultDir)
	require.NoError(t, err)
	require.NoError(t, store.save("s-one", netip.MustParseAddr("198.18.1.2")))
	_, _, err = newSubjectQuarantineStore(policyDir, policyDir)
	require.Error(t, err)
}
