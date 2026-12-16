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
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/stretchr/testify/require"
)

func TestSubjectScanPersistenceRestart(t *testing.T) {
	dir := t.TempDir()
	q, records, err := newSubjectQuarantineStore(dir)
	require.NoError(t, err)
	require.Empty(t, records)
	for _, entry := range []struct {
		s  subject.Subject
		ip string
	}{{"s-one", "198.18.1.2"}, {"s-six", "fd33:1::2"}} {
		require.NoError(t, q.save(entry.s, netip.MustParseAddr(entry.ip)))
	}
	_, records, err = newSubjectQuarantineStore(dir)
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, netip.MustParseAddr("fd33:1::2"), records["s-six"])
	require.NoError(t, q.save("s-one", netip.MustParseAddr("198.18.2.2")))
	require.NoError(t, q.remove("s-six"))
	require.NoError(t, q.remove("s-six"))
	_, records, err = newSubjectQuarantineStore(dir)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, netip.MustParseAddr("198.18.2.2"), records["s-one"])
	require.Error(t, q.save("s-../escape", netip.MustParseAddr("198.18.1.2")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.quarantine"), []byte("partial"), 0600))
	_, _, err = newSubjectQuarantineStore(dir)
	require.Error(t, err)
}
func TestSubjectScanPersistenceRejectsAmbiguityAndSymlinks(t *testing.T) {
	for _, kind := range []string{"symlink", "duplicate", "huge", "loopback"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			q, _, err := newSubjectQuarantineStore(dir)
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
			}
			_, _, err = newSubjectQuarantineStore(dir)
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
