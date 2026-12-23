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

import "testing"

// execd renames Jupyter's "text/plain" key to "text" and forwards the other
// MIME values as they are, which may be JSON objects rather than strings.
func TestProcessStreamEvent_ExecdResultShape(t *testing.T) {
	tests := []struct {
		name string
		data string
		want map[string]string
	}{
		{
			name: "text key",
			data: `{"type":"result","results":{"text":"2"},"timestamp":1}`,
			want: map[string]string{"text": "2", "text/plain": "2"},
		},
		{
			name: "non-string MIME value",
			data: `{"type":"result","results":{"text":"x","application/json":{"a":1}},"timestamp":2}`,
			want: map[string]string{"text": "x", "text/plain": "x", "application/json": `{"a":1}`},
		},
		{
			name: "null MIME value",
			data: `{"type":"result","results":{"text":"None","application/json":null},"timestamp":5}`,
			want: map[string]string{"text": "None", "text/plain": "None", "application/json": "null"},
		},
		{
			name: "empty string MIME value",
			data: `{"type":"result","results":{"application/json":""},"timestamp":6}`,
			want: map[string]string{"application/json": ""},
		},
		{
			name: "quoted null MIME value",
			data: `{"type":"result","results":{"application/json":"null"},"timestamp":7}`,
			want: map[string]string{"application/json": "null"},
		},
		{
			name: "text/plain wins over text",
			data: `{"type":"result","results":{"text/plain":"4","text":"other"},"timestamp":4}`,
			want: map[string]string{"text/plain": "4", "text": "other"},
		},
		{
			name: "text/plain key",
			data: `{"type":"result","results":{"text/plain":"4","text/html":"<b>4</b>"},"timestamp":3}`,
			want: map[string]string{"text/plain": "4", "text/html": "<b>4</b>"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec := &Execution{}
			require.NoError(t, processStreamEvent(exec, StreamEvent{Data: tt.data}, nil))

			require.Len(t, exec.Stdout, 0)
			require.Len(t, exec.Results, 1)
			require.Equal(t, tt.want, exec.Results[0].Results)
			require.Equal(t, tt.want["text/plain"], exec.Results[0].Text())
		})
	}
}
