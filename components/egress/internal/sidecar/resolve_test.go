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

package sidecar

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/stretchr/testify/require"
)

func TestSidecarResolveVaultAccessEnvSubject(t *testing.T) {
	s := &policyServer{credentialVault: credentialvault.NewStore(nil, nil)}

	t.Setenv(constants.EnvSandboxID, "")
	_, accessErr := s.resolveVaultAccess(nil)
	require.NotNil(t, accessErr)
	require.Equal(t, http.StatusServiceUnavailable, accessErr.Status)
	require.Equal(t, "sandbox identity unavailable", accessErr.Reason)

	t.Setenv(constants.EnvSandboxID, " sbx-sidecar-7 ")
	access, accessErr := s.resolveVaultAccess(nil)
	require.Nil(t, accessErr)
	require.Equal(t, "sbx-sidecar-7", access.SandboxID)
	require.Same(t, s.credentialVault, access.Store)
}

func TestPolicyServerResolveSubresourceForbiddenOnTCP(t *testing.T) {
	s := &policyServer{}
	req := httptest.NewRequest(http.MethodPost, "/credential-vault/_resolve", nil)
	rec := httptest.NewRecorder()
	s.handleCredentialVaultSubresource(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, "forbidden", strings.TrimSpace(rec.Body.String()))

	req = httptest.NewRequest(http.MethodGet, "/credential-vault/_resolve", nil)
	rec = httptest.NewRecorder()
	s.handleCredentialVaultSubresource(rec, req)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	require.Equal(t, "POST", rec.Header().Get("Allow"))
}
