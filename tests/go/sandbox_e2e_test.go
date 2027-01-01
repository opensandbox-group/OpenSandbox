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

package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/require"
)

func TestSandbox_LifecycleMetadataExtensionsConnectAndSession(t *testing.T) {
	config := getConnectionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Invalid API key must surface 401 APIError when server auth is enabled.
	if config.GetAPIKey() != "" {
		badClient := opensandbox.NewLifecycleClient(
			config.GetProtocol()+"://"+config.GetDomain()+"/v1",
			"invalid-go-e2e-key",
		)
		_, authErr := badClient.ListSandboxes(ctx, opensandbox.ListOptions{Page: 1, PageSize: 5})
		if authErr != nil {
			var apiErr *opensandbox.APIError
			require.True(t, errors.As(authErr, &apiErr), "expected APIError on bad key, got %T", authErr)
			require.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
		}
	}

	sb, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
		Image:      getSandboxImage(),
		Env:        map[string]string{"EXECD_API_GRACE_SHUTDOWN": "3s", "EXECD_JUPYTER_IDLE_POLL_INTERVAL": "200ms"},
		Entrypoint: []string{"tail", "-f", "/dev/null"},
		ResourceLimits: opensandbox.ResourceLimits{
			"cpu":    "500m",
			"memory": "256Mi",
		},
		Metadata: map[string]string{
			"test":    "go-e2e-create",
			"drop_me": "initial",
		},
		Extensions: map[string]string{
			"opensandbox.extensions.test-key": "test-value",
		},
	})
	require.NoError(t, err)
	defer func() {
		_ = sb.Kill(context.Background())
		_ = sb.Close()
	}()

	require.True(t, sb.IsHealthy(ctx), "sandbox should be healthy after creation")

	info, err := sb.GetInfo(ctx)
	require.NoError(t, err)
	require.Equal(t, sb.ID(), info.ID)
	require.Equal(t, opensandbox.StateRunning, info.Status.State)
	require.Equal(t, "test-value", info.Extensions["opensandbox.extensions.test-key"])

	// JSON Merge Patch serialization: pointer string adds/updates, nil deletes key.
	team := "go-sdk"
	patched, err := sb.PatchMetadata(ctx, opensandbox.MetadataPatch{
		"team":    &team,
		"drop_me": nil,
	})
	require.NoError(t, err)
	require.Equal(t, "go-sdk", patched.Metadata["team"])
	_, stillHasDeleted := patched.Metadata["drop_me"]
	require.False(t, stillHasDeleted, "nil metadata patch entry must delete key")

	endpoint, err := sb.GetEndpoint(ctx, opensandbox.DefaultExecdPort)
	require.NoError(t, err)
	require.NotEmpty(t, endpoint.Endpoint)

	metrics, err := sb.GetMetrics(ctx)
	require.NoError(t, err)
	require.NotZero(t, metrics.CPUCount)

	_, err = sb.Renew(ctx, 20*time.Minute)
	require.NoError(t, err)

	connected, err := opensandbox.ConnectSandbox(ctx, config, sb.ID(), opensandbox.ReadyOptions{})
	require.NoError(t, err)
	defer func() { _ = connected.Close() }()
	execRes, err := connected.RunCommand(ctx, "echo connected", nil)
	require.NoError(t, err)
	require.Contains(t, execRes.Text(), "connected")

	session, err := sb.CreateSession(ctx)
	require.NoError(t, err)
	_, err = sb.RunInSession(ctx, session.ID, opensandbox.RunInSessionRequest{
		Command: "export MY_VAR=hello_session",
	}, nil)
	require.NoError(t, err)
	sessExec, err := sb.RunInSession(ctx, session.ID, opensandbox.RunInSessionRequest{
		Command: "echo $MY_VAR",
	}, nil)
	require.NoError(t, err)
	require.Contains(t, sessExec.Text(), "hello_session")
	require.NoError(t, sb.DeleteSession(ctx, session.ID))
}
