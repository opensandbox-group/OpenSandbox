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
	"WITH":     true, // Parenthesized WITH queries.
	"TABLE":    true,
	"VALUES":   true,
}

// returnsRows reports whether to read a result set instead of an affected-row count.
func returnsRows(query string) bool {
	lex := sqlLexer{}
	token, query := lex.nextToken(query)
	if strings.EqualFold(token, "WITH") {
		return withReturnsRows(query)
	}
	// Only a query can be wrapped in parentheses.
	for token == "(" {
		token, query = lex.nextToken(query)
	}
	return rowReturningStatements[strings.ToUpper(token)]
}

// MySQL permits WITH before SELECT, UPDATE and DELETE. Keep the query path
// unless the token immediately after the CTE list identifies a write.
func withReturnsRows(query string) bool {
	// The session may use NO_BACKSLASH_ESCAPES. A query in either mode
	// takes precedence, but an incomplete CTE in one mode does not rule
	// out a clear UPDATE or DELETE in the other.
	write := false
	for _, lex := range [...]sqlLexer{{}, {noBackslashEscapes: true}} {
		if lex.noBackslashEscapes && !strings.Contains(query, `\`) {
			break
		}
		token := strings.ToUpper(lex.statementAfterWith(query))
		if token == "(" || rowReturningStatements[token] {
			return true
		}
		if token == "UPDATE" || token == "DELETE" {
			write = true
		}
	}
	return !write
}

type sqlLexer struct {
	noBackslashEscapes bool
}

func (lex sqlLexer) statementAfterWith(query string) string {
	name, query := lex.nextToken(query)
	if strings.EqualFold(name, "RECURSIVE") {
		name, query = lex.nextToken(query)
	}
	for {
		if name == "" || !(isSQLIdentifierByte(name[0]) || name[0] == '`' || name[0] == '"') {
			return ""
		}
		token, rest := lex.nextToken(query)
		if token == "(" { // optional column list
			token, rest = lex.tokenAfterGroup(rest)
		}
		if !strings.EqualFold(token, "AS") {
			return ""
		}
		token, rest = lex.nextToken(rest)
		if token != "(" {
			return ""
		}
		token, rest = lex.tokenAfterGroup(rest)
		if token != "," {
			return token
		}
		name, query = lex.nextToken(rest)
	}
}

// The opening parenthesis has already been consumed.
func (lex sqlLexer) tokenAfterGroup(query string) (string, string) {
	for depth := 1; depth > 0; {
		token, rest := lex.nextToken(query)
		query = rest
		switch token {
		case "":
			return "", ""
		case "(":
			depth++
		case ")":
			depth--
		}
	}
	return lex.nextToken(query)
}

const sqlWhitespace = " \t\n\r\v\f"

// nextToken skips ordinary comments and keeps quoted text opaque so
// parentheses and keywords inside it cannot affect statement routing.
func (lex sqlLexer) nextToken(query string) (string, string) {
	for {
		query = strings.TrimLeft(query, sqlWhitespace)
		switch {
		case query == "":
			return "", ""
		case strings.HasPrefix(query, "#"), startsSQLDashComment(query):
			end := strings.IndexByte(query, '\n')
			if end < 0 {
				return "", ""
			}
			query = query[end+1:]
		case strings.HasPrefix(query, "/*"):
			// Executable comments may depend on the server version. A leading
			// optimizer hint, on the other hand, is an ordinary comment.
			if strings.HasPrefix(query, "/*!") {
				return "", ""
			}
			end := strings.Index(query[2:], "*/")
			if end < 0 {
				return "", ""
			}
			query = query[end+4:]
		case isSQLIdentifierByte(query[0]):
			end := 1
			for end < len(query) && isSQLIdentifierByte(query[end]) {
				end++
			}
			return query[:end], query[end:]
		case query[0] == '\'', query[0] == '"', query[0] == '`':
			end := lex.quotedEnd(query)
			return query[:end], query[end:]
		default:
			return query[:1], query[1:]
		}
	}
}

func (lex sqlLexer) quotedEnd(query string) int {
	quote := query[0]
	for i := 1; i < len(query); i++ {
		switch {
		case query[i] == '\\' && quote != '`' && !lex.noBackslashEscapes:
			i++
		case query[i] == quote:
			if i+1 < len(query) && query[i+1] == quote {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(query)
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
