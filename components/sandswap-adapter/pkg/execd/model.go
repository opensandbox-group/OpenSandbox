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

// Package execd implements the subset of the execd HTTP contract
// (specs/execd-api.yaml) that Sandswap can honor, translating it to the
// Sandswap agent API.
package execd

// Field names mirror specs/execd-api.yaml; the SDKs decode these shapes.
type RunCommandRequest struct {
	Command    string   `json:"command,omitempty"`
	Argv       []string `json:"argv,omitempty"`
	Cwd        string   `json:"cwd,omitempty"`
	Background bool     `json:"background,omitempty"`
	// TimeoutMs caps execution duration; 0 means no timeout.
	TimeoutMs int64             `json:"timeout,omitempty"`
	Uid       *uint32           `json:"uid,omitempty"`
	Gid       *uint32           `json:"gid,omitempty"`
	Envs      map[string]string `json:"envs,omitempty"`
}

type ErrorOutput struct {
	EName     string   `json:"ename"`
	EValue    string   `json:"evalue"`
	Traceback []string `json:"traceback"`
	// ExitCode is set only when the process ran and finished with a non-zero
	// status (-1 for signal death), like execd.
	ExitCode *int `json:"exit_code,omitempty"`
}

type StreamEvent struct {
	Type          string       `json:"type,omitempty"`
	Text          string       `json:"text,omitempty"`
	ExitCode      *int         `json:"exit_code,omitempty"`
	ExecutionTime int64        `json:"execution_time,omitempty"`
	Timestamp     int64        `json:"timestamp,omitempty"`
	Error         *ErrorOutput `json:"error,omitempty"`
}

type CommandStatusResponse struct {
	ID         string  `json:"id"`
	Content    string  `json:"content,omitempty"`
	Running    bool    `json:"running"`
	ExitCode   *int    `json:"exit_code,omitempty"`
	Error      string  `json:"error,omitempty"`
	StartedAt  string  `json:"started_at,omitempty"`
	FinishedAt *string `json:"finished_at,omitempty"`
}

type FileInfo struct {
	Path       string `json:"path"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
	ModifiedAt string `json:"modified_at"`
	CreatedAt  string `json:"created_at"`
	Owner      string `json:"owner"`
	Group      string `json:"group"`
	// Mode is the permission bits written as an octal-looking integer (755).
	Mode int `json:"mode"`
}

type Permission struct {
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
	Mode  int    `json:"mode"`
}

type FileMetadata struct {
	Path  string `json:"path"`
	Owner string `json:"owner"`
	Group string `json:"group"`
	Mode  int    `json:"mode"`
}

type RenameItem struct {
	Src  string `json:"src"`
	Dest string `json:"dest"`
}

type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error codes are the execd vocabulary.
const (
	CodeInvalidRequest     = "INVALID_REQUEST_BODY"
	CodeMissingQuery       = "MISSING_QUERY"
	CodeFileNotFound       = "FILE_NOT_FOUND"
	CodeInvalidFile        = "INVALID_FILE"
	CodeInvalidFileContent = "INVALID_FILE_CONTENT"
	CodeInvalidFileMeta    = "INVALID_FILE_METADATA"
	CodeRuntimeError       = "RUNTIME_ERROR"
	CodeNotSupported       = "NOT_SUPPORTED"
	CodeInternal           = "INTERNAL_ERROR"
	CodeServiceUnavail     = "SERVICE_UNAVAILABLE"
)

// Stream event types.
const (
	EventInit     = "init"
	EventStdout   = "stdout"
	EventStderr   = "stderr"
	EventError    = "error"
	EventComplete = "execution_complete"
	EventPing     = "ping"
)

// TailCursorHeader carries the byte offset after the returned log page.
const TailCursorHeader = "EXECD-COMMANDS-TAIL-CURSOR"
