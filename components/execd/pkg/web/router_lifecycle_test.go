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
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
)

func TestLifecycleStatusReachableBeforeRuntimeInit(t *testing.T) {
	withRuntimeInit(t, true)
	withTestBinding(t, nil)
	withManager(t, false)

	w := doRequest(t, NewRouter(""), http.MethodGet, lifecycleStatusPath, "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"startup":{"state":"pending"}}`, w.Body.String())
}

func TestLifecycleStatusRequiresAccessToken(t *testing.T) {
	withRuntimeInit(t, true)
	withTestBinding(t, &binding.RuntimeBinding{
		SandboxID:       "sandbox-1",
		AccessTokenHash: mustHash(t, "token-1"),
		HasAccessToken:  true,
	})
	withManager(t, false)

	w := doRequest(t, NewRouter(""), http.MethodGet, lifecycleStatusPath, "")

	require.Equal(t, http.StatusUnauthorized, w.Code)
}
