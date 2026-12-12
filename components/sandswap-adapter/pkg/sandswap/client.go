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

// Package sandswap is a small client for the Sandswap gateway agent API
// (/agent/execute, /agent/exec/*, /agent/file).
package sandswap

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// APIError is a non-2xx answer from the gateway in its public error shape.
type APIError struct {
	Status       int
	Code         string
	Message      string
	Retryable    bool
	RetryAfterMS int
	// Attempts is how many calls were made before this error stuck.
	Attempts int
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("sandswap %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("sandswap %d: %s", e.Status, e.Message)
}

// IsNotFound reports the gateway's uniform 404 for an unknown or foreign sandfs.
func (e *APIError) IsNotFound() bool { return e.Status == http.StatusNotFound }

// NotDispatched lists the retryable 503 classes for which the gateway never
// handed the command to a node, so re-issuing it cannot run it twice.
var NotDispatched = map[string]bool{
	"UNMOUNT_IN_PROGRESS":  true,
	"CONCURRENT_MOUNT":     true,
	"NO_AVAILABLE_SANDBOX": true,
	"SANDBOX_CLEANING":     true,
}

// ExecuteRequest is the /agent/execute body.
type ExecuteRequest struct {
	SandfsID      string `json:"sandfs_id"`
	Code          string `json:"code"`
	Language      string `json:"language,omitempty"`
	Timeout       int    `json:"timeout,omitempty"`
	Background    bool   `json:"background,omitempty"`
	LeaseDuration int    `json:"lease_duration,omitempty"`
}

// ExecuteResponse is the sync/background /agent/execute answer. The gateway
// reports its own three-layer breakdown (warden exec, sandlot, gateway E2E);
// the client adds what it observed around the call.
type ExecuteResponse struct {
	Stdout           string `json:"stdout"`
	Stderr           string `json:"stderr"`
	ExitCode         int    `json:"exit_code"`
	ExecID           string `json:"exec_id"`
	Status           string `json:"status"`
	ExecDurationNS   uint64 `json:"exec_duration_ns"`
	SandlotDurationN uint64 `json:"sandlot_duration_ns"`
	GatewayDurationN uint64 `json:"gateway_duration_ns"`

	// Lease is "hit" when the gateway served the command from a still-mounted
	// VM (the sticky window); empty means a cold mount.
	Lease string `json:"-"`
	// RoundTrip is the client-side wall time of the (last) HTTP call, and
	// Attempts counts the calls made when a never-dispatched 503 was retried.
	RoundTrip time.Duration `json:"-"`
	Attempts  int           `json:"-"`
}

// Milliseconds renders a gateway nanosecond duration for logs and headers.
func Milliseconds(ns uint64) float64 { return float64(ns) / 1e6 }

// ExecStatusResponse answers /agent/exec/status and /agent/exec/kill.
type ExecStatusResponse struct {
	Status   string `json:"status"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error"`
}

// FileRequest is the unified /agent/file body.
type FileRequest struct {
	SandfsID   string `json:"sandfs_id"`
	Action     string `json:"action"`
	Path       string `json:"path,omitempty"`
	NewPath    string `json:"new_path,omitempty"`
	Data       string `json:"data,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	Offset     *int64 `json:"offset,omitempty"`
	Length     *int64 `json:"length,omitempty"`
	Append     bool   `json:"append,omitempty"`
	Mode       uint32 `json:"mode,omitempty"`
	Recursive  bool   `json:"recursive,omitempty"`
	Depth      uint32 `json:"depth,omitempty"`
}

// FileEntry is one list_dir entry as serialized by the warden.
type FileEntry struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	FileType     string `json:"file_type"`
	Size         int64  `json:"size"`
	Mode         uint32 `json:"mode"`
	ModifiedTime string `json:"modified_time"`
}

// FileResponse is the unified /agent/file answer; which fields are set
// depends on the action.
type FileResponse struct {
	OK         *bool           `json:"ok"`
	Data       string          `json:"data"`
	DataBase64 string          `json:"data_base64"`
	IsText     *bool           `json:"is_text"`
	Size       int64           `json:"size"`
	Entries    json.RawMessage `json:"entries"`
	// Sandswap reports the same three-layer timing on every file op.
	ExecDurationNs    uint64 `json:"exec_duration_ns,omitempty"`
	SandlotDurationNs uint64 `json:"sandlot_duration_ns,omitempty"`
	GatewayDurationNs uint64 `json:"gateway_duration_ns,omitempty"`
	// RoundTrip is the client-side wall time of the (last) HTTP call.
	RoundTrip time.Duration `json:"-"`
	// stat answers with the entry object at the top level.
	Entry FileEntry
}

func (f *FileResponse) UnmarshalJSON(data []byte) error {
	type alias FileResponse
	var plain alias
	if err := json.Unmarshal(data, &plain); err != nil {
		return err
	}
	*f = FileResponse(plain)
	var entry struct {
		FileEntry
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return err
	}
	f.Entry = entry.FileEntry
	return nil
}

// TimingString renders the breakdown of a file op for headers and logs.
func (f *FileResponse) TimingString(action string) string {
	ms := func(ns uint64) float64 { return float64(ns) / 1e6 }
	roundTrip := float64(f.RoundTrip.Microseconds()) / 1000
	return fmt.Sprintf("op=%s total_ms=%.1f adapter_ms=%.1f gateway_ms=%.1f sandlot_ms=%.1f exec_ms=%.1f",
		action, roundTrip, roundTrip-ms(f.GatewayDurationNs), ms(f.GatewayDurationNs), ms(f.SandlotDurationNs), ms(f.ExecDurationNs))
}

func (f *FileResponse) FileEntries() ([]FileEntry, error) {
	if len(f.Entries) == 0 {
		return nil, nil
	}
	var out []FileEntry
	if err := json.Unmarshal(f.Entries, &out); err != nil {
		// A listing the warden did not serialize as an array comes back as
		// text; surface it instead of pretending the directory is empty.
		var text string
		if json.Unmarshal(f.Entries, &text) == nil && text != "" {
			return nil, errors.New(text)
		}
		return nil, err
	}
	return out, nil
}

// StatError reports a stat the warden did not serialize as an entry object:
// Sandswap then answers {"ok":true,"data":"<text>"}.
func (f *FileResponse) StatError() error {
	if f.Entry.FileType == "" && f.Entry.Path == "" && (f.Data != "" || f.OK != nil) {
		if f.Data == "" {
			f.Data = "the gateway returned no file metadata"
		}
		return errors.New(f.Data)
	}
	return nil
}

// Client talks to one Sandswap gateway agent listener.
type Client struct {
	base  string
	key   string
	http  *http.Client
	retry int
}

// New builds a client. caCertFile may be empty for plain HTTP or system roots.
func New(baseURL, apiKey, caCertFile string, timeout time.Duration) (*Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caCertFile != "" {
		pem, err := os.ReadFile(caCertFile)
		if err != nil {
			return nil, fmt.Errorf("reading sandswap CA cert: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("sandswap CA cert %s holds no certificate", caCertFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &Client{
		base: strings.TrimRight(baseURL, "/"),
		key:  apiKey,
		http: &http.Client{Timeout: timeout, Transport: transport},
		// Bounded retries for transient, never-dispatched failures.
		retry: 3,
	}, nil
}

// Close releases the underlying connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

// do performs one call; it returns the response headers alongside the error
// so callers can read gateway annotations such as X-Sandbox-Lease.
func (c *Client) do(ctx context.Context, method, path string, body any, out any) (http.Header, *APIError) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, &APIError{Status: 0, Message: err.Error()}
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, &APIError{Status: 0, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// Both carriers: a cross-host 307 to the owning gateway may strip
	// Authorization, the custom header survives.
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("X-Sandswap-Api-Key", c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &APIError{Status: 0, Code: "CANCELED", Message: ctx.Err().Error()}
		}
		return nil, &APIError{Status: http.StatusServiceUnavailable, Code: "NODE_UNAVAILABLE",
			Message: "Sandswap gateway is unreachable: " + err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, &APIError{Status: resp.StatusCode, Message: "reading gateway response: " + err.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
		var shaped struct {
			Error        string `json:"error"`
			ErrorCode    string `json:"error_code"`
			Retryable    bool   `json:"retryable"`
			RetryAfterMS int    `json:"retry_after_ms"`
		}
		if json.Unmarshal(raw, &shaped) == nil && shaped.Error != "" {
			apiErr.Message, apiErr.Code = shaped.Error, shaped.ErrorCode
			apiErr.Retryable, apiErr.RetryAfterMS = shaped.Retryable, shaped.RetryAfterMS
		}
		if apiErr.Message == "" {
			apiErr.Message = resp.Status
		}
		return resp.Header, apiErr
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.Header, &APIError{Status: resp.StatusCode, Message: "decoding gateway response: " + err.Error()}
		}
	}
	return resp.Header, nil
}

// retryable decides whether a failed call may be re-issued. A command is only
// re-issued for the classes the gateway documents as never dispatched.
func retryable(err *APIError, execute bool) bool {
	if err == nil || !err.Retryable || err.Status != http.StatusServiceUnavailable {
		return false
	}
	if execute {
		return NotDispatched[err.Code]
	}
	return true
}

func (c *Client) withRetry(ctx context.Context, execute bool, call func() *APIError) (int, *APIError) {
	var err *APIError
	for attempt := 0; ; attempt++ {
		err = call()
		if err == nil || attempt >= c.retry || !retryable(err, execute) || ctx.Err() != nil {
			return attempt + 1, err
		}
		delay := time.Duration(err.RetryAfterMS) * time.Millisecond
		if delay <= 0 || delay > time.Second {
			delay = 200 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return attempt + 1, err
		case <-time.After(delay):
		}
	}
}

// Execute runs a command (sync or background) in the named SandFS. The
// response carries the gateway's timing breakdown plus the observed round trip.
func (c *Client) Execute(ctx context.Context, req ExecuteRequest) (*ExecuteResponse, *APIError) {
	var out ExecuteResponse
	var header http.Header
	started := time.Now()
	attempts, err := c.withRetry(ctx, true, func() *APIError {
		var callErr *APIError
		header, callErr = c.do(ctx, http.MethodPost, "/agent/execute", req, &out)
		return callErr
	})
	if err != nil {
		err.Attempts = attempts
		return nil, err
	}
	out.Lease = header.Get("X-Sandbox-Lease")
	out.RoundTrip = time.Since(started)
	out.Attempts = attempts
	return &out, nil
}

// ExecStatus polls a background exec.
func (c *Client) ExecStatus(ctx context.Context, sandfsID, execID string) (*ExecStatusResponse, *APIError) {
	var out ExecStatusResponse
	if _, err := c.withRetry(ctx, false, func() *APIError {
		_, callErr := c.do(ctx, http.MethodPost, "/agent/exec/status",
			map[string]string{"sandfs_id": sandfsID, "exec_id": execID}, &out)
		return callErr
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ExecKill kills a background exec; killing a finished exec is still a success.
func (c *Client) ExecKill(ctx context.Context, sandfsID, execID string) (*ExecStatusResponse, *APIError) {
	var out ExecStatusResponse
	if _, err := c.withRetry(ctx, false, func() *APIError {
		_, callErr := c.do(ctx, http.MethodPost, "/agent/exec/kill",
			map[string]string{"sandfs_id": sandfsID, "exec_id": execID}, &out)
		return callErr
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

// File performs one unified file operation.
func (c *Client) File(ctx context.Context, req FileRequest) (*FileResponse, *APIError) {
	var out FileResponse
	started := time.Now()
	if _, err := c.withRetry(ctx, false, func() *APIError {
		_, callErr := c.do(ctx, http.MethodPost, "/agent/file", req, &out)
		return callErr
	}); err != nil {
		return nil, err
	}
	out.RoundTrip = time.Since(started)
	return &out, nil
}

// ReadFile returns the bytes of a workspace-relative file, paging through the
// gateway's single-op cap.
func (c *Client) ReadFile(ctx context.Context, sandfsID, relPath string, offset, length int64) ([]byte, *APIError) {
	req := FileRequest{SandfsID: sandfsID, Action: "read", Path: relPath, Offset: &offset}
	if length > 0 {
		req.Length = &length
	}
	resp, err := c.File(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.DataBase64 != "" {
		raw, err := decodeBase64(resp.DataBase64)
		if err != nil {
			return nil, &APIError{Status: http.StatusBadGateway, Message: err.Error()}
		}
		return raw, nil
	}
	return []byte(resp.Data), nil
}

// WriteFile stores content at a workspace-relative path; overwrite unless append.
func (c *Client) WriteFile(ctx context.Context, sandfsID, relPath string, data []byte, mode uint32, append_ bool) *APIError {
	req := FileRequest{SandfsID: sandfsID, Action: "write", Path: relPath,
		DataBase64: encodeBase64(data), Mode: mode, Append: append_}
	if append_ {
		req.Offset = int64Ptr(-1)
	}
	_, err := c.File(ctx, req)
	return err
}

func int64Ptr(v int64) *int64 { return &v }

// ParseCursor parses a non-negative int64 query value.
func ParseCursor(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errors.New("cursor must be an integer")
	}
	if v < 0 {
		return 0, errors.New("cursor cannot be negative")
	}
	return v, nil
}
