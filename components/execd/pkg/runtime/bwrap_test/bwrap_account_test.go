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

//go:build linux && bwrap

package bwrap_test

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
)

func init() {
	// Runs before TestMain's euid==0 guard when re-execed as a reduced-UID
	// probe inside an isolated session to verify Go's os/user.Current().
	if os.Getenv("EXECD_ACCOUNT_PROBE_HELPER") != "1" {
		return
	}
	u, err := user.Current()
	if err != nil {
		fmt.Printf("GO_USER_ERR=%v\n", err)
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Printf("GO_HOME_ERR=%v\n", err)
		os.Exit(3)
	}
	fmt.Printf("GO_USER=%s:%s:%s:%s:%s\n", u.Uid, u.Gid, u.Username, u.HomeDir, home)
	os.Exit(0)
}

func pickUnmappedIDs(t *testing.T) (uint32, uint32) {
	t.Helper()
	var uid uint32 = 142424
	for {
		if _, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err != nil {
			break
		}
		uid++
	}
	var gid uint32 = uid + 1
	for {
		if _, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10)); err != nil {
			break
		}
		gid++
	}
	return uid, gid
}

func newTraversableWorkspace(t *testing.T, uid, gid uint32, chown bool) string {
	t.Helper()
	return newTraversableWorkspaceIn(t, "/tmp", uid, gid, chown)
}

func newTraversableWorkspaceIn(t *testing.T, baseDir string, uid, gid uint32, chown bool) string {
	t.Helper()
	wsDir, err := os.MkdirTemp(baseDir, "bwrap-acct-ws-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(wsDir) })
	require.NoError(t, os.Chmod(wsDir, 0o755))
	if chown {
		require.NoError(t, os.Chown(wsDir, int(uid), int(gid)))
	}
	return wsDir
}

func TestUnmappedUID_SynthesizesPasswdGroupAndHome(t *testing.T) {
	r, _ := newStrictRunner(t)
	caps := r.Capabilities()
	uid, gid := pickUnmappedIDs(t)
	wantUser := fmt.Sprintf("session_%d", uid)
	wantGroup := fmt.Sprintf("session_%d", gid)
	selfExe, err := os.Executable()
	require.NoError(t, err)
	selfBytes, err := os.ReadFile(selfExe)
	require.NoError(t, err)

	for _, mode := range []struct {
		name      string
		available bool
		chownWS   bool
	}{
		{"setpriv", caps.SetprivSwitchAvailable && os.Geteuid() == 0, true},
		{"userns", caps.UsernsAvailable, false},
	} {
		if !mode.available {
			continue
		}
		for _, profile := range []string{"strict", "balanced"} {
			t.Run(mode.name+"_"+profile, func(t *testing.T) {
				wsDir := newTraversableWorkspace(t, uid, gid, mode.chownWS)
				probeBin := filepath.Join(wsDir, "account-probe")
				require.NoError(t, os.WriteFile(probeBin, selfBytes, 0o755))

				wantHome := "/tmp/home"
				if profile == "balanced" {
					wantHome = isolation.DefaultRuntimeHomeMount
				}

				id, err := r.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
					Profile:            profile,
					WorkspacePath:      wsDir,
					WorkspaceMode:      "rw",
					Uid:                &uid,
					Gid:                &gid,
					UidMode:            mode.name,
					EnvPassthroughMode: "allow",
					EnvPassthroughKeys: []string{"PATH"},
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = r.DeleteIsolatedSession(id) })

				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()

				script := strings.Join([]string{
					"echo ID=$(id -u):$(id -g):$(id -un):$(id -gn)",
					"echo ENV=$USER:$LOGNAME:$HOME",
					"echo MODES=$(stat -c '%a:%a' /etc/passwd /etc/group | tr '\\n' ' ')",
					"if (echo x >> /etc/passwd) 2>/dev/null; then echo RO=no; else echo RO=yes; fi",
					"echo -n home-ok > \"$HOME/.toolrc\" && echo HOME_WRITE=$(cat \"$HOME/.toolrc\")",
					"EXECD_ACCOUNT_PROBE_HELPER=1 " + probeBin,
				}, " && ")

				var lines []string
				require.NoError(t, r.RunInIsolatedSession(ctx, id, script, nil, func(line string) {
					lines = append(lines, line)
				}))
				out := strings.Join(lines, "\n")

				assert.Contains(t, out, fmt.Sprintf("ID=%d:%d:%s:%s", uid, gid, wantUser, wantGroup))
				assert.Contains(t, out, fmt.Sprintf("ENV=%s:%s:%s", wantUser, wantUser, wantHome))
				assert.Contains(t, out, "444:444")
				assert.Contains(t, out, "RO=yes")
				assert.Contains(t, out, "HOME_WRITE=home-ok")
				assert.Contains(t, out, fmt.Sprintf("GO_USER=%d:%d:%s:%s:%s", uid, gid, wantUser, wantHome, wantHome))

				hostPasswd, err := os.ReadFile("/etc/passwd")
				require.NoError(t, err)
				assert.NotContains(t, string(hostPasswd), wantUser)

				if profile == "strict" {
					mv, err := r.GetMergedView(id)
					require.NoError(t, err)
					got, err := mv.ReadFile("/tmp/home/.toolrc")
					require.NoError(t, err)
					assert.Equal(t, "home-ok", string(got))
				}
			})
		}
	}
}

func TestUnmappedUID_ExplicitPasswdBindOverridesSynthesis(t *testing.T) {
	r, _ := newStrictRunner(t)
	caps := r.Capabilities()
	uid, gid := pickUnmappedIDs(t)

	uidMode := "setpriv"
	if !caps.SetprivSwitchAvailable || os.Geteuid() != 0 {
		require.True(t, caps.UsernsAvailable)
		uidMode = "userns"
	}

	wsDir := newTraversableWorkspace(t, uid, gid, uidMode == "setpriv")
	hostPasswd, err := os.ReadFile("/etc/passwd")
	require.NoError(t, err)
	customPasswd := filepath.Join(wsDir, "custom-passwd")
	entry := fmt.Sprintf("%s\ncustom_override_user:x:%d:%d:custom:/tmp:/bin/sh\n", strings.TrimRight(string(hostPasswd), "\n"), uid, gid)
	require.NoError(t, os.WriteFile(customPasswd, []byte(entry), 0o644))

	id, err := r.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		Profile:       "strict",
		WorkspacePath: wsDir,
		WorkspaceMode: "rw",
		Uid:           &uid,
		Gid:           &gid,
		UidMode:       uidMode,
		Binds:         []isolation.BindMount{{Source: customPasswd, Dest: "/etc/passwd", ReadOnly: true}},
	})
	require.NoError(t, err)
	defer r.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var lines []string
	require.NoError(t, r.RunInIsolatedSession(ctx, id, "echo $(id -un):$USER:$LOGNAME:$HOME && grep '^session_' /etc/group", nil, func(line string) {
		lines = append(lines, line)
	}))
	out := strings.Join(lines, "\n")
	assert.Contains(t, out, "custom_override_user:custom_override_user:custom_override_user:/tmp")
	assert.Contains(t, out, fmt.Sprintf("session_%d:x:%d:custom_override_user", gid, gid))
}

func TestUnmappedUID_StrictTmpBindFallsBackToRuntimeHome(t *testing.T) {
	r, _ := newStrictRunner(t)
	caps := r.Capabilities()
	uid, gid := pickUnmappedIDs(t)

	uidMode := "setpriv"
	if !caps.SetprivSwitchAvailable || os.Geteuid() != 0 {
		require.True(t, caps.UsernsAvailable)
		uidMode = "userns"
	}

	for _, tc := range []struct {
		name   string
		wsBase string
		dest   string
	}{
		// Workspace must live outside /tmp when binding Dest="/tmp", because
		// runtime validation rejects binds that are strict ancestors of an overlay.
		{name: "bind_tmp", wsBase: "/var/tmp", dest: "/tmp"},
		{name: "bind_tmp_home", wsBase: "/tmp", dest: "/tmp/home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wsDir := newTraversableWorkspaceIn(t, tc.wsBase, uid, gid, uidMode == "setpriv")
			boundTmp := newTraversableWorkspace(t, uid, gid, false)

			id, err := r.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
				Profile:       "strict",
				WorkspacePath: wsDir,
				WorkspaceMode: "rw",
				Uid:           &uid,
				Gid:           &gid,
				UidMode:       uidMode,
				Binds:         []isolation.BindMount{{Source: boundTmp, Dest: tc.dest, ReadOnly: true}},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.DeleteIsolatedSession(id) })

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			var lines []string
			require.NoError(t, r.RunInIsolatedSession(ctx, id, "echo HOME=$HOME && echo -n ok > \"$HOME/.rc\" && cat \"$HOME/.rc\"", nil, func(line string) {
				lines = append(lines, line)
			}))
			assert.Equal(t, []string{"HOME=" + isolation.DefaultRuntimeHomeMount, "ok"}, lines)
		})
	}

	t.Run("overlay_ro_tmp_home", func(t *testing.T) {
		if _, preErr := os.Stat("/tmp/home"); os.IsNotExist(preErr) {
			t.Cleanup(func() { _ = os.RemoveAll("/tmp/home") })
		}
		wsDir := newTraversableWorkspace(t, uid, gid, uidMode == "setpriv")
		id, err := r.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
			Profile: "strict",
			Overlays: []runtime.IsolatedOverlayOptions{
				{Path: wsDir, Mode: "rw"},
				{Path: "/tmp/home", Mode: "ro"},
			},
			Uid:     &uid,
			Gid:     &gid,
			UidMode: uidMode,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.DeleteIsolatedSession(id) })

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var lines []string
		require.NoError(t, r.RunInIsolatedSession(ctx, id, "echo HOME=$HOME && echo -n ok > \"$HOME/.rc\" && cat \"$HOME/.rc\"", nil, func(line string) {
			lines = append(lines, line)
		}))
		assert.Equal(t, []string{"HOME=" + isolation.DefaultRuntimeHomeMount, "ok"}, lines)
	})
}

func TestUnmappedUID_FilesViewMirrorsSynthesizedAccountOverrides(t *testing.T) {
	r, _ := newStrictRunner(t)
	caps := r.Capabilities()
	uid, gid := pickUnmappedIDs(t)
	wantUser := fmt.Sprintf("session_%d", uid)
	wantGroup := fmt.Sprintf("session_%d", gid)

	uidMode := "setpriv"
	if !caps.SetprivSwitchAvailable || os.Geteuid() != 0 {
		require.True(t, caps.UsernsAvailable)
		uidMode = "userns"
	}

	wsDir := newTraversableWorkspace(t, uid, gid, uidMode == "setpriv")
	id, err := r.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		Profile: "strict",
		Overlays: []runtime.IsolatedOverlayOptions{
			{Path: wsDir, Mode: "rw"},
			{Path: "/etc", Mode: "overlay"},
		},
		Uid:     &uid,
		Gid:     &gid,
		UidMode: uidMode,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.DeleteIsolatedSession(id) })

	mv, err := r.GetMergedView(id)
	require.NoError(t, err)

	passwdBytes, err := mv.ReadFile("/etc/passwd")
	require.NoError(t, err)
	assert.Contains(t, string(passwdBytes), fmt.Sprintf("%s:x:%d:%d:", wantUser, uid, gid))

	groupBytes, err := mv.ReadFile("/etc/group")
	require.NoError(t, err)
	assert.Contains(t, string(groupBytes), fmt.Sprintf("%s:x:%d:%s", wantGroup, gid, wantUser))

	err = mv.WriteFile("/etc/passwd", []byte("tamper"), 0o644)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only")
}
