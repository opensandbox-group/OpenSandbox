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

import { aggregateLabelCounts, metadataMatchesLabelQuery } from '../src/utils/sandboxLabels.ts';

test('aggregateLabelCounts counts each key=value and skips blanks', () => {
  const counts = aggregateLabelCounts([
    { metadata: { env: 'prod', team: 'platform' } },
    { metadata: { env: 'prod', team: '' } },
    { metadata: { env: 'staging' } },
    { metadata: undefined },
  ]);
  assert.deepEqual(counts, [
    { key: 'env', value: 'prod', count: 2 },
    { key: 'env', value: 'staging', count: 1 },
    { key: 'team', value: 'platform', count: 1 },
  ]);
});

test('metadataMatchesLabelQuery still matches a selected key=value pair', () => {
  const metadata = { env: 'prod', team: 'platform' };
  assert.equal(metadataMatchesLabelQuery(metadata, 'env=prod'), true);
  assert.equal(metadataMatchesLabelQuery(metadata, 'env=staging'), false);
});
