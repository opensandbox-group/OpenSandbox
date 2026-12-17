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

package opensandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ErrWatchInterrupted is returned by WatchFiles when the stream stopped
// without execd ending it, for example because the connection was closed or
// reset, the last event was cut short, or the sandbox paused. The directory
// may still exist and be changing. The returned error wraps the cause, if
// any.
var ErrWatchInterrupted = errors.New("opensandbox: filesystem watch interrupted")

// FilesystemEventType is the type of a filesystem watch event.
type FilesystemEventType string

const (
	// FilesystemEventInit is the first event: the watch is live.
	FilesystemEventInit   FilesystemEventType = "init"
	FilesystemEventCreate FilesystemEventType = "create"
	FilesystemEventWrite  FilesystemEventType = "write"
	FilesystemEventRemove FilesystemEventType = "remove"
	// FilesystemEventRename with a NewPath is a move within the watched
	// tree; without one, a move out of it. A move into the tree is a create.
	FilesystemEventRename FilesystemEventType = "rename"
	FilesystemEventChmod  FilesystemEventType = "chmod"
	// FilesystemEventOverflow means events were lost; rescan to catch up.
	FilesystemEventOverflow FilesystemEventType = "overflow"
	// FilesystemEventError ends the stream; Error says why.
	FilesystemEventError FilesystemEventType = "error"
)

// FilesystemEvent is one event of a filesystem watch.
type FilesystemEvent struct {
	Type FilesystemEventType `json:"type"`
	// Path is the entry that changed, or the watched directory on init.
	Path string `json:"path,omitempty"`
	// NewPath is the destination of a rename within the watched tree.
	NewPath string `json:"new_path,omitempty"`
	// IsDir reports whether the entry is a directory, on change events.
	IsDir bool `json:"is_dir,omitempty"`
	// Recursive reports whether subdirectories are watched, on init.
	Recursive bool `json:"recursive,omitempty"`
	// Error says why the stream ended, on error.
	Error string `json:"error,omitempty"`
	// Timestamp is when execd read the event, in Unix milliseconds.
	Timestamp int64 `json:"timestamp"`
}

// WatchOptions configures a filesystem watch.
type WatchOptions struct {
	// Recursive also watches subdirectories, including ones created later.
	Recursive bool
	// Events limits delivery to these change types: create, write, remove,
	// rename and chmod; empty means all. Other types are refused by execd.
	// init, overflow, error and the event that ends the stream are always
	// delivered.
	Events []FilesystemEventType
}

// WatchFilesystem is the optional capability for watching a directory.
// ExecdClient implements it, including clients returned by FilesWithIdentity,
// which watch with their uid and gid.
type WatchFilesystem interface {
	WatchFiles(context.Context, string, WatchOptions, func(FilesystemEvent) error) error
}

// WatchFiles watches the directory at path and calls handler for each event,
// starting with init, until ctx ends, handler returns an error, or execd ends
// the stream. A stream that execd ends with an error event returns that
// error; one that ends after the directory was removed or moved returns
// nil once execd closes it; one that stops otherwise returns
// [ErrWatchInterrupted]. The watch is never resumed: events in a gap would
// be lost unseen, so after it ends, rescan and watch again.
func (e *ExecdClient) WatchFiles(ctx context.Context, path string, opts WatchOptions, handler func(FilesystemEvent) error) error {
	params := url.Values{}
	params.Set("path", path)
	if opts.Recursive {
		params.Set("recursive", "true")
	}
	if len(opts.Events) > 0 {
		names := make([]string, len(opts.Events))
		for i, t := range opts.Events {
			names[i] = string(t)
		}
		params.Set("events", strings.Join(names, ","))
	}
	var root string
	rootGone := false
	err := e.client.doStreamRequest(ctx, http.MethodGet, "/files/watch?"+params.Encode(), nil, func(se StreamEvent) error {
		var event FilesystemEvent
		if err := json.Unmarshal([]byte(se.Data), &event); err != nil {
			if rootGone {
				// The watch already ended; nothing is lost.
				return nil
			}
			// execd writes whole events, so one that does not decode was
			// cut short.
			return fmt.Errorf("%w: decode filesystem event: %w", ErrWatchInterrupted, err)
		}
		switch event.Type {
		case "ping":
			return nil
		case FilesystemEventInit:
			root = event.Path
		case FilesystemEventRemove, FilesystemEventRename:
			if root != "" && event.Path == root {
				rootGone = true
			}
		}
		if err := handler(event); err != nil {
			return err
		}
		if event.Type == FilesystemEventError {
			return fmt.Errorf("opensandbox: filesystem watch ended: %s", event.Error)
		}
		return nil
	})
	switch {
	case err != nil && ctx.Err() != nil:
		return err
	case rootGone && errors.Is(err, errSSERead):
		// A stream that breaks after the watched directory went loses nothing.
		return nil
	case errors.Is(err, errSSERead), errors.Is(err, errEmptySSEStream):
		return fmt.Errorf("%w: %w", ErrWatchInterrupted, err)
	case err == nil && !rootGone:
		return ErrWatchInterrupted
	}
	return err
}
