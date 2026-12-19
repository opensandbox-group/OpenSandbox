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

package runtime

import (
	"errors"
	"fmt"
	"os/exec"

	"golang.org/x/sys/unix"
)

// waitCommandWithExitBarrier observes process exit without reaping before
// exec.Cmd.Wait reaps the group leader. markBeforeReap is therefore serialized
// with process-group signalling while the kernel still reserves the numeric
// PID/PGID for this child.
//
// It prefers waitid(WNOWAIT) and falls back to pidfd_open + poll(POLLIN) when
// waitid is unsupported or denied (ENOSYS/EPERM/EACCES), preserving timeout
// and cancellation enforcement without weakening pre-reap safety.
func waitCommandWithExitBarrier(
	cmd *exec.Cmd,
	markBeforeReap func(error),
) error {
	return waitCommandWithExitBarrierUsing(cmd, waitidNoWait, pidfdWaitNoReap, markBeforeReap)
}

var (
	waitidNoWait = func(pid int) error {
		var info unix.Siginfo
		return unix.Waitid(
			unix.P_PID,
			pid,
			&info,
			unix.WEXITED|unix.WNOWAIT,
			nil,
		)
	}
	pidfdWaitNoReap = observeExitWithPidfd
)

func isBarrierUnavailable(err error) bool {
	return errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EPERM) ||
		errors.Is(err, unix.EACCES)
}

func observeExitWithPidfd(pid int) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return fmt.Errorf("pidfd_open for pid %d: %w", pid, err)
	}
	defer unix.Close(fd)

	pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(pfd, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("poll pidfd for pid %d: %w", pid, err)
		}
		if n > 0 {
			if pfd[0].Revents&unix.POLLIN != 0 {
				return nil
			}
			if pfd[0].Revents&(unix.POLLERR|unix.POLLNVAL|unix.POLLHUP) != 0 {
				return fmt.Errorf("poll pidfd for pid %d: unexpected revents 0x%x", pid, pfd[0].Revents)
			}
		}
	}
}

// observeExitBarrier observes child exit without reaping via waitid(WNOWAIT)
// and falls back to pidfd_open + poll(POLLIN) when waitid is unavailable.
// unavailable reports that both kernel barriers were denied or unsupported
// (ENOSYS/EPERM/EACCES), so the child may still be running and owned.
func observeExitBarrier(
	pid int,
	waitidFn func(int) error,
	pidfdWaitFn func(int) error,
) (barrierErr error, unavailable bool) {
	for {
		err := waitidFn(pid)
		if err == nil {
			return nil, false
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		waitidErr := fmt.Errorf("waitid WNOWAIT for pid %d: %w", pid, err)
		if !isBarrierUnavailable(err) || pidfdWaitFn == nil {
			return waitidErr, false
		}
		pidfdErr := pidfdWaitFn(pid)
		if pidfdErr == nil {
			return nil, false
		}
		return errors.Join(waitidErr, pidfdErr), isBarrierUnavailable(pidfdErr)
	}
}

func waitCommandWithExitBarrierUsing(
	cmd *exec.Cmd,
	waitidFn func(int) error,
	pidfdWaitFn func(int) error,
	markBeforeReap func(error),
) error {
	if cmd == nil || cmd.Process == nil {
		err := errors.New("isolated session command was not started")
		markBeforeReap(err)
		return err
	}

	barrierErr, _ := observeExitBarrier(cmd.Process.Pid, waitidFn, pidfdWaitFn)
	markBeforeReap(barrierErr)
	return errors.Join(barrierErr, cmd.Wait())
}
