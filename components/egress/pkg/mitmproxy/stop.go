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
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
)

// GracefulShutdown sends SIGTERM to mitmdump, waits up to timeout, then SIGKILL if still running.
func GracefulShutdown(r *Running, timeout time.Duration) {
	if r == nil || r.Cmd == nil {
		return
	}
	if r.Cmd.Process == nil {
		return
	}

	select {
	case <-r.done:
		if r.exitErr != nil && !isSigKillOrTerm(r.exitErr) {
			log.Warnf("[mitmproxy] mitmdump already exited: %v", r.exitErr)
		}
		return
	default:
	}

	if err := signalMitmdump(r.Cmd, syscall.SIGTERM); err != nil {
		log.Warnf("[mitmproxy] SIGTERM mitmdump: %v", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-r.done:
		if r.exitErr != nil && !isSigKillOrTerm(r.exitErr) {
			log.Warnf("[mitmproxy] mitmdump exited: %v", r.exitErr)
		} else {
			log.Infof("[mitmproxy] mitmdump stopped")
		}
		return
	case <-timer.C:
	}

	log.Warnf("[mitmproxy] mitmdump did not exit within %v; sending SIGKILL", timeout)
	if err := signalMitmdump(r.Cmd, syscall.SIGKILL); err != nil {
		log.Warnf("[mitmproxy] kill mitmdump: %v", err)
	}
	<-r.done
	if r.exitErr != nil && !isSigKillOrTerm(r.exitErr) {
		log.Warnf("[mitmproxy] mitmdump exited after kill: %v", r.exitErr)
	}
}

func signalMitmdump(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid && cmd.Process.Pid > 0 {
		if err := syscall.Kill(-cmd.Process.Pid, sig); err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
	}
	if sig == syscall.SIGKILL {
		return cmd.Process.Kill()
	}
	return cmd.Process.Signal(sig)
}

func isSigKillOrTerm(err error) bool {
	if err == nil {
		return true
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			return ws.Signaled() && (ws.Signal() == syscall.SIGKILL || ws.Signal() == syscall.SIGTERM)
		}
	}

	return fmt.Sprint(err) == "signal: killed" || fmt.Sprint(err) == "signal: terminated"
}
