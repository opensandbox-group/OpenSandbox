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

package model

type ErrorCode string

const (
	ErrorCodeInvalidRequest      ErrorCode = "INVALID_REQUEST_BODY"
	ErrorCodeMissingQuery        ErrorCode = "MISSING_QUERY"
	ErrorCodeRuntimeError        ErrorCode = "RUNTIME_ERROR"
	ErrorCodeInvalidFile         ErrorCode = "INVALID_FILE"
	ErrorCodeInvalidFileContent  ErrorCode = "INVALID_FILE_CONTENT"
	ErrorCodeInvalidFileMetadata ErrorCode = "INVALID_FILE_METADATA"
	ErrorCodeFileNotFound        ErrorCode = "FILE_NOT_FOUND"
	ErrorCodeUnknown             ErrorCode = "UNKNOWN"
	ErrorCodeContextNotFound     ErrorCode = "CONTEXT_NOT_FOUND"
	ErrorCodeNotSupported        ErrorCode = "NOT_SUPPORTED"
	ErrorCodeServiceUnavailable  ErrorCode = "SERVICE_UNAVAILABLE"
	ErrorCodeSessionNotFound     ErrorCode = "SESSION_NOT_FOUND"
	ErrorCodeAlreadyInitialized  ErrorCode = "ALREADY_INITIALIZED"

	ErrorCodeIdempotencyKeyMismatch   ErrorCode = "IDEMPOTENCY_KEY_MISMATCH"
	ErrorCodeIdempotencyKeyInProgress ErrorCode = "IDEMPOTENCY_KEY_IN_PROGRESS"
)

type ErrorResponse struct {
	Code    ErrorCode `json:"code,omitempty"`
	Message string    `json:"message,omitempty"`
}
