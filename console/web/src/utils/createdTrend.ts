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

import type { Dayjs } from 'dayjs';

export type CreatedBucket = 'day' | 'month';

/** Inclusive UTC days at or under this stay on daily buckets by default. */
export const CREATED_TREND_AUTO_DAY_MAX = 62;

/** Daily buckets are refused above this span. */
export const CREATED_TREND_DAY_MAX = 120;

/** Named stacks before the rest fold into 其他. Eight or fewer stay as-is. */
export const CREATED_TREND_NAMED_TENANTS = 7;

/** Palette shared by created-trend bars and the label total cards. */
export const CREATED_SERIES_COLORS = [
  '#1677ff',
  '#2f54eb',
  '#722ed1',
  '#13c2c2',
  '#52c41a',
  '#fa8c16',
  '#faad14',
  '#eb2f96',
];

export const CREATED_SERIES_OTHER_COLOR = '#8c8c8c';

export function createdSeriesColor(name: string): string {
  if (name === '其他') return CREATED_SERIES_OTHER_COLOR;
  let hash = 0;
  for (let i = 0; i < name.length; i++) hash = (hash * 31 + name.charCodeAt(i)) >>> 0;
  return CREATED_SERIES_COLORS[hash % CREATED_SERIES_COLORS.length];
}

/** A value drawn as its own bar keeps that color. One folded into 其他 uses the gray bar. */
export function labelTotalColor(label: string, visibleLabels: string[]): string {
  if (visibleLabels.includes(label)) return createdSeriesColor(label);
  return createdSeriesColor('其他');
}

export interface CreatedSeriesRow {
  tenant: string;
  counts: number[];
}

export function inclusiveUtcDays(start: Dayjs, end: Dayjs): number {
  return end.utc().startOf('day').diff(start.utc().startOf('day'), 'day') + 1;
}

export function defaultCreatedBucket(range: [Dayjs, Dayjs] | null): CreatedBucket {
  if (!range) return 'month';
  return inclusiveUtcDays(range[0], range[1]) <= CREATED_TREND_AUTO_DAY_MAX ? 'day' : 'month';
}

export function canUseCreatedDayBucket(range: [Dayjs, Dayjs] | null): boolean {
  if (!range) return false;
  return inclusiveUtcDays(range[0], range[1]) <= CREATED_TREND_DAY_MAX;
}

function seriesTotal(row: CreatedSeriesRow): number {
  return row.counts.reduce((sum, count) => sum + count, 0);
}

export function labelValueTotals(
  series: { label: string; counts: number[] }[],
  labelValue?: string,
): { label: string; total: number }[] {
  const rows = labelValue ? series.filter((row) => row.label === labelValue) : series;
  return rows.map((row) => ({
    label: row.label,
    total: row.counts.reduce((sum, count) => sum + count, 0),
  }));
}

export function visibleLabelSeries(
  series: { label: string; counts: number[] }[],
  labelValue?: string,
): CreatedSeriesRow[] {
  const mapped = series.map((row) => ({ tenant: row.label, counts: row.counts }));
  if (labelValue) return mapped.filter((row) => row.tenant === labelValue);
  return collapseCreatedSeries(mapped);
}

export function collapseCreatedSeries(
  series: CreatedSeriesRow[],
  named = CREATED_TREND_NAMED_TENANTS,
): CreatedSeriesRow[] {
  const ranked = [...series].sort((a, b) => {
    const diff = seriesTotal(b) - seriesTotal(a);
    if (diff !== 0) return diff;
    return a.tenant.localeCompare(b.tenant);
  });
  if (ranked.length <= named + 1) return ranked;
  const head = ranked.slice(0, named);
  const rest = ranked.slice(named);
  const width = Math.max(0, ...ranked.map((row) => row.counts.length));
  const other = Array.from({ length: width }, (_, index) =>
    rest.reduce((sum, row) => sum + (row.counts[index] ?? 0), 0),
  );
  const existingOther = head.findIndex((row) => row.tenant === '其他');
  if (existingOther >= 0) {
    return head.map((row, index) =>
      index === existingOther
        ? {
            tenant: row.tenant,
            counts: Array.from({ length: width }, (_, slot) => (row.counts[slot] ?? 0) + other[slot]),
          }
        : row,
    );
  }
  return [...head, { tenant: '其他', counts: other }];
}
