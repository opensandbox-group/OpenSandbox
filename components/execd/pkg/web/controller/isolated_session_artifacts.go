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

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

const maxIsolatedCommitBodyBytes = 1 << 20 // 1 MiB

func (c *IsolatedSessionController) handleIsolatedDiff() {
	if !c.initialized() {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, "isolation unavailable")
		return
	}

	sessionID := c.ctx.Param("sessionId")
	targetPath := c.ctx.Query("path")

	streamFn, release, err := isolatedRunner.PrepareIsolatedSessionDiff(sessionID, targetPath)
	if err != nil {
		status, code := classifyIsolatedDiffError(err)
		c.RespondError(status, code, err.Error())
		return
	}
	defer release()

	// Disable per-request write deadlines while streaming large archives.
	_ = http.NewResponseController(c.ctx.Writer).SetWriteDeadline(time.Time{})

	filename := sanitizeDiffFilename(sessionID) + "-diff.tar.gz"
	c.ctx.Header("Content-Type", "application/gzip")
	c.ctx.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": filename,
	}))
	c.ctx.Status(http.StatusOK)

	reqCtx := context.Background()
	if c.ctx.Request != nil {
		reqCtx = c.ctx.Request.Context()
	}
	if err := streamFn(reqCtx, c.ctx.Writer); err != nil {
		if reqCtx.Err() != nil {
			return
		}
		if !c.ctx.Writer.Written() {
			status, code := classifyIsolatedDiffError(err)
			c.RespondError(status, code, err.Error())
			return
		}
		log.Error("isolated session: stream diff %s: %v", sessionID, err)
	}
}

func (c *IsolatedSessionController) handleIsolatedCommit() {
	if !c.initialized() {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, "isolation unavailable")
		return
	}

	sessionID := c.ctx.Param("sessionId")
	req, err := decodeOptionalCommitRequest(c.ctx.Request)
	if err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
		return
	}

	res, err := isolatedRunner.CommitIsolatedSession(sessionID, runtime.IsolatedCommitOptions{
		Paths:           req.Paths,
		ResetUpperAfter: req.ResetUpperAfter,
	})
	if err != nil {
		status, code := classifyIsolatedCommitError(err)
		c.RespondError(status, code, err.Error())
		return
	}

	committed := res.CommittedPaths
	if committed == nil {
		committed = []string{}
	}
	c.RespondSuccess(model.IsolatedCommitResponse{
		CommittedPaths: committed,
		FilesWritten:   res.FilesWritten,
		EntriesDeleted: res.EntriesDeleted,
		UpperReset:     res.UpperReset,
	})
}

func decodeOptionalCommitRequest(httpReq *http.Request) (model.IsolatedCommitRequest, error) {
	var req model.IsolatedCommitRequest
	if httpReq == nil || httpReq.Body == nil {
		return req, nil
	}
	raw, err := io.ReadAll(io.LimitReader(httpReq.Body, maxIsolatedCommitBodyBytes+1))
	if err != nil {
		return req, fmt.Errorf("read request body: %w", err)
	}
	if len(raw) > maxIsolatedCommitBodyBytes {
		return req, fmt.Errorf("request body exceeds %d bytes", maxIsolatedCommitBodyBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return req, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("invalid JSON body: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return req, errors.New("invalid JSON body: unexpected trailing data")
	}
	return req, nil
}

func classifyIsolatedDiffError(err error) (int, model.ErrorCode) {
	switch {
	case errors.Is(err, runtime.ErrContextNotFound):
		return http.StatusNotFound, model.ErrorCodeSessionNotFound
	case errors.Is(err, runtime.ErrDiffUnsupported):
		return http.StatusServiceUnavailable, model.ErrorCodeNotSupported
	case errors.Is(err, runtime.ErrSessionBusy):
		return http.StatusConflict, model.ErrorCodeSessionBusy
	case errors.Is(err, isolation.ErrDiffLimitExceeded):
		return http.StatusRequestEntityTooLarge, model.ErrorCodePayloadTooLarge
	case errors.Is(err, runtime.ErrInvalidDiffTarget), errors.Is(err, runtime.ErrSessionNotActive):
		return http.StatusBadRequest, model.ErrorCodeInvalidRequest
	default:
		return http.StatusInternalServerError, model.ErrorCodeRuntimeError
	}
}

func classifyIsolatedCommitError(err error) (int, model.ErrorCode) {
	switch {
	case errors.Is(err, runtime.ErrContextNotFound):
		return http.StatusNotFound, model.ErrorCodeSessionNotFound
	case errors.Is(err, runtime.ErrCommitUnsupported):
		return http.StatusServiceUnavailable, model.ErrorCodeNotSupported
	case errors.Is(err, runtime.ErrSessionNamespaceCleanup):
		return http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable
	case errors.Is(err, runtime.ErrSessionBusy):
		return http.StatusConflict, model.ErrorCodeSessionBusy
	case errors.Is(err, runtime.ErrInvalidCommitPaths), errors.Is(err, runtime.ErrSessionNotActive):
		return http.StatusBadRequest, model.ErrorCodeInvalidRequest
	default:
		return http.StatusInternalServerError, model.ErrorCodeRuntimeError
	}
}

func sanitizeDiffFilename(sessionID string) string {
	var b strings.Builder
	for _, r := range sessionID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}
