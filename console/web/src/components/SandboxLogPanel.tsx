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

import { Alert, Button, Select, Space, Switch, Typography, message } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';

import { adminApi, sandboxApi } from '../api/client';
import type { DiagnosticContentResponse } from '../api/types';
import { useAuth } from '../auth/AuthContext';
import { SandboxColoredLogViewer } from './SandboxColoredLogViewer';
import { DIAGNOSTIC_SCOPES } from '../utils/format';

type Props = {
  sandboxId: string;
  /** The admin global list requires a tenant so the BFF can forward its key. */
  tenant?: string;
  defaultScope?: string;
  autoLoad?: boolean;
  maxHeight?: number;
};

export function SandboxLogPanel({
  sandboxId,
  tenant,
  defaultScope = 'container',
  autoLoad = true,
  maxHeight = 640,
}: Props) {
  const { user } = useAuth();
  const [scope, setScope] = useState(defaultScope);
  const [data, setData] = useState<DiagnosticContentResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [autoRefresh, setAutoRefresh] = useState(false);
  /** 仅在成功拉取后递增，用于 remount LazyLog；勿把 loading 写入 key，否则会 remount 两次并滚到顶部 */
  const [viewerEpoch, setViewerEpoch] = useState(0);
  const timerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);
  const requestRef = useRef(0);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const fetchLogs = useCallback(async (options?: { pinTail?: boolean }) => {
    if (!sandboxId.trim()) return;
    if (user?.role === 'admin' && !tenant) {
      message.warning('Admin 查看日志需指定 tenant');
      return;
    }
    const requestId = ++requestRef.current;
    setLoading(true);
    try {
      const result =
        user?.role === 'admin' && tenant
          ? await adminApi.diagnosticLogs(sandboxId.trim(), tenant, scope)
          : await sandboxApi.diagnosticLogs(sandboxId.trim(), scope);
      if (!mountedRef.current || requestId !== requestRef.current) return;
      setData(result);
      if (options?.pinTail) {
        setViewerEpoch((epoch) => epoch + 1);
      }
    } catch (e) {
      if (!mountedRef.current || requestId !== requestRef.current) return;
      setData(null);
      message.error(e instanceof Error ? e.message : '加载日志失败');
    } finally {
      if (mountedRef.current && requestId === requestRef.current) setLoading(false);
    }
  }, [sandboxId, scope, tenant, user?.role]);

  useEffect(() => {
    if (autoLoad && sandboxId) void fetchLogs({ pinTail: true });
  }, [autoLoad, sandboxId, scope, fetchLogs]);

  useEffect(() => {
    if (!autoRefresh) {
      if (timerRef.current) window.clearInterval(timerRef.current);
      timerRef.current = null;
      return;
    }
    timerRef.current = window.setInterval(() => void fetchLogs(), 10_000);
    return () => {
      if (timerRef.current) window.clearInterval(timerRef.current);
    };
  }, [autoRefresh, fetchLogs]);

  const toolbar = (
    <Space wrap size="small">
      <Select
        value={scope}
        onChange={setScope}
        style={{ width: 160 }}
        options={DIAGNOSTIC_SCOPES.map((s) => ({ label: s, value: s }))}
      />
      <Button type="primary" loading={loading} onClick={() => void fetchLogs({ pinTail: true })}>
        刷新
      </Button>
      <Space size="small">
        <Typography.Text type="secondary">Auto-refresh: 10s</Typography.Text>
        <Switch checked={autoRefresh} onChange={setAutoRefresh} />
      </Space>
    </Space>
  );
  const showViewer = Boolean(data) && !data?.contentUrl;

  return (
    <div>
      {data?.truncated && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 8 }}
          message="The server truncated the response. Use the CLI or increase the retention setting to retrieve the full log."
        />
      )}
      {data?.warnings?.map((w) => (
        <Alert key={w} type="warning" showIcon message={w} style={{ marginBottom: 8 }} />
      ))}
      {showViewer ? (
        <SandboxColoredLogViewer
          toolbar={toolbar}
          content={data?.content ?? ''}
          maxHeight={maxHeight}
          contentKey={`${scope}-${viewerEpoch}`}
        />
      ) : (
        <>
          <div style={{ marginBottom: 12 }}>{toolbar}</div>
          {!data && <Typography.Text type="secondary">Select “Refresh” to load logs</Typography.Text>}
          {data?.contentUrl && (
            <Space direction="vertical">
              <Alert type="info" showIcon message="Log is too large. Download it to view." />
              <Typography.Link href={data.contentUrl} target="_blank" rel="noreferrer">
                Download logs ({data.contentLength ?? '?'} bytes)
              </Typography.Link>
            </Space>
          )}
        </>
      )}
    </div>
  );
}
