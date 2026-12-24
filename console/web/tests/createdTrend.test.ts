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

import dayjs from 'dayjs';
import utc from 'dayjs/plugin/utc.js';

import {
  canUseCreatedDayBucket,
  collapseCreatedSeries,
  createdSeriesColor,
  defaultCreatedBucket,
  labelTotalColor,
  labelValueTotals,
  visibleLabelSeries,
} from '../src/utils/createdTrend.ts';

dayjs.extend(utc);

test('month range defaults to daily buckets and a long range does not', () => {
  const month: [dayjs.Dayjs, dayjs.Dayjs] = [
    dayjs.utc('2026-10-01'),
    dayjs.utc('2026-10-31'),
  ];
  assert.equal(defaultCreatedBucket(month), 'day');
  assert.equal(canUseCreatedDayBucket(month), true);

  const quarter: [dayjs.Dayjs, dayjs.Dayjs] = [
    dayjs.utc('2026-10-01'),
    dayjs.utc('2026-12-31'),
  ];
  assert.equal(defaultCreatedBucket(quarter), 'month');
  assert.equal(canUseCreatedDayBucket(quarter), true);

  assert.equal(defaultCreatedBucket(null), 'month');
  assert.equal(canUseCreatedDayBucket(null), false);

  const allTime: [dayjs.Dayjs, dayjs.Dayjs] = [
    dayjs.utc('1970-01-01'),
    dayjs.utc('2026-10-19'),
  ];
  assert.equal(defaultCreatedBucket(allTime), 'month');
  assert.equal(canUseCreatedDayBucket(allTime), false);
});

test('more than eight tenants collapse to the top seven plus 其他', () => {
  const series = Array.from({ length: 9 }, (_, i) => ({
    tenant: `t${i}`,
    counts: [10 - i, i],
  }));
  const collapsed = collapseCreatedSeries(series);
  assert.deepEqual(
    collapsed.map((row) => row.tenant),
    ['t0', 't1', 't2', 't3', 't4', 't5', 't6', '其他'],
  );
  assert.deepEqual(collapsed[7].counts, [3 + 2, 7 + 8]);

  const eight = series.slice(0, 8);
  assert.equal(collapseCreatedSeries(eight).length, 8);
});

test('a real 其他 series in the top seven absorbs the folded tail', () => {
  const series = [
    { tenant: '其他', counts: [100] },
    ...Array.from({ length: 8 }, (_, i) => ({ tenant: `a${i}`, counts: [8 - i] })),
  ];
  const collapsed = collapseCreatedSeries(series);
  assert.deepEqual(
    collapsed.map((row) => row.tenant),
    ['其他', 'a0', 'a1', 'a2', 'a3', 'a4', 'a5'],
  );
  assert.equal(collapsed.filter((row) => row.tenant === '其他').length, 1);
  assert.deepEqual(collapsed[0].counts, [100 + 2 + 1]);
  assert.deepEqual(series[0].counts, [100]);
});

test('label value totals sum each filtered value and keep a single selected value', () => {
  const series = [
    { label: 'prod', counts: [2, 3] },
    { label: 'staging', counts: [1, 0] },
    { label: 'dev', counts: [4] },
  ];
  assert.deepEqual(labelValueTotals(series), [
    { label: 'prod', total: 5 },
    { label: 'staging', total: 1 },
    { label: 'dev', total: 4 },
  ]);
  assert.deepEqual(labelValueTotals(series, 'dev'), [{ label: 'dev', total: 4 }]);
  assert.deepEqual(labelValueTotals(series, 'missing'), []);
});

test('label total color matches a named bar and uses 其他 gray when that value is folded', () => {
  assert.equal(createdSeriesColor('其他'), '#8c8c8c');
  assert.equal(createdSeriesColor('prod'), createdSeriesColor('prod'));
  assert.notEqual(createdSeriesColor('prod'), '#8c8c8c');
  assert.equal(labelTotalColor('prod', ['prod', '其他']), createdSeriesColor('prod'));
  assert.equal(labelTotalColor('tail', ['prod', '其他']), '#8c8c8c');
  assert.equal(labelTotalColor('tail', ['tail']), createdSeriesColor('tail'));
});

test('label value filter keeps one series and skips the chart collapse', () => {
  const series = Array.from({ length: 9 }, (_, i) => ({
    label: `v${i}`,
    counts: [10 - i],
  }));
  assert.equal(visibleLabelSeries(series).length, 8);
  assert.deepEqual(visibleLabelSeries(series, 'v8'), [{ tenant: 'v8', counts: [2] }]);
  assert.deepEqual(visibleLabelSeries(series, 'missing'), []);
});
