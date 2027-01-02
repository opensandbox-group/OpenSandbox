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

type sqlTokenKind int

const (
	sqlTokenEOF sqlTokenKind = iota
	sqlTokenWord
	sqlTokenQuotedIdentifier
	sqlTokenString
	sqlTokenNumber
	sqlTokenPunct
	sqlTokenComment
	sqlTokenExecutableComment
	sqlTokenOptimizerHint
)

// sqlToken is a single MySQL lexical token. Text preserves the original bytes
// of the token, including quotes and comment delimiters.
type sqlToken struct {
	kind sqlTokenKind
	text string
}

type sqlLexerOptions struct {
	backslashEscapes bool
	// ansiQuotes models ANSI_QUOTES: double quotes delimit identifiers, where
	// a backslash is literal and a doubled quote is the only escape.
	ansiQuotes bool
}

// tokenizeSQL splits input into MySQL tokens and appends a trailing
// sqlTokenEOF using default SQL mode. It never fails: malformed strings and
// comments consume the rest of the input so the classifier degrades to the
// non-row-returning path, which lets MySQL report the syntax error.
func tokenizeSQL(input string) []sqlToken {
	tokens, _ := tokenizeSQLWithOptions(input, sqlLexerOptions{backslashEscapes: true})
	return tokens
}

// tokenizeSQLWithOptions tokenizes input under the given quote rules. The
// second result reports a lexical anomaly: a quoted token (string, quoted
// identifier or backtick identifier) reached the end of input without a
// closing delimiter, or a bare backslash appeared outside a quoted token or
// comment. The classifier uses it to decide whether the query may only be
// valid under NO_BACKSLASH_ESCAPES or ANSI_QUOTES.
func tokenizeSQLWithOptions(input string, opts sqlLexerOptions) ([]sqlToken, bool) {
	tokens := make([]sqlToken, 0, 16)
	anomalous := false
	for i := 0; i < len(input); {
		b := input[i]
		switch {
		case isSQLSpace(b):
			i++
		case b == '#':
			end := scanSQLLineComment(input, i)
			tokens = append(tokens, sqlToken{kind: sqlTokenComment, text: input[i:end]})
			i = end
		case b == '-' && i+1 < len(input) && input[i+1] == '-' &&
			i+2 < len(input) && isSQLDashCommentTerminator(input[i+2]):
			end := scanSQLLineComment(input, i)
			tokens = append(tokens, sqlToken{kind: sqlTokenComment, text: input[i:end]})
			i = end
		case b == '/' && i+1 < len(input) && input[i+1] == '*':
			end := len(input)
			if idx := strings.Index(input[i+2:], "*/"); idx >= 0 {
				end = i + 2 + idx + 2
			}
			kind := sqlTokenComment
			if i+2 < len(input) {
				switch input[i+2] {
				case '!':
					kind = sqlTokenExecutableComment
				case '+':
					kind = sqlTokenOptimizerHint
				}
			}
			tokens = append(tokens, sqlToken{kind: kind, text: input[i:end]})
			i = end
		case b == '\'' || b == '"':
			kind := sqlTokenString
			backslashEscapes := opts.backslashEscapes
			if b == '"' && opts.ansiQuotes {
				kind = sqlTokenQuotedIdentifier
				backslashEscapes = false
			}
			end, closed := scanSQLQuoted(input, i, b, backslashEscapes)
			if !closed {
				anomalous = true
			}
			tokens = append(tokens, sqlToken{kind: kind, text: input[i:end]})
			i = end
		case b == '`':
			end, closed := scanSQLQuoted(input, i, b, false)
			if !closed {
				anomalous = true
			}
			tokens = append(tokens, sqlToken{kind: sqlTokenQuotedIdentifier, text: input[i:end]})
			i = end
		case isSQLDigit(b) || (b == '.' && i+1 < len(input) && isSQLDigit(input[i+1])):
			end := scanSQLNumber(input, i)
			// MySQL permits unquoted identifiers to begin with a digit (for
			// example, 1abc), so reinterpret a numeric prefix followed by
			// identifier bytes as a single word token. Only a prefix made
			// entirely of identifier bytes can be part of such an identifier;
			// a decimal point or exponent sign terminates a real number
			// (for example, 1.INTO is Number("1.") + Word("INTO")).
			if isSQLDigit(b) && isSQLWordPrefix(input[i:end]) && end < len(input) && isSQLIdentifierByte(input[end]) {
				for end < len(input) && isSQLIdentifierByte(input[end]) {
					end++
				}
				tokens = append(tokens, sqlToken{kind: sqlTokenWord, text: input[i:end]})
			} else {
				tokens = append(tokens, sqlToken{kind: sqlTokenNumber, text: input[i:end]})
			}
			i = end
		case isSQLIdentifierByte(b):
			end := i + 1
			for end < len(input) && isSQLIdentifierByte(input[end]) {
				end++
			}
			tokens = append(tokens, sqlToken{kind: sqlTokenWord, text: input[i:end]})
			i = end
		default:
			if b == '\\' {
				anomalous = true
			}
			tokens = append(tokens, sqlToken{kind: sqlTokenPunct, text: input[i : i+1]})
			i++
		}
	}
	return append(tokens, sqlToken{kind: sqlTokenEOF}), anomalous
}

func scanSQLLineComment(input string, start int) int {
	for i := start; i < len(input); i++ {
		if input[i] == '\n' {
			return i
		}
	}
	return len(input)
}

func scanSQLQuoted(input string, start int, quote byte, backslashEscapes bool) (int, bool) {
	for i := start + 1; i < len(input); i++ {
		if backslashEscapes && input[i] == '\\' {
			i++
			continue
		}
		if input[i] != quote {
			continue
		}
		if i+1 < len(input) && input[i+1] == quote {
			i++
			continue
		}
		return i + 1, true
	}
	return len(input), false
}

func isSQLWordPrefix(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isSQLIdentifierByte(s[i]) {
			return false
		}
	}
	return true
}

func scanSQLNumber(input string, start int) int {
	if input[start] == '0' && start+1 < len(input) {
		switch input[start+1] {
		case 'x', 'X':
			if start+2 < len(input) && isSQLHexDigit(input[start+2]) {
				end := start + 2
				for end < len(input) && isSQLHexDigit(input[end]) {
					end++
				}
				return end
			}
		case 'b', 'B':
			if start+2 < len(input) && (input[start+2] == '0' || input[start+2] == '1') {
				end := start + 2
				for end < len(input) && (input[end] == '0' || input[end] == '1') {
					end++
				}
				return end
			}
		}
	}

	end := start
	if input[end] == '.' {
		end++
		for end < len(input) && isSQLDigit(input[end]) {
			end++
		}
	} else {
		for end < len(input) && isSQLDigit(input[end]) {
			end++
		}
		if end < len(input) && input[end] == '.' {
			end++
			for end < len(input) && isSQLDigit(input[end]) {
				end++
			}
		}
	}
	if end < len(input) && (input[end] == 'e' || input[end] == 'E') {
		exponent := end + 1
		if exponent < len(input) && (input[exponent] == '+' || input[exponent] == '-') {
			exponent++
		}
		if exponent < len(input) && isSQLDigit(input[exponent]) {
			end = exponent + 1
			for end < len(input) && isSQLDigit(input[end]) {
				end++
			}
		}
	}
	return end
}

func isSQLSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

func isSQLDigit(b byte) bool {
	return '0' <= b && b <= '9'
}

func isSQLHexDigit(b byte) bool {
	return isSQLDigit(b) || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

// isSQLIdentifierByte reports whether b can be part of an unquoted MySQL
// identifier, which includes every non-ASCII byte. Any other byte ends a
// keyword, with or without a space.
func isSQLIdentifierByte(b byte) bool {
	return b == '_' || b == '$' || b >= 0x80 ||
		isSQLDigit(b) || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// MySQL recognizes -- as a line comment only when followed by whitespace or a
// control character.
func isSQLDashCommentTerminator(b byte) bool {
	return b <= ' ' || b == 0x7f
}
