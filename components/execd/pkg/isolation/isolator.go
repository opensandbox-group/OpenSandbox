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

// Package isolation provides per-execution namespace isolation via bubblewrap.
package isolation

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
)

// Profile presets default isolation settings.
type Profile string

const (
	ProfileStrict   Profile = "strict"
	ProfileBalanced Profile = "balanced"
)

func (p Profile) Valid() bool {
	return p == ProfileStrict || p == ProfileBalanced
}

// WorkspaceMode controls how the workspace directory is mounted into the
// isolated namespace.
type WorkspaceMode string

const (
	WorkspaceRW      WorkspaceMode = "rw"
	WorkspaceOverlay WorkspaceMode = "overlay"
	WorkspaceRO      WorkspaceMode = "ro"
)

func (m WorkspaceMode) Valid() bool {
	return m == WorkspaceRW || m == WorkspaceOverlay || m == WorkspaceRO
}

// EnvMode controls how host environment variables are passed through to the
// isolated namespace.
type EnvMode string

const (
	EnvModeDeny  EnvMode = "deny"
	EnvModeAllow EnvMode = "allow"
)

func (m EnvMode) Valid() bool {
	return m == EnvModeDeny || m == EnvModeAllow
}

// UidMode controls how user identity is established inside the namespace.
type UidMode string

const (
	// UidModeSetpriv uses setpriv(1) after bwrap to drop privileges via
	// real setuid/setgid. Requires CAP_SETUID/CAP_SETGID or root.
	// This is the default when UidMode is empty.
	UidModeSetpriv UidMode = "setpriv"

	// UidModeUserns creates a user namespace (--unshare-user) and maps the
	// desired uid/gid inside it via --uid/--gid. Also passes
	// --disable-userns to prevent nested user namespace creation.
	// Does not require elevated privileges.
	UidModeUserns UidMode = "userns"
)

func (m UidMode) Valid() bool {
	return m == UidModeSetpriv || m == UidModeUserns
}

// OverlaySpec describes one mount destination inside the isolated namespace.
// A WrapOptions carries one or more overlays; bubblewrap processes mounts in
// argv order and a later mount shadows earlier ones in its subtree, so a
// nested overlay (e.g. /workspace on top of a / root overlay) takes effect
// at its own path.
type OverlaySpec struct {
	// Path is the mount destination inside the namespace. Required and
	// absolute; duplicates across overlays are rejected.
	Path string
	// Mode controls how the path is mounted: rw (direct bind), ro
	// (read-only bind), or overlay (copy-on-write).
	Mode WorkspaceMode
	// UpperDir is the host upper directory for overlay mode. Empty means an
	// ephemeral tmpfs upper (the API-level persist=false). Ignored for
	// rw/ro modes.
	UpperDir string
	// WorkDir is the host work directory for overlay mode. Empty defaults to
	// UpperDir + "-work". Must be empty when UpperDir is empty.
	WorkDir string
}

// EnvSpec controls environment variable passthrough into the namespace.
type EnvSpec struct {
	Mode EnvMode
	Keys []string // allowlist (mode=allow) or denylist (mode=deny)
}

// BindMount describes an additional host path bind-mounted into the namespace
// with an explicit source-to-destination mapping. Unlike WrapOptions.ExtraWritable
// (which always mounts Source==Dest read-write), a BindMount may map a distinct
// destination and be mounted read-only.
type BindMount struct {
	Source   string // host path (required)
	Dest     string // mount destination; defaults to Source when empty
	ReadOnly bool   // true → --ro-bind; false → --bind
}

// Capabilities describes what the isolator can and cannot do.
type Capabilities struct {
	Available        bool
	Isolator         string
	Version          string
	Message          string
	SetprivAvailable bool
	// SetprivSwitchAvailable is used internally to reject a setpriv
	// request that selects IDs different from execd's own before side effects.
	SetprivSwitchAvailable bool
	UsernsAvailable        bool
	// SetprivNetAvailable / UsernsNetAvailable report whether the uid mode
	// can also create the private network namespace required by share_net=
	// false (bwrap --unshare-net; its loopback setup needs CAP_NET_ADMIN in
	// the setpriv mode). Runtime rejects such requests with a named error
	// before starting bwrap when the mode's flag is false.
	SetprivNetAvailable    bool
	UsernsNetAvailable     bool
	Profiles               []Profile
	AllowedWorkspaces      []string
	AllowedExtraWritable   []string
	ShareNetOverridable    bool
	SeccompProfileSHA256   string
	PersistAvailable       bool
	PersistMaxBytesDefault int64
	PersistMaxBytesLimit   int64
	PersistRetainDefault   int64 // seconds
}

// WrapOptions configures a single isolated execution.
type WrapOptions struct {
	Profile       Profile
	Overlays      []OverlaySpec
	ExtraWritable []string
	Binds         []BindMount
	// TmpDir is the session-private /tmp backing dir (absolute host path),
	// bound to the namespace /tmp in place of the profile's segment. Empty
	// keeps the profile default.
	TmpDir         string
	ShareNet       bool
	EnvPassthrough EnvSpec
	Uid, Gid       *uint32
	UidMode        UidMode // "" or "setpriv" → setpriv; "userns" → user namespace
	// Account carries an optional pre-resolved session account snapshot so
	// the launcher and files view share identical synthesized payloads.
	Account *PreparedAccount
}

// OverlaysCoverPath reports whether any overlay mounts over path, either
// at path itself or at one of its ancestors: bubblewrap applies mounts in
// argv order and a later shallower mount shadows the subtree of any earlier
// segment, so an ancestor overlay already provides path.
func OverlaysCoverPath(overlays []OverlaySpec, path string) bool {
	for _, ov := range overlays {
		p := filepath.Clean(ov.Path)
		if p == path || p == "/" || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// Isolator wraps an *exec.Cmd in a namespace-isolated execution environment.
type Isolator interface {
	Name() string
	Available() bool
	Capabilities() Capabilities
	Wrap(cmd *exec.Cmd, opts WrapOptions) error
}

// WorkloadIdentity is the host-visible identity of a workload that is
// completely constructed but still blocked behind its fail-closed ready gate.
//
// PID is the process that will exec the caller's command after MarkReady.
// SandboxPID is bubblewrap's host-visible child PID (the namespace init when
// PID namespaces are enabled). NetNamespaceID is the inode reported by
// /proc/PID/ns/net. ProcessStartTimeTicks disambiguates PID reuse.
//
// These values identify the workload; they do not pin a namespace or create a
// cgroup. Callers that require those facilities must install them before
// MarkReady and fail closed if they cannot.
type WorkloadIdentity struct {
	PID                   int
	SandboxPID            int
	NetNamespaceID        uint64
	ProcessStartTimeTicks uint64
}

// WorkloadLifecycle controls the startup gate and consumes bubblewrap's
// complete JSON status stream. A workload cannot execute the caller's command
// until MarkReady succeeds. Abort and Close are idempotent.
type WorkloadLifecycle interface {
	// WaitForIdentity waits until both bubblewrap and the native workload gate
	// have been authenticated and returns the host-visible workload identity.
	// Context cancellation aborts startup; it never releases the workload.
	WaitForIdentity(ctx context.Context) (WorkloadIdentity, error)

	// MarkReady releases the native workload gate. It is valid only after a
	// successful WaitForIdentity call.
	MarkReady() error

	// Abort permanently denies startup and closes all gate channels. Closing a
	// gate is deliberately not treated as readiness.
	Abort()

	// DrainDone closes after the JSON status stream reaches a validated EOF or
	// encounters an error. The stream continues to be drained after MarkReady.
	// Once a workload has been released, callers must monitor DrainDone and
	// terminate that workload if DrainError is non-nil: its lifecycle identity
	// and exit accounting can no longer be trusted.
	DrainDone() <-chan struct{}
	DrainError() error
	ExitCode() (int, bool)

	// Close releases lifecycle descriptors and waits for the status-drain
	// goroutine. It does not release or terminate the workload, so callers must
	// stop a running command before Close.
	Close() error
}

// LifecycleIsolator is required for secure isolated sessions. The legacy Wrap
// method remains for ordinary callers, while WrapWithLifecycle adds the
// fail-closed startup protocol. After WrapWithLifecycle returns successfully,
// the caller owns every file in cmd.ExtraFiles and must close those parent
// copies immediately after cmd.Start returns, whether Start succeeds or fails.
type LifecycleIsolator interface {
	Isolator
	WrapWithLifecycle(cmd *exec.Cmd, opts WrapOptions) (WorkloadLifecycle, error)
}
