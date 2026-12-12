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

// Package watch reports changes under a directory, as specified by OSEP-0036.
// Only Linux is supported, on top of inotify; elsewhere New returns
// errors.ErrUnsupported.
package watch

import (
	"context"
	"errors"
	"time"
)

// Op is the kind of change an Event describes. Its value is the event type
// sent to clients.
type Op string

const (
	OpCreate Op = "create"
	OpWrite  Op = "write"
	OpRemove Op = "remove"
	// OpRename is a move within the watched tree when NewPath is set, and a
	// move out of it otherwise.
	OpRename Op = "rename"
	// OpChmod is any metadata change: mode, owner, timestamps or link count.
	OpChmod Op = "chmod"
	// OpOverflow means events were lost. It has no path.
	OpOverflow Op = "overflow"
)

// Event is one change under the watched directory.
type Event struct {
	Op      Op
	Path    string
	NewPath string
	IsDir   bool
	// Time is when the change was read from the kernel, which keeps no
	// timestamps of its own.
	Time time.Time
}

var (
	// ErrLimit means a watch would exceed its own or the global directory
	// limit, or the kernel's inotify limits.
	ErrLimit = errors.New("watch: directory limit reached")
	// ErrRootUnavailable means the watched directory went away other than by
	// being removed or renamed, such as by its filesystem being unmounted.
	ErrRootUnavailable = errors.New("watch: watched directory is no longer available")
	// ErrClosed is returned by Next once the watcher has been closed.
	ErrClosed = errors.New("watch: watcher closed")
)

// Options configure a Watcher.
type Options struct {
	Recursive bool
	// MaxDirs caps the directories this watcher watches. Zero means no cap.
	MaxDirs int
	// QueueSize is how many events wait for Next before later ones are
	// dropped and OpOverflow is reported. It must be positive.
	QueueSize int
	// Budget, when set, is charged one unit per watched directory.
	Budget *Budget
	// Ignore reports names whose entries are never reported, such as
	// execd's staging files. A rename from an ignored name is reported as
	// OpCreate of its destination.
	Ignore func(name string) bool
}

// Watcher streams the changes under one directory. Next and Close may be
// called from different goroutines.
type Watcher struct {
	queue *queue
	stop  func()
}

// Next returns the next event, waiting for one until ctx is done. After the
// watched directory itself is removed or renamed, Next returns that event and
// then io.EOF. Any other end of the watch is reported by an error, after the
// events queued before it.
func (w *Watcher) Next(ctx context.Context) (Event, error) {
	return w.queue.next(ctx)
}

// Close stops the watch and releases its kernel resources and budget.
func (w *Watcher) Close() {
	w.stop()
}
