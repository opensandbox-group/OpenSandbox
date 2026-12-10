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
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEgressClientPolicyMutationOptions(t *testing.T) {
	t.Run("patch omits dropEstablished when false", func(t *testing.T) {
		var rawQuery string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPatch, r.Method)
			require.Equal(t, "/policy", r.URL.Path)
			rawQuery = r.URL.RawQuery
			jsonResponse(w, http.StatusOK, PolicyStatusResponse{Status: "ok"})
		}))
		defer srv.Close()

		client := NewEgressClient(srv.URL, "")
		got, err := client.PatchPolicyWithOptions(
			context.Background(),
			[]NetworkRule{{Action: "deny", Target: "api.example.com"}},
			PolicyMutationOptions{},
		)
		require.NoError(t, err)
		require.Equal(t, "", rawQuery)
		require.True(t, got.DroppedEstablished == nil)
	})

	t.Run("patch sends dropEstablished=true and decodes zero and non-zero counts", func(t *testing.T) {
		for _, wantCount := range []int{0, 3} {
			count := wantCount
			var gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPatch, r.Method)
				require.Equal(t, "/policy", r.URL.Path)
				gotQuery = r.URL.RawQuery
				jsonResponse(w, http.StatusOK, PolicyStatusResponse{
					Status:             "ok",
					DroppedEstablished: &count,
				})
			}))

			client := NewEgressClient(srv.URL, "")
			got, err := client.PatchPolicyWithOptions(
				context.Background(),
				[]NetworkRule{{Action: "deny", Target: "api.example.com"}},
				PolicyMutationOptions{DropEstablished: true},
			)
			srv.Close()

			require.NoError(t, err)
			require.Equal(t, "dropEstablished=true", gotQuery)
			require.NotNil(t, got.DroppedEstablished)
			require.Equal(t, wantCount, *got.DroppedEstablished)
		}
	})

	t.Run("delete sends dropEstablished=true and omits when false", func(t *testing.T) {
		var queries []string
		dropped := 2
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodDelete, r.Method)
			require.Equal(t, "/policy", r.URL.Path)
			queries = append(queries, r.URL.RawQuery)
			var targets []string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&targets))
			require.Equal(t, []string{"api.example.com"}, targets)

			resp := PolicyStatusResponse{Status: "ok"}
			if r.URL.Query().Get("dropEstablished") == "true" {
				resp.DroppedEstablished = &dropped
			}
			jsonResponse(w, http.StatusOK, resp)
		}))
		defer srv.Close()

		client := NewEgressClient(srv.URL, "")
		gotNoDrop, err := client.DeletePolicyWithOptions(context.Background(), []string{"api.example.com"}, PolicyMutationOptions{})
		require.NoError(t, err)
		require.True(t, gotNoDrop.DroppedEstablished == nil)

		gotDrop, err := client.DeletePolicyWithOptions(context.Background(), []string{"api.example.com"}, PolicyMutationOptions{DropEstablished: true})
		require.NoError(t, err)
		require.NotNil(t, gotDrop.DroppedEstablished)
		require.Equal(t, 2, *gotDrop.DroppedEstablished)
		require.Equal(t, []string{"", "dropEstablished=true"}, queries)
	})

	t.Run("501 text/plain returns APIError without changing message", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = w.Write([]byte("dropEstablished requires dns+nft enforcement\n"))
		}))
		defer srv.Close()

		client := NewEgressClient(srv.URL, "")
		_, err := client.PatchPolicyWithOptions(
			context.Background(),
			[]NetworkRule{{Action: "deny", Target: "api.example.com"}},
			PolicyMutationOptions{DropEstablished: true},
		)
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusNotImplemented, apiErr.StatusCode)
		assert.Contains(t, apiErr.Response.Message, "dropEstablished requires dns+nft enforcement")
	})
}

func TestLifecycleClientNetworkPolicyReplaceAndOptions(t *testing.T) {
	t.Run("replace sends PUT /sandboxes/{id}/networkpolicy with escaped id", func(t *testing.T) {
		wantPolicy := NetworkPolicy{
			DefaultAction: "deny",
			Egress: []NetworkRule{
				{Action: "allow", Target: "pypi.org"},
				{Action: "allow", Target: "10.0.0.0/8", Ports: []int{443}},
			},
		}
		var gotPolicy NetworkPolicy
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPut, r.Method)
			require.Equal(t, "/sandboxes/sb%2F1/networkpolicy", r.URL.EscapedPath())
			require.Equal(t, "", r.URL.RawQuery)
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotPolicy))
			jsonResponse(w, http.StatusOK, PolicyStatusResponse{
				Status: "ok",
				Mode:   "deny_all",
				Policy: &gotPolicy,
			})
		}))
		defer srv.Close()

		lc := NewLifecycleClient(srv.URL, "k")
		resp, err := lc.ReplaceNetworkPolicy(context.Background(), "sb/1", wantPolicy)
		require.NoError(t, err)
		require.Equal(t, wantPolicy, gotPolicy)
		require.Equal(t, "ok", resp.Status)
		require.Equal(t, &wantPolicy, resp.Policy)
	})

	t.Run("patch and delete forward dropEstablished query parameter", func(t *testing.T) {
		dropped := 1
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/sandboxes/sb-1/networkpolicy", r.URL.Path)
			seen = append(seen, r.Method+"?"+r.URL.RawQuery)
			resp := PolicyStatusResponse{Status: "ok"}
			if r.URL.RawQuery == "dropEstablished=true" {
				resp.DroppedEstablished = &dropped
			}
			jsonResponse(w, http.StatusOK, resp)
		}))
		defer srv.Close()

		lc := NewLifecycleClient(srv.URL, "k")
		res1, err := lc.PatchNetworkPolicyWithOptions(context.Background(), "sb-1", []NetworkRule{{Action: "deny", Target: "a.example"}}, PolicyMutationOptions{})
		require.NoError(t, err)
		require.True(t, res1.DroppedEstablished == nil)

		res2, err := lc.PatchNetworkPolicyWithOptions(context.Background(), "sb-1", []NetworkRule{{Action: "deny", Target: "a.example"}}, PolicyMutationOptions{DropEstablished: true})
		require.NoError(t, err)
		require.NotNil(t, res2.DroppedEstablished)
		require.Equal(t, 1, *res2.DroppedEstablished)

		res3, err := lc.DeleteNetworkPolicyRulesWithOptions(context.Background(), "sb-1", []string{"a.example"}, PolicyMutationOptions{DropEstablished: true})
		require.NoError(t, err)
		require.NotNil(t, res3.DroppedEstablished)
		require.Equal(t, 1, *res3.DroppedEstablished)

		require.Equal(t, []string{
			"PATCH?",
			"PATCH?dropEstablished=true",
			"DELETE?dropEstablished=true",
		}, seen)
	})
}

func TestSandboxEgressReplaceAndDropEstablishedRouting(t *testing.T) {
	t.Run("replace forwards secure access token from resolved endpoint", func(t *testing.T) {
		var gotToken string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				require.Equal(t, "/sandboxes/sb-secure/endpoints/18080", r.URL.Path)
				jsonResponse(w, http.StatusOK, Endpoint{Endpoint: "http://gateway.test", Headers: map[string]string{
					"OpenSandbox-Secure-Access": "sandbox-token",
				}})
				return
			}
			require.Equal(t, http.MethodPut, r.Method)
			gotToken = r.Header.Get("OpenSandbox-Secure-Access")
			jsonResponse(w, http.StatusOK, PolicyStatusResponse{Status: "ok"})
		}))
		defer srv.Close()

		config := ConnectionConfig{}
		sb := &Sandbox{
			id:        "sb-secure",
			config:    &config,
			lifecycle: NewLifecycleClient(srv.URL, "k"),
		}
		_, err := sb.ReplaceEgressPolicy(context.Background(), NetworkPolicy{DefaultAction: "deny"})
		require.NoError(t, err)
		require.Equal(t, "sandbox-token", gotToken)
	})

	t.Run("standard sandbox routes patch/delete options to sidecar and replace to lifecycle", func(t *testing.T) {
		dropped := 4
		var sidecarCalls []string
		sidecarSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sidecarCalls = append(sidecarCalls, r.Method+" "+r.URL.RequestURI())
			jsonResponse(w, http.StatusOK, PolicyStatusResponse{
				Status:             "ok",
				DroppedEstablished: &dropped,
			})
		}))
		defer sidecarSrv.Close()

		var lifecycleCalls []string
		lifecycleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lifecycleCalls = append(lifecycleCalls, r.Method+" "+r.URL.RequestURI())
			jsonResponse(w, http.StatusOK, PolicyStatusResponse{
				Status: "ok",
				Policy: &NetworkPolicy{DefaultAction: "deny"},
			})
		}))
		defer lifecycleSrv.Close()

		sb := &Sandbox{
			id:        "sb-std",
			lifecycle: NewLifecycleClient(lifecycleSrv.URL, "k"),
			egress:    NewEgressClient(sidecarSrv.URL, "tok"),
		}

		patchResp, err := sb.PatchEgressRulesWithOptions(
			context.Background(),
			[]NetworkRule{{Action: "deny", Target: "blocked.example"}},
			PolicyMutationOptions{DropEstablished: true},
		)
		require.NoError(t, err)
		require.NotNil(t, patchResp.DroppedEstablished)
		require.Equal(t, 4, *patchResp.DroppedEstablished)

		delResp, err := sb.DeleteEgressRulesWithOptions(
			context.Background(),
			[]string{"allowed.example"},
			PolicyMutationOptions{DropEstablished: true},
		)
		require.NoError(t, err)
		require.NotNil(t, delResp.DroppedEstablished)

		replaceResp, err := sb.ReplaceEgressPolicy(context.Background(), NetworkPolicy{DefaultAction: "deny"})
		require.NoError(t, err)
		require.Equal(t, "ok", replaceResp.Status)

		require.Equal(t, []string{
			"PATCH /policy?dropEstablished=true",
			"DELETE /policy?dropEstablished=true",
		}, sidecarCalls)
		require.Equal(t, []string{
			"PUT /sandboxes/sb-std/networkpolicy",
		}, lifecycleCalls)
	})

	t.Run("template-backed sandbox routes replace, patch, and delete options through lifecycle", func(t *testing.T) {
		var lifecycleCalls []string
		lifecycleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lifecycleCalls = append(lifecycleCalls, r.Method+" "+r.URL.RequestURI())
			jsonResponse(w, http.StatusOK, PolicyStatusResponse{Status: "ok"})
		}))
		defer lifecycleSrv.Close()

		sb := &Sandbox{
			id:        "fsb-123",
			origin:    SandboxOriginTemplate,
			lifecycle: NewLifecycleClient(lifecycleSrv.URL, "k"),
		}

		_, err := sb.ReplaceEgressPolicy(context.Background(), NetworkPolicy{
			DefaultAction: "deny",
			Egress:        []NetworkRule{{Action: "allow", Target: "pypi.org"}},
		})
		require.NoError(t, err)

		_, err = sb.PatchEgressRulesWithOptions(
			context.Background(),
			[]NetworkRule{{Action: "deny", Target: "pypi.org"}},
			PolicyMutationOptions{DropEstablished: true},
		)
		require.NoError(t, err)

		_, err = sb.DeleteEgressRulesWithOptions(
			context.Background(),
			[]string{"pypi.org"},
			PolicyMutationOptions{DropEstablished: true},
		)
		require.NoError(t, err)

		require.Equal(t, []string{
			"PUT /sandboxes/fsb-123/networkpolicy",
			"PATCH /sandboxes/fsb-123/networkpolicy?dropEstablished=true",
			"DELETE /sandboxes/fsb-123/networkpolicy?dropEstablished=true",
		}, lifecycleCalls)
	})
}
