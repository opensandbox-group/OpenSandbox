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

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/watch"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// The limits all watch streams of this process share.
var (
	watchStreams *watch.Budget
	watchDirs    *watch.Budget
	// watchShutdown is done once execd starts shutting down, so open streams
	// end instead of holding the shutdown up.
	watchShutdown, stopWatches = context.WithCancel(context.Background())
)

// watchFinalWriteTimeout bounds the writes left once a stream ends, such as
// its final error event.
const watchFinalWriteTimeout = time.Second

var (
	errShuttingDown  = errors.New("execd is shutting down")
	errAccessChanged = errors.New("the sandbox's runtime binding changed")
)

// InitFileWatches sets the limits shared by all watch streams from the flags.
func InitFileWatches() {
	watchStreams = watch.NewBudget(flag.WatchMaxStreams)
	watchDirs = watch.NewBudget(flag.WatchMaxTotalDirectories)
}

// StopFileWatches ends every watch stream, now and later.
func StopFileWatches() {
	stopWatches()
}

// watchRequest is a validated GET /files/watch request.
type watchRequest struct {
	root      string
	recursive bool
	// ops holds the kinds of change to deliver; nil means all of them.
	ops map[watch.Op]bool
}

// wants reports whether e is delivered. The events filter applies to changes
// only: an overflow, and the change of the root that ends the stream, are
// always delivered.
func (r watchRequest) wants(e watch.Event) bool {
	if r.ops == nil || r.ops[e.Op] || e.Op == watch.OpOverflow {
		return true
	}
	return e.Path == r.root && (e.Op == watch.OpRemove || e.Op == watch.OpRename)
}

// WatchFiles streams the changes under a directory until the client goes
// away, the directory does, or the watch cannot go on, which it reports with
// an error event. admitted is the runtime binding the request was authorized
// under.
func (c *FilesystemController) WatchFiles(admitted *binding.Snapshot) {
	if flag.WatchMaxStreams == 0 {
		c.RespondError(http.StatusNotImplemented, model.ErrorCodeNotSupported, "filesystem watch is disabled")
		return
	}
	req, ok := c.parseWatchRequest()
	if !ok {
		return
	}
	if !watchStreams.Reserve(1) {
		c.RespondError(http.StatusTooManyRequests, model.ErrorCodeTooManyRequests, "too many filesystem watch streams")
		return
	}
	defer watchStreams.Release(1)
	if c.refuseChangedAccess(admitted) {
		return
	}

	w, err := watch.New(req.root, watch.Options{
		Recursive: req.recursive,
		MaxDirs:   flag.WatchMaxDirectories,
		QueueSize: flag.WatchQueueSize,
		Budget:    watchDirs,
		Ignore:    isAnyStagingName,
	})
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		c.RespondError(http.StatusNotImplemented, model.ErrorCodeNotSupported, "filesystem watch is not supported on this platform")
		return
	case errors.Is(err, watch.ErrLimit):
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, err.Error())
		return
	case err != nil:
		c.handleFileError(err)
		return
	}
	defer w.Close()
	// Access may have changed while the watches were being added; after this
	// point, cancelOnAccessChange ends the stream instead.
	if c.refuseChangedAccess(admitted) {
		return
	}
	c.streamWatch(w, req, admitted)
}

// WatchLimits are the limits a filesystem worker applies to the one watch it
// serves.
type WatchLimits struct {
	MaxDirectories int
	QueueSize      int
}

// WatchFilesInWorker admits a watch that serve runs in a filesystem worker
// under another identity. The worker cannot see the limits shared across
// streams, so this process holds a stream slot and reserves the worker's
// whole directory limit while serve runs: the per-stream limit for a
// recursive watch, 1 for a watch of the root alone. serve's context is
// canceled when execd shuts down or access changes, which ends the stream.
func (c *FilesystemController) WatchFilesInWorker(admitted *binding.Snapshot, serve func(context.Context, WatchLimits)) {
	if flag.WatchMaxStreams == 0 {
		c.RespondError(http.StatusNotImplemented, model.ErrorCodeNotSupported, "filesystem watch is disabled")
		return
	}
	recursive, ok := c.parseWatchRecursive()
	if !ok {
		return
	}
	limits := WatchLimits{MaxDirectories: 1, QueueSize: flag.WatchQueueSize}
	if recursive {
		limits.MaxDirectories = flag.WatchMaxDirectories
	}
	if !watchStreams.Reserve(1) {
		c.RespondError(http.StatusTooManyRequests, model.ErrorCodeTooManyRequests, "too many filesystem watch streams")
		return
	}
	defer watchStreams.Release(1)
	if !watchDirs.Reserve(limits.MaxDirectories) {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, watch.ErrLimit.Error())
		return
	}
	defer watchDirs.Release(limits.MaxDirectories)
	if c.refuseChangedAccess(admitted) {
		return
	}

	ctx, cancel := context.WithCancelCause(c.ctx.Request.Context())
	defer cancel(nil)
	stopOnShutdown := context.AfterFunc(watchShutdown, func() { cancel(errShuttingDown) })
	defer stopOnShutdown()
	safego.Go(func() { cancelOnAccessChange(ctx, admitted, cancel) })
	serve(ctx, limits)
}

// refuseChangedAccess answers 401 when the runtime binding no longer admits
// what admitted did.
func (c *FilesystemController) refuseChangedAccess(admitted *binding.Snapshot) bool {
	if admitted.SameAccess(binding.CurrentSnapshot()) {
		return false
	}
	c.RespondError(http.StatusUnauthorized, model.ErrorCodeRuntimeError, "Unauthorized: "+errAccessChanged.Error())
	return true
}

// parseWatchRecursive reads the recursive query parameter, answering 400
// when it is not a boolean.
func (c *FilesystemController) parseWatchRecursive() (recursive, ok bool) {
	raw := c.ctx.Query("recursive")
	if raw == "" {
		return false, true
	}
	recursive, err := strconv.ParseBool(raw)
	if err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("invalid query parameter 'recursive': %s", raw))
		return false, false
	}
	return recursive, true
}

func (c *FilesystemController) parseWatchRequest() (watchRequest, bool) {
	invalid := func(format string, args ...any) (watchRequest, bool) {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, fmt.Sprintf(format, args...))
		return watchRequest{}, false
	}
	path := c.ctx.Query("path")
	if path == "" {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeMissingQuery, "missing query parameter 'path'")
		return watchRequest{}, false
	}
	recursive, ok := c.parseWatchRecursive()
	if !ok {
		return watchRequest{}, false
	}
	req := watchRequest{recursive: recursive}
	if raw := c.ctx.Query("events"); raw != "" {
		req.ops = make(map[watch.Op]bool)
		for name := range strings.SplitSeq(raw, ",") {
			switch op := watch.Op(strings.TrimSpace(name)); op {
			case watch.OpCreate, watch.OpWrite, watch.OpRemove, watch.OpRename, watch.OpChmod:
				req.ops[op] = true
			default:
				return invalid("invalid query parameter 'events': unknown event %q", name)
			}
		}
	}

	root, err := pathutil.ExpandAbsPath(path)
	if err != nil {
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError,
			fmt.Sprintf("error converting path %s to absolute. %v", path, err))
		return watchRequest{}, false
	}
	// As /directories/list does, refuse a symlink root rather than watch a
	// different tree than the one asked for.
	info, err := os.Lstat(root)
	if err != nil {
		c.handleFileError(err)
		return watchRequest{}, false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return invalid("path is a symbolic link, refusing to watch: %s", root)
	}
	if !info.IsDir() {
		return invalid("path is not a directory: %s", root)
	}
	req.root = root
	return req, true
}

func (c *FilesystemController) streamWatch(w *watch.Watcher, req watchRequest, admitted *binding.Snapshot) {
	ctx, cancel := context.WithCancelCause(c.ctx.Request.Context())
	stopOnShutdown := context.AfterFunc(watchShutdown, func() { cancel(errShuttingDown) })
	defer stopOnShutdown()
	safego.Go(func() { cancelOnAccessChange(ctx, admitted, cancel) })
	// A client that stopped reading would hold a write, and with it the
	// stream's slot and directory budget, past the end of the stream. The
	// grace period lets a client that is reading get the final event.
	// Returning waits for the deadline to be set: gin reuses the context
	// once the handler returns.
	rc := http.NewResponseController(c.ctx.Writer)
	deadlineSet := make(chan struct{})
	stopWrites := context.AfterFunc(ctx, func() {
		defer close(deadlineSet)
		_ = rc.SetWriteDeadline(time.Now().Add(watchFinalWriteTimeout))
	})
	defer func() {
		if !stopWrites() {
			<-deadlineSet
		}
	}()

	c.setupSSEResponse()
	c.writeWatchEvent(model.FilesystemWatchEvent{
		Type:      "init",
		Path:      req.root,
		Recursive: new(req.recursive),
		Timestamp: time.Now().UnixMilli(),
	})
	var pingWg sync.WaitGroup
	pingWg.Add(1)
	safego.Go(func() {
		defer pingWg.Done()
		c.ping(ctx)
	})
	defer func() {
		cancel(nil)
		pingWg.Wait()
	}()

	for {
		e, err := w.Next(ctx)
		if err == nil {
			// Next returns events already queued even after ctx is done.
			err = ctx.Err()
		}
		if err != nil {
			if ctx.Err() != nil {
				err = context.Cause(ctx)
			}
			// io.EOF follows the event about the root going away, and a
			// canceled request has no one left to tell.
			if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				c.writeWatchEvent(model.FilesystemWatchEvent{Type: "error", Error: err.Error(), Timestamp: time.Now().UnixMilli()})
			}
			return
		}
		if !req.wants(e) {
			continue
		}
		event := model.FilesystemWatchEvent{
			Type:      string(e.Op),
			Path:      e.Path,
			NewPath:   e.NewPath,
			Timestamp: e.Time.UnixMilli(),
		}
		if e.Op != watch.OpOverflow {
			event.IsDir = new(e.IsDir)
		}
		c.writeWatchEvent(event)
	}
}

func (c *FilesystemController) writeWatchEvent(event model.FilesystemWatchEvent) {
	c.writeSingleEvent("Watch", event.ToJSON(), false, event.Type+" "+event.Path)
}

// cancelOnAccessChange cancels ctx once the runtime binding no longer admits
// what admitted did: another allocation, or another access token.
func cancelOnAccessChange(ctx context.Context, admitted *binding.Snapshot, cancel context.CancelCauseFunc) {
	for {
		changed := binding.Changed()
		if !admitted.SameAccess(binding.CurrentSnapshot()) {
			cancel(errAccessChanged)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}
