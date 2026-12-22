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

import { PlusOutlined } from '@ant-design/icons';
import { Button, Form, Input, Modal, Select, Space, Table, Typography, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { useCallback, useEffect, useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';

import { sandboxApi } from '../api/client';
import type { Sandbox } from '../api/types';
import { sandboxLabelsColumn } from '../components/SandboxLabelTags';
import { SandboxPauseResumeActions } from '../components/SandboxPauseResumeActions';
import { SandboxStateTag } from '../components/SemanticTags';
import { formatDateTime, formatDuration, SANDBOX_STATES, sandboxDisplayName } from '../utils/format';
import { sandboxShellPath } from '../utils/shellPath';

export function SandboxListPage() {
  const navigate = useNavigate();
  const [loading, setLoading] = useState(false);
  const [stateFilter, setStateFilter] = useState<string | undefined>();
  const [items, setItems] = useState<Sandbox[]>([]);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [total, setTotal] = useState(0);
  const requestSeq = useRef(0);
  const [snapshotTarget, setSnapshotTarget] = useState<Sandbox | null>(null);
  const [snapshotSubmitting, setSnapshotSubmitting] = useState(false);
  const [lifecycleBusyId, setLifecycleBusyId] = useState<string | null>(null);

  const load = useCallback(async () => {
    const seq = ++requestSeq.current;
    setLoading(true);
    try {
      const data = await sandboxApi.list({
        page,
        pageSize,
        state: stateFilter,
      });
      if (seq !== requestSeq.current) return;
      setItems(data.items ?? []);
      setTotal(data.pagination?.totalItems ?? data.items?.length ?? 0);
    } catch (e) {
      if (seq !== requestSeq.current) return;
      message.error(e instanceof Error ? e.message : '加载失败');
    } finally {
      if (seq === requestSeq.current) setLoading(false);
    }
  }, [page, pageSize, stateFilter]);

  useEffect(() => {
    void load();
  }, [load]);

  useEffect(() => {
    setPage(1);
  }, [stateFilter]);

  const runLifecycle = async (id: string, action: 'pause' | 'resume') => {
    setLifecycleBusyId(id);
    try {
      if (action === 'pause') await sandboxApi.pause(id);
      else await sandboxApi.resume(id);
      message.success(action === 'pause' ? '已提交暂停' : '已提交恢复');
      await load();
    } catch (e) {
      message.error(e instanceof Error ? e.message : action === 'pause' ? '暂停失败' : '恢复失败');
    } finally {
      setLifecycleBusyId(null);
    }
  };

  const columns: ColumnsType<Sandbox> = [
    {
      title: 'Name / ID',
      render: (_, r) => (
        <Link to={`/sandboxes/${r.id}`}>{sandboxDisplayName(r)}</Link>
      ),
    },
    sandboxLabelsColumn<Sandbox>({ records: items }),
    {
      title: 'Status',
      dataIndex: ['status', 'state'],
      render: (s: string | undefined) => <SandboxStateTag state={s} />,
    },
    {
      title: 'Image',
      render: (_, r) => r.image?.uri ?? '—',
      ellipsis: true,
    },
    {
      title: 'Uptime',
      render: (_, r) => formatDuration(r.runtimeSummary?.wallClockSeconds),
    },
    {
      title: 'Remaining',
      render: (_, r) =>
        r.runtimeSummary?.remainingSeconds !== undefined
          ? formatDuration(r.runtimeSummary.remainingSeconds)
          : '—',
    },
    {
      title: 'Created At',
      dataIndex: 'createdAt',
      width: 200,
      render: (v: string | undefined) => formatDateTime(v),
    },
    {
      title: '操作',
      width: 280,
      render: (_, r) => (
        <Space>
          <Link to={`/sandboxes/${r.id}?tab=logs`}>日志</Link>
          {r.status?.state === 'Running' ? (
            <Link to={sandboxShellPath(r.id)}>Shell</Link>
          ) : (
            <Typography.Text type="secondary">Shell</Typography.Text>
          )}
          <SandboxPauseResumeActions
            state={r.status?.state}
            busy={lifecycleBusyId === r.id}
            variant="link"
            onPause={() => runLifecycle(r.id, 'pause')}
            onResume={() => runLifecycle(r.id, 'resume')}
          />
          <Button
            type="link"
            size="small"
            style={{ padding: 0 }}
            disabled={r.status?.state !== 'Running'}
            onClick={() => setSnapshotTarget(r)}
          >
            生成快照
          </Button>
        </Space>
      ),
    },
  ];

  return (
    <div>
      <Space style={{ marginBottom: 16, width: '100%', justifyContent: 'space-between' }}>
        <Typography.Title level={4} style={{ margin: 0 }}>
          Sandbox
        </Typography.Title>
        <Space>
          <Select
            allowClear
            placeholder="Filter by status"
            style={{ width: 180 }}
            value={stateFilter}
            onChange={setStateFilter}
            options={SANDBOX_STATES.map((s) => ({ label: s, value: s }))}
          />
          <Button onClick={() => void load()}>Refresh</Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={() => navigate('/sandboxes/new')}>
            Create Sandbox
          </Button>
        </Space>
      </Space>
      <Table
        rowKey="id"
        loading={loading}
        columns={columns}
        dataSource={items}
        pagination={{
          current: page,
          pageSize,
          total,
          showSizeChanger: true,
          onChange: (nextPage, nextPageSize) => {
            setPage(nextPage);
            setPageSize(nextPageSize);
          },
        }}
        scroll={{ x: 'max-content' }}
      />
      <Modal
        title="生成快照"
        open={snapshotTarget !== null}
        onCancel={() => setSnapshotTarget(null)}
        footer={null}
        destroyOnClose
      >
        <Typography.Paragraph type="secondary">
          {snapshotTarget ? sandboxDisplayName(snapshotTarget) : null}
        </Typography.Paragraph>
        <Form
          layout="vertical"
          onFinish={async (values: { description?: string }) => {
            if (!snapshotTarget) return;
            setSnapshotSubmitting(true);
            try {
              const description = values.description?.trim();
              await sandboxApi.createSnapshot(
                snapshotTarget.id,
                description ? { description } : undefined,
              );
              message.success('快照已创建，镜像地址在快照镜像历史里');
              setSnapshotTarget(null);
              navigate('/snapshots');
            } catch (e) {
              message.error(e instanceof Error ? e.message : '创建失败');
            } finally {
              setSnapshotSubmitting(false);
            }
          }}
        >
          <Form.Item name="description" label="备注（可选）">
            <Input.TextArea rows={3} placeholder="记录这次快照的用途" />
          </Form.Item>
          <Button type="primary" htmlType="submit" block loading={snapshotSubmitting}>
            创建
          </Button>
        </Form>
      </Modal>
    </div>
  );
}
