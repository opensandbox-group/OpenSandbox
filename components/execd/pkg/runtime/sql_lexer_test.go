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

func TestTokenizeSQL(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []sqlToken
	}{
		{
			name:  "empty",
			input: "",
			want:  []sqlToken{{kind: sqlTokenEOF}},
		},
		{
			name:  "whitespace and word",
			input: " \t\n\r\v\fSELECT",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "line and block comments",
			input: "# hash )\n-- dash )\r\n/* block ) */ SELECT",
			want: []sqlToken{
				{kind: sqlTokenComment, text: "# hash )"},
				{kind: sqlTokenComment, text: "-- dash )\r"},
				{kind: sqlTokenComment, text: "/* block ) */"},
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "dash dash without whitespace is not a comment",
			input: "--not-comment",
			want: []sqlToken{
				{kind: sqlTokenPunct, text: "-"},
				{kind: sqlTokenPunct, text: "-"},
				{kind: sqlTokenWord, text: "not"},
				{kind: sqlTokenPunct, text: "-"},
				{kind: sqlTokenWord, text: "comment"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "trailing dash dash is not a comment",
			input: "--",
			want: []sqlToken{
				{kind: sqlTokenPunct, text: "-"},
				{kind: sqlTokenPunct, text: "-"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "dash dash followed by control character",
			input: "--\x7fcomment\nSELECT",
			want: []sqlToken{
				{kind: sqlTokenComment, text: "--\x7fcomment"},
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "optimizer hint",
			input: "/*+ MAX_EXECUTION_TIME(1000) */ SELECT",
			want: []sqlToken{
				{kind: sqlTokenOptimizerHint, text: "/*+ MAX_EXECUTION_TIME(1000) */"},
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "executable comment",
			input: "/*!40101 SELECT 1 */",
			want: []sqlToken{
				{kind: sqlTokenExecutableComment, text: "/*!40101 SELECT 1 */"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "unterminated block comment",
			input: "/* unterminated )",
			want: []sqlToken{
				{kind: sqlTokenComment, text: "/* unterminated )"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "unterminated executable comment",
			input: "/*! unterminated",
			want: []sqlToken{
				{kind: sqlTokenExecutableComment, text: "/*! unterminated"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "single and double quoted strings with escapes",
			input: `'a''b' "c""d" 'e\'f' "g\"h"`,
			want: []sqlToken{
				{kind: sqlTokenString, text: `'a''b'`},
				{kind: sqlTokenString, text: `"c""d"`},
				{kind: sqlTokenString, text: `'e\'f'`},
				{kind: sqlTokenString, text: `"g\"h"`},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "string hides parens and comment markers",
			input: "SELECT ')' FROM t",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: "')'"},
				{kind: sqlTokenWord, text: "FROM"},
				{kind: sqlTokenWord, text: "t"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "backtick identifier with doubled quote",
			input: "`a``b` `c)d`",
			want: []sqlToken{
				{kind: sqlTokenQuotedIdentifier, text: "`a``b`"},
				{kind: sqlTokenQuotedIdentifier, text: "`c)d`"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "backslash does not escape in backtick identifier",
			input: "`a\\`",
			want: []sqlToken{
				{kind: sqlTokenQuotedIdentifier, text: "`a\\`"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "numbers and digit-leading identifier",
			input: "123 1.5 .5 1e10 1E-3 0x1F 0b101 1abc",
			want: []sqlToken{
				{kind: sqlTokenNumber, text: "123"},
				{kind: sqlTokenNumber, text: "1.5"},
				{kind: sqlTokenNumber, text: ".5"},
				{kind: sqlTokenNumber, text: "1e10"},
				{kind: sqlTokenNumber, text: "1E-3"},
				{kind: sqlTokenNumber, text: "0x1F"},
				{kind: sqlTokenNumber, text: "0b101"},
				{kind: sqlTokenWord, text: "1abc"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "number with suffix does not swallow decimal or exponent",
			input: "1.INTO 1.5foo 1e+2foo",
			want: []sqlToken{
				{kind: sqlTokenNumber, text: "1."},
				{kind: sqlTokenWord, text: "INTO"},
				{kind: sqlTokenNumber, text: "1.5"},
				{kind: sqlTokenWord, text: "foo"},
				{kind: sqlTokenNumber, text: "1e+2"},
				{kind: sqlTokenWord, text: "foo"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "identifiers, unicode and punctuation",
			input: "SELECT1 SELECT_name SELECT$x SELECTé (name), @@version",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT1"},
				{kind: sqlTokenWord, text: "SELECT_name"},
				{kind: sqlTokenWord, text: "SELECT$x"},
				{kind: sqlTokenWord, text: "SELECTé"},
				{kind: sqlTokenPunct, text: "("},
				{kind: sqlTokenWord, text: "name"},
				{kind: sqlTokenPunct, text: ")"},
				{kind: sqlTokenPunct, text: ","},
				{kind: sqlTokenPunct, text: "@"},
				{kind: sqlTokenPunct, text: "@"},
				{kind: sqlTokenWord, text: "version"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "comments between tokens",
			input: "SELECT/* c */name",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenComment, text: "/* c */"},
				{kind: sqlTokenWord, text: "name"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "comments at end of input",
			input: "# hash tail",
			want: []sqlToken{
				{kind: sqlTokenComment, text: "# hash tail"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "dash comment at end of input",
			input: "-- tail",
			want: []sqlToken{
				{kind: sqlTokenComment, text: "-- tail"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "unterminated single quoted string",
			input: "SELECT 'abc",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: "'abc"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "unterminated double quoted string",
			input: "SELECT \"abc",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: "\"abc"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "unterminated backtick identifier",
			input: "SELECT `abc",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenQuotedIdentifier, text: "`abc"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "trailing backslash in string",
			input: `SELECT 'abc\`,
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: `'abc\`},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "escaped backslash before closing quote",
			input: `'a\\' 'b'`,
			want: []sqlToken{
				{kind: sqlTokenString, text: `'a\\'`},
				{kind: sqlTokenString, text: `'b'`},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "strings hide comment markers",
			input: "SELECT '-- not comment' '# hash' '/* block */'",
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: "'-- not comment'"},
				{kind: sqlTokenString, text: "'# hash'"},
				{kind: sqlTokenString, text: "'/* block */'"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "number edge cases",
			input: "1. 1e 1e+ 0x 0b2 .5e2 1.2e+3",
			want: []sqlToken{
				{kind: sqlTokenNumber, text: "1."},
				{kind: sqlTokenWord, text: "1e"},
				{kind: sqlTokenWord, text: "1e"},
				{kind: sqlTokenPunct, text: "+"},
				{kind: sqlTokenWord, text: "0x"},
				{kind: sqlTokenWord, text: "0b2"},
				{kind: sqlTokenNumber, text: ".5e2"},
				{kind: sqlTokenNumber, text: "1.2e+3"},
				{kind: sqlTokenEOF},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tokenizeSQL(tt.input))
		})
	}
}

func TestTokenizeSQLWithOptions(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		opts      sqlLexerOptions
		want      []sqlToken
		anomalous bool
	}{
		{
			name:  "default mode trailing escaped quote is complete",
			input: `SELECT '\'' INTO @x`,
			opts:  sqlLexerOptions{backslashEscapes: true},
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: `'\''`},
				{kind: sqlTokenWord, text: "INTO"},
				{kind: sqlTokenPunct, text: "@"},
				{kind: sqlTokenWord, text: "x"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:      "default mode unterminated string after escaped quote",
			input:     `SELECT '\'`,
			opts:      sqlLexerOptions{backslashEscapes: true},
			anomalous: true,
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: `'\'`},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "no backslash escapes closes string after backslash",
			input: `SELECT '\' AS p`,
			opts:  sqlLexerOptions{backslashEscapes: false},
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenString, text: `'\'`},
				{kind: sqlTokenWord, text: "AS"},
				{kind: sqlTokenWord, text: "p"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "ansi quotes treats double quote as identifier and backslash literal",
			input: `WITH "c\" AS (SELECT 1) SELECT * FROM "c\"`,
			opts:  sqlLexerOptions{backslashEscapes: true, ansiQuotes: true},
			want: []sqlToken{
				{kind: sqlTokenWord, text: "WITH"},
				{kind: sqlTokenQuotedIdentifier, text: `"c\"`},
				{kind: sqlTokenWord, text: "AS"},
				{kind: sqlTokenPunct, text: "("},
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenNumber, text: "1"},
				{kind: sqlTokenPunct, text: ")"},
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenPunct, text: "*"},
				{kind: sqlTokenWord, text: "FROM"},
				{kind: sqlTokenQuotedIdentifier, text: `"c\"`},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:  "ansi quotes double quote identifier with doubled quote",
			input: `SELECT "a""b" FROM t`,
			opts:  sqlLexerOptions{backslashEscapes: true, ansiQuotes: true},
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenQuotedIdentifier, text: `"a""b"`},
				{kind: sqlTokenWord, text: "FROM"},
				{kind: sqlTokenWord, text: "t"},
				{kind: sqlTokenEOF},
			},
		},
		{
			name:      "bare backslash outside quotes is anomalous",
			input:     `SELECT 1 \`,
			opts:      sqlLexerOptions{backslashEscapes: true},
			anomalous: true,
			want: []sqlToken{
				{kind: sqlTokenWord, text: "SELECT"},
				{kind: sqlTokenNumber, text: "1"},
				{kind: sqlTokenPunct, text: `\`},
				{kind: sqlTokenEOF},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens, anomalous := tokenizeSQLWithOptions(tt.input, tt.opts)
			require.Equal(t, tt.want, tokens)
			require.Equal(t, tt.anomalous, anomalous)
		})
	}
}
