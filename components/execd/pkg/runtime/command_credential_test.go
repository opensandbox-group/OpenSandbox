//go:build !windows
// +build !windows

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

package runtime

import (
	"errors"
	"os"
	"os/user"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCredential_NilIdentityReturnsNil(t *testing.T) {
	cred, err := buildCredential(nil, nil)
	require.NoError(t, err)
	assert.Nil(t, cred)
}

// Explicit ids matching the identity execd already runs as must stay on the
// plain exec path: a non-nil Credential makes the child call setgroups even
// when every id matches, and setgroups requires CAP_SETGID regardless of the
// requested values (#1802).
func TestBuildCredential_SameIdentityReturnsNil(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())

	cred, err := buildCredential(&uid, &gid)
	require.NoError(t, err)
	assert.Nil(t, cred, "explicit current uid+gid must not produce a credential")

	cred, err = buildCredential(nil, &gid)
	require.NoError(t, err)
	assert.Nil(t, cred, "explicit current gid must not produce a credential")
}

func TestBuildCredential_CurrentUID(t *testing.T) {
	uid := uint32(os.Getuid())
	cred, err := buildCredential(&uid, nil)
	require.NoError(t, err)

	// Distinguish inherited group differences from a missing account database.
	account, lookupErr := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if lookupErr == nil {
		_, lookupErr = account.GroupIds()
	}
	if lookupErr == nil && sameProcessGroups(uid) {
		assert.Nil(t, cred, "uid-only current identity with matching groups must not produce a credential")
		return
	}
	require.NotNil(t, cred)
	require.Equal(t, uid, cred.Uid)
	if lookupErr != nil {
		t.Skipf("cannot check current account groups: %v", lookupErr)
	}
}

func TestSameProcessGroups(t *testing.T) {
	gid := uint32(os.Getgid())
	primary := strconv.FormatUint(uint64(gid), 10)
	for _, tc := range []struct {
		name       string
		primary    string
		account    []string
		process    []int
		lookupErr  error
		accountErr error
		processErr error
		want       bool
	}{
		{name: "unknown uid", primary: primary, lookupErr: user.UnknownUserIdError(1000)},
		{name: "lookup failed", primary: primary, lookupErr: os.ErrPermission},
		{name: "different primary group", primary: strconv.FormatUint(uint64(gid^1), 10)},
		{name: "account groups unavailable", primary: primary, accountErr: os.ErrPermission},
		{name: "process groups unavailable", primary: primary, processErr: syscall.EIO},
		{name: "no supplementary groups", primary: primary, want: true},
		{name: "same groups in different order", primary: primary, account: []string{"10", "20"}, process: []int{20, 10}, want: true},
		{name: "extra process group", primary: primary, account: []string{"10"}, process: []int{10, 20}},
		{name: "missing process group", primary: primary, account: []string{"10", "20"}, process: []int{10}},
		{name: "same count different groups", primary: primary, account: []string{"10", "20"}, process: []int{10, 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sameProcessGroupsWith(1000,
				func(id string) (*user.User, error) {
					require.Equal(t, "1000", id)
					if tc.lookupErr != nil {
						return nil, tc.lookupErr
					}
					return &user.User{Gid: tc.primary}, nil
				},
				func(*user.User) ([]string, error) { return tc.account, tc.accountErr },
				func() ([]int, error) { return tc.process, tc.processErr },
			)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestBuildCredential_IdentitySwitchBuildsCredential(t *testing.T) {
	otherUID := uint32(4294967294) // max-1; not a real login uid in practice
	if otherUID == uint32(os.Getuid()) {
		otherUID-- // paranoia: never collide with the real current uid
	}
	otherGID := otherUID - 1

	cred, err := buildCredential(&otherUID, &otherGID)
	require.NoError(t, err)
	require.NotNil(t, cred)
	assert.Equal(t, otherUID, cred.Uid)
	assert.Equal(t, otherGID, cred.Gid)

	// uid only: credential is built even if the user entry is unknown
	cred, err = buildCredential(&otherUID, nil)
	require.NoError(t, err)
	require.NotNil(t, cred)
	assert.Equal(t, otherUID, cred.Uid)
}

func TestCredentialStartHint(t *testing.T) {
	cred := &syscall.Credential{Uid: 1000, Gid: 1000}
	permErr := &os.PathError{Op: "fork/exec", Path: "/usr/bin/bash", Err: syscall.EPERM}

	hinted := credentialStartHint(permErr, cred)
	require.ErrorIs(t, hinted, os.ErrPermission)
	assert.Contains(t, hinted.Error(), "CAP_SETUID")
	assert.Contains(t, hinted.Error(), "drop_capabilities")
	assert.Contains(t, hinted.Error(), "uid=1000")

	same := credentialStartHint(permErr, nil)
	assert.Equal(t, permErr, same)

	otherErr := &os.PathError{Op: "fork/exec", Path: "/usr/bin/bash", Err: syscall.ENOENT}
	assert.Equal(t, otherErr, credentialStartHint(otherErr, cred))

	assert.NoError(t, credentialStartHint(nil, cred))
	assert.True(t, errors.Is(hinted, syscall.EPERM))
}
