//go:build !windows
// +build !windows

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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// delayedBody withholds the request body until the test releases it. It says
// when the server first reads it, which is after the request was admitted.
type delayedBody struct {
	arrived    chan struct{}
	arriveOnce sync.Once
	release    chan struct{}
	inner      *strings.Reader
}

func newDelayedBody(payload string) *delayedBody {
	return &delayedBody{
		arrived: make(chan struct{}),
		release: make(chan struct{}),
		inner:   strings.NewReader(payload),
	}
}

func (b *delayedBody) Read(p []byte) (int, error) {
	b.arriveOnce.Do(func() { close(b.arrived) })
	<-b.release
	return b.inner.Read(p)
}

func boundAccess(t *testing.T, sandboxID, token string) *binding.RuntimeBinding {
	t.Helper()
	return &binding.RuntimeBinding{
		SandboxID:       sandboxID,
		Generation:      1,
		HasAccessToken:  true,
		AccessTokenHash: mustHash(t, token),
	}
}

// renewTestBinding installs b as a renewal of the current allocation, the way
// /internal/init does for the same sandbox, and restores the previous state.
func renewTestBinding(t *testing.T, b *binding.RuntimeBinding) {
	t.Helper()
	previous := binding.Current()
	binding.ApplyPreservingRuntime(b)
	t.Cleanup(func() { binding.Apply(previous) })
}

// heldCommand is a POST /command whose body waits, running a command that
// creates a file once it runs.
type heldCommand struct {
	body   *delayedBody
	marker string
	w      *httptest.ResponseRecorder
	done   chan struct{}
}

func startCommand(t *testing.T, r http.Handler, token string) *heldCommand {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "marker")
	body := newDelayedBody(fmt.Sprintf(`{"argv":["/bin/sh","-c","touch '%[1]s'"]}`, marker))
	req := httptest.NewRequest(http.MethodPost, "/command", body)
	req.Header.Set(model.ApiAccessTokenHeader, token)
	req.Header.Set("Content-Type", "application/json")
	held := &heldCommand{body: body, marker: marker, w: httptest.NewRecorder(), done: make(chan struct{})}
	go func() {
		defer close(held.done)
		r.ServeHTTP(held.w, req)
	}()
	return held
}

// waitUntilAdmitted returns once the server reads the body, so the token was
// already verified.
func (c *heldCommand) waitUntilAdmitted(t *testing.T) {
	t.Helper()
	select {
	case <-c.body.arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not start reading the body")
	}
}

func (c *heldCommand) release(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	close(c.body.release)
	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not finish")
	}
	return c.w
}

func (c *heldCommand) ran() bool {
	_, err := os.Stat(c.marker)
	return err == nil
}

// TestCommandRefusesTheAccessOfAPreviousAllocation verifies that a request
// whose body arrives after another allocation was installed does not run
// under it. Its token was verified when the request arrived, under the
// allocation in charge at the time.
func TestCommandRefusesTheAccessOfAPreviousAllocation(t *testing.T) {
	controller.InitCodeRunner()
	withTestBinding(t, boundAccess(t, "sandbox-1", "token-1"))
	r := NewRouter("")

	held := startCommand(t, r, "token-1")
	held.waitUntilAdmitted(t)
	withTestBinding(t, boundAccess(t, "sandbox-2", "token-2"))

	w := held.release(t)
	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
	require.False(t, held.ran(), "the command ran under the next allocation")
	// The handler fails on the same bind and must not append a second response.
	var response model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Equal(t, "Unauthorized: the sandbox's runtime binding changed", response.Message)
}

// TestCommandRefusesARequestAdmittedBeforeTheFirstAllocation verifies the
// same for a request that arrived while execd still answered to the token
// from its environment, before /internal/init installed an allocation.
func TestCommandRefusesARequestAdmittedBeforeTheFirstAllocation(t *testing.T) {
	controller.InitCodeRunner()
	withTestBinding(t, nil)
	r := NewRouter("legacy-token")

	held := startCommand(t, r, "legacy-token")
	held.waitUntilAdmitted(t)
	withTestBinding(t, boundAccess(t, "sandbox-1", "token-1"))

	w := held.release(t)
	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
	require.False(t, held.ran(), "the command ran under the first allocation")
}

// TestCommandGoesOnUnderARenewedAllocation verifies that a request admitted
// under an allocation still runs when /internal/init renews that allocation
// with the same access, as it does when the same sandbox is resumed.
func TestCommandGoesOnUnderARenewedAllocation(t *testing.T) {
	controller.InitCodeRunner()
	withTestBinding(t, boundAccess(t, "sandbox-1", "token-1"))
	r := NewRouter("")

	held := startCommand(t, r, "token-1")
	held.waitUntilAdmitted(t)
	renewed := boundAccess(t, "sandbox-1", "token-1")
	renewed.Generation = 2
	renewTestBinding(t, renewed)

	w := held.release(t)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.True(t, held.ran(), "the command did not run")
}

// blockingResetter holds /internal/init inside its apply, after it dropped
// ready and before it applies the new binding.
type blockingResetter struct {
	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
}

func newBlockingResetter() *blockingResetter {
	return &blockingResetter{entered: make(chan struct{}), release: make(chan struct{})}
}

func (r *blockingResetter) Reset() error {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.release
	return nil
}

// TestCommandRefusesTheBodyReleasedWhileAnInitRuns verifies that a request is
// refused when its body arrives while /internal/init is replacing the
// allocation. From the moment the init starts, the previous access has stopped
// serving (the gate answers 503, which anyone can watch for) but stays the
// current binding until the new one is applied.
func TestCommandRefusesTheBodyReleasedWhileAnInitRuns(t *testing.T) {
	controller.InitCodeRunner()
	resetter := newBlockingResetter()
	controller.InitRuntimeInitManager(&controller.RuntimeInitConfig{IsolatedResetter: resetter})
	var released bool
	releaseInit := func() {
		if !released {
			released = true
			close(resetter.release)
		}
	}
	t.Cleanup(releaseInit)
	withTestBinding(t, boundAccess(t, "sandbox-1", "token-1"))
	r := NewRouter("")

	held := startCommand(t, r, "token-1")
	held.waitUntilAdmitted(t)

	initDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/internal/init", strings.NewReader(
			fmt.Sprintf(`{"sandboxId":"sandbox-2","generation":1,"accessTokenHash":%q}`, binding.HashAccessToken("token-2"))))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		initDone <- w
	}()
	select {
	case <-resetter.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the init did not reach the workload reset")
	}
	// The window: the previous access no longer serves, but is still current.
	require.False(t, controller.GetRuntimeInitManager().Ready())
	require.Equal(t, "sandbox-1", binding.Current().SandboxID)

	w := held.release(t)
	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
	require.False(t, held.ran(), "the command ran while the init was replacing the allocation")

	releaseInit()
	select {
	case w := <-initDone:
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the init did not finish")
	}
}
