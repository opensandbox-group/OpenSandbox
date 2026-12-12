//go:build linux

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

package mitmproxy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The shared privileged CI runner supplies this opt-in inside a private mount namespace.
func TestPrivateCACertDirectoryBindMountRejected(t *testing.T) {
	switch os.Getenv("OPENSANDBOX_ATOMIC_POLICY_MOUNT_TEST") {
	case "":
		t.Skip("run with the privileged private-mount regression runner")
	case "1":
		require.Equal(t, 0, os.Geteuid())
	default:
		t.Fatal("invalid mount integration opt-in")
	}
	self, err := os.Readlink("/proc/self/ns/mnt")
	require.NoError(t, err)
	init, err := os.Readlink("/proc/1/ns/mnt")
	require.NoError(t, err)
	require.NotEqual(t, init, self, "never bind-mount outside the runner's private namespace")
	shared, alias := t.TempDir(), t.TempDir()
	cert := generateTestCA(t, "shared-directory-mount").certPEM
	require.NoError(t, os.WriteFile(filepath.Join(shared, mitmCACertName), cert, 0600))
	require.NoError(t, unix.Mount(shared, alias, "", unix.MS_BIND, ""))
	t.Cleanup(func() { require.NoError(t, unix.Unmount(alias, unix.MNT_DETACH)) })
	installed := false
	err = exportRootCA(alias, "", shared, cert, func([]byte) error { installed = true; return nil })
	require.ErrorContains(t, err, "shared CA source")
	require.False(t, installed, "a second mount of the export directory must not supply upstream trust")
}
