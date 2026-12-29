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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// AdmittedRevisionKey is where the access token middleware records what a
// request was admitted under.
const AdmittedRevisionKey = "admittedBindingRevision"

type basicController struct {
	ctx          *gin.Context
	sseSetupOnce sync.Once
	chunkWriter  sync.Mutex
	// Assigned once before all command callbacks/goroutines; immutable thereafter.
	commandID string
	// Set once the request was refused because the access it was admitted
	// under is no longer in charge: the 401 is already sent.
	refused bool
}

func newBasicController(ctx *gin.Context) *basicController {
	return &basicController{ctx: ctx}
}

func (c *basicController) RespondError(status int, code model.ErrorCode, message ...string) {
	if c.refused {
		return
	}
	resp := model.ErrorResponse{
		Code:    code,
		Message: "",
	}
	if len(message) > 0 {
		resp.Message = message[0]
	}
	c.ctx.JSON(status, resp)
}

func (c *basicController) RespondSuccess(data any) {
	if data == nil {
		c.ctx.Status(http.StatusOK)
		return
	}
	c.ctx.JSON(http.StatusOK, data)
}

func (c *basicController) QueryInt64(query string, defaultValue int64) int64 {
	val, err := strconv.ParseInt(query, 10, 64)
	if err != nil {
		return defaultValue
	}
	return val
}

// AdmittedRevision returns the access a request was admitted under, and
// whether that was recorded. The revision is nil for a request that arrived
// before the first /internal/init.
func AdmittedRevision(ctx *gin.Context) (*binding.Snapshot, bool) {
	value, recorded := ctx.Get(AdmittedRevisionKey)
	revision, _ := value.(*binding.Snapshot)
	return revision, recorded
}

// accessInCharge reports whether a request may still act on the sandbox: the
// access it was admitted with must still be in charge, so a request whose body
// arrived after /internal/init installed another allocation does not run under
// it. A request that did not go through the access token check, such as
// /internal/init without --init-auth, has none to answer for.
func accessInCharge(ctx *gin.Context) bool {
	admitted, recorded := AdmittedRevision(ctx)
	return !recorded || admitted.SameAccess(binding.CurrentSnapshot())
}

// admittedAccessInCharge is accessInCharge for this request. It answers the
// request with 401 when the access is no longer in charge.
func (c *basicController) admittedAccessInCharge() bool {
	if accessInCharge(c.ctx) {
		return true
	}
	c.RespondError(http.StatusUnauthorized, model.ErrorCodeRuntimeError, "Unauthorized: "+errAccessChanged.Error())
	c.refused = true
	return false
}

// bindJSON decodes the request body. A request acts on the sandbox once its
// body is read, so it is refused when another allocation was installed while
// the body arrived: the token was verified before that, under the access in
// charge at the time.
func (c *basicController) bindJSON(target any) error {
	decoder := json.NewDecoder(c.ctx.Request.Body)
	err := decoder.Decode(target)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !c.admittedAccessInCharge() {
		return errAccessChanged
	}
	return err
}
