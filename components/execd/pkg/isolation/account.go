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
	"io"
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

	// maxAccountFileBytes bounds host or caller-bound passwd/group reads so an
	// oversized regular file bound onto /etc/passwd cannot exhaust daemon memory.
	maxAccountFileBytes = 4 << 20
)

type accountSpec struct {
	passwdData     []byte
	groupData      []byte
	createRunHome  bool
	setIdentityEnv bool
	unsetUserEnv   bool
	username       string
	homeDir        string
}

type accountResolveInput struct {
	processUID      uint32
	processGID      uint32
	opts            WrapOptions
	shellPath       string
	passwdPath      string
	groupPath       string
	skipHomePrepare bool
}

// PreparedAccount holds a frozen snapshot of the session-scoped /etc/passwd
// and /etc/group overrides and identity settings so the namespace launcher and
// the session files view serve identical content.
type PreparedAccount struct {
	resolved bool
	spec     accountSpec
}

// Resolved reports whether this account snapshot has been populated.
func (p *PreparedAccount) Resolved() bool {
	return p != nil && p.resolved
}

func (p *PreparedAccount) setSpec(spec accountSpec) {
	if p != nil {
		p.spec = spec
		p.resolved = true
	}
}

// PasswdData returns a copy of the synthesized /etc/passwd file when bwrap
// mounts a read-only override at DefaultPasswdPath, or nil otherwise.
func (p *PreparedAccount) PasswdData() []byte {
	if p == nil || len(p.spec.passwdData) == 0 {
		return nil
	}
	return append([]byte(nil), p.spec.passwdData...)
}

// GroupData returns a copy of the synthesized /etc/group file when bwrap
// mounts a read-only override at DefaultGroupPath, or nil otherwise.
func (p *PreparedAccount) GroupData() []byte {
	if p == nil || len(p.spec.groupData) == 0 {
		return nil
	}
	return append([]byte(nil), p.spec.groupData...)
}

// PreviewAccount resolves session account synthesis without mutating the host
// filesystem. It backs synthetic unit-test sessions that inspect the files
// view without launching bwrap.
func PreviewAccount(opts WrapOptions, shellPath string) *PreparedAccount {
	if opts.Account.Resolved() {
		return opts.Account
	}
	uid, gid := currentAccountProcessIDs()
	spec, err := resolveAccount(accountResolveInput{
		processUID:      uid,
		processGID:      gid,
		opts:            opts,
		shellPath:       shellPath,
		skipHomePrepare: true,
	})
	if err != nil {
		return nil
	}
	return &PreparedAccount{resolved: true, spec: spec}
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
		in.opts, passwdPath, shellPath, uid, gid, uidSwitched, chownHome, in.skipHomePrepare, &spec,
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
	uidSwitched, chownHome, skipHomePrepare bool,
	spec *accountSpec,
) (username string, userMapped, passwdOK bool, err error) {
	effectivePasswdPath, passwdBound := resolveAccountSourcePath(opts.Binds, passwdPath, DefaultPasswdPath)
	rawPasswd, ok, reason := readRegularFile(effectivePasswdPath)
	var byUID map[uint32]passwdEntry
	var usedNames map[string]struct{}
	if !ok {
		if uidSwitched && !passwdBound {
			log.Warn("isolation: skip /etc/passwd synthesis for uid %d: %s", uid, reason)
		}
	} else {
		passwdOK = true
		byUID, usedNames = parsePasswd(rawPasswd)
		if entry, exists := byUID[uid]; exists {
			if (uidSwitched || passwdBound) && validUsername(entry.username) && filepath.IsAbs(entry.homeDir) &&
				!strings.ContainsAny(entry.homeDir, ":\r\n\x00") {
				spec.setIdentityEnv = true
				spec.username = entry.username
				spec.homeDir = entry.homeDir
			} else if uidSwitched {
				spec.setIdentityEnv = true
				spec.unsetUserEnv = true
			}
			return entry.username, true, true, nil
		}
	}

	if !passwdOK && !uidSwitched {
		return "", false, false, nil
	}

	hostedHome := "/tmp/" + HostedTmpHomeSubdir
	homeDir := DefaultRuntimeHomeMount
	if canUseHostedTmpHome(opts, hostedHome) {
		if !skipHomePrepare {
			if err := prepareHostedHomeDir(filepath.Join(opts.TmpDir, HostedTmpHomeSubdir), uid, gid, chownHome); err != nil {
				return "", false, passwdOK, err
			}
		}
		homeDir = hostedHome
	} else {
		spec.createRunHome = true
	}

	if passwdBound {
		// Caller explicitly bound /etc/passwd (or /etc) without mapping this
		// UID: still provide a writable HOME, and strip inherited daemon
		// USER/LOGNAME on UID switch without claiming an unmapped username.
		spec.setIdentityEnv = true
		spec.unsetUserEnv = uidSwitched
		spec.homeDir = homeDir
		return "", false, passwdOK, nil
	}

	username = chooseSyntheticName("session", "execd_u", uid, usedNames)
	if passwdOK {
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
	if bindsCoverPath(binds, DefaultGroupPath) {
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

// canUseHostedTmpHome reports whether <opts.TmpDir>/home remains visible at
// /tmp/home after overlays, upper-root hide tmpfs mounts, extra_writable, and
// caller binds are applied in bwrap.
func canUseHostedTmpHome(opts WrapOptions, hostedHome string) bool {
	return opts.TmpDir != "" &&
		!OverlaysCoverPath(opts.Overlays, hostedHome) &&
		!pathsCoverPath(upperHideRoots(opts.Overlays, opts.TmpDir), hostedHome) &&
		!pathsCoverPath(opts.ExtraWritable, hostedHome) &&
		!bindsCoverPath(opts.Binds, hostedHome)
}

// upperHideRoots returns the roots to hide in-namespace: one per overlay
// upper root plus the /tmp backing dir's derived root, deduped. Dir(Dir(
// upper|tmpDir)) yields the operator-configured upper root for both.
func upperHideRoots(overlays []OverlaySpec, tmpDir string) []string {
	roots := distinctUpperRoots(overlays)
	if tmpDir == "" {
		return roots
	}
	root := filepath.Dir(filepath.Dir(tmpDir))
	for _, r := range roots {
		if r == root {
			return roots
		}
	}
	return append(roots, root)
}

// distinctUpperRoots returns one hidden root per distinct upper root
// containing a persistent overlay upper: filepath.Dir(filepath.Dir(upper)),
// i.e. the operator-configured upper_root itself.
func distinctUpperRoots(overlays []OverlaySpec) []string {
	seen := make(map[string]struct{})
	var roots []string
	for _, ov := range overlays {
		if ov.Mode != WorkspaceOverlay || ov.UpperDir == "" {
			continue
		}
		root := filepath.Dir(filepath.Dir(ov.UpperDir))
		if _, ok := seen[root]; ok {
			continue
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	return roots
}

// pathsCoverPath reports whether any path equals target or is an ancestor of
// target.
func pathsCoverPath(paths []string, target string) bool {
	cleanedTarget := filepath.Clean(target)
	for _, p := range paths {
		if p == "" {
			continue
		}
		cleaned := filepath.Clean(p)
		if cleaned == cleanedTarget || cleaned == "/" ||
			strings.HasPrefix(cleanedTarget, cleaned+"/") {
			return true
		}
	}
	return false
}

// bindsCoverPath reports whether any bind mounts at target or an ancestor of
// target, shadowing earlier mounts in that subtree inside bwrap.
func bindsCoverPath(binds []BindMount, target string) bool {
	cleanedTarget := filepath.Clean(target)
	for _, b := range binds {
		dest := b.Dest
		if dest == "" {
			dest = b.Source
		}
		cleanedDest := filepath.Clean(dest)
		if cleanedDest == cleanedTarget || cleanedDest == "/" ||
			strings.HasPrefix(cleanedTarget, cleanedDest+"/") {
			return true
		}
	}
	return false
}

// resolveAccountSourcePath returns the host file that will back namespacePath
// after caller binds are applied, and whether a caller bind covers it. When
// multiple binds match, the last one wins to mirror bwrap's mount order.
func resolveAccountSourcePath(binds []BindMount, defaultHostPath, namespacePath string) (string, bool) {
	cleanedTarget := filepath.Clean(namespacePath)
	resolved := defaultHostPath
	bound := false
	for _, b := range binds {
		dest := b.Dest
		if dest == "" {
			dest = b.Source
		}
		cleanedDest := filepath.Clean(dest)
		switch {
		case cleanedDest == cleanedTarget:
			resolved = b.Source
			bound = true
		case cleanedDest == "/":
			resolved = filepath.Join(b.Source, strings.TrimPrefix(cleanedTarget, "/"))
			bound = true
		case strings.HasPrefix(cleanedTarget, cleanedDest+"/"):
			rel := strings.TrimPrefix(cleanedTarget, cleanedDest+"/")
			resolved = filepath.Join(b.Source, rel)
			bound = true
		}
	}
	return resolved, bound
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
	f, err := openAccountFile(cleaned)
	if err != nil {
		return nil, false, err.Error()
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, false, err.Error()
	}
	if !info.Mode().IsRegular() {
		return nil, false, cleaned + " is not a regular file"
	}
	if info.Size() > maxAccountFileBytes {
		return nil, false, fmt.Sprintf("%s exceeds %d bytes", cleaned, maxAccountFileBytes)
	}
	data, err := readBounded(f, maxAccountFileBytes)
	if err != nil {
		return nil, false, fmt.Sprintf("%s: %v", cleaned, err)
	}
	return data, true, ""
}

func readBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("exceeds %d bytes", maxBytes)
	}
	return data, nil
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
