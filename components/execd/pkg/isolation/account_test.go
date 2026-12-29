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

package isolation

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeAccountFixtures(t *testing.T, passwdContent, groupContent string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "passwd")
	g := filepath.Join(dir, "group")
	require.NoError(t, os.WriteFile(p, []byte(passwdContent), 0o644))
	require.NoError(t, os.WriteFile(g, []byte(groupContent), 0o644))
	return p, g
}

func newHostedTmpDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "isolation", "session-1", "tmp")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	return dir
}

func TestResolveAccount(t *testing.T) {
	t.Run("current_mapped_identity_is_noop", func(t *testing.T) {
		p, g := writeAccountFixtures(t, "root:x:0:0:root:/root:/bin/bash\n", "root:x:0:\n")
		tmpDir := newHostedTmpDir(t)
		spec, err := resolveAccount(accountResolveInput{
			opts:       WrapOptions{TmpDir: tmpDir},
			shellPath:  "/bin/bash",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.Empty(t, spec.passwdData)
		assert.Empty(t, spec.groupData)
		assert.False(t, spec.setIdentityEnv)
		_, statErr := os.Stat(filepath.Join(tmpDir, HostedTmpHomeSubdir))
		assert.True(t, os.IsNotExist(statErr))
	})

	t.Run("switched_mapped_uid_normalizes_env_without_duplicate_entry", func(t *testing.T) {
		p, g := writeAccountFixtures(
			t,
			"root:x:0:0:root:/root:/bin/bash\nubuntu:x:1000:1000::/home/ubuntu:/bin/bash\n",
			"root:x:0:\nubuntu:x:1000:\n",
		)
		uid, gid := uint32(1000), uint32(1000)
		spec, err := resolveAccount(accountResolveInput{
			opts:       WrapOptions{Uid: &uid, Gid: &gid},
			shellPath:  "/bin/bash",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.Empty(t, spec.passwdData)
		assert.Empty(t, spec.groupData)
		assert.True(t, spec.setIdentityEnv)
		assert.Equal(t, "ubuntu", spec.username)
		assert.Equal(t, "/home/ubuntu", spec.homeDir)
	})

	t.Run("unmapped_uid_with_hosted_tmp_and_no_trailing_newline", func(t *testing.T) {
		p, g := writeAccountFixtures(t, "root:x:0:0:root:/root:/bin/sh", "root:x:0:")
		tmpDir := newHostedTmpDir(t)
		uid, gid := uint32(100000), uint32(100001)
		spec, err := resolveAccount(accountResolveInput{
			opts:       WrapOptions{TmpDir: tmpDir, Uid: &uid, Gid: &gid, UidMode: UidModeUserns},
			shellPath:  "/bin/bash",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.False(t, spec.createRunHome)
		assert.Equal(t, "/tmp/home", spec.homeDir)
		assert.Equal(t, []string{
			"root:x:0:0:root:/root:/bin/sh",
			"session_100000:x:100000:100001:isolated session user:/tmp/home:/bin/bash",
		}, strings.Split(strings.TrimSuffix(string(spec.passwdData), "\n"), "\n"))
		assert.Equal(t, []string{
			"root:x:0:",
			"session_100001:x:100001:session_100000",
		}, strings.Split(strings.TrimSuffix(string(spec.groupData), "\n"), "\n"))
		info, err := os.Stat(filepath.Join(tmpDir, HostedTmpHomeSubdir))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	})

	t.Run("unmapped_uid_without_hosted_tmp_uses_run_home_and_handles_name_collision", func(t *testing.T) {
		p, g := writeAccountFixtures(
			t,
			"root:x:0:0:root:/root:/bin/sh\nsession_100000:x:2000:2000::/home/x:/bin/sh\n",
			"root:x:0:\nsession_100000:x:2000:\n",
		)
		uid, gid := uint32(100000), uint32(100000)
		spec, err := resolveAccount(accountResolveInput{
			opts:       WrapOptions{Uid: &uid, Gid: &gid, UidMode: UidModeUserns},
			shellPath:  "/bin/sh",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.True(t, spec.createRunHome)
		assert.Equal(t, DefaultRuntimeHomeMount, spec.homeDir)
		assert.Equal(t, "execd_u_100000", spec.username)
		assert.Contains(t, string(spec.passwdData), "execd_u_100000:x:100000:100000:isolated session user:/run/session-home:/bin/sh\n")
		assert.Contains(t, string(spec.groupData), "execd_g_100000:x:100000:execd_u_100000\n")
	})

	t.Run("explicit_caller_bind_skips_synthesis_and_adopts_bound_entry", func(t *testing.T) {
		p, g := writeAccountFixtures(t, "root:x:0:0:root:/root:/bin/sh\n", "root:x:0:\n")
		boundDir := t.TempDir()
		boundPasswd := filepath.Join(boundDir, "passwd")
		require.NoError(t, os.WriteFile(
			boundPasswd,
			[]byte("root:x:0:0:root:/root:/bin/sh\ncustom_u:x:100000:100001::/workspace/home:/bin/bash\n"),
			0o644,
		))
		uid, gid := uint32(100000), uint32(100001)

		// Direct file bind to /etc/passwd: no --ro-bind-data for passwd, and
		// identity env + /etc/group member match the bound passwd entry.
		spec, err := resolveAccount(accountResolveInput{
			opts: WrapOptions{
				TmpDir:  newHostedTmpDir(t),
				Uid:     &uid,
				Gid:     &gid,
				UidMode: UidModeUserns,
				Binds:   []BindMount{{Source: boundPasswd, Dest: DefaultPasswdPath, ReadOnly: true}},
			},
			shellPath:  "/bin/sh",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.Empty(t, spec.passwdData, "must not stack --ro-bind-data beneath a caller /etc/passwd bind")
		assert.True(t, spec.setIdentityEnv)
		assert.Equal(t, "custom_u", spec.username)
		assert.Equal(t, "/workspace/home", spec.homeDir)
		assert.Contains(t, string(spec.groupData), "session_100001:x:100001:custom_u\n")

		// Ancestor bind to /etc: both passwd and group --ro-bind-data are
		// skipped because /etc shadows them, and <source>/passwd is read.
		specEtc, err := resolveAccount(accountResolveInput{
			opts: WrapOptions{
				Uid:     &uid,
				Gid:     &gid,
				UidMode: UidModeUserns,
				Binds:   []BindMount{{Source: boundDir, Dest: "/etc", ReadOnly: true}},
			},
			shellPath:  "/bin/sh",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.Empty(t, specEtc.passwdData)
		assert.Empty(t, specEtc.groupData)
		assert.Equal(t, "custom_u", specEtc.username)
		assert.Equal(t, "/workspace/home", specEtc.homeDir)

		// Bound passwd lacking the target UID keeps HOME writable and strips
		// inherited daemon USER/LOGNAME instead of inventing an unmapped name.
		unmappedUID := uint32(199999)
		specUnmapped, err := resolveAccount(accountResolveInput{
			opts: WrapOptions{
				Uid:     &unmappedUID,
				Gid:     &gid,
				UidMode: UidModeUserns,
				Binds:   []BindMount{{Source: boundPasswd, Dest: DefaultPasswdPath, ReadOnly: true}},
			},
			shellPath:  "/bin/sh",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.Empty(t, specUnmapped.passwdData)
		assert.Empty(t, specUnmapped.username)
		assert.True(t, specUnmapped.unsetUserEnv)
		assert.Equal(t, DefaultRuntimeHomeMount, specUnmapped.homeDir)
	})

	t.Run("caller_bind_covering_tmp_falls_back_to_runtime_home", func(t *testing.T) {
		p, g := writeAccountFixtures(t, "root:x:0:0:root:/root:/bin/sh\n", "root:x:0:\n")
		hostedTmp := newHostedTmpDir(t)
		uid, gid := uint32(100000), uint32(100000)

		for _, dest := range []string{"/tmp", "/tmp/home"} {
			spec, err := resolveAccount(accountResolveInput{
				opts: WrapOptions{
					TmpDir:  hostedTmp,
					Uid:     &uid,
					Gid:     &gid,
					UidMode: UidModeUserns,
					Binds:   []BindMount{{Source: "/workspace/tmp", Dest: dest}},
				},
				shellPath:  "/bin/sh",
				passwdPath: p,
				groupPath:  g,
			})
			require.NoError(t, err)
			assert.True(t, spec.createRunHome, "bind on %s shadows hosted /tmp/home", dest)
			assert.Equal(t, DefaultRuntimeHomeMount, spec.homeDir)
			assert.Contains(t, string(spec.passwdData), ":"+DefaultRuntimeHomeMount+":/bin/sh\n")
		}
		specExtra, err := resolveAccount(accountResolveInput{
			opts: WrapOptions{
				TmpDir:        hostedTmp,
				Uid:           &uid,
				Gid:           &gid,
				UidMode:       UidModeUserns,
				ExtraWritable: []string{"/tmp"},
			},
			shellPath:  "/bin/sh",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.True(t, specExtra.createRunHome)
		assert.Equal(t, DefaultRuntimeHomeMount, specExtra.homeDir)

		specOverlayHome, err := resolveAccount(accountResolveInput{
			opts: WrapOptions{
				TmpDir:  hostedTmp,
				Uid:     &uid,
				Gid:     &gid,
				UidMode: UidModeUserns,
				Overlays: []OverlaySpec{
					{Path: "/workspace", Mode: WorkspaceRW},
					{Path: "/tmp/home", Mode: WorkspaceRO},
				},
			},
			shellPath:  "/bin/sh",
			passwdPath: p,
			groupPath:  g,
		})
		require.NoError(t, err)
		assert.True(t, specOverlayHome.createRunHome, "overlay on /tmp/home shadows hosted /tmp/home")
		assert.Equal(t, DefaultRuntimeHomeMount, specOverlayHome.homeDir)
		assert.Contains(t, string(specOverlayHome.passwdData), ":"+DefaultRuntimeHomeMount+":/bin/sh\n")

		// Operator upper_root = /tmp/home (derived from TmpDir or an overlay
		// UpperDir) makes bwrap mount --tmpfs /tmp/home after --bind TmpDir /tmp.
		for _, opts := range []WrapOptions{
			{
				TmpDir:  "/tmp/home/session-1/tmp",
				Uid:     &uid,
				Gid:     &gid,
				UidMode: UidModeUserns,
			},
			{
				TmpDir:  hostedTmp,
				Uid:     &uid,
				Gid:     &gid,
				UidMode: UidModeUserns,
				Overlays: []OverlaySpec{
					{Path: "/workspace", Mode: WorkspaceOverlay, UpperDir: "/tmp/home/session-1/upper"},
				},
			},
		} {
			specHideRoot, err := resolveAccount(accountResolveInput{
				opts:       opts,
				shellPath:  "/bin/sh",
				passwdPath: p,
				groupPath:  g,
			})
			require.NoError(t, err)
			assert.True(t, specHideRoot.createRunHome, "hidden upper root at /tmp/home shadows hosted /tmp/home")
			assert.Equal(t, DefaultRuntimeHomeMount, specHideRoot.homeDir)
		}

		_, statErr := os.Stat(filepath.Join(hostedTmp, HostedTmpHomeSubdir))
		assert.True(t, os.IsNotExist(statErr), "must not create dead /tmp/home inside shadowed TmpDir")
	})

	t.Run("missing_or_symlink_passwd_degrades_gracefully", func(t *testing.T) {
		dir := t.TempDir()
		realFile := filepath.Join(dir, "real")
		linkFile := filepath.Join(dir, "link")
		require.NoError(t, os.WriteFile(realFile, []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644))
		require.NoError(t, os.Symlink(realFile, linkFile))
		uid := uint32(100000)

		for _, pp := range []string{filepath.Join(dir, "missing"), linkFile} {
			spec, err := resolveAccount(accountResolveInput{
				opts:       WrapOptions{Uid: &uid, UidMode: UidModeUserns},
				passwdPath: pp,
				groupPath:  filepath.Join(dir, "missing-group"),
			})
			require.NoError(t, err)
			assert.Empty(t, spec.passwdData)
			assert.True(t, spec.setIdentityEnv)
		}
	})
}

type endlessZeroReader struct {
	remaining int64
	readBytes int64
}

func (r *endlessZeroReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.remaining {
		n = r.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = 'a'
	}
	r.remaining -= n
	r.readBytes += n
	return int(n), nil
}

func TestReadBounded_EnforcesCapOnConcurrentGrowth(t *testing.T) {
	// Simulates a file that passed f.Stat() <= maxAccountFileBytes and then
	// expanded to 64 MiB while being read.
	stream := &endlessZeroReader{remaining: 64 << 20}
	data, err := readBounded(stream, maxAccountFileBytes)
	require.Error(t, err)
	assert.Nil(t, data)
	assert.Equal(t, int64(maxAccountFileBytes+1), stream.readBytes,
		"readBounded must stop at maxBytes+1 instead of draining to EOF")

	oversized := filepath.Join(t.TempDir(), "oversized-passwd")
	require.NoError(t, os.WriteFile(oversized, []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644))
	require.NoError(t, os.Truncate(oversized, maxAccountFileBytes+1))
	got, ok, reason := readRegularFile(oversized)
	assert.False(t, ok)
	assert.Nil(t, got)
	assert.Contains(t, reason, "exceeds")
}
