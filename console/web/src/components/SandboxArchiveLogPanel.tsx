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

import { DownloadOutlined } from '@ant-design/icons';
import { Alert, Button, Space, Tooltip, Typography, message } from 'antd';
import { useCallback, useEffect, useState } from 'react';

import { adminApi, downloadArchiveLogs, sandboxApi } from '../api/client';
import type { DiagnosticContentResponse } from '../api/types';
import { useAuth } from '../auth/AuthContext';
import { SandboxColoredLogViewer } from './SandboxColoredLogViewer';

type Props = {
  sandboxId: string;
  tenant?: string;
  autoLoad?: boolean;
  maxHeight?: number;
  /** 沙箱已销毁时归档不再变化，隐藏刷新。 */
  allowRefresh?: boolean;
};

export function SandboxArchiveLogPanel({
  sandboxId,
  tenant,
  autoLoad = true,
  maxHeight = 640,
  allowRefresh = true,
}: Props) {
  const { user } = useAuth();
  const [data, setData] = useState<DiagnosticContentResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [viewerEpoch, setViewerEpoch] = useState(0);
  const [disabledNote, setDisabledNote] = useState<string | null>(null);
  const [downloading, setDownloading] = useState(false);

  const fetchArchive = useCallback(async (options?: { pinTail?: boolean }) => {
    if (!sandboxId.trim()) return;
    if (user?.role === 'admin' && !tenant) {
      message.warning('Admins must specify a tenant to view archived logs');
      return;
    }
    setLoading(true);
    setDisabledNote(null);
    try {
      const result =
        user?.role === 'admin' && tenant
          ? await adminApi.archiveLogs(sandboxId.trim(), tenant)
          : await sandboxApi.archiveLogs(sandboxId.trim());
      setData(result);
      if (options?.pinTail ?? true) {
        setViewerEpoch((epoch) => epoch + 1);
      }
    } catch (e) {
      setData(null);
      const msg = e instanceof Error ? e.message : '加载归档失败';
      if (msg.includes('NODEAGENT') || msg.includes('DISABLED') || msg.includes('OSS')) {
        setDisabledNote(msg);
      } else {
        message.error(msg);
      }
    } finally {
      setLoading(false);
    }
  }, [sandboxId, tenant, user?.role]);

  const handleDownload = useCallback(async () => {
    if (!sandboxId.trim()) return;
    if (user?.role === 'admin' && !tenant) {
      message.warning('Admin 下载归档日志需指定 tenant');
      return;
    }
    setDownloading(true);
    try {
      await downloadArchiveLogs(
        sandboxId.trim(),
        user?.role === 'admin' && tenant ? tenant : undefined,
      );
      message.success('已开始下载归档日志');
    } catch (e) {
      message.error(e instanceof Error ? e.message : '下载归档失败');
    } finally {
      setDownloading(false);
    }
  }, [sandboxId, tenant, user?.role]);

  useEffect(() => {
    if (autoLoad && sandboxId) void fetchArchive({ pinTail: true });
  }, [autoLoad, sandboxId, fetchArchive]);

  if (disabledNote) {
    return (
      <Alert
        type="info"
        showIcon
        message="Archived logs are not enabled"
        description={
          <>
            {disabledNote}
            <Typography.Paragraph type="secondary" style={{ marginTop: 8, marginBottom: 0 }}>
              Enable node-agent in the cluster and configure read-only OSS credentials in the BFF to use archived logs. The BFF cannot centrally read file sinks. You can still use the Live Logs tab.
            </Typography.Paragraph>
          </>
        }
      />
    );
  }

  const objectKey = data?.archive?.objectKey;
  const actions = (
    <Space wrap size="small">
      {allowRefresh && (
        <Button type="primary" loading={loading} onClick={() => void fetchArchive({ pinTail: true })}>
          刷新归档
        </Button>
      )}
      <Button icon={<DownloadOutlined />} loading={downloading} onClick={() => void handleDownload()}>
        下载归档
        {data?.archive?.objectSizeBytes != null ? ` (${data.archive.objectSizeBytes} bytes)` : ''}
      </Button>
      {objectKey && (
        <Space size={4}>
          <Tooltip title={<span style={{ wordBreak: 'break-all' }}>{objectKey}</span>}>
            <Typography.Text
              type="secondary"
              style={{ cursor: 'help', borderBottom: '1px dashed rgba(0, 0, 0, 0.45)' }}
            >
              持久化日志
            </Typography.Text>
          </Tooltip>
          <Typography.Text copyable={{ text: objectKey, tooltips: ['复制 OSS 地址', '已复制'] }} />
        </Space>
      )}
    </Space>
  );

  return (
    <div>
      {data?.warnings
        ?.filter(
          (w) =>
            !w.startsWith('Source: node-agent durable store') &&
            !w.startsWith('Latest marker status:'),
        )
        .map((w) => (
          <Alert key={w} type="info" showIcon message={w} style={{ marginBottom: 8 }} />
        ))}
      {data?.truncated && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 8 }}
          message="内容已按 maxBytes 截断，请使用「下载归档」获取完整对象"
        />
      )}
      {!data && !loading && allowRefresh && (
        <Typography.Text type="secondary">Select “Refresh Archive” to load logs from node-agent storage</Typography.Text>
      )}
      {!data && !loading && !allowRefresh && (
        <Typography.Text type="secondary">暂无归档日志</Typography.Text>
      )}
      {data?.content != null ? (
        <SandboxColoredLogViewer
          content={data.content}
          maxHeight={maxHeight}
          contentKey={`archive-${viewerEpoch}`}
          toolbar={actions}
        />
      ) : (
        <div style={{ marginBottom: 12 }}>{actions}</div>
      )}
    </div>
  );
}
