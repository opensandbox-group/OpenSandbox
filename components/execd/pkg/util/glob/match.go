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
//
// This code is based on or derived from doublestar
// Copyright (c) 2014 Bob Matcuk
// Licensed under MIT License
// https://github.com/bmatcuk/doublestar/blob/master/LICENSE

package glob

import (
	"path/filepath"
	"unicode/utf8"

	globutil "github.com/bmatcuk/doublestar/v4"
)

// PathMatch is filepath.Match compatible but honors doublestar semantics.
func PathMatch(pattern, name string) (bool, error) {
	return matchWithSeparator(pattern, name, filepath.Separator, true)
}

// ValidPattern reports whether pattern is well formed for PathMatch.
func ValidPattern(pattern string) bool {
	return globutil.ValidatePathPattern(pattern) && negationGroupsClosed(pattern, filepath.Separator)
}

func matchWithSeparator(pattern, name string, separator rune, validate bool) (matched bool, err error) {
	return newMatchState().doMatchWithSeparator(pattern, name, separator, validate, -1, -1, -1, -1, 0, 0, true)
}

// matchState carries per-match bookkeeping. Negated groups try every run
// length and re-enter the matcher with fresh backtracking state; memoizing
// those calls keeps patterns such as `!(a)!(a)...!(a)z` polynomial instead of
// enumerating every way to partition the name.
type matchState struct {
	memo  map[matchKey]bool
	calls int
}

type matchKey struct {
	pattern, name   string
	patIdx, nameIdx int
	startOfSegment  bool
}

func newMatchState() *matchState {
	return &matchState{}
}

//nolint:gocognit,nestif,gocyclo,maintidx
func (s *matchState) doMatchWithSeparator(pattern, name string, separator rune, validate bool, doublestarPatternBacktrack, doublestarNameBacktrack, starPatternBacktrack, starNameBacktrack, patIdx, nameIdx int, startOfSegment bool) (matched bool, err error) {
	s.calls++
	if s.memo != nil && doublestarPatternBacktrack < 0 && doublestarNameBacktrack < 0 && starPatternBacktrack < 0 && starNameBacktrack < 0 {
		// With no pending backtrack the result depends only on these inputs.
		// The memo is allocated by the first negated group, so patterns
		// without one pay nothing for it.
		key := matchKey{pattern: pattern, name: name, patIdx: patIdx, nameIdx: nameIdx, startOfSegment: startOfSegment}
		if cached, ok := s.memo[key]; ok {
			return cached, nil
		}
		defer func() {
			if err == nil {
				s.memo[key] = matched
			}
		}()
	}

	patLen := len(pattern)
	nameLen := len(name)
MATCH:
	for nameIdx < nameLen {
		if patIdx < patLen {
			op := pattern[patIdx]
			if op == '!' && (patIdx+1 >= patLen || pattern[patIdx+1] != '(') {
				// Only "!(" opens a negated group; any other '!' matches itself.
				op = 0
			}
			switch op {
			case '*':
				if patIdx++; patIdx < patLen && pattern[patIdx] == '*' {
					// doublestar - must begin with a path separator, otherwise we'll
					patIdx++
					if startOfSegment {
						if patIdx >= patLen {
							// pattern ends in `/**`: return true
							return true, nil
						}

						// doublestar must also end with a path separator, otherwise we're
						patRune, patRuneLen := utf8.DecodeRuneInString(pattern[patIdx:])
						if patRune == separator {
							patIdx += patRuneLen

							doublestarPatternBacktrack = patIdx
							doublestarNameBacktrack = nameIdx
							starPatternBacktrack = -1
							starNameBacktrack = -1
							continue
						}
					}
				}
				startOfSegment = false

				starPatternBacktrack = patIdx
				starNameBacktrack = nameIdx
				continue

			case '?':
				startOfSegment = false
				nameRune, nameRuneLen := utf8.DecodeRuneInString(name[nameIdx:])
				if nameRune == separator {
					// `?` cannot match the separator
					break
				}

				patIdx++
				nameIdx += nameRuneLen
				continue

			case '[':
				startOfSegment = false
				if patIdx++; patIdx >= patLen {
					// class didn't end
					return false, globutil.ErrBadPattern
				}
				nameRune, nameRuneLen := utf8.DecodeRuneInString(name[nameIdx:])

				matched := false
				negate := pattern[patIdx] == '!' || pattern[patIdx] == '^'
				if negate {
					patIdx++
				}

				if patIdx >= patLen || pattern[patIdx] == ']' {
					// class didn't end or empty character class
					return false, globutil.ErrBadPattern
				}

				last := utf8.MaxRune
				for patIdx < patLen && pattern[patIdx] != ']' {
					patRune, patRuneLen := utf8.DecodeRuneInString(pattern[patIdx:])
					patIdx += patRuneLen

					// match a range
					if last < utf8.MaxRune && patRune == '-' && patIdx < patLen && pattern[patIdx] != ']' {
						if separator != '\\' && pattern[patIdx] == '\\' {
							// next character is escaped
							patIdx++
						}
						patRune, patRuneLen = utf8.DecodeRuneInString(pattern[patIdx:])
						patIdx += patRuneLen

						if last <= nameRune && nameRune <= patRune {
							matched = true
							break
						}

						// didn't match range - reset `last`
						last = utf8.MaxRune
						continue
					}

					// not a range - check if the next rune is escaped
					if separator != '\\' && patRune == '\\' {
						patRune, patRuneLen = utf8.DecodeRuneInString(pattern[patIdx:])
						patIdx += patRuneLen
					}

					// check if the rune matches
					if patRune == nameRune {
						matched = true
						break
					}

					// no matches yet
					last = patRune
				}

				// Leave the class even on a mismatch, so the rest of the pattern is
				// not validated from the middle of it.
				closingIdx := findUnescapedByteIndex(pattern[patIdx:], ']', separator != '\\')
				if closingIdx == -1 {
					// no closing `]`
					return false, globutil.ErrBadPattern
				}
				patIdx += closingIdx + 1
				if matched == negate {
					break
				}

				nameIdx += nameRuneLen
				continue
			case '!':
				negateIdx := patIdx
				// begin index of (
				patIdx++
				closingIdx := findMatchedClosingBracketIndex(pattern[patIdx:], separator != '\\')
				if closingIdx == -1 {
					return false, globutil.ErrBadPattern
				}
				closingIdx += patIdx

				// The group matches a run of name within the current segment
				// that the group's pattern does not match, and the rest of the
				// pattern must still match what follows that run.
				if s.memo == nil {
					s.memo = make(map[matchKey]bool)
				}
				inner := pattern[patIdx+1 : closingIdx]
				rest := pattern[:negateIdx] + pattern[closingIdx+1:]
				segmentEnd := nameIdx
				for segmentEnd < nameLen {
					nameRune, nameRuneLen := utf8.DecodeRuneInString(name[segmentEnd:])
					if nameRune == separator {
						break
					}
					segmentEnd += nameRuneLen
				}
				for runEnd := nameIdx; ; {
					innerMatched, err := s.doMatchWithSeparator(inner, name[nameIdx:runEnd], separator, validate, -1, -1, -1, -1, 0, 0, true)
					if err != nil {
						return false, err
					}
					if !innerMatched {
						// What follows the group is inside the same segment, so a
						// `**` right after it must not cross directories.
						restMatched, err := s.doMatchWithSeparator(rest, name, separator, validate, -1, -1, -1, -1, negateIdx, runEnd, false)
						if err != nil || restMatched {
							return restMatched, err
						}
					}
					if runEnd >= segmentEnd {
						break
					}
					_, nameRuneLen := utf8.DecodeRuneInString(name[runEnd:])
					runEnd += nameRuneLen
				}
				// No run fits here; let an earlier `*` or `**` consume more.
				patIdx = negateIdx
			case '{':
				// Each alternative is matched from here with the segment state
				// at the brace, so a `**` inside it only spans directories when
				// the brace itself begins a segment.
				beforeIdx := patIdx
				patIdx++
				closingIdx := findMatchedClosingAltIndex(pattern[patIdx:], separator != '\\')
				if closingIdx == -1 {
					// no closing `}`
					return false, globutil.ErrBadPattern
				}
				closingIdx += patIdx

				for {
					commaIdx := findNextCommaIndex(pattern[patIdx:closingIdx], separator != '\\')
					if commaIdx == -1 {
						break
					}
					commaIdx += patIdx

					result, err := s.doMatchWithSeparator(pattern[:beforeIdx]+pattern[patIdx:commaIdx]+pattern[closingIdx+1:], name, separator, validate, doublestarPatternBacktrack, doublestarNameBacktrack, starPatternBacktrack, starNameBacktrack, beforeIdx, nameIdx, startOfSegment)
					if result || err != nil {
						return result, err
					}

					patIdx = commaIdx + 1
				}
				return s.doMatchWithSeparator(pattern[:beforeIdx]+pattern[patIdx:closingIdx]+pattern[closingIdx+1:], name, separator, validate, doublestarPatternBacktrack, doublestarNameBacktrack, starPatternBacktrack, starNameBacktrack, beforeIdx, nameIdx, startOfSegment)

			case '\\':
				if separator != '\\' {
					// next rune is "escaped" in the pattern - literal match
					if patIdx++; patIdx >= patLen {
						// pattern ended
						return false, globutil.ErrBadPattern
					}
				}
				fallthrough

			default:
				patRune, patRuneLen := utf8.DecodeRuneInString(pattern[patIdx:])
				nameRune, nameRuneLen := utf8.DecodeRuneInString(name[nameIdx:])
				if patRune != nameRune {
					if separator != '\\' && patIdx > 0 && pattern[patIdx-1] == '\\' {
						// if this rune was meant to be escaped, we need to move patIdx
						patIdx--
					}
					break
				}

				patIdx += patRuneLen
				nameIdx += nameRuneLen
				startOfSegment = patRune == separator
				continue
			}
		}

		if starPatternBacktrack >= 0 {
			// `*` backtrack, but only if the `name` rune isn't the separator
			nameRune, nameRuneLen := utf8.DecodeRuneInString(name[starNameBacktrack:])
			if nameRune != separator {
				starNameBacktrack += nameRuneLen
				patIdx = starPatternBacktrack
				nameIdx = starNameBacktrack
				startOfSegment = false
				continue
			}
		}

		if doublestarPatternBacktrack >= 0 {
			// `**` backtrack, advance `name` past next separator
			nameIdx = doublestarNameBacktrack
			for nameIdx < nameLen {
				nameRune, nameRuneLen := utf8.DecodeRuneInString(name[nameIdx:])
				nameIdx += nameRuneLen
				if nameRune == separator {
					doublestarNameBacktrack = nameIdx
					patIdx = doublestarPatternBacktrack
					startOfSegment = true
					continue MATCH
				}
			}
		}

		if validate && patIdx < patLen && !isValidPattern(pattern[patIdx:], separator) {
			return false, globutil.ErrBadPattern
		}
		return false, nil
	}

	if nameIdx < nameLen {
		// we reached the end of `pattern` before the end of `name`
		return false, nil
	}

	// we've reached the end of `name`; we've successfully matched if we've also
	return isZeroLengthPattern(pattern[patIdx:], separator)
}

// nolint:nakedret
func isZeroLengthPattern(pattern string, separator rune) (ret bool, err error) {
	// `/**` is a special case - a pattern such as `path/to/a/**` *should* match
	if pattern == "" || pattern == "*" || pattern == "**" || pattern == string(separator)+"**" {
		return true, nil
	}

	if pattern[0] == '*' {
		// A star matches the empty string, so only what follows it matters,
		// e.g. `*{,a}` (needed to decide whether a negated group may be empty).
		return isZeroLengthPattern(pattern[1:], separator)
	}

	if len(pattern) > 1 && pattern[0] == '!' && pattern[1] == '(' {
		// A negated group matches the empty string unless its pattern does.
		closingIdx := findMatchedClosingBracketIndex(pattern[1:], separator != '\\')
		if closingIdx == -1 {
			return false, globutil.ErrBadPattern
		}
		closingIdx++
		innerEmpty, innerErr := isZeroLengthPattern(pattern[2:closingIdx], separator)
		if innerEmpty || innerErr != nil {
			return false, innerErr
		}
		return isZeroLengthPattern(pattern[closingIdx+1:], separator)
	}

	if pattern[0] == '{' {
		closingIdx := findMatchedClosingAltIndex(pattern[1:], separator != '\\')
		if closingIdx == -1 {
			// no closing '}'
			return false, globutil.ErrBadPattern
		}
		closingIdx += 1

		patIdx := 1
		for {
			commaIdx := findNextCommaIndex(pattern[patIdx:closingIdx], separator != '\\')
			if commaIdx == -1 {
				break
			}
			commaIdx += patIdx

			ret, err = isZeroLengthPattern(pattern[patIdx:commaIdx]+pattern[closingIdx+1:], separator)
			if ret || err != nil {
				return
			}

			patIdx = commaIdx + 1
		}
		return isZeroLengthPattern(pattern[patIdx:closingIdx]+pattern[closingIdx+1:], separator)
	}

	// no luck - validate the rest of the pattern
	if !isValidPattern(pattern, separator) {
		return false, globutil.ErrBadPattern
	}
	return false, nil
}
