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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUploadFileRejectsAllRedirectsAndNon2xxResponses(t *testing.T) {
	for _, status := range []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	} {
		t.Run(fmt.Sprintf("redirect_%d", status), func(t *testing.T) {
			var targetCalls atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer target.Close()

			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("X-Request-Id", "req-upload-redirect")
				w.Header().Set("Location", target.URL+"/canonical")
				w.WriteHeader(status)
			}))
			defer source.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			client := NewExecdClient(source.URL, "token")
			err := client.UploadFile(ctx, strings.NewReader("updated"), UploadFileOptions{
				FileName: "orders.csv",
				Metadata: FileMetadata{Path: "/workspace/orders.csv"},
			})
			require.Error(t, err)
			if status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect {
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, status, apiErr.StatusCode)
				require.Equal(t, "req-upload-redirect", apiErr.RequestID)
			} else {
				require.True(t, strings.Contains(err.Error(), fmt.Sprintf("refusing %d redirect", status)), err.Error())
			}
			require.Equal(t, int32(0), targetCalls.Load())

			// UploadFiles shares the same redirect protection.
			err = client.UploadFiles(ctx, []UploadFileEntry{{
				File:    strings.NewReader("updated"),
				Options: UploadFileOptions{FileName: "orders.csv", Metadata: FileMetadata{Path: "/workspace/orders.csv"}},
			}})
			require.Error(t, err)
			if status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect {
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, status, apiErr.StatusCode)
				require.Equal(t, "req-upload-redirect", apiErr.RequestID)
			} else {
				require.True(t, strings.Contains(err.Error(), fmt.Sprintf("refusing %d redirect", status)), err.Error())
			}
			require.Equal(t, int32(0), targetCalls.Load())
		})
	}

	t.Run("redirect_without_location", func(t *testing.T) {
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		defer source.Close()

		err := NewExecdClient(source.URL, "token").UploadFile(context.Background(), strings.NewReader("data"), UploadFileOptions{
			FileName: "file.txt",
			Metadata: FileMetadata{Path: "/workspace/file.txt"},
		})
		require.Error(t, err)
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusTemporaryRedirect, apiErr.StatusCode)
	})

	t.Run("caller_policy_err_use_last_response_reports_status", func(t *testing.T) {
		var targetCalls atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Location", target.URL+"/final")
			w.WriteHeader(http.StatusFound)
		}))
		defer source.Close()

		client := NewExecdClient(source.URL, "token", WithHTTPClient(&http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}))
		err := client.UploadFile(context.Background(), strings.NewReader("data"), UploadFileOptions{
			FileName: "file.txt",
			Metadata: FileMetadata{Path: "/workspace/file.txt"},
		})
		require.Error(t, err)
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusFound, apiErr.StatusCode)
		require.Equal(t, int32(0), targetCalls.Load())
	})

	t.Run("caller_policy_custom_error_propagates", func(t *testing.T) {
		sentinel := errors.New("custom redirect refusal")
		var sourceURL string
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Location", sourceURL+"/final")
			w.WriteHeader(http.StatusFound)
		}))
		defer source.Close()
		sourceURL = source.URL

		client := NewExecdClient(source.URL, "token", WithHTTPClient(&http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return sentinel
			},
		}))
		err := client.UploadFile(context.Background(), strings.NewReader("data"), UploadFileOptions{
			FileName: "file.txt",
			Metadata: FileMetadata{Path: "/workspace/file.txt"},
		})
		require.ErrorIs(t, err, sentinel)
	})

	t.Run("non_2xx_304_response_rejected", func(t *testing.T) {
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNotModified)
		}))
		defer source.Close()

		err := NewExecdClient(source.URL, "token").UploadFile(context.Background(), strings.NewReader("data"), UploadFileOptions{
			FileName: "file.txt",
			Metadata: FileMetadata{Path: "/workspace/file.txt"},
		})
		require.Error(t, err)
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusNotModified, apiErr.StatusCode)
	})
}
