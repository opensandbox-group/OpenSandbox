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

import { Alert, Card, Empty, Select, Space, Spin, Tooltip, Typography } from 'antd';
import type { Dayjs } from 'dayjs';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Link } from 'react-router-dom';

import { ApiError, historyApi } from '../api/client';
import type { LabelStatsSeriesRow } from '../api/types';
import { useAuth } from '../auth/AuthContext';
import { AdminTenantSelect, ALL_TENANTS, tenantFilterToQuery } from '../components/AdminTenantSelect';
import { CreatedTrendChart } from '../components/CreatedTrendChart';
import { UsagePeriodFilterBar } from '../components/UsagePeriodFilterBar';
import { canUseCreatedDayBucket, labelTotalColor, labelValueTotals, visibleLabelSeries } from '../utils/createdTrend';
import { allTimeUsageRangeUtc, currentMonthRangeUtc, monthRangeToUsageQuery } from '../utils/usagePeriod';

import './LabelStatsPage.css';

function seriesTotals(series: { counts: number[] }[], width: number): number[] {
  return Array.from({ length: width }, (_, index) =>
    series.reduce((sum, row) => sum + (row.counts[index] ?? 0), 0),
  );
}

export function LabelStatsPage() {
  const { user } = useAuth();
  const isAdmin = user?.role === 'admin';
  const [tenantFilter, setTenantFilter] = useState(ALL_TENANTS);
  const [range, setRange] = useState<[Dayjs, Dayjs] | null>(() => currentMonthRangeUtc());
  const [labelKey, setLabelKey] = useState<string>();
  const [labelValue, setLabelValue] = useState<string>();
  const [keys, setKeys] = useState<string[]>([]);
  const [points, setPoints] = useState<string[]>([]);
  const [series, setSeries] = useState<LabelStatsSeriesRow[]>([]);
  const [truncated, setTruncated] = useState(false);
  const [loading, setLoading] = useState(true);
  const [historyOff, setHistoryOff] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const requestSeq = useRef(0);

  const bucketRange = range ?? allTimeUsageRangeUtc();
  const dayAllowed = canUseCreatedDayBucket(bucketRange);
  const tenantQuery = isAdmin ? tenantFilterToQuery(tenantFilter) : undefined;

  useEffect(() => {
    setLabelValue(undefined);
  }, [labelKey]);

  useEffect(() => {
    const seq = ++requestSeq.current;
    if (!dayAllowed) {
      setLoading(false);
      setError(null);
      setHistoryOff(false);
      setKeys([]);
      setSeries([]);
      setPoints([]);
      setTruncated(false);
      return;
    }
    setLoading(true);
    setError(null);
    const query = monthRangeToUsageQuery(range ?? allTimeUsageRangeUtc());
    let followUp = false;
    void (async () => {
      try {
        const resp = await historyApi.labelStats({
          ...query,
          bucket: 'day',
          ...(tenantQuery ? { tenant: tenantQuery } : {}),
          ...(labelKey ? { labelKey } : {}),
        });
        if (seq !== requestSeq.current) return;
        if (resp.enabled === false) {
          setHistoryOff(true);
          setKeys([]);
          setSeries([]);
          setPoints([]);
          return;
        }
        setHistoryOff(false);
        const nextKeys = resp.keys ?? [];
        setKeys(nextKeys);
        setLabelKey((current) => {
          const next = current && nextKeys.includes(current) ? current : nextKeys[0];
          followUp = next !== current;
          return next;
        });
        if (followUp) return;
        setPoints(resp.points ?? []);
        setSeries(resp.series ?? []);
        setTruncated(resp.truncated === true);
      } catch (e) {
        if (seq !== requestSeq.current) return;
        if (e instanceof ApiError && e.status === 503) {
          setHistoryOff(true);
          return;
        }
        setError(e instanceof Error ? e.message : '加载标签统计失败');
      } finally {
        if (seq === requestSeq.current && !followUp) setLoading(false);
      }
    })();
  }, [dayAllowed, labelKey, range, tenantQuery]);

  useEffect(() => {
    if (labelValue && series.every((row) => row.label !== labelValue)) {
      setLabelValue(undefined);
    }
  }, [labelValue, series]);

  const visible = useMemo(() => visibleLabelSeries(series, labelValue), [labelValue, series]);
  const visibleLabels = useMemo(() => visible.map((row) => row.tenant), [visible]);
  const valueTotals = useMemo(() => labelValueTotals(series, labelValue), [labelValue, series]);
  const totals = useMemo(() => seriesTotals(visible, points.length), [points.length, visible]);
  const hasCounts = totals.some((count) => count > 0);

  return (
    <div>
      <Space style={{ width: '100%', justifyContent: 'space-between', marginBottom: 16 }} align="start" wrap>
        <div>
          <Typography.Title level={4} style={{ margin: 0 }}>
            标签统计
          </Typography.Title>
          <Typography.Paragraph type="secondary" style={{ marginBottom: 0, marginTop: 4 }}>
            按创建时间按天计数。选一个标签键后，每个值是一条系列。没有这个键的沙箱不计入。
          </Typography.Paragraph>
        </div>
        {isAdmin && <AdminTenantSelect value={tenantFilter} onChange={setTenantFilter} width={220} />}
      </Space>

      {historyOff && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 16 }}
          message="历史统计未启用"
          description="需配置 BFF_HISTORY_ENABLED 与 BFF_HISTORY_DATABASE_URL。"
        />
      )}
      {error && <Alert type="error" message={error} style={{ marginBottom: 16 }} />}

      <Card style={{ marginBottom: 16 }}>
        <Space wrap>
          <UsagePeriodFilterBar
            range={range}
            onRangeChange={setRange}
            allowAllTime
            includeRollingDays
            allTimeLabel="历史累计"
          />
          <Select
            showSearch
            placeholder="标签键"
            style={{ minWidth: 180 }}
            value={labelKey}
            options={keys.map((key) => ({ value: key, label: key }))}
            onChange={setLabelKey}
            disabled={!keys.length}
          />
          <Select
            showSearch
            allowClear
            placeholder="全部值"
            style={{ minWidth: 180 }}
            value={labelValue}
            options={series.map((row) => ({ value: row.label, label: row.label }))}
            onChange={(value) => setLabelValue(value)}
            disabled={!series.length}
          />
          <Link to="/history/sandboxes">查看申请历史 →</Link>
        </Space>
        <Typography.Paragraph type="secondary" style={{ marginBottom: 0, marginTop: 12 }}>
          上方合计是当前筛选出的每个值。值超过 8 个时，图里保留前 7 个，其余并入「其他」。下拉仍可单独查看被合并的值。
          {truncated ? ' 创建数最多的 50 个值之外的部分已并入「其他」，不能再单独选出。' : ''}
          {!dayAllowed ? ' 区间超过 120 天时无法按天统计。' : ''}
        </Typography.Paragraph>
      </Card>

      <Spin spinning={loading}>
        {loading ? (
          <div style={{ minHeight: 240 }} />
        ) : !dayAllowed ? (
          <Empty description="按天统计最多 120 天，请缩短时间范围" />
        ) : !labelKey || !keys.length ? (
          <Empty description={historyOff ? '历史统计未启用' : '该区间没有带标签的沙箱'} />
        ) : !hasCounts ? (
          <Empty description="这些沙箱没有这个标签键" />
        ) : (
          <Space direction="vertical" size={16} style={{ width: '100%' }}>
            <Card title="标签指标统计">
              <div className="label-stats-totals">
                {valueTotals.map((item) => {
                  const color = labelTotalColor(item.label, visibleLabels);
                  const folded = !visibleLabels.includes(item.label);
                  const card = (
                    <Card
                      key={item.label}
                      size="small"
                      className="label-stats-total-card"
                      style={{ borderTop: `3px solid ${color}` }}
                    >
                      <div className="label-stats-total-key">{labelKey}</div>
                      <div className="label-stats-total-value">{item.label}</div>
                      <div className="label-stats-total-count" style={{ color }}>
                        {item.total}
                      </div>
                    </Card>
                  );
                  return folded ? (
                    <Tooltip key={item.label} title="此值已并入下方柱状图的「其他」">
                      {card}
                    </Tooltip>
                  ) : (
                    card
                  );
                })}
              </div>
            </Card>
            <Card title="按天统计">
              <CreatedTrendChart
                className="label-stats-chart"
                points={points}
                series={visible}
                totals={totals}
                bucket="day"
                showTotal={visible.length > 1}
              />
            </Card>
          </Space>
        )}
      </Spin>
    </div>
  );
}
