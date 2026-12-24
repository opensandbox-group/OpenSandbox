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

import { Alert, Button, Form, Input, Modal, Select, Space, Table, Tooltip, Typography, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { useCallback, useEffect, useRef, useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';

import { AdminTenantSelect, ALL_TENANTS } from '../components/AdminTenantSelect';
import { SandboxStateTag, TenantTag } from '../components/SemanticTags';
import { ApiError, adminApi, sandboxApi, snapshotApi } from '../api/client';
import type { Sandbox, SandboxImageCatalogItem, Snapshot } from '../api/types';
import { useAuth } from '../auth/AuthContext';
import { formatDateTime, sandboxDisplayName } from '../utils/format';
import { ImagePreheatDialog } from './ImagePreheatDialog';
import { ImagePreheatHistoryDialog } from './ImagePreheatHistoryDialog';

function snapshotReady(row: Snapshot) {
  return row.status?.state === 'Ready' && Boolean(row.image?.trim());
}

function snapshotStateLabel(state?: string) {
  return state === 'Ready' ? 'Success' : state;
}

function snapshotCreateBody(values: { description?: string }) {
  const description = values.description?.trim();
  return description ? { description } : undefined;
}

function sandboxDetailPath(row: Snapshot, role?: string) {
  const sandboxId = row.sandboxId ?? row.sourceSandboxId;
  if (!sandboxId) return '';
  if (role === 'admin' && row.tenant) {
    return `/sandboxes/${encodeURIComponent(sandboxId)}?tenant=${encodeURIComponent(row.tenant)}`;
  }
  return `/sandboxes/${encodeURIComponent(sandboxId)}`;
}

export function SnapshotsPage() {
  const { user } = useAuth();
  const [loading, setLoading] = useState(false);
  const [items, setItems] = useState<Snapshot[]>([]);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [total, setTotal] = useState(0);
  const requestSeq = useRef(0);
  const [unavailable, setUnavailable] = useState(false);
  const [tenantErrors, setTenantErrors] = useState<
    { tenant: string; code: string; message: string }[]
  >([]);
  const [searchParams, setSearchParams] = useSearchParams();
  const [createOpen, setCreateOpen] = useState(false);
  const tenantFilter =
    user?.role === 'admin' ? searchParams.get('tenant') || ALL_TENANTS : undefined;
  const selectedTenant = tenantFilter && tenantFilter !== ALL_TENANTS ? tenantFilter : undefined;
  const [sandboxOptions, setSandboxOptions] = useState<{ label: string; value: string }[]>([]);
  const [sandboxesLoading, setSandboxesLoading] = useState(false);
  const [preheatImage, setPreheatImage] = useState<SandboxImageCatalogItem | null>(null);
  const [preheatTenant, setPreheatTenant] = useState<string | undefined>();
  const [historyImage, setHistoryImage] = useState<SandboxImageCatalogItem | null>(null);

  const openCatalogPreheat = async (row: Snapshot, kind: 'start' | 'history') => {
    if (!snapshotReady(row)) {
      message.warning('快照完成后才能预热');
      return;
    }
    if (user?.role === 'admin' && !row.tenant) {
      message.error('这条快照没有租户，无法预热');
      return;
    }
    try {
      const item =
        user?.role === 'admin'
          ? await adminApi.snapshotCatalogImage(row.id, row.tenant || '')
          : await snapshotApi.catalogImage(row.id);
      if (kind === 'start') {
        setPreheatTenant(row.tenant);
        setPreheatImage(item);
      } else {
        setHistoryImage(item);
      }
    } catch (error) {
      message.error(error instanceof Error ? error.message : '打开预热失败');
    }
  };

  const load = useCallback(async () => {
    const seq = ++requestSeq.current;
    setLoading(true);
    setUnavailable(false);
    try {
      const data =
        user?.role === 'admin'
          ? await adminApi.listSnapshots(selectedTenant, { page, pageSize })
          : await snapshotApi.list({ page: String(page), pageSize: String(pageSize) });
      if (seq !== requestSeq.current) return;
      setItems(data.items ?? []);
      setTotal(data.pagination?.totalItems ?? data.items?.length ?? 0);
      setTenantErrors(data.pagination?.tenantErrors ?? []);
    } catch (e) {
      if (seq !== requestSeq.current) return;
      if (e instanceof ApiError && (e.status === 403 || e.status === 501)) {
        setUnavailable(true);
        setItems([]);
        setTotal(0);
      } else {
        message.error(e instanceof Error ? e.message : '加载失败');
      }
    } finally {
      if (seq === requestSeq.current) setLoading(false);
    }
  }, [page, pageSize, selectedTenant, user?.role]);

  useEffect(() => {
    void load();
  }, [load]);

  useEffect(() => {
    setPage(1);
  }, [selectedTenant, user?.role]);

  useEffect(() => {
    const pending = items.some(
      (item) => item.status?.state === 'Creating' || item.status?.state === 'Deleting',
    );
    if (!pending) return;
    const timer = window.setInterval(() => {
      void load();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [items, user?.role, selectedTenant]);

  const selectAdminTenant = (tenant: string) => {
    const next = new URLSearchParams(searchParams);
    if (tenant === ALL_TENANTS) next.delete('tenant');
    else next.set('tenant', tenant);
    setSearchParams(next);
  };

  const onDelete = (id: string) => {
    Modal.confirm({
      title: 'Delete snapshot?',
      okType: 'danger',
      onOk: async () => {
        try {
          const row = items.find((item) => item.id === id);
          if (user?.role === 'admin') {
            const tenant = row?.tenant || selectedTenant;
            if (!tenant) {
              message.error('这条快照没有租户，无法删除');
              return;
            }
            await adminApi.deleteSnapshot(id, tenant);
          } else {
            await snapshotApi.remove(id);
          }
          message.success('Deleted');
          await load();
        } catch (e) {
          message.error(e instanceof Error ? e.message : 'Failed to delete');
        }
      },
    });
  };

  const loadSandboxes = async (tenant?: string) => {
    setSandboxesLoading(true);
    try {
      const data =
        user?.role === 'admin'
          ? await adminApi.sandboxes({ tenant, state: 'Running', pageSize: 200 })
          : await sandboxApi.list({ state: 'Running', pageSize: 200 });
      setSandboxOptions(
        (data.items ?? [])
          .filter((sandbox: Sandbox) => sandbox.status?.state === 'Running')
          .map((sandbox: Sandbox) => ({
            value: sandbox.id,
            label: sandboxDisplayName(sandbox),
          })),
      );
    } catch (e) {
      setSandboxOptions([]);
      message.error(e instanceof Error ? e.message : '加载沙箱失败');
    } finally {
      setSandboxesLoading(false);
    }
  };

  const openCreate = async () => {
    setSandboxOptions([]);
    setCreateOpen(true);
    if (user?.role !== 'admin' || selectedTenant) await loadSandboxes(selectedTenant);
  };

  const onCreate = async (values: { sandboxId: string; tenant?: string; description?: string }) => {
    try {
      const body = snapshotCreateBody(values);
      if (user?.role === 'admin') {
        const tenant = values.tenant || selectedTenant;
        if (!tenant) {
          message.warning('请选择租户');
          return;
        }
        await adminApi.createSnapshot(values.sandboxId.trim(), tenant, body);
      } else {
        await sandboxApi.createSnapshot(values.sandboxId.trim(), body);
      }
      message.success('快照已创建，状态会在列表里更新');
      setCreateOpen(false);
      await load();
    } catch (e) {
      message.error(e instanceof Error ? e.message : 'Failed to create');
    }
  };

  const columns: ColumnsType<Snapshot> = [
    ...(user?.role === 'admin'
      ? [
          {
            title: '租户',
            dataIndex: 'tenant',
            width: 140,
            render: (tenant: string | undefined) => <TenantTag tenant={tenant} />,
          } satisfies ColumnsType<Snapshot>[number],
        ]
      : []),
    {
      title: '快照镜像',
      dataIndex: 'image',
      onCell: () => ({ style: { whiteSpace: 'nowrap' } }),
      render: (image: string | undefined) =>
        image ? (
          <Typography.Text copyable={{ text: image }} style={{ fontSize: 13, whiteSpace: 'nowrap' }}>
            {image}
          </Typography.Text>
        ) : (
          '—'
        ),
    },
    { title: '备注', dataIndex: 'description', width: 160, render: (v) => v ?? '—' },
    {
      title: '来源沙箱',
      onCell: () => ({ style: { whiteSpace: 'nowrap' } }),
      render: (_, row) => {
        const sandboxId = row.sandboxId ?? row.sourceSandboxId;
        const path = sandboxDetailPath(row, user?.role);
        if (!sandboxId || !path) return '—';
        return <Link to={path}>{sandboxId}</Link>;
      },
    },
    {
      title: '状态',
      width: 120,
      render: (_, r) => {
        const tag = <SandboxStateTag state={snapshotStateLabel(r.status?.state)} />;
        const detail = r.status?.message?.trim();
        if (!detail) return tag;
        return (
          <Tooltip title={detail}>
            <span>{tag}</span>
          </Tooltip>
        );
      },
    },
    {
      title: 'Created At',
      dataIndex: 'createdAt',
      width: 180,
      onCell: () => ({ style: { whiteSpace: 'nowrap' } }),
      render: (v: string | undefined) => formatDateTime(v),
    },
    {
      title: '操作',
      width: 220,
      fixed: 'right',
      onCell: () => ({ style: { whiteSpace: 'nowrap' } }),
      render: (_, r) => (
        <Space size="small">
          <Button
            type="link"
            size="small"
            disabled={!snapshotReady(r)}
            title={snapshotReady(r) ? undefined : '快照完成后才能预热'}
            onClick={() => void openCatalogPreheat(r, 'start')}
          >
            节点预热
          </Button>
          <Button
            type="link"
            size="small"
            disabled={!snapshotReady(r)}
            title={snapshotReady(r) ? undefined : '快照完成后才能预热'}
            onClick={() => void openCatalogPreheat(r, 'history')}
          >
            预热历史
          </Button>
          <Button danger size="small" onClick={() => onDelete(r.id)}>
            删除
          </Button>
        </Space>
      ),
    },
  ];

  return (
    <div>
      <Space style={{ marginBottom: 16, width: '100%', justifyContent: 'space-between' }}>
        <Typography.Title level={4} style={{ margin: 0 }}>
          快照镜像历史
        </Typography.Title>
        <Space>
          {user?.role === 'admin' && (
            <AdminTenantSelect value={tenantFilter ?? ALL_TENANTS} onChange={selectAdminTenant} width={220} />
          )}
          {(user?.role === 'tenant' || user?.role === 'admin') && (
            <Button type="primary" onClick={() => void openCreate()}>
              创建快照
            </Button>
          )}
        </Space>
      </Space>

      {tenantErrors.length > 0 && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 16 }}
          message="部分租户的快照没有读到"
          description={
            <ul style={{ margin: 0, paddingLeft: 20 }}>
              {tenantErrors.map((error) => (
                <li key={error.tenant}>
                  {error.tenant}: {error.code} — {error.message}
                </li>
              ))}
            </ul>
          }
        />
      )}
      {user?.role === 'admin' && (
        <Typography.Paragraph type="secondary">
          {selectedTenant ? `当前只看租户 ${selectedTenant}。` : '当前展示全部租户。创建快照时再指定租户。'}
        </Typography.Paragraph>
      )}

      {unavailable && (
        <Typography.Paragraph type="secondary">
          The snapshot API is unavailable or not enabled for the current runtime.
        </Typography.Paragraph>
      )}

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
      <ImagePreheatDialog
        image={preheatImage}
        open={preheatImage !== null}
        isAdmin={user?.role === 'admin'}
        lockedTenant={user?.role === 'admin' ? preheatTenant : undefined}
        onClose={() => setPreheatImage(null)}
      />
      <ImagePreheatHistoryDialog
        image={historyImage}
        open={historyImage !== null}
        onClose={() => setHistoryImage(null)}
      />

      <Modal
        title="创建快照"
        open={createOpen}
        onCancel={() => setCreateOpen(false)}
        footer={null}
        destroyOnClose
      >
        <Form
          layout="vertical"
          initialValues={selectedTenant ? { tenant: selectedTenant } : undefined}
          onValuesChange={(changed) => {
            if (typeof changed.tenant === 'string' && changed.tenant) void loadSandboxes(changed.tenant);
          }}
          onFinish={onCreate}
        >
          {user?.role === 'admin' && !selectedTenant && (
            <Form.Item name="tenant" label="租户" rules={[{ required: true, message: '请选择租户' }]}>
              <AdminTenantSelect includeAll={false} onChange={() => undefined} placeholder="选择租户" />
            </Form.Item>
          )}
          <Form.Item name="sandboxId" label="沙箱" rules={[{ required: true, message: '请选择沙箱' }]}>
            <Select
              showSearch
              loading={sandboxesLoading}
              options={sandboxOptions}
              optionFilterProp="label"
              placeholder={sandboxesLoading ? '正在加载运行中的沙箱' : '选择运行中的沙箱'}
              notFoundContent="没有运行中的沙箱"
            />
          </Form.Item>
          <Form.Item name="description" label="备注（可选）">
            <Input.TextArea rows={3} placeholder="记录这次快照的用途" />
          </Form.Item>
          <Button type="primary" htmlType="submit" block>
            Create
          </Button>
        </Form>
      </Modal>
    </div>
  );
}
