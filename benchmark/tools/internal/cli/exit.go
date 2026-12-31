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

package cli

import (
	"context"
	"errors"
)

// Process exit codes shared by every opensandbox-bench command. Callers can branch on
// the code alone to tell "the check ran and failed" apart from "the tool could not run".
const (
	// ExitSuccess reports that the command completed and every check it ran passed.
	ExitSuccess = 0
	// ExitFailure reports a usage, input, infrastructure, or unexpected error.
	ExitFailure = 1
	// ExitVerification reports that a check ran and failed (preflight, readiness, suite, leak audit).
	ExitVerification = 2
	// ExitRegression reports that `compare --fail-on-regression` detected a regression.
	ExitRegression = 3
	// ExitInterrupted reports that the command was cancelled by SIGINT/SIGTERM.
	ExitInterrupted = 130
)

// ExitError carries a specific process exit code through cobra while keeping the
// cause available to errors.Is/errors.As.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }

func (e *ExitError) Unwrap() error { return e.Err }

// ExitWrap marks err as failing with code instead of the generic ExitFailure.
func ExitWrap(code int, err error) error {
	if err == nil {
		return nil
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) {
		return err
	}
	return &ExitError{Code: code, Err: err}
}

// VerificationError marks err as a failed verification (ExitVerification).
func VerificationError(err error) error {
	return ExitWrap(ExitVerification, err)
}

// ExitCode maps a command error to the process exit code.
func ExitCode(err error) int {
	if err == nil {
		return ExitSuccess
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) {
		return exitErr.Code
	}
	if errors.Is(err, context.Canceled) {
		return ExitInterrupted
	}
	return ExitFailure
}
