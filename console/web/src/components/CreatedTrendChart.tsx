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

import { BarChart, LineChart } from 'echarts/charts';
import { GridComponent, LegendComponent, TooltipComponent } from 'echarts/components';
import * as echarts from 'echarts/core';
import type { EChartsCoreOption } from 'echarts/core';
import { CanvasRenderer } from 'echarts/renderers';
import 'echarts/theme/v5.js';
import { useEffect, useRef } from 'react';

import { CREATED_SERIES_COLORS, createdSeriesColor, type CreatedBucket, type CreatedSeriesRow } from '../utils/createdTrend';

echarts.use([BarChart, LineChart, GridComponent, LegendComponent, TooltipComponent, CanvasRenderer]);

/** ECharts 6 changed its default theme; the bundled v5 theme keeps this chart's existing look. */
const CHART_THEME = 'v5';

const TOTAL_COLOR = '#10239e';
/** Legend label for the total line (display only). */
const CREATED_TOTAL_LEGEND = '合计';
/** Internal series name so a label value of「合计」does not share the legend key. */
const CREATED_TOTAL_SERIES_NAME = '__created_total__';

function axisLabel(point: string, bucket: CreatedBucket): string {
  return bucket === 'day' ? point.slice(5) : point;
}

function buildOption(
  points: string[],
  series: CreatedSeriesRow[],
  totals: number[],
  bucket: CreatedBucket,
  showTotal: boolean,
  variant: 'bar' | 'line',
): EChartsCoreOption {
  const bars = series.map((row, index) =>
    variant === 'line'
      ? {
          id: `series:${index}:${row.tenant}`,
          name: row.tenant,
          type: 'line' as const,
          data: row.counts,
          symbol: 'circle',
          symbolSize: 6,
          itemStyle: { color: createdSeriesColor(row.tenant) },
        }
      : {
          id: `series:${index}:${row.tenant}`,
          name: row.tenant,
          type: 'bar' as const,
          stack: 'created',
          data: row.counts,
          barMaxWidth: 28,
          itemStyle: { color: createdSeriesColor(row.tenant) },
          emphasis: { focus: 'series' as const },
        },
  );
  const line = showTotal
    ? [
        {
          id: 'created-total',
          name: CREATED_TOTAL_SERIES_NAME,
          type: 'line' as const,
          data: totals,
          symbol: 'circle',
          symbolSize: 7,
          z: 3,
          itemStyle: { color: TOTAL_COLOR },
          lineStyle: { width: 2, color: TOTAL_COLOR },
        },
      ]
    : [];
  return {
    color: CREATED_SERIES_COLORS,
    tooltip: { trigger: 'axis', axisPointer: { type: variant === 'line' ? 'line' : 'shadow' } },
    legend: {
      type: 'scroll',
      top: 0,
      formatter: (name: string) => (name === CREATED_TOTAL_SERIES_NAME ? CREATED_TOTAL_LEGEND : name),
    },
    grid: { left: 48, right: 16, top: 48, bottom: 28 },
    xAxis: {
      type: 'category',
      data: points,
      axisLabel: {
        formatter: (value: string) => axisLabel(value, bucket),
        hideOverlap: true,
      },
    },
    yAxis: {
      type: 'value',
      name: '创建数',
      minInterval: 1,
    },
    series: [...bars, ...line],
  };
}

export function CreatedTrendChart({
  points,
  series,
  totals,
  bucket,
  showTotal,
  variant = 'bar',
  className = 'overview-trend-chart',
}: {
  points: string[];
  series: CreatedSeriesRow[];
  totals: number[];
  bucket: CreatedBucket;
  showTotal: boolean;
  variant?: 'bar' | 'line';
  className?: string;
}) {
  const hostRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const host = hostRef.current;
    if (!host) return;
    const chart = echarts.init(host, CHART_THEME);
    chart.setOption(buildOption(points, series, totals, bucket, showTotal, variant));
    if (showTotal) {
      chart.on('legendselectchanged', (raw: unknown) => {
        const selected = (raw as { selected?: Record<string, boolean> }).selected ?? {};
        const next = points.map((_, index) =>
          series.reduce((sum, row) => {
            if (selected[row.tenant] === false) return sum;
            return sum + (row.counts[index] ?? 0);
          }, 0),
        );
        chart.setOption({ series: [{ id: 'created-total', data: next }] });
      });
    }
    const observer = new ResizeObserver(() => chart.resize());
    observer.observe(host);
    return () => {
      observer.disconnect();
      chart.dispose();
    };
  }, [bucket, points, series, showTotal, totals, variant]);

  return <div ref={hostRef} className={className} />;
}
