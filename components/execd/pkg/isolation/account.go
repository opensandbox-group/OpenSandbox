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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

const (
	DefaultPasswdPath       = "/etc/passwd"
	DefaultGroupPath        = "/etc/group"
	HostedTmpHomeSubdir     = "home"
	DefaultRuntimeHomeMount = "/run/session-home"
)

type accountSpec struct {
	passwdData     []byte
	groupData      []byte
	createRunHome  bool
	setIdentityEnv bool
	username       string
	homeDir        string
}

type accountResolveInput struct {
	processUID uint32
	processGID uint32
	opts       WrapOptions
	shellPath  string
	passwdPath string
	groupPath  string
}

type passwdEntry struct {
	username string
	homeDir  string
}

// resolveAccount inspects the host account files and synthesizes session-scoped
// /etc/passwd and /etc/group payloads plus home-directory defaults whenever the
// session's effective UID/GID has no entry in the host database.
func resolveAccount(in accountResolveInput) (accountSpec, error) {
	passwdPath := in.passwdPath
	if passwdPath == "" {
		passwdPath = DefaultPasswdPath
	}
	groupPath := in.groupPath
	if groupPath == "" {
		groupPath = DefaultGroupPath
	}
	shellPath := in.shellPath
	if !filepath.IsAbs(shellPath) || strings.ContainsAny(shellPath, ":\r\n\x00") {
		shellPath = "/bin/sh"
	}

	uid, gid := in.processUID, in.processGID
	if in.opts.Uid != nil {
		uid = *in.opts.Uid
	}
	if in.opts.Gid != nil {
		gid = *in.opts.Gid
	}
	uidSwitched := uid != in.processUID
	gidSwitched := gid != in.processGID
	chownHome := in.opts.UidMode != UidModeUserns && (uidSwitched || gidSwitched)

	var spec accountSpec
	username, userMapped, passwdOK, err := resolveUserEntry(
		in.opts, passwdPath, shellPath, uid, gid, uidSwitched, chownHome, &spec,
	)
	if err != nil {
		return accountSpec{}, err
	}

	resolveGroupEntry(in.opts.Binds, groupPath, gid, gidSwitched, userMapped, passwdOK, username, &spec)
	return spec, nil
}

func resolveUserEntry(
	opts WrapOptions,
	passwdPath, shellPath string,
	uid, gid uint32,
	uidSwitched, chownHome bool,
	spec *accountSpec,
) (username string, userMapped, passwdOK bool, err error) {
	rawPasswd, ok, reason := readRegularFile(passwdPath)
	var byUID map[uint32]passwdEntry
	var usedNames map[string]struct{}
	if !ok {
		if uidSwitched {
			log.Warn("isolation: skip /etc/passwd synthesis for uid %d: %s", uid, reason)
		}
	} else {
		passwdOK = true
		byUID, usedNames = parsePasswd(rawPasswd)
		if entry, exists := byUID[uid]; exists {
			if uidSwitched && validUsername(entry.username) && filepath.IsAbs(entry.homeDir) &&
				!strings.ContainsAny(entry.homeDir, ":\r\n\x00") {
				spec.setIdentityEnv = true
				spec.username = entry.username
				spec.homeDir = entry.homeDir
			}
			return entry.username, true, true, nil
		}
	}

	if !passwdOK && !uidSwitched {
		return "", false, false, nil
	}

	username = chooseSyntheticName("session", "execd_u", uid, usedNames)
	homeDir := DefaultRuntimeHomeMount
	if opts.TmpDir != "" && !OverlaysCoverPath(opts.Overlays, "/tmp") {
		if err := prepareHostedHomeDir(filepath.Join(opts.TmpDir, HostedTmpHomeSubdir), uid, gid, chownHome); err != nil {
			return "", false, passwdOK, err
		}
		homeDir = "/tmp/" + HostedTmpHomeSubdir
	} else {
		spec.createRunHome = true
	}

	if passwdOK && !bindsCoverDest(opts.Binds, DefaultPasswdPath) {
		line := fmt.Sprintf("%s:x:%d:%d:isolated session user:%s:%s", username, uid, gid, homeDir, shellPath)
		spec.passwdData = appendAccountLine(rawPasswd, line)
	}
	spec.setIdentityEnv = true
	spec.username = username
	spec.homeDir = homeDir
	return username, false, passwdOK, nil
}

func resolveGroupEntry(
	binds []BindMount,
	groupPath string,
	gid uint32,
	gidSwitched, userMapped, passwdOK bool,
	username string,
	spec *accountSpec,
) {
	if bindsCoverDest(binds, DefaultGroupPath) {
		return
	}
	rawGroup, ok, reason := readRegularFile(groupPath)
	if !ok {
		if gidSwitched || (!userMapped && passwdOK) {
			log.Warn("isolation: skip /etc/group synthesis for gid %d: %s", gid, reason)
		}
		return
	}
	byGID, usedNames := parseGroup(rawGroup)
	if _, exists := byGID[gid]; exists {
		return
	}
	groupName := chooseSyntheticName("session", "execd_g", gid, usedNames)
	if !validUsername(username) {
		username = ""
	}
	spec.groupData = appendAccountLine(rawGroup, fmt.Sprintf("%s:x:%d:%s", groupName, gid, username))
}

func bindsCoverDest(binds []BindMount, target string) bool {
	for _, b := range binds {
		dest := b.Dest
		if dest == "" {
			dest = b.Source
		}
		if filepath.Clean(dest) == target {
			return true
		}
	}
	return false
}

func prepareHostedHomeDir(dir string, uid, gid uint32, chown bool) error {
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil {
			return fmt.Errorf("isolation: create session home %s: %w", dir, mkErr)
		}
	case err != nil:
		return fmt.Errorf("isolation: stat session home %s: %w", dir, err)
	case info.Mode()&os.ModeSymlink != 0 || !info.IsDir():
		return fmt.Errorf("isolation: session home %s is not a real directory", dir)
	}
	// #nosec G302 -- directory requires owner execute bit
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("isolation: chmod session home %s: %w", dir, err)
	}
	if !chown {
		return nil
	}
	if err := os.Chown(dir, int(uid), int(gid)); err != nil {
		if errors.Is(err, syscall.EPERM) {
			// #nosec G302 -- fallback inside private /tmp when CAP_CHOWN is absent
			return os.Chmod(dir, 0o777|os.ModeSticky)
		}
		return fmt.Errorf("isolation: chown session home %s: %w", dir, err)
	}
	return nil
}

func readRegularFile(path string) ([]byte, bool, string) {
	cleaned := filepath.Clean(path)
	info, err := os.Lstat(cleaned)
	if err != nil {
		return nil, false, err.Error()
	}
	if !info.Mode().IsRegular() {
		return nil, false, cleaned + " is not a regular file"
	}
	// #nosec G304 -- reading trusted host /etc/passwd or /etc/group
	data, err := os.ReadFile(cleaned)
	if err != nil {
		return nil, false, err.Error()
	}
	return data, true, ""
}

func parsePasswd(data []byte) (map[uint32]passwdEntry, map[string]struct{}) {
	byUID := make(map[uint32]passwdEntry)
	usedNames := make(map[string]struct{})
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(raw, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if fields[0] != "" {
			usedNames[fields[0]] = struct{}{}
		}
		if len(fields) < 7 {
			continue
		}
		if uid, err := strconv.ParseUint(fields[2], 10, 32); err == nil {
			if _, dup := byUID[uint32(uid)]; !dup {
				byUID[uint32(uid)] = passwdEntry{username: fields[0], homeDir: fields[5]}
			}
		}
	}
	return byUID, usedNames
}

func parseGroup(data []byte) (map[uint32]struct{}, map[string]struct{}) {
	byGID := make(map[uint32]struct{})
	usedNames := make(map[string]struct{})
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(raw, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if fields[0] != "" {
			usedNames[fields[0]] = struct{}{}
		}
		if len(fields) >= 3 {
			if gid, err := strconv.ParseUint(fields[2], 10, 32); err == nil {
				byGID[uint32(gid)] = struct{}{}
			}
		}
	}
	return byGID, usedNames
}

func chooseSyntheticName(primaryPrefix, fallbackPrefix string, id uint32, used map[string]struct{}) string {
	for i, candidate := 0, fmt.Sprintf("%s_%d", primaryPrefix, id); ; i++ {
		if _, taken := used[candidate]; !taken {
			return candidate
		}
		if i == 0 {
			candidate = fmt.Sprintf("%s_%d", fallbackPrefix, id)
		} else {
			candidate = fmt.Sprintf("%s_%d_%d", fallbackPrefix, id, i)
		}
	}
}

func appendAccountLine(base []byte, line string) []byte {
	needsNL := len(base) > 0 && base[len(base)-1] != '\n'
	out := make([]byte, 0, len(base)+len(line)+2)
	out = append(out, base...)
	if needsNL {
		out = append(out, '\n')
	}
	out = append(out, line...)
	return append(out, '\n')
}

func validUsername(name string) bool {
	return name != "" && !strings.ContainsAny(name, ":=\r\n\x00")
}
