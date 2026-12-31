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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReturnsRowsQueryExpressions(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"SELECT name FROM users", true},
		{"select 1", true},
		{"SeLeCt 1", true},
		{"SELECT 1 UNION SELECT 2", true},
		{"SELECT 1 UNION ALL SELECT 2", true},
		{"SELECT 1 INTERSECT SELECT 2", true},
		{"SELECT 1 EXCEPT SELECT 2", true},
		{"(SELECT 1)", true},
		{"((SELECT 1))", true},
		{"(SELECT 1) UNION (SELECT 2)", true},
		{"(SELECT 1) INTERSECT (SELECT 2)", true},
		{"(SELECT 1) EXCEPT (SELECT 2)", true},
		{"( /* report */ (SELECT name FROM users) UNION (TABLE users))", true},
		{"(TABLE users)", true},
		{"(VALUES ROW(1))", true},
		{"TABLE users", true},
		{"TABLE users ORDER BY id LIMIT 1", true},
		{"TABLE `into`", true},
		{"VALUES ROW(1), ROW(2)", true},
		{"SELECT * FROM users FOR UPDATE", true},
		{"SELECT * FROM users LOCK IN SHARE MODE", true},
		{"SELECT 1;", true},
		{"SELECT 1; UPDATE users SET name = 'bob'", true},
		{"UPDATE users SET name = 'bob'; SELECT 1", false},
		{";", false},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query))
		})
	}
}

func TestReturnsRowsWithClause(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1), cte2 AS (SELECT 2) SELECT * FROM cte2", true},
		{"WITH RECURSIVE cte (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM cte WHERE n < 3) SELECT * FROM cte", true},
		{"WITH cte (a, b) AS (SELECT 1, 2) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT ')') SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1 /* ) */) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1 # )\n) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1 -- )\n) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1 /*!50000 ) */) SELECT * FROM cte", true},
		{"WITH `cte` AS (SELECT 1) SELECT * FROM `cte`", true},
		{"WITH \"cte\" AS (SELECT 1) SELECT * FROM \"cte\"", true},
		{"WITH cte AS (SELECT (1 + (2))) SELECT * FROM cte", true},
		{"WITH cte AS (TABLE users) SELECT * FROM cte", true},
		{"WITH cte AS (VALUES ROW(1)) SELECT * FROM cte", true},
		{"WITH cte AS (WITH inner_cte AS (SELECT 1) SELECT * FROM inner_cte) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1) (SELECT * FROM cte)", true},
		{"WITH cte AS (SELECT 1) (WITH d AS (SELECT * FROM cte) SELECT * FROM d)", true},
		{"WITH cte AS (SELECT 1) ((WITH d AS (SELECT * FROM cte) SELECT * FROM d))", true},
		{"WITH cte AS (SELECT 1) (WITH d AS (SELECT 1) UPDATE users SET name = 'x')", false},
		{"WITH cte AS (SELECT 1) (WITH d AS (SELECT * FROM cte) SELECT * FROM d) INTO @x", false},
		{"WITH 'cte' AS (SELECT 1) SELECT 1", false},
		{"WITH cte AS (SELECT 1) TABLE cte", true},
		{"WITH cte AS (SELECT 1) VALUES ROW(1)", true},
		{"(WITH cte AS (SELECT 1) SELECT * FROM cte)", true},
		{"/* report */ WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"WITH /* c */ cte /* c */ ( /* c */ a /* c */ ) AS /* c */ (SELECT 1) /* c */ SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 'INTO OUTFILE') SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1) SELECT * FROM cte INTO OUTFILE '/tmp/x'", false},
		{"WITH cte AS (SELECT 1) UPDATE users SET name = 'bob'", false},
		{"WITH cte AS (SELECT 1) DELETE FROM users", false},
		{"WITH cte AS (SELECT 1) /* report */ UPDATE users SET name = 'bob'", false},
		{"WITH cte AS (SELECT 1) # report\n DELETE FROM users", false},
		{"WITH cte AS (SELECT 1) INSERT INTO users VALUES (1)", false},
		{"WITH cte AS (SELECT 1) REPLACE INTO users VALUES (1)", false},
		{"WITH", false},
		{"WITH cte AS SELECT 1", false},
		{"WITH cte AS (SELECT 1)", false},
		{"WITH cte AS (SELECT 1) WITH cte2 AS (SELECT 2) SELECT 1", false},
		{"WITH cte AS (SELECT 1", false},
		{"WITH /*+ MAX_EXECUTION_TIME(1000) */ cte AS (SELECT 1) SELECT * FROM cte", true},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query))
		})
	}
}

func TestReturnsRowsWithClauseDeepNesting(t *testing.T) {
	const depth = 64
	query := strings.Repeat("WITH cte AS (SELECT 1) (", depth) + "SELECT 1" + strings.Repeat(")", depth)
	require.True(t, returnsRows(query))
}

func TestReturnsRowsSQLModeQuoteFallback(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  bool
	}{
		{
			name:  "no backslash escapes CTE string ending in backslash",
			query: `WITH c AS (SELECT '\' AS p) SELECT p FROM c`,
			want:  true,
		},
		{
			name:  "no backslash escapes string before INTO string literal",
			query: `SELECT '\' AS a, 'INTO' AS b`,
			want:  true,
		},
		{
			name:  "no backslash escapes SELECT INTO stays write",
			query: `SELECT '\' INTO @x`,
			want:  false,
		},
		{
			name:  "no backslash escapes CTE UPDATE stays write",
			query: `WITH c AS (SELECT '\' AS p) UPDATE users SET name = 'x'`,
			want:  false,
		},
		{
			name:  "ansi quotes double quoted identifier ending in backslash",
			query: `WITH "c\" AS (SELECT 1) SELECT * FROM "c\"`,
			want:  true,
		},
		{
			name:  "ansi quotes INTO after double quoted identifier stays write",
			query: `SELECT "a\" INTO @x`,
			want:  false,
		},
		{
			name:  "default escaped quote INTO stays write",
			query: `SELECT '\'' INTO @x`,
			want:  false,
		},
		{
			name:  "default comment hides update after string",
			query: `WITH c AS (SELECT '\' ) SELECT 1 -- ') UPDATE t SET x = 1`,
			want:  false,
		},
		{
			name:  "default valid query with backslash stays row returning",
			query: `SELECT 'a\\' AS x`,
			want:  true,
		},
		{
			name:  "ansi quotes double quote identifier followed by FROM",
			query: `SELECT "a\" FROM t`,
			want:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query), tt.query)
		})
	}
}

func TestReturnsRowsUtilityAndMaintenanceStatements(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"SHOW TABLES", true},
		{"show tables", true},
		{"SHOW STATUS LIKE 'Threads%'", true},
		{"DESCRIBE users", true},
		{"DESC users", true},
		{"EXPLAIN SELECT * FROM users", true},
		{"EXPLAIN UPDATE users SET name = 'bob'", true},
		{"EXPLAIN ANALYZE WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"ANALYZE TABLE users", true},
		{"ANALYZE NO_WRITE_TO_BINLOG TABLE users", true},
		{"analyze local table users", true},
		{"CHECK TABLE users", true},
		{"CHECKSUM TABLE users", true},
		{"OPTIMIZE TABLE users", true},
		{"OPTIMIZE NO_WRITE_TO_BINLOG TABLE users", true},
		{"OPTIMIZE LOCAL TABLE users", true},
		{"REPAIR TABLE users", true},
		{"REPAIR NO_WRITE_TO_BINLOG TABLE users", true},
		{"REPAIR LOCAL TABLE users", true},
		{"HELP 'SELECT'", true},
		{"ANALYZE SELECT 1", false},
		{"ANALYZE LOCAL users", false},
		{"CHECK users", false},
		{"CHECK NO_WRITE_TO_BINLOG TABLE users", false},
		{"CHECK LOCAL TABLE users", false},
		{"CHECKSUM users", false},
		{"CHECKSUM LOCAL TABLE users", false},
		{"OPTIMIZE users", false},
		{"REPAIR users", false},
		{"CACHE INDEX t IN k", true},
		{"LOAD INDEX INTO CACHE t", true},
		{"HANDLER users OPEN", false},
		{"HANDLER users CLOSE", false},
		{"HANDLER users READ idx FIRST", true},
		{"HANDLER db.users READ FIRST", true},
		{"HANDLER `users` READ NEXT", true},
		{"HANDLER users /* c */ READ /* c */ idx FIRST", true},
		{"HANDLER users /*+ MAX_EXECUTION_TIME(1000) */ READ FIRST", true},
		{"HANDLER db . `users` READ NEXT", true},
		{"HANDLER", false},
		{"HANDLER READ", false},
		{"HANDLER db. READ", false},
		{"HANDLER users", false},
		// CALL stays on the update path to match pre-classifier behavior (known limitation).
		{"CALL proc()", false},
		{"XA RECOVER", true},
		{"xa recover", true},
		{"XA START 'x'", false},
		{"XA COMMIT 'x'", false},
		{"EXECUTE stmt", false},
		{"EXECUTE stmt USING @a, @b", false},
		{"PREPARE stmt FROM 'SELECT 1'", false},
		{"DEALLOCATE PREPARE stmt", false},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query))
		})
	}
}

func TestReturnsRowsSelectInto(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"SELECT name FROM users INTO OUTFILE '/tmp/out'", false},
		{"SELECT name FROM users INTO DUMPFILE '/tmp/out'", false},
		{"SELECT name INTO @x FROM users", false},
		{"SELECT name FROM users FOR UPDATE INTO @x", false},
		{"SELECT name INTO @x FROM users FOR UPDATE", false},
		{"(SELECT 1 INTO @x)", false},
		{"(SELECT 1) UNION (SELECT 2 INTO @x)", false},
		{"TABLE users INTO @x", false},
		{"TABLE users ORDER BY id LIMIT 1 INTO OUTFILE '/tmp/x'", false},
		{"WITH cte AS (SELECT 1) TABLE cte INTO @x", false},
		{"SELECT * FROM (VALUES ROW(1)) AS t INTO @x", false},
		{"SELECT 'INTO OUTFILE' FROM users", true},
		{"SELECT `into` FROM users", true},
		{"SELECT @into", true},
		{"SELECT @@into", true},
		{"SELECT @@session.into", true},
		{"SELECT t.into FROM t", true},
		{"SELECT db.into()", true},
		{"SELECT db.t.into FROM db.t", true},
		{"SELECT @into, t.into FROM t", true},
		{"SELECT t /* c */ . /* c */ into FROM t", true},
		{"TABLE db.into", true},
		{"WITH c AS (SELECT 1) SELECT c.into FROM c", true},
		{"SELECT @into INTO @out", false},
		{"SELECT t.into FROM t INTO @out", false},
		{"SELECT 1.INTO @x", false},
		{"SELECT 1 /* INTO OUTFILE */", true},
		{"SELECT 1 # INTO OUTFILE\n", true},
		{"SELECT 1 -- INTO OUTFILE\n", true},
		{"SELECT 1 FROM t WHERE x IN (SELECT 2)", true},
		{"SELECT (SELECT 1) FROM t", true},
		{"VALUES ROW(1)", true},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query))
		})
	}
}

func TestReturnsRowsNonRowStatements(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"INSERT INTO users VALUES (1)", false},
		{"INSERT INTO users SELECT * FROM users", false},
		{"INSERT INTO users WITH cte AS (SELECT 1) SELECT * FROM cte", false},
		{"UPDATE users SET name = 'bob'", false},
		{"DELETE FROM users", false},
		{"REPLACE INTO users VALUES (1)", false},
		{"LOAD DATA INFILE '/tmp/x' INTO TABLE users", false},
		{"LOAD XML INFILE '/tmp/x' INTO TABLE users", false},
		{"DO 1 + 1", false},
		{"CREATE TABLE users (id INT)", false},
		{"CREATE TABLE users AS SELECT 1", false},
		{"CREATE TABLE users WITH cte AS (SELECT 1) SELECT * FROM cte", false},
		{"CREATE VIEW v AS SELECT 1", false},
		{"DROP TABLE users", false},
		{"SET @a = 1", false},
		{"USE sandbox", false},
		{"START TRANSACTION", false},
		{"COMMIT", false},
		{"LOCK TABLES users WRITE", false},
		{"GRANT SELECT ON *.* TO 'u'@'%'", false},
		{"FLUSH TABLES", false},
		{"START REPLICA", false},
		{"SIGNAL SQLSTATE '45000'", false},
		{"FETCH cur INTO @x", false},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query))
		})
	}
}

func TestReturnsRowsCommentsAndLexicalEdges(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"", false},
		{"   \t\r\n\v\f", false},
		{"/* comment only */", false},
		{"-- comment only", false},
		{"# comment only", false},
		{"# report\nSELECT 1", true},
		{"-- report\nSELECT 1", true},
		{"--\tSELECT 1", false},
		{"--report\nSELECT 1", false},
		{"/* report */ SELECT 1", true},
		{"/*+ MAX_EXECUTION_TIME(1000) */ SELECT 1", true},
		{"SELECT /*+ MAX_EXECUTION_TIME(1000) */ 1", true},
		{"/*!40101 SET @a=1 */", false},
		{"/*!50000 UPDATE users SET name = 'x' */", false},
		{"SELECT /*!40001 SQL_NO_CACHE */ * FROM users", true},
		{"SELECT 1 /*!50000 INTO OUTFILE '/tmp/x' */", true},
		{"WITH cte AS (SELECT 1) /*!50000 UPDATE users SET name = 'x' */ SELECT * FROM cte", true},
		{"SELECT 1 -- comment with )", true},
		{"SELECT 1 # comment with )", true},
		{"SELECT 1 /* comment with ) */", true},
		{"SELECT ')'", true},
		{"SELECT \")\"", true},
		{"SELECT `)`", true},
		{"\vSELECT 1", true},
		{"\fSELECT 1", true},
		{"\r\nSELECT 1", true},
		{"sHoW tAbLeS", true},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query))
		})
	}
}
