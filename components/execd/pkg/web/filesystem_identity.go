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

package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// FilesystemWorkerArg selects the internal, single-request worker entrypoint.
const FilesystemWorkerArg = "--filesystem-worker"

func parseFilesystemID(raw string) (uint32, error) {
	if raw == "" {
		return 0, fmt.Errorf("identity must be a decimal integer")
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("identity must be a decimal integer")
		}
	}
	id, err := strconv.ParseUint(raw, 10, 32)
	// Linux reserves (uid_t)-1 / (gid_t)-1 for 'do not change'.
	if err != nil || id == 1<<32-1 {
		return 0, fmt.Errorf("identity must be between 0 and 4294967294")
	}
	return uint32(id), nil
}

// parseFilesystemIdentity reads the uid and gid path parameters, answering
// 400 when either is invalid.
func parseFilesystemIdentity(c *gin.Context) (uid, gid uint32, ok bool) {
	uid, err := parseFilesystemID(c.Param("uid"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.ErrorResponse{Code: model.ErrorCodeInvalidRequest, Message: "invalid uid: " + err.Error()})
		return 0, 0, false
	}
	gid, err = parseFilesystemID(c.Param("gid"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.ErrorResponse{Code: model.ErrorCodeInvalidRequest, Message: "invalid gid: " + err.Error()})
		return 0, 0, false
	}
	return uid, gid, true
}

func filesystemIdentityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Never let the ordinary handler run in the privileged parent, including
		// when parsing, credential setup, or worker startup fails.
		c.Abort()
		if uid, gid, ok := parseFilesystemIdentity(c); ok {
			serveFilesystemIdentity(c, uid, gid)
		}
	}
}

var errWorkerStreamBroken = errors.New("the filesystem worker's stream broke off")

// identityWatchPath is the route of a watch that runs as another identity.
const identityWatchPath = "/v1/filesystem/:uid/:gid/files/watch"

// Worker flags that carry a watch's limits, since the worker reads no
// configuration of its own.
const (
	workerWatchMaxDirectoriesFlag = "watch-max-directories"
	workerWatchQueueSizeFlag      = "watch-queue-size"
)

// serveIdentityWatch serves GET /v1/filesystem/{uid}/{gid}/files/watch: this
// process admits the stream and a worker running as uid/gid watches.
func serveIdentityWatch(c *gin.Context) {
	uid, gid, ok := parseFilesystemIdentity(c)
	if !ok {
		return
	}
	controller.NewFilesystemController(c).WatchFilesInWorker(admittedRevision(c), func(ctx context.Context, limits controller.WatchLimits) (err error) {
		// The reverse proxy panics with http.ErrAbortHandler when the stream
		// is cut off: the client went away, ctx ended it, or the worker's
		// side broke off. Only the last is reported, as ctx is still live.
		defer func() {
			if r := recover(); r != nil {
				if r != http.ErrAbortHandler { //nolint:errorlint // r is the panic value, never wrapped
					panic(r)
				}
				err = errWorkerStreamBroken
			}
		}()
		c.Request = c.Request.WithContext(ctx)
		serveFilesystemIdentity(c, uid, gid,
			fmt.Sprintf("--%s=%d", workerWatchMaxDirectoriesFlag, limits.MaxDirectories),
			fmt.Sprintf("--%s=%d", workerWatchQueueSizeFlag, limits.QueueSize),
		)
		return nil
	})
}
