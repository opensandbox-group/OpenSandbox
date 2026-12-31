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

import "strings"

// returnsRows reports whether the first statement in query returns a result
// set, so its rows are read instead of discarded.
//
// The classifier is intentionally shallow: it only needs to know the statement
// kind, not validate the full MySQL grammar. Unrecognized or malformed input
// takes the affected-rows path so MySQL can report the syntax error.
//
// MySQL executable comments (/*! ... */) are conditionally executed by the
// server based on its version, which the dispatcher cannot know. The lexer
// records them as distinct tokens and the classifier treats them as trivia,
// matching the conservative behavior of not evaluating version-gated SQL.
// Optimizer hints (/*+ ... */) are never statement syntax and are trivia too.
func returnsRows(query string) bool {
	tokens, anomalous := tokenizeSQLWithOptions(query, sqlLexerOptions{backslashEscapes: true})
	result := sqlTokensReturnRows(tokens)
	if !anomalous || strings.IndexByte(query, '\\') < 0 {
		return result
	}

	// The default lexer assumes backslash escapes and double-quoted strings. If
	// that scan is incomplete (unterminated quote or bare backslash), the query
	// may instead be valid under NO_BACKSLASH_ESCAPES or ANSI_QUOTES. Retry
	// those modes and trust only a scan that completes; prefer the row path
	// when any complete interpretation returns rows. The fallback never runs
	// for a complete default scan, so default-mode edge cases such as
	// SELECT '\'' INTO @x and WITH ... UPDATE keep their classification.
	sawComplete := false
	sawRows := false
	for _, opts := range []sqlLexerOptions{
		{backslashEscapes: false},
		{backslashEscapes: true, ansiQuotes: true},
		{backslashEscapes: false, ansiQuotes: true},
	} {
		variantTokens, variantAnomalous := tokenizeSQLWithOptions(query, opts)
		if variantAnomalous {
			continue
		}
		sawComplete = true
		if sqlTokensReturnRows(variantTokens) {
			sawRows = true
		}
	}
	if !sawComplete {
		return result
	}
	return sawRows
}

func sqlTokensReturnRows(tokens []sqlToken) bool {
	significant := significantSQLTokens(tokens)
	if len(significant) == 0 || significant[0].kind == sqlTokenEOF {
		return false
	}
	return sqlStatementReturnsRows(significant, 0)
}

// significantSQLTokens drops comments and hints while keeping strings, quoted
// identifiers and punctuation intact.
func significantSQLTokens(tokens []sqlToken) []sqlToken {
	significant := make([]sqlToken, 0, len(tokens))
	for _, token := range tokens {
		switch token.kind {
		case sqlTokenComment, sqlTokenExecutableComment, sqlTokenOptimizerHint:
			continue
		default:
			significant = append(significant, token)
		}
	}
	return significant
}

func sqlStatementReturnsRows(tokens []sqlToken, start int) bool {
	i := start
	// Parenthesized query expressions may wrap the statement keyword.
	for isSQLPunctAt(tokens, i, "(") {
		i++
	}
	keyword, ok := sqlKeywordAt(tokens, i)
	if !ok {
		return false
	}
	if keyword == "WITH" {
		return sqlWithReturnsRows(tokens, i+1)
	}
	return sqlKeywordReturnsRows(tokens, i, keyword)
}

func sqlKeywordReturnsRows(tokens []sqlToken, index int, keyword string) bool {
	switch keyword {
	case "SELECT", "TABLE", "VALUES":
		// SELECT/TABLE/VALUES ... INTO writes variables or files and returns
		// an OK packet rather than a result set.
		return !sqlStatementHasInto(tokens, index)
	case "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "HELP":
		return true
	case "ANALYZE", "OPTIMIZE", "REPAIR":
		// Optional [NO_WRITE_TO_BINLOG | LOCAL] modifier before TABLE.
		j := index + 1
		if next, ok := sqlKeywordAt(tokens, j); ok && (next == "NO_WRITE_TO_BINLOG" || next == "LOCAL") {
			j++
		}
		next, ok := sqlKeywordAt(tokens, j)
		return ok && next == "TABLE"
	case "CHECK", "CHECKSUM":
		// CHECK/CHECKSUM TABLE take no NO_WRITE_TO_BINLOG/LOCAL modifier.
		next, ok := sqlKeywordAt(tokens, index+1)
		return ok && next == "TABLE"
	case "CACHE", "LOAD":
		// CACHE INDEX and LOAD INDEX INTO CACHE report progress as a result set.
		next, ok := sqlKeywordAt(tokens, index+1)
		return ok && next == "INDEX"
	case "HANDLER":
		return sqlHandlerReturnsRows(tokens, index+1)
	case "CALL":
		// A procedure may return zero, one, or more result sets. The query
		// path returns the first result set, drains trailing result sets and
		// errors, and completes with an empty result when the call produces no
		// result set because QueryContext does not expose affected_rows.
		return true
	case "EXECUTE":
		// A prepared statement may be DML, DDL, or SELECT, so statically it is
		// not guaranteed to return rows. Keep it on the update path to preserve
		// affected_rows (and match pre-classifier behavior); EXECUTE of a
		// SELECT prepared statement is a known limitation.
		return false
	case "XA":
		// XA RECOVER reports prepared XA transactions as a result set; the
		// other XA transaction statements return an OK packet.
		next, ok := sqlKeywordAt(tokens, index+1)
		return ok && next == "RECOVER"
	default:
		return false
	}
}

// sqlWithReturnsRows skips a WITH [RECURSIVE] cte_list clause and classifies
// the statement it prefixes. MySQL permits WITH at the start of SELECT, UPDATE,
// and DELETE statements (and as a query expression prefix for TABLE/VALUES);
// WITH ... INSERT/REPLACE is not valid MySQL syntax and is treated as
// non-row-returning.
//
// A parenthesized query expression opens a new nesting level that may carry
// its own WITH clause, for example:
//
//	WITH c AS (SELECT 1) (WITH d AS (SELECT * FROM c) SELECT * FROM d)
//
// Two WITH clauses at the same level (WITH ... WITH ...) are invalid MySQL
// syntax and stay non-row-returning. Iterating rather than recursing keeps
// deeply nested input bounded by the token stream and avoids stack growth.
func sqlWithReturnsRows(tokens []sqlToken, start int) bool {
	i := start
	for {
		if keyword, ok := sqlKeywordAt(tokens, i); ok && keyword == "RECURSIVE" {
			i++
		}
		for {
			if !isSQLIdentifierAt(tokens, i) {
				return false
			}
			i++
			if isSQLPunctAt(tokens, i, "(") {
				next, ok := skipSQLBalancedParens(tokens, i)
				if !ok {
					return false
				}
				i = next
			}
			keyword, ok := sqlKeywordAt(tokens, i)
			if !ok || keyword != "AS" {
				return false
			}
			i++
			if !isSQLPunctAt(tokens, i, "(") {
				return false
			}
			next, ok := skipSQLBalancedParens(tokens, i)
			if !ok {
				return false
			}
			i = next
			if isSQLPunctAt(tokens, i, ",") {
				i++
				continue
			}
			break
		}

		// A query expression after the CTE list may itself be parenthesized.
		hadParens := false
		for isSQLPunctAt(tokens, i, "(") {
			i++
			hadParens = true
		}
		keyword, ok := sqlKeywordAt(tokens, i)
		if !ok {
			return false
		}
		switch keyword {
		case "WITH":
			if !hadParens {
				return false
			}
			i++
			continue
		case "SELECT", "TABLE", "VALUES":
			return !sqlStatementHasInto(tokens, i)
		case "UPDATE", "DELETE", "INSERT", "REPLACE":
			return false
		default:
			return false
		}
	}
}

// sqlStatementHasInto reports whether a SELECT/TABLE/VALUES statement contains
// an unquoted INTO keyword starting an INTO clause before the next statement
// terminator. Strings, quoted identifiers and comments have already been
// tokenized, so text such as 'INTO OUTFILE' cannot trigger a false positive.
// INTO is reserved in MySQL, but it can still appear as an identifier or
// variable name: qualified names allow reserved words after a period (t.into)
// and user/system variable names follow @ or @@ (@into, @@into). Skip those
// occurrences; only the remaining unquoted INTO tokens start an INTO clause.
func sqlStatementHasInto(tokens []sqlToken, start int) bool {
	for i := start; i < len(tokens); i++ {
		token := tokens[i]
		if token.kind == sqlTokenEOF {
			return false
		}
		if token.kind == sqlTokenPunct && token.text == ";" {
			return false
		}
		if keyword, ok := sqlTokenKeyword(token); ok && keyword == "INTO" {
			if i > start {
				prev := tokens[i-1]
				if prev.kind == sqlTokenPunct && (prev.text == "." || prev.text == "@") {
					continue
				}
			}
			return true
		}
	}
	return false
}

// sqlHandlerReturnsRows classifies HANDLER tbl_name {OPEN|READ|CLOSE}. Only
// READ produces a result set.
func sqlHandlerReturnsRows(tokens []sqlToken, start int) bool {
	i := start
	if !isSQLIdentifierAt(tokens, i) {
		return false
	}
	i++
	if isSQLPunctAt(tokens, i, ".") {
		i++
		if !isSQLIdentifierAt(tokens, i) {
			return false
		}
		i++
	}
	keyword, ok := sqlKeywordAt(tokens, i)
	return ok && keyword == "READ"
}

func skipSQLBalancedParens(tokens []sqlToken, openIndex int) (int, bool) {
	depth := 0
	for i := openIndex; i < len(tokens); i++ {
		token := tokens[i]
		if token.kind == sqlTokenEOF {
			break
		}
		if token.kind != sqlTokenPunct {
			continue
		}
		switch token.text {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return 0, false
}

func sqlKeywordAt(tokens []sqlToken, index int) (string, bool) {
	if index < 0 || index >= len(tokens) {
		return "", false
	}
	return sqlTokenKeyword(tokens[index])
}

func sqlTokenKeyword(token sqlToken) (string, bool) {
	if token.kind != sqlTokenWord {
		return "", false
	}
	return strings.ToUpper(token.text), true
}

func isSQLPunctAt(tokens []sqlToken, index int, text string) bool {
	return index >= 0 && index < len(tokens) &&
		tokens[index].kind == sqlTokenPunct && tokens[index].text == text
}

func isSQLIdentifierAt(tokens []sqlToken, index int) bool {
	if index < 0 || index >= len(tokens) {
		return false
	}
	token := tokens[index]
	switch token.kind {
	case sqlTokenWord, sqlTokenQuotedIdentifier:
		return true
	case sqlTokenString:
		// Under ANSI_QUOTES double-quoted literals are identifiers, and the
		// default lexer cannot know the server mode. Accept only double-quoted
		// tokens here; single-quoted strings are never identifiers.
		return len(token.text) > 0 && token.text[0] == '"'
	default:
		return false
	}
}
