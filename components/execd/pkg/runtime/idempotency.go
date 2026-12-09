// Copyright 2025 The OpenSandbox Authors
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
)

// Idempotency keys make background command creation at-most-once per key.
// A caller that lost the response of a create request retries with the same
// key and gets the original command ID back instead of a second process.
// Records live in memory and expire with the command record, so they do not
// survive an execd restart.

var (
	// ErrIdempotencyKeyUnsupported is returned when a request other than a
	// background command carries an idempotency key.
	ErrIdempotencyKeyUnsupported = errors.New("idempotency keys are supported only for background commands")
	// ErrIdempotencyKeyMismatch is returned when a key is reused with a
	// different request.
	ErrIdempotencyKeyMismatch = errors.New("idempotency key was already used with a different request")
	// ErrIdempotencyKeyInProgress is returned while the first request with the
	// key has not finished starting its process.
	ErrIdempotencyKeyInProgress = errors.New("a request with this idempotency key is still starting")
)

// IdempotentReplayError reports that the key already started a command. The
// caller replays the original response for CommandID and starts no process.
type IdempotentReplayError struct {
	CommandID string
}

func (e *IdempotentReplayError) Error() string {
	return fmt.Sprintf("idempotency key already started command %s", e.CommandID)
}

// InvalidWorkingDirError reports that a new command with an idempotency key
// has an invalid working directory. No process started and the key is free.
type InvalidWorkingDirError struct {
	Err error
}

func (e *InvalidWorkingDirError) Error() string { return e.Err.Error() }

func (e *InvalidWorkingDirError) Unwrap() error { return e.Err }

type idempotencyRecord struct {
	fingerprint string
	commandID   string
	started     bool
}

// claimIdempotencyKey reserves request.IdempotencyKey before any side effect.
// On success it binds the allocated command ID to the key through the
// OnCommandAllocated hook, and returns a function that the caller must call
// with the result of the create operation.
func (c *Controller) claimIdempotencyKey(request *ExecuteCodeRequest) (func(error), error) {
	key := request.IdempotencyKey

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idempotencyKeys == nil {
		c.idempotencyKeys = make(map[string]*idempotencyRecord)
	}
	if existing, ok := c.idempotencyKeys[key]; ok {
		switch {
		case existing.fingerprint != request.IdempotencyFingerprint:
			return nil, ErrIdempotencyKeyMismatch
		case !existing.started:
			return nil, ErrIdempotencyKeyInProgress
		default:
			return nil, &IdempotentReplayError{CommandID: existing.commandID}
		}
	}

	record := &idempotencyRecord{fingerprint: request.IdempotencyFingerprint}
	c.idempotencyKeys[key] = record

	allocated := request.Hooks.OnCommandAllocated
	request.Hooks.OnCommandAllocated = func(commandID string) {
		c.mu.Lock()
		record.commandID = commandID
		c.mu.Unlock()
		if allocated != nil {
			allocated(commandID)
		}
	}

	finish := func(err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil || record.commandID == "" {
			// No process started, so a retry cannot run the command twice.
			if c.idempotencyKeys[key] == record {
				delete(c.idempotencyKeys, key)
			}
			return
		}
		record.started = true
	}
	return finish, nil
}

// forgetIdempotencyKeysLocked removes the keys of deleted command records.
// The caller must hold c.mu.
func (c *Controller) forgetIdempotencyKeysLocked(commandIDs map[string]struct{}) {
	if len(commandIDs) == 0 {
		return
	}
	for key, record := range c.idempotencyKeys {
		if _, ok := commandIDs[record.commandID]; ok {
			delete(c.idempotencyKeys, key)
		}
	}
}
