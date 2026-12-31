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
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	_ "github.com/go-sql-driver/mysql"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
)

// QueryResult represents a SQL query response.
type QueryResult struct {
	Columns []string `json:"columns,omitempty"`
	Rows    [][]any  `json:"rows,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// runSQL executes SQL queries based on their type.
func (c *Controller) runSQL(ctx context.Context, request *ExecuteCodeRequest) error {
	request.Hooks.OnExecuteInit(uuid.New().String())
	err := c.initDB()
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "DBInitError", EValue: err.Error()})
		log.Error("sql: init db server: %v", err)
		return err
	}

	err = c.db.PingContext(ctx)
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "DBPingError", EValue: err.Error()})
		log.Error("sql: ping db server: %v", err)
		return err
	}

	if returnsRows(request.Code) {
		return c.executeSelectSQLQuery(ctx, request)
	}
	return c.executeUpdateSQLQuery(ctx, request)
}

func (c *Controller) executeSelectSQLQuery(ctx context.Context, request *ExecuteCodeRequest) error {
	startAt := time.Now()

	// The SQL runtime intentionally executes the user's submitted SQL program
	// against the sandbox-local database; no trusted query template is composed here.
	rows, err := c.db.QueryContext(ctx, request.Code) // lgtm[go/sql-injection]
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "DBQueryError", EValue: err.Error()})
		return nil
	}
	// Keep defer for early returns; database/sql Rows.Close is idempotent and
	// the explicit Close below reports errors on the success path.
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "DBQueryError", EValue: err.Error()})
		return nil
	}

	var result [][]any
	values := make([]any, len(columns))
	scanArgs := make([]any, len(columns))
	for i := range values {
		scanArgs[i] = &values[i]
	}

	for rows.Next() {
		err := rows.Scan(scanArgs...)
		if err != nil {
			request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "RowScanError", EValue: err.Error()})
			return nil
		}
		row := make([]any, len(columns))
		for i, v := range values {
			switch x := v.(type) {
			case nil:
				row[i] = nil
			case []byte:
				// MySQL's text protocol returns non-numeric columns as raw bytes.
				// Keep non-UTF-8 payloads lossless: json.Marshal would otherwise
				// silently replace invalid bytes with U+FFFD.
				if utf8.Valid(x) {
					row[i] = string(x)
				} else {
					row[i] = fmt.Sprintf("%v", x)
				}
			default:
				row[i] = fmt.Sprintf("%v", x)
			}
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "RowIterationError", EValue: err.Error()})
		return nil
	}

	// Callable statements (CALL, and multi-statement queries) may return more
	// result sets or a trailing error after the first result set. Consume the
	// rest before reporting success; the response keeps the historical
	// single-result-set shape and returns only the first result set.
	for rows.NextResultSet() {
		for rows.Next() {
		}
	}
	if err := rows.Err(); err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "RowIterationError", EValue: err.Error()})
		return nil
	}
	if err := rows.Close(); err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "RowCloseError", EValue: err.Error()})
		return nil
	}

	// A statement that produces no result set (for example a CALL that only runs
	// DML) reaches QueryContext as an OK packet with zero columns. Complete
	// normally with an empty QueryResult ({}) instead of reporting an error
	// after the database has already executed and committed the statement.
	queryResult := QueryResult{
		Columns: columns,
		Rows:    result,
	}
	bytes, err := json.Marshal(queryResult)
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "JSONMarshalError", EValue: err.Error()})
		return nil
	}
	request.Hooks.OnExecuteResult(
		map[string]any{
			"text/plain": string(bytes),
		},
		1,
	)
	request.Hooks.OnExecuteComplete(time.Since(startAt))
	return nil
}

// executeUpdateSQLQuery handles statements that do not return rows.
func (c *Controller) executeUpdateSQLQuery(ctx context.Context, request *ExecuteCodeRequest) error {
	startAt := time.Now()

	// The SQL runtime intentionally executes the user's submitted SQL program
	// against the sandbox-local database; no trusted query template is composed here.
	result, err := c.db.ExecContext(ctx, request.Code) // lgtm[go/sql-injection]
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "DBExecError", EValue: err.Error()})
		return err
	}

	affected, _ := result.RowsAffected()
	queryResult := QueryResult{
		Rows:    [][]any{{affected}},
		Columns: []string{"affected_rows"},
	}
	bytes, err := json.Marshal(queryResult)
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "JSONMarshalError", EValue: err.Error()})
		return err
	}
	request.Hooks.OnExecuteResult(
		map[string]any{
			"text/plain": string(bytes),
		},
		1,
	)
	request.Hooks.OnExecuteComplete(time.Since(startAt))
	return nil
}

// sandboxMySQLDSN is the local sandbox database. Tests point it at a closed
// port; production keeps the historical default.
var sandboxMySQLDSN = "root:@tcp(127.0.0.1:3306)/"

// initDB lazily opens the local sandbox database.
// A failed attempt closes the pool and leaves c.db nil, so a later call can
// try again. sync.Once made the first dial error permanent.
func (c *Controller) initDB() error {
	c.dbMu.Lock()
	defer c.dbMu.Unlock()
	if c.db != nil {
		return nil
	}

	db, err := sql.Open("mysql", sandboxMySQLDSN)
	if err != nil {
		return err
	}
	if err = db.Ping(); err != nil {
		_ = db.Close()
		return err
	}
	if _, err = db.Exec("CREATE DATABASE IF NOT EXISTS sandbox"); err != nil {
		_ = db.Close()
		return err
	}
	if _, err = db.Exec("USE sandbox"); err != nil {
		_ = db.Close()
		return err
	}
	c.db = db
	return nil
}
