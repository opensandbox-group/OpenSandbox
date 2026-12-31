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

package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func FuzzTokenizeSQL(f *testing.F) {
	for _, seed := range []string{
		"",
		"   \t\r\n\v\f",
		"SELECT 1",
		"# comment\nSELECT 1",
		"-- comment\nSELECT 1",
		"--not-comment",
		"/* block */ SELECT 1",
		"/*!40101 SELECT 1 */",
		"/*+ MAX_EXECUTION_TIME(1000) */ SELECT 1",
		"'a''b' \"c\\\"d\" `e``f`",
		"1e-3 0xFF 0b10 1abc .5",
		"SELECT ')' FROM t",
		"/* unterminated",
		"SELECT 'unterminated",
		"SELECT `unterminated",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		tokens := tokenizeSQL(string(data))
		require.NotEmpty(t, tokens)
		require.Equal(t, sqlTokenEOF, tokens[len(tokens)-1].kind)
		require.Empty(t, tokens[len(tokens)-1].text)
		require.LessOrEqual(t, len(tokens), len(data)+1)
		for _, token := range tokens[:len(tokens)-1] {
			require.NotEqual(t, sqlTokenEOF, token.kind)
			require.NotEmpty(t, token.text)
		}
	})
}

func FuzzReturnsRows(f *testing.F) {
	for _, seed := range []string{
		"",
		"(",
		"WITH",
		"SELECT 1",
		"SELECT 1 INTO @x",
		"WITH cte AS (SELECT 1) SELECT * FROM cte",
		"WITH cte AS (SELECT 1) UPDATE users SET name = 'bob'",
		"WITH cte AS (SELECT ')') DELETE FROM users",
		"SHOW TABLES",
		"HANDLER t READ FIRST",
		"XA RECOVER",
		"CALL proc()",
		"/*!40101 SELECT 1 */",
		"/*+ MAX_EXECUTION_TIME(1000) */ SELECT 1",
		"SELECT 'unterminated",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		query := string(data)
		require.Equal(t, returnsRows(query), returnsRows(query))
	})
}
