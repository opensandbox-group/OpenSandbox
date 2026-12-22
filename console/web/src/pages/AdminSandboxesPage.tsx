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

import { SearchOutlined } from '@ant-design/icons';
import { Alert, Button, Form, Input, Modal, Select, Space, Table, Typography, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { useEffect, useMemo, useState } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';

import { adminApi } from '../api/client';
import { AdminTenantSelect, ALL_TENANTS, tenantFilterToQuery } from '../components/AdminTenantSelect';
import { sandboxLabelsColumn } from '../components/SandboxLabelTags';
import { SandboxPauseResumeActions } from '../components/SandboxPauseResumeActions';
import type { Sandbox } from '../api/types';
import { consoleTagTableCellProps, SandboxStateTag, TenantTag } from '../components/SemanticTags';
import { formatDuration, SANDBOX_STATES, sandboxDisplayName } from '../utils/format';
import { sandboxShellPath } from '../utils/shellPath';

export function AdminSandboxesPage() {
  const navigate = useNavigate();
  const [loading, setLoading] = useState(false);
  const [idQuery, setIdQuery] = useState('');
  const [stateFilter, setStateFilter] = useState<string | undefined>();
  const [searchParams] = useSearchParams();
  const [tenantFilter, setTenantFilter] = useState(() => searchParams.get('tenant') || ALL_TENANTS);
  const [items, setItems] = useState<Sandbox[]>([]);
  const [tenantErrors, setTenantErrors] = useState<
    { tenant: string; code: string; message: string }[]
  >([]);
  const [snapshotTarget, setSnapshotTarget] = useState<Sandbox | null>(null);
  const [snapshotSubmitting, setSnapshotSubmitting] = useState(false);
  const [lifecycleBusyId, setLifecycleBusyId] = useState<string | null>(null);

  const load = async () => {
    setLoading(true);
    try {
      const data = await adminApi.sandboxes({
        pageSize: 200,
        state: stateFilter,
        tenant: tenantFilterToQuery(tenantFilter),
      });
      setItems(data.items ?? []);
      setTenantErrors(data.pagination?.tenantErrors ?? []);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [stateFilter, tenantFilter]);

  const runLifecycle = async (id: string, tenant: string, action: 'pause' | 'resume') => {
    setLifecycleBusyId(id);
    try {
      if (action === 'pause') await adminApi.pauseSandbox(id, tenant);
      else await adminApi.resumeSandbox(id, tenant);
      message.success(action === 'pause' ? '已提交暂停' : '已提交恢复');
      await load();
    } catch (e) {
      message.error(e instanceof Error ? e.message : action === 'pause' ? '暂停失败' : '恢复失败');
    } finally {
      setLifecycleBusyId(null);
    }
  };

  const visibleItems = useMemo(() => {
    const needle = idQuery.trim().toLowerCase();
    if (!needle) return items;
    return items.filter((item) => item.id.toLowerCase().includes(needle));
  }, [idQuery, items]);

  const columns: ColumnsType<Sandbox> = [
    {
      title: 'Name / ID',
      render: (_, r) => (
        <Link to={`/sandboxes/${r.id}?tenant=${encodeURIComponent(r.tenant ?? '')}`}>
          {sandboxDisplayName(r)}
        </Link>
      ),
    },
    {
      title: 'Tenant',
      dataIndex: 'tenant',
      width: 128,
      ellipsis: true,
      onCell: () => consoleTagTableCellProps,
      render: (t: string | undefined) => <TenantTag tenant={t} />,
    },
    sandboxLabelsColumn<Sandbox>({ records: visibleItems }),
    {
      title: 'Status',
      width: 124,
      ellipsis: true,
      onCell: () => consoleTagTableCellProps,
      render: (_, r) => <SandboxStateTag state={r.status?.state} />,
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
      title: '操作',
      key: 'actions',
      width: 360,
      fixed: 'right',
      render: (_, r) => {
        const tenant = r.tenant;
        return (
          <Space>
            <Link to={`/sandboxes/${r.id}?tenant=${encodeURIComponent(tenant ?? '')}&tab=logs`}>
              监控日志
            </Link>
            <Link
              to={`/diagnostics?sandboxId=${encodeURIComponent(r.id)}&tenant=${encodeURIComponent(tenant ?? '')}`}
            >
              Diagnostics
            </Link>
            {r.status?.state === 'Running' ? (
              <Link to={sandboxShellPath(r.id, tenant)}>Shell</Link>
            ) : (
              <Typography.Text type="secondary">Shell</Typography.Text>
            )}
            {tenant ? (
              <SandboxPauseResumeActions
                state={r.status?.state}
                busy={lifecycleBusyId === r.id}
                variant="link"
                onPause={() => runLifecycle(r.id, tenant, 'pause')}
                onResume={() => runLifecycle(r.id, tenant, 'resume')}
              />
            ) : null}
            <Button
              type="link"
              size="small"
              style={{ padding: 0 }}
              disabled={!tenant || r.status?.state !== 'Running'}
              onClick={() => setSnapshotTarget(r)}
            >
              生成快照
            </Button>
          </Space>
        );
      },
    },
  ];

  return (
    <div>
      <Typography.Title level={4}>Sandboxes (All Tenants)</Typography.Title>
      <Typography.Paragraph type="secondary">
        来自 Lifecycle 的当前沙箱列表。持久化申请记录见侧栏「沙箱 → 申请历史」。Admin 默认全部租户，可筛选单租户。
      </Typography.Paragraph>
      {tenantErrors.length > 0 && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 16 }}
          message="Some tenant upstream requests failed"
          description={
            <ul style={{ margin: 0, paddingLeft: 20 }}>
              {tenantErrors.map((e) => (
                <li key={e.tenant}>
                  {e.tenant}: {e.code} — {e.message}
                </li>
              ))}
            </ul>
          }
        />
      )}
      <Space style={{ marginBottom: 16 }}>
        <Input
          allowClear
          prefix={<SearchOutlined />}
          placeholder="搜索沙箱 ID"
          value={idQuery}
          onChange={(e) => setIdQuery(e.target.value)}
          style={{ width: 240 }}
        />
        <AdminTenantSelect value={tenantFilter} onChange={setTenantFilter} />
        <Select
          allowClear
          placeholder="Status"
          style={{ width: 160 }}
          value={stateFilter}
          onChange={setStateFilter}
          options={SANDBOX_STATES.map((s) => ({ label: s, value: s }))}
        />
      </Space>
      <Table
        rowKey="id"
        loading={loading}
        columns={columns}
        dataSource={visibleItems}
        pagination={false}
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
          {snapshotTarget
            ? `${sandboxDisplayName(snapshotTarget)} · ${snapshotTarget.tenant ?? ''}`
            : null}
        </Typography.Paragraph>
        <Form
          layout="vertical"
          onFinish={async (values: { description?: string }) => {
            if (!snapshotTarget?.tenant) return;
            setSnapshotSubmitting(true);
            try {
              const description = values.description?.trim();
              await adminApi.createSnapshot(
                snapshotTarget.id,
                snapshotTarget.tenant,
                description ? { description } : undefined,
              );
              message.success('快照已创建，镜像地址在快照镜像历史里');
              const tenant = snapshotTarget.tenant;
              setSnapshotTarget(null);
              navigate(`/snapshots?tenant=${encodeURIComponent(tenant)}`);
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
