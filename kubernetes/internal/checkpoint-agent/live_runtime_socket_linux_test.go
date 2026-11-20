//go:build linux

package checkpointagent

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep mutation-test address selection separate from production defaults.
func mutationRuntimeTestAddress(raw string) (string, error) {
	address := strings.TrimPrefix(strings.TrimSpace(raw), "unix://")
	root := filepath.Dir(address)
	if !filepath.IsAbs(address) || filepath.Clean(address) != address || filepath.Base(address) != "containerd.sock" || filepath.Dir(root) != "/tmp" || !strings.HasPrefix(filepath.Base(root), "osep0015-runtime-") {
		return "", errors.New("mutation tests require an explicit isolated /tmp/osep0015-runtime-*/containerd.sock; a namespace alone does not isolate the daemon")
	}
	if err := validateRealDirectoryAncestors(root); err != nil {
		return "", err
	}
	info, err := os.Lstat(address)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return "", errors.New("isolated runtime address must be a real Unix socket")
	}
	return address, nil
}

func TestMutationRuntimeAddressRejectsSharedAndMissingSockets(t *testing.T) {
	for _, address := range []string{"", DefaultContainerdSocket, "unix://" + DefaultContainerdSocket, "/var/run/containerd/containerd.sock", "relative.sock", "/tmp/osep0015-runtime-a/../containerd.sock", "tcp://127.0.0.1:4242", "/tmp/osep0015-runtime-does-not-exist/containerd.sock"} {
		t.Run(address, func(t *testing.T) {
			_, err := mutationRuntimeTestAddress(address)
			require.Error(t, err, "mutation acceptance must fail before connecting to a default or unverified socket")
		})
	}
}

func TestMutationRuntimeAddressRequiresRealTaskOwnedSocket(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "osep0015-runtime-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	address := filepath.Join(root, "containerd.sock")
	require.NoError(t, os.WriteFile(address, []byte("not a socket"), 0o600))
	_, err = mutationRuntimeTestAddress(address)
	require.Error(t, err)
	require.NoError(t, os.Remove(address))
	listener, err := net.Listen("unix", address)
	require.NoError(t, err)
	defer listener.Close()
	for _, raw := range []string{address, "unix://" + address} {
		got, err := mutationRuntimeTestAddress(raw)
		require.NoError(t, err)
		require.Equal(t, address, got)
	}
	aliasRoot, err := os.MkdirTemp("/tmp", "osep0015-runtime-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(aliasRoot)) })
	require.NoError(t, os.Remove(aliasRoot))
	require.NoError(t, os.Symlink(root, aliasRoot))
	_, err = mutationRuntimeTestAddress(filepath.Join(aliasRoot, "containerd.sock"))
	require.ErrorContains(t, err, "ancestors must be real directories", "symlink parents cannot attest runtime isolation")
}
