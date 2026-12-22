// Copyright 2026 The OpenSandbox Authors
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

const STRIP_ANSI = /\x1b\[[0-9;]*m/g;

export type FilteredLogText = {
  text: string;
  matched: number;
  total: number;
};

/** Keep lines whose visible text contains keyword. Empty keyword returns the original text. */
export function filterLogByKeyword(content: string, keyword: string): FilteredLogText {
  const normalized = content.replace(/\r\n/g, '\n');
  const hasTrailingNewline = normalized.endsWith('\n');
  const lines = normalized.split('\n');
  if (hasTrailingNewline) lines.pop();
  const total = lines.length;
  const query = keyword.trim().toLowerCase();
  if (!query) {
    return { text: content, matched: total, total };
  }
  const matchedLines = lines.filter((line) => line.replace(STRIP_ANSI, '').toLowerCase().includes(query));
  return {
    text: matchedLines.join('\n'),
    matched: matchedLines.length,
    total,
  };
}
