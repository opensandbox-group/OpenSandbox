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
		{"WITH cte AS (SELECT 1) TABLE cte", true},
		{"WITH cte AS (SELECT 1) VALUES ROW(1)", true},
		{"(WITH cte AS (SELECT 1) SELECT * FROM cte)", true},
		{"/* report */ WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"WITH /* c */ cte /* c */ ( /* c */ a /* c */ ) AS /* c */ (SELECT 1) /* c */ SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 'INTO OUTFILE') SELECT * FROM cte", true},
		{"WITH cte AS (SELECT 1) SELECT 'INTO OUTFILE'", true},
		{"WITH cte AS (SELECT 1) SELECT * FROM cte INTO OUTFILE '/tmp/x'", false},
		{"WITH cte AS (SELECT 1) SELECT * FROM cte INTO @x", false},
		{"WITH cte AS (SELECT 1) UPDATE users SET name = 'bob'", false},
		{"WITH cte AS (SELECT 1) DELETE FROM users", false},
		{"WITH cte AS (SELECT 1) /* report */ UPDATE users SET name = 'bob'", false},
		{"WITH cte AS (SELECT 1) # report\n DELETE FROM users", false},
		{"WITH cte AS (SELECT 1) INSERT INTO users VALUES (1)", false},
		{"WITH cte AS (SELECT 1) REPLACE INTO users VALUES (1)", false},
		{"WITH", false},
		{"WITH RECURSIVE", false},
		{"WITH cte AS SELECT 1", false},
		{"WITH cte SELECT 1", false},
		{"WITH cte AS (SELECT 1)", false},
		{"WITH cte AS (SELECT 1), SELECT 1", false},
		{"WITH cte AS (SELECT 1) WITH cte2 AS (SELECT 2) SELECT 1", false},
		{"WITH cte AS (SELECT 1", false},
		{"WITH cte (a AS (SELECT 1) SELECT 1", false},
		{"WITH cte (a) AS (SELECT 1) SELECT * FROM cte", true},
		{"WITH /*+ MAX_EXECUTION_TIME(1000) */ cte AS (SELECT 1) SELECT * FROM cte", true},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			require.Equal(t, tt.want, returnsRows(tt.query))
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
		{"SHOW DATABASES", true},
		{"SHOW COLUMNS FROM users", true},
		{"SHOW CREATE TABLE users", true},
		{"SHOW WARNINGS", true},
		{"SHOW ERRORS", true},
		{"SHOW STATUS LIKE 'Threads%'", true},
		{"SHOW VARIABLES", true},
		{"SHOW ENGINE INNODB STATUS", true},
		{"SHOW PROCESSLIST", true},
		{"SHOW GRANTS FOR 'u'@'%'", true},
		{"SHOW BINARY LOGS", true},
		{"SHOW REPLICA STATUS", true},
		{"SHOW TABLE STATUS FROM db", true},
		{"DESCRIBE users", true},
		{"DESC users", true},
		{"DESCRIBE SELECT * FROM users", true},
		{"DESC SELECT * FROM users", true},
		{"EXPLAIN SELECT * FROM users", true},
		{"EXPLAIN ANALYZE SELECT * FROM users", true},
		{"EXPLAIN FORMAT=JSON SELECT * FROM users", true},
		{"EXPLAIN FORMAT=TREE SELECT * FROM users", true},
		{"EXPLAIN ANALYZE FORMAT=TREE SELECT * FROM users", true},
		{"EXPLAIN FOR CONNECTION 42", true},
		{"EXPLAIN FORMAT=JSON FOR CONNECTION 42", true},
		{"EXPLAIN UPDATE users SET name = 'bob'", true},
		{"EXPLAIN DELETE FROM users", true},
		{"EXPLAIN INSERT INTO users VALUES (1)", true},
		{"EXPLAIN REPLACE INTO users VALUES (1)", true},
		{"EXPLAIN TABLE users", true},
		{"EXPLAIN WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"EXPLAIN ANALYZE WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"ANALYZE TABLE users", true},
		{"ANALYZE TABLE users UPDATE HISTOGRAM ON name", true},
		{"ANALYZE TABLE users DROP HISTOGRAM ON name", true},
		{"CHECK TABLE users", true},
		{"CHECK TABLE users FOR UPGRADE", true},
		{"CHECKSUM TABLE users", true},
		{"OPTIMIZE TABLE users", true},
		{"REPAIR TABLE users", true},
		{"HELP 'SELECT'", true},
		{"HELP contents", true},
		{"ANALYZE SELECT 1", false},
		{"CHECK users", false},
		{"CHECKSUM users", false},
		{"OPTIMIZE users", false},
		{"REPAIR users", false},
		{"HANDLER users OPEN", false},
		{"HANDLER users CLOSE", false},
		{"HANDLER users READ idx FIRST", true},
		{"HANDLER users READ idx NEXT", true},
		{"HANDLER db.users READ FIRST", true},
		{"HANDLER `users` READ NEXT", true},
		{"HANDLER users /* c */ READ /* c */ idx FIRST", true},
		{"HANDLER users /*+ MAX_EXECUTION_TIME(1000) */ READ FIRST", true},
		{"HANDLER db . `users` OPEN", false},
		{"HANDLER db . `users` READ NEXT", true},
		{"HANDLER", false},
		{"HANDLER READ", false},
		{"HANDLER db.", false},
		{"HANDLER db. READ", false},
		{"HANDLER users", false},
		{"CALL proc()", true},
		{"CALL db.proc(1, 'x')", true},
		{"XA RECOVER", true},
		{"XA RECOVER CONVERT XID", true},
		{"xa recover", true},
		{"XA START 'x'", false},
		{"XA BEGIN 'x'", false},
		{"XA END 'x'", false},
		{"XA PREPARE 'x'", false},
		{"XA COMMIT 'x'", false},
		{"XA ROLLBACK 'x'", false},
		{"EXECUTE stmt", true},
		{"EXECUTE stmt USING @a, @b", true},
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
		{"CREATE INDEX idx ON users (name)", false},
		{"ALTER TABLE users ADD COLUMN age INT", false},
		{"DROP TABLE users", false},
		{"TRUNCATE TABLE users", false},
		{"RENAME TABLE a TO b", false},
		{"SET @a = 1", false},
		{"SET NAMES utf8mb4", false},
		{"USE sandbox", false},
		{"BEGIN", false},
		{"START TRANSACTION", false},
		{"COMMIT", false},
		{"ROLLBACK", false},
		{"SAVEPOINT s", false},
		{"RELEASE SAVEPOINT s", false},
		{"ROLLBACK TO SAVEPOINT s", false},
		{"LOCK TABLES users WRITE", false},
		{"UNLOCK TABLES", false},
		{"LOCK INSTANCE FOR BACKUP", false},
		{"UNLOCK INSTANCE", false},
		{"GRANT SELECT ON *.* TO 'u'@'%'", false},
		{"REVOKE SELECT ON *.* FROM 'u'@'%'", false},
		{"CREATE USER 'u'@'%' IDENTIFIED BY 'p'", false},
		{"ALTER USER 'u'@'%' IDENTIFIED BY 'p'", false},
		{"DROP USER 'u'@'%'", false},
		{"SET PASSWORD FOR 'u'@'%' = 'p'", false},
		{"FLUSH TABLES", false},
		{"FLUSH PRIVILEGES", false},
		{"KILL 42", false},
		{"PURGE BINARY LOGS TO 'mysql-bin.010'", false},
		{"RESET MASTER", false},
		{"RESET REPLICA", false},
		{"CHANGE REPLICATION SOURCE TO SOURCE_HOST = 'h'", false},
		{"CHANGE REPLICATION FILTER REPLICATE_DO_DB = (db)", false},
		{"START REPLICA", false},
		{"STOP REPLICA", false},
		{"START GROUP_REPLICATION", false},
		{"STOP GROUP_REPLICATION", false},
		{"INSTALL PLUGIN p SONAME 'p.so'", false},
		{"UNINSTALL PLUGIN p", false},
		{"INSTALL COMPONENT 'file://comp'", false},
		{"UNINSTALL COMPONENT 'file://comp'", false},
		{"CLONE LOCAL DATA DIRECTORY '/tmp/clone'", false},
		{"IMPORT TABLE FROM '/tmp/t'", false},
		{"BINLOG 'abc'", false},
		{"CACHE INDEX t IN k", false},
		{"LOAD INDEX INTO CACHE t", false},
		{"RESET PERSIST", false},
		{"RESTART", false},
		{"SHUTDOWN", false},
		{"SIGNAL SQLSTATE '45000'", false},
		{"RESIGNAL", false},
		{"GET DIAGNOSTICS @a = NUMBER", false},
		{"DECLARE x INT", false},
		{"FETCH cur INTO @x", false},
		{"OPEN cur", false},
		{"CLOSE cur", false},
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
		{"/*!40101 SELECT 1 */", false},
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
		{"SELECT1", false},
		{"SELECT_name FROM users", false},
		{"SELECT$x", false},
		{"SELECTé", false},
		{"SHOWS TABLES", false},
		{"\u00a0SELECT name FROM users", false},
		{"SELECT\u2028name FROM users", false},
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
