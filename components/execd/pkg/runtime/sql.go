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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
)

// QueryResult represents a SQL query response.
type QueryResult struct {
	Columns []string `json:"columns,omitempty"`
	Rows    [][]any  `json:"rows"`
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
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		request.Hooks.OnExecuteError(&execute.ErrorOutput{EName: "DBQueryError", EValue: err.Error()})
		return nil
	}

	result := [][]any{} // not nil, so that no rows is written as []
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

// rowReturningStatements are the MySQL statements that answer with a result
// set rather than an affected-row count.
var rowReturningStatements = map[string]bool{
	"SELECT":   true,
	"SHOW":     true,
	"DESCRIBE": true,
	"DESC":     true,
	"EXPLAIN":  true,
	"WITH":     true,
	"TABLE":    true,
	"VALUES":   true,
}

// returnsRows reports whether query's first keyword starts a statement that
// returns rows, so its result set is read instead of discarded.
func returnsRows(query string) bool {
	// Preserve the routing of WITH statements whether or not they contain
	// comments; distinguishing CTE queries from CTE updates is separate.
	return rowReturningStatements[firstSQLKeyword(query)]
}

const sqlWhitespace = " \t\n\r\v\f"

func firstSQLKeyword(query string) string {
	for {
		query = strings.TrimLeft(query, sqlWhitespace)
		switch {
		case strings.HasPrefix(query, "#"), startsSQLDashComment(query):
			end := strings.IndexByte(query, '\n')
			if end < 0 {
				return ""
			}
			query = query[end+1:]
		case strings.HasPrefix(query, "/*"):
			// Executable comments may depend on the server version. A leading
			// optimizer hint, on the other hand, is an ordinary comment.
			if strings.HasPrefix(query, "/*!") {
				return ""
			}
			end := strings.Index(query[2:], "*/")
			if end < 0 {
				return ""
			}
			query = query[end+4:]
		case strings.HasPrefix(query, "("):
			// Only a query can be wrapped in parentheses.
			query = query[1:]
		default:
			end := 0
			for end < len(query) && isSQLIdentifierByte(query[end]) {
				end++
			}
			return strings.ToUpper(query[:end])
		}
	}
}

// isSQLIdentifierByte reports whether b can be part of an unquoted MySQL
// identifier, which includes every non-ASCII character. Any other byte ends a
// keyword, with or without a space.
func isSQLIdentifierByte(b byte) bool {
	return b == '_' || b == '$' || b >= 0x80 ||
		'0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// MySQL recognizes -- as a line comment only when followed by whitespace or a control character.
func startsSQLDashComment(query string) bool {
	return strings.HasPrefix(query, "--") && len(query) > 2 &&
		(query[2] <= ' ' || query[2] == 0x7f)
}

// sandboxMySQLDSN is the local sandbox database. Tests point it at a closed
// port; production keeps the historical default.
var sandboxMySQLDSN = "root:@tcp(127.0.0.1:3306)/"

// sandboxDatabase is the database every SQL run uses.
const sandboxDatabase = "sandbox"

// initDB lazily opens the local sandbox database.
// A failed attempt closes the pool and leaves c.db nil, so a later call can
// try again. sync.Once made the first dial error permanent.
func (c *Controller) initDB() error {
	c.dbMu.Lock()
	defer c.dbMu.Unlock()
	if c.db != nil {
		return nil
	}

	if err := createSandboxDatabase(sandboxMySQLDSN); err != nil {
		return err
	}

	cfg, err := mysql.ParseDSN(sandboxMySQLDSN)
	if err != nil {
		return err
	}
	// Name the database in the DSN rather than running USE, which would only
	// apply to the one pooled connection it ran on.
	cfg.DBName = sandboxDatabase
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return err
	}
	if err = db.Ping(); err != nil {
		_ = db.Close()
		return err
	}
	c.db = db
	return nil
}

// createSandboxDatabase creates the sandbox database if it is missing. It
// connects without a default database, since the one it creates may not
// exist yet.
func createSandboxDatabase(dsn string) error {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec("CREATE DATABASE IF NOT EXISTS " + sandboxDatabase)
	return err
}
