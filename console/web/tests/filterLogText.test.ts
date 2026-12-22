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

import assert from 'node:assert/strict';
import test from 'node:test';

import { filterLogByKeyword } from '../src/utils/filterLogText.ts';

test('filterLogByKeyword keeps only lines that contain the keyword', () => {
  const content = 'INFO boot ok\nERROR disk full\ninfo retry\n';
  const filtered = filterLogByKeyword(content, 'error');
  assert.equal(filtered.matched, 1);
  assert.equal(filtered.total, 3);
  assert.equal(filtered.text, 'ERROR disk full');
});

test('filterLogByKeyword ignores ANSI codes and an empty keyword', () => {
  const content = 'plain\n\x1b[31mERROR\x1b[0m failed\n';
  assert.equal(filterLogByKeyword(content, 'error').text, '\x1b[31mERROR\x1b[0m failed');
  assert.equal(filterLogByKeyword(content, '  ').text, content);
});
