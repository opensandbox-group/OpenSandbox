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
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/stretchr/testify/require"
)

func TestInitDBRetriesAfterConnectionFailure(t *testing.T) {
	orig := sandboxMySQLDSN
	t.Cleanup(func() { sandboxMySQLDSN = orig })
	sandboxMySQLDSN = "root:@tcp(127.0.0.1:1)/?timeout=200ms&readTimeout=200ms&writeTimeout=200ms"

	c := NewController("", "")
	err1 := c.initDB()
	require.Error(t, err1)
	require.NotContains(t, err1.Error(), "db is not initialized")

	err2 := c.initDB()
	require.Error(t, err2)
	require.NotContains(t, err2.Error(), "db is not initialized")
}

func TestExecuteSelectSQLQuery_Success(t *testing.T) {
	driver := &stubDriver{
		columns: []string{"id", "name"},
		rows: [][]driver.Value{
			{int64(1), "alice"},
			{int64(2), "bob"},
		},
	}
	db := newStubDB(t, driver)

	c := NewController("", "")
	c.db = db

	var (
		gotResult map[string]any
		gotError  *execute.ErrorOutput
		completed bool
	)

	req := &ExecuteCodeRequest{
		Code: "SELECT * FROM users",
		Hooks: ExecuteResultHook{
			OnExecuteResult: func(result map[string]any, _ int) {
				gotResult = result
			},
			OnExecuteError: func(err *execute.ErrorOutput) {
				gotError = err
			},
			OnExecuteComplete: func(time.Duration) {
				completed = true
			},
		},
	}

	require.NoError(t, c.executeSelectSQLQuery(context.Background(), req))

	require.Nil(t, gotError, "unexpected error hook")
	require.True(t, completed, "expected completion hook to be triggered")

	raw, ok := gotResult["text/plain"]
	require.True(t, ok, "expected text/plain payload")
	var qr QueryResult
	require.NoError(t, json.Unmarshal([]byte(raw.(string)), &qr))

	require.Equal(t, []string{"id", "name"}, qr.Columns, "unexpected columns")
	require.Len(t, qr.Rows, 2, "unexpected rows")
	require.Equal(t, "1", qr.Rows[0][0])
	require.Equal(t, "bob", qr.Rows[1][1])
}

func TestExecuteSelectSQLQuery_RendersByteColumnsAsText(t *testing.T) {
	driver := &stubDriver{
		columns: []string{"id", "name", "note"},
		rows: [][]driver.Value{
			{int64(1), []byte("alice"), nil},
		},
	}
	db := newStubDB(t, driver)

	c := NewController("", "")
	c.db = db

	var (
		gotResult map[string]any
		gotError  *execute.ErrorOutput
	)
	req := &ExecuteCodeRequest{
		Code: "SELECT * FROM users",
		Hooks: ExecuteResultHook{
			OnExecuteResult: func(result map[string]any, _ int) {
				gotResult = result
			},
			OnExecuteError: func(err *execute.ErrorOutput) {
				gotError = err
			},
			OnExecuteComplete: func(time.Duration) {},
		},
	}

	require.NoError(t, c.executeSelectSQLQuery(context.Background(), req))
	require.Nil(t, gotError, "unexpected error hook")

	var qr QueryResult
	require.NoError(t, json.Unmarshal([]byte(gotResult["text/plain"].(string)), &qr))
	require.Len(t, qr.Rows, 1)
	require.Equal(t, []any{"1", "alice", nil}, qr.Rows[0])
}

func TestExecuteSelectSQLQuery_PreservesNonUTF8ByteColumns(t *testing.T) {
	driver := &stubDriver{
		columns: []string{"id", "payload"},
		rows: [][]driver.Value{
			{int64(1), []byte{0xFF, 0xFE}},
		},
	}
	db := newStubDB(t, driver)

	c := NewController("", "")
	c.db = db

	var (
		gotResult map[string]any
		gotError  *execute.ErrorOutput
	)
	req := &ExecuteCodeRequest{
		Code: "SELECT * FROM blobs",
		Hooks: ExecuteResultHook{
			OnExecuteResult: func(result map[string]any, _ int) {
				gotResult = result
			},
			OnExecuteError: func(err *execute.ErrorOutput) {
				gotError = err
			},
			OnExecuteComplete: func(time.Duration) {},
		},
	}

	require.NoError(t, c.executeSelectSQLQuery(context.Background(), req))
	require.Nil(t, gotError, "unexpected error hook")

	var qr QueryResult
	require.NoError(t, json.Unmarshal([]byte(gotResult["text/plain"].(string)), &qr))
	require.Len(t, qr.Rows, 1)
	// Non-UTF-8 bytes keep the lossless byte-list rendering; json.Marshal
	// would otherwise silently replace them with U+FFFD.
	require.Equal(t, []any{"1", "[255 254]"}, qr.Rows[0])
}

func TestExecuteUpdateSQLQuery_Success(t *testing.T) {
	driver := &stubDriver{
		execRowsAffected: 3,
	}
	db := newStubDB(t, driver)

	c := NewController("", "")
	c.db = db

	var (
		gotResult map[string]any
		gotError  *execute.ErrorOutput
		completed bool
	)

	req := &ExecuteCodeRequest{
		Code: "UPDATE users SET name='alice' WHERE id=1",
		Hooks: ExecuteResultHook{
			OnExecuteResult: func(result map[string]any, _ int) {
				gotResult = result
			},
			OnExecuteError: func(err *execute.ErrorOutput) {
				gotError = err
			},
			OnExecuteComplete: func(time.Duration) {
				completed = true
			},
		},
	}

	require.NoError(t, c.executeUpdateSQLQuery(context.Background(), req))

	require.Nil(t, gotError, "unexpected error hook")
	require.True(t, completed, "expected completion hook to be triggered")

	raw, ok := gotResult["text/plain"]
	require.True(t, ok, "expected text/plain payload")
	var qr QueryResult
	require.NoError(t, json.Unmarshal([]byte(raw.(string)), &qr))

	require.Equal(t, []string{"affected_rows"}, qr.Columns, "unexpected columns")
	require.Len(t, qr.Rows, 1, "unexpected rows length")
	require.Len(t, qr.Rows[0], 1, "unexpected row entry length")
	require.Equal(t, float64(3), qr.Rows[0][0])
}

func TestExecuteSelectSQLQuery_MultiResultSetLifecycle(t *testing.T) {
	tests := []struct {
		name           string
		driver         *stubDriver
		wantErrName    string
		wantErrContain string
		wantColumns    []string
		wantRows       [][]any
		wantReadRows   int
	}{
		{
			name: "late error after first result set reports error without result or completion",
			driver: &stubDriver{
				columns:          []string{"c"},
				rows:             [][]driver.Value{{"row1"}},
				nextResultSetErr: errors.New("Error 1644 (45000): boom"),
			},
			wantErrName:    "RowIterationError",
			wantErrContain: "1644",
			wantReadRows:   1,
		},
		{
			name: "close error after result set reports error without result or completion",
			driver: &stubDriver{
				columns:  []string{"c"},
				rows:     [][]driver.Value{{"row1"}},
				closeErr: errors.New("close failed"),
			},
			wantErrContain: "close failed",
			wantReadRows:   1,
		},
		{
			name: "multiple result sets consume all sets and return the first",
			driver: &stubDriver{
				resultSets: []stubResultSet{
					{columns: []string{"a"}, rows: [][]driver.Value{{"first"}}},
					{columns: []string{"b"}, rows: [][]driver.Value{{"second1"}, {"second2"}}},
				},
			},
			wantColumns:  []string{"a"},
			wantRows:     [][]any{{"first"}},
			wantReadRows: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newStubDB(t, tt.driver)
			c := NewController("", "")
			c.db = db

			var (
				gotResult map[string]any
				gotError  *execute.ErrorOutput
				completed bool
			)
			req := &ExecuteCodeRequest{
				Code: "CALL p()",
				Hooks: ExecuteResultHook{
					OnExecuteResult: func(result map[string]any, _ int) {
						gotResult = result
					},
					OnExecuteError: func(err *execute.ErrorOutput) {
						gotError = err
					},
					OnExecuteComplete: func(time.Duration) {
						completed = true
					},
				},
			}

			require.NoError(t, c.executeSelectSQLQuery(context.Background(), req))
			require.Equal(t, tt.wantReadRows, tt.driver.rowsRead)
			if tt.wantErrContain != "" {
				require.NotNil(t, gotError)
				require.Contains(t, gotError.EValue, tt.wantErrContain)
				if tt.wantErrName != "" {
					require.Equal(t, tt.wantErrName, gotError.EName)
				}
				require.Nil(t, gotResult)
				require.False(t, completed)
				return
			}
			require.Nil(t, gotError)
			require.True(t, completed)
			require.Positive(t, tt.driver.nextResultSetCalls)

			var qr QueryResult
			require.NoError(t, json.Unmarshal([]byte(gotResult["text/plain"].(string)), &qr))
			require.Equal(t, tt.wantColumns, qr.Columns)
			require.Equal(t, tt.wantRows, qr.Rows)
		})
	}
}

func TestRunSQLCallWithoutResultSetCompletesEmpty(t *testing.T) {
	c := NewController("", "")
	c.db = newStubDB(t, &stubDriver{})

	var (
		gotResult map[string]any
		gotError  *execute.ErrorOutput
		completed bool
	)
	req := &ExecuteCodeRequest{
		Code: "CALL update_proc()",
		Hooks: ExecuteResultHook{
			OnExecuteInit: func(string) {},
			OnExecuteResult: func(result map[string]any, _ int) {
				gotResult = result
			},
			OnExecuteError: func(err *execute.ErrorOutput) {
				gotError = err
			},
			OnExecuteComplete: func(time.Duration) {
				completed = true
			},
		},
	}

	require.NoError(t, c.runSQL(context.Background(), req))
	require.Nil(t, gotError)
	require.True(t, completed)

	raw, ok := gotResult["text/plain"]
	require.True(t, ok, "expected text/plain payload")
	require.Equal(t, "{}", raw)

	var qr QueryResult
	require.NoError(t, json.Unmarshal([]byte(raw.(string)), &qr))
	require.Empty(t, qr.Columns)
	require.Empty(t, qr.Rows)
}

func TestRunSQLReturnsRowsForEveryRowReturningStatement(t *testing.T) {
	tests := []struct {
		code        string
		wantColumns []string
	}{
		{code: "SELECT name FROM users", wantColumns: []string{"name"}},
		{code: "-- report\nSELECT name FROM users", wantColumns: []string{"name"}},
		{code: "# report\nSELECT name FROM users", wantColumns: []string{"name"}},
		{code: "/* report */ SELECT name FROM users", wantColumns: []string{"name"}},
		{code: "/*+ report */ SELECT name FROM users", wantColumns: []string{"name"}},
		{code: "# report\nWITH u AS (SELECT name FROM users) SELECT * FROM u", wantColumns: []string{"name"}},
		{code: "WITH/* report */ u AS (SELECT name FROM users) SELECT * FROM u", wantColumns: []string{"name"}},
		{code: "\v/* report */ \f-- daily\r\n# report\nshow tables", wantColumns: []string{"name"}},
		{code: "SELECT/* report */ name FROM users", wantColumns: []string{"name"}},
		{code: "SHOW/* report */ TABLES", wantColumns: []string{"name"}},
		{code: "\vSELECT\f name FROM users", wantColumns: []string{"name"}},
		{code: "/* report */ WITH u AS (SELECT name FROM users) SELECT * FROM u", wantColumns: []string{"name"}},
		{code: "/* report */ WITH u AS (SELECT 1) UPDATE users SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "WITH/* report */ u AS (SELECT 1) UPDATE users SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "WITH u AS (SELECT 1) UPDATE users SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "WITH /* report */ u AS (SELECT 1) UPDATE users SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "WITH u AS (SELECT 1) DELETE FROM users", wantColumns: []string{"affected_rows"}},
		{code: "WITH RECURSIVE cte (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM cte WHERE n < 3) SELECT * FROM cte", wantColumns: []string{"name"}},
		{code: "WITH a AS (SELECT 1), b AS (SELECT ')') UPDATE users SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "WITH `u` AS (SELECT 1 /* ) */) DELETE FROM users", wantColumns: []string{"affected_rows"}},
		{code: "WITH u AS (SELECT ')' # )\n) SELECT * FROM u", wantColumns: []string{"name"}},
		{code: "/* report */ UPDATE users SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "SELECT*FROM users", wantColumns: []string{"name"}},
		{code: "SELECT(name)FROM users", wantColumns: []string{"name"}},
		{code: "select`name` from users", wantColumns: []string{"name"}},
		{code: "SELECT'alice'", wantColumns: []string{"name"}},
		{code: "SELECT@@version", wantColumns: []string{"name"}},
		{code: "SELECT-1", wantColumns: []string{"name"}},
		{code: "/* report */SELECT*FROM users", wantColumns: []string{"name"}},
		{code: "(SELECT name FROM users)", wantColumns: []string{"name"}},
		{code: "( /* report */ (SELECT name FROM users) UNION (TABLE users))", wantColumns: []string{"name"}},
		{code: "UPDATE`users` SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "SHOW TABLES", wantColumns: []string{"name"}},
		{code: "describe users", wantColumns: []string{"name"}},
		{code: "DESC users", wantColumns: []string{"name"}},
		{code: "EXPLAIN SELECT * FROM users", wantColumns: []string{"name"}},
		{code: "WITH u AS (SELECT name FROM users) SELECT * FROM u", wantColumns: []string{"name"}},
		{code: "TABLE users", wantColumns: []string{"name"}},
		{code: "VALUES ROW(1)", wantColumns: []string{"name"}},
		{code: "CALL p()", wantColumns: []string{"name"}},
		{code: "ANALYZE LOCAL TABLE users", wantColumns: []string{"name"}},
		{code: "CACHE INDEX t IN k", wantColumns: []string{"name"}},
		{code: "LOAD INDEX INTO CACHE t", wantColumns: []string{"name"}},
		{code: "UPDATE users SET name = 'bob'", wantColumns: []string{"affected_rows"}},
		{code: "EXECUTE stmt", wantColumns: []string{"affected_rows"}},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			c := NewController("", "")
			c.db = newStubDB(t, &stubDriver{
				columns:          []string{"name"},
				rows:             [][]driver.Value{{"alice"}},
				execRowsAffected: 1,
			})

			var gotResult map[string]any
			req := &ExecuteCodeRequest{
				Code: tt.code,
				Hooks: ExecuteResultHook{
					OnExecuteInit: func(string) {},
					OnExecuteResult: func(result map[string]any, _ int) {
						gotResult = result
					},
					OnExecuteError: func(err *execute.ErrorOutput) {
						t.Fatalf("unexpected error: %+v", err)
					},
					OnExecuteComplete: func(time.Duration) {},
				},
			}

			require.NoError(t, c.runSQL(context.Background(), req))

			var qr QueryResult
			require.NoError(t, json.Unmarshal([]byte(gotResult["text/plain"].(string)), &qr))
			require.Equal(t, tt.wantColumns, qr.Columns)
			if tt.wantColumns[0] == "name" {
				require.Equal(t, [][]any{{"alice"}}, qr.Rows)
			} else {
				require.Equal(t, [][]any{{float64(1)}}, qr.Rows)
			}
		})
	}
}

func TestReturnsRowsMySQLWhitespaceAndExecutableComments(t *testing.T) {
	// The dispatcher does not evaluate version-dependent executable comments.
	require.False(t, returnsRows("/*!40101 SELECT name FROM users */"))
	require.False(t, returnsRows("\u00a0SELECT name FROM users"))
	require.False(t, returnsRows("SELECT\u2028name FROM users"))
}

func TestReturnsRowsKeywordEndsWithTheIdentifier(t *testing.T) {
	// These are identifiers that only start like a keyword.
	for _, query := range []string{"SELECT1", "SELECT_name FROM users", "SELECT$x", "SELECTé", "SHOWS TABLES"} {
		require.False(t, returnsRows(query), query)
	}
}
