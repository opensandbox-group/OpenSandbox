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
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestUploadFilesSendsReplaceSymlink checks that ReplaceSymlink reaches the
// upload metadata as replace_symlink, and that it is left out when not set.
func TestUploadFilesSendsReplaceSymlink(t *testing.T) {
	var metadata []map[string]any
	_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseMultipartForm(1<<20))
		for _, part := range r.MultipartForm.File["metadata"] {
			f, err := part.Open()
			require.NoError(t, err)
			data, err := io.ReadAll(f)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			var meta map[string]any
			require.NoError(t, json.Unmarshal(data, &meta))
			metadata = append(metadata, meta)
		}
		w.WriteHeader(http.StatusOK)
	})

	err := client.UploadFiles(context.Background(), []UploadFileEntry{
		{File: strings.NewReader("a"), Options: UploadFileOptions{Metadata: FileMetadata{Path: "/workspace/link", ReplaceSymlink: true}}},
		{File: strings.NewReader("b"), Options: UploadFileOptions{Metadata: FileMetadata{Path: "/workspace/b.txt"}}},
	})

	require.NoError(t, err)
	require.Len(t, metadata, 2)
	require.Equal(t, true, metadata[0]["replace_symlink"])
	_, sent := metadata[1]["replace_symlink"]
	require.True(t, !sent, "replace_symlink must be left out when not set: %v", metadata[1])
}
