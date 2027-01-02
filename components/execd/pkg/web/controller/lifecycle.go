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
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/lifecycle"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

const lifecycleUnavailable = "lifecycle management is not available"

// LifecycleStatusHandler implements GET /v1/lifecycle/status.
func LifecycleStatusHandler(ctx *gin.Context) {
	c := newBasicController(ctx)
	manager := GetRuntimeInitManager()
	if manager == nil {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, "lifecycle status is not available")
		return
	}
	c.RespondSuccess(manager.LifecycleStatus())
}

// LifecycleRunHandler implements POST /v1/lifecycle/run. It runs the hook that
// the effective lifecycle config holds for the event and waits for its outcome.
// admitted is the runtime binding the request was authorized under.
func LifecycleRunHandler(ctx *gin.Context, admitted *binding.Snapshot) {
	c := newBasicController(ctx)
	manager := GetRuntimeInitManager()
	if manager == nil {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, lifecycleUnavailable)
		return
	}
	var req model.LifecycleRunRequest
	if err := c.bindJSON(&req); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "invalid lifecycle run request: "+err.Error())
		return
	}
	if !lifecycle.Triggerable(req.Event) {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "event must be prePause or postResume")
		return
	}
	hook, runCtx, ok, err := manager.TriggerHook(req.Event, admitted)
	if err != nil {
		c.RespondError(http.StatusUnauthorized, model.ErrorCodeRuntimeError, "Unauthorized: "+err.Error())
		return
	}
	if !ok {
		c.RespondSuccess(lifecycle.RunResult{Reason: lifecycle.ReasonNotConfigured})
		return
	}

	log.Info("lifecycle: %s hook started", req.Event)
	result := lifecycle.RunHookReported(runCtx, hook)
	switch {
	case result.Reason == lifecycle.ReasonHookTimeout:
		log.Warn("lifecycle: %s hook timed out duration=%dms", req.Event, result.DurationMs)
	case result.ExitCode != nil && *result.ExitCode == 0:
		log.Info("lifecycle: %s hook completed duration=%dms", req.Event, result.DurationMs)
	case result.ExitCode != nil:
		log.Warn("lifecycle: %s hook failed exit_code=%d duration=%dms", req.Event, *result.ExitCode, result.DurationMs)
	default:
		log.Warn("lifecycle: %s hook could not run duration=%dms: %s", req.Event, result.DurationMs, result.Error)
	}

	status := http.StatusOK
	if result.Reason == lifecycle.ReasonHookTimeout {
		status = http.StatusGatewayTimeout
	}
	c.ctx.JSON(status, result)
}

// LifecycleConfigHandler implements POST /v1/lifecycle/config. admitted is
// the runtime binding the request was authorized under, when there is one.
func LifecycleConfigHandler(ctx *gin.Context, admitted *binding.Snapshot) {
	c := newBasicController(ctx)
	manager := GetRuntimeInitManager()
	if manager == nil {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, lifecycleUnavailable)
		return
	}
	// Without runtime init the server serves while preStart still runs, and
	// the startup installs its periodic hooks when it ends. A replacement that
	// landed before would be overwritten by them.
	if !manager.Ready() {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, "lifecycle startup has not finished")
		return
	}
	var cfg lifecycle.Config
	if err := c.bindJSON(&cfg); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "invalid lifecycle config: "+err.Error())
		return
	}
	code, status, err := manager.ApplyLifecycleConfig(&cfg, admitted)
	if err != nil {
		c.RespondError(status, code, err.Error())
		return
	}
	c.RespondSuccess(nil)
}
