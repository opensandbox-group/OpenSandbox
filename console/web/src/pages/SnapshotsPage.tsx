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

import { Button, Form, Input, Modal, Space, Table, Typography, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { useCallback, useEffect, useRef, useState } from 'react';

import { SandboxStateTag } from '../components/SemanticTags';
import { ApiError, adminApi, sandboxApi, snapshotApi } from '../api/client';
import type { SandboxImageCatalogItem, Snapshot } from '../api/types';
import { useAuth } from '../auth/AuthContext';
import { formatDateTime } from '../utils/format';
import { ImagePreheatDialog } from './ImagePreheatDialog';

function snapshotUnavailable(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 403 || error.status === 404 || error.status === 501);
}

const POLL_INTERVAL_MS = 2_000;
const POLL_TIMEOUT_MS = 300_000;

// A newly requested snapshot may not yet appear on the current page.
function SnapshotProgress({
  id,
  tenant,
  onDone,
}: {
  id: string;
  tenant?: string;
  onDone: (id: string, snapshot?: Snapshot) => void;
}) {
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let timer = window.setTimeout(check, POLL_INTERVAL_MS);
    const deadline = window.setTimeout(() => {
      controller.abort();
      window.clearTimeout(timer);
      message.warning(`Status check for snapshot ${id} timed out. Refresh to check again.`);
      onDone(id);
    }, POLL_TIMEOUT_MS);

    async function check() {
      try {
        const snapshot = tenant
          ? await adminApi.getSnapshot(id, tenant, signal)
          : await snapshotApi.get(id, signal);
        if (signal.aborted) return;
        if (snapshot.status?.state === 'Creating') {
          timer = window.setTimeout(check, POLL_INTERVAL_MS);
          return;
        }
        window.clearTimeout(deadline);
        if (snapshot.status?.state === 'Ready') {
          message.success(`Snapshot ${id} is ready`);
        } else if (snapshot.status?.state === 'Failed') {
          message.error(snapshot.status.message || `Snapshot ${id} failed`);
        }
        onDone(id, snapshot);
      } catch (error) {
        if (signal.aborted) return;
        window.clearTimeout(deadline);
        message.error(error instanceof Error ? error.message : `Failed to check snapshot ${id}`);
        onDone(id);
      }
    }

    return () => {
      controller.abort();
      window.clearTimeout(timer);
      window.clearTimeout(deadline);
    };
  }, [id, tenant, onDone]);

  return null;
}

export function SnapshotsPage() {
  const { user } = useAuth();
  const [loading, setLoading] = useState(false);
  const [items, setItems] = useState<Snapshot[]>([]);
  const [unavailable, setUnavailable] = useState(false);
  const [createOpen, setCreateOpen] = useState(false);
  const [tenantInput, setTenantInput] = useState('');
  const [adminTenant, setAdminTenant] = useState<string>();
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [total, setTotal] = useState(0);
  const requestSeq = useRef(0);
  const appliedTenant = useRef<string | undefined>(undefined);
  const [tracking, setTracking] = useState<string[]>([]);
  const [preheatImage, setPreheatImage] = useState<SandboxImageCatalogItem | null>(null);
  const [catalogingId, setCatalogingId] = useState<string | null>(null);
  const scope = useRef(0);
  // A list request started before the detail GET can still return Creating.
  const completedDuringLoad = useRef(new Map<string, Snapshot>());

  const finishTracking = useCallback((id: string, snapshot?: Snapshot) => {
    setTracking((ids) => ids.filter((key) => key !== id));
    if (snapshot) {
      completedDuringLoad.current.set(id, snapshot);
      setItems((rows) => rows.map((row) =>
        row.id === id && row.status?.state === 'Creating' ? snapshot : row,
      ));
    }
  }, []);

  useEffect(() => {
    completedDuringLoad.current.clear();
    setTracking([]);
    setItems([]);
    setTotal(0);
    return () => {
      scope.current++;
      requestSeq.current++;
    };
  }, [adminTenant, user?.role]);

  const applyTenant = useCallback((next: string | undefined) => {
    if (appliedTenant.current === next) return;
    appliedTenant.current = next;
    // Invalidate the previous tenant's in-flight request before the next load starts.
    requestSeq.current += 1;
    // Drop the previous tenant's rows right away so they are never shown under the new tenant.
    setItems([]);
    setTotal(0);
    setUnavailable(false);
    setLoading(true);
    setAdminTenant(next);
    setPage(1);
  }, []);

  useEffect(() => {
    const timer = window.setTimeout(() => {
      applyTenant(tenantInput.trim() || undefined);
    }, 300);
    return () => window.clearTimeout(timer);
  }, [applyTenant, tenantInput]);

  const load = useCallback(async () => {
    if (user?.role === 'admin' && !adminTenant) {
      // Invalidate any in-flight request so a late response cannot repopulate the cleared list.
      requestSeq.current += 1;
      setLoading(false);
      setItems([]);
      setTotal(0);
      setUnavailable(false);
      setLoading(false);
      return;
    }
    const seq = ++requestSeq.current;
    completedDuringLoad.current.clear();
    setLoading(true);
    setUnavailable(false);
    try {
      const data =
        user?.role === 'admin' && adminTenant
          ? await adminApi.listSnapshots(adminTenant, { page, pageSize })
          : await snapshotApi.list({ page: String(page), pageSize: String(pageSize) });
      if (seq !== requestSeq.current) return;
      const rows = (data.items ?? []).map((row) =>
        row.status?.state === 'Creating' ? completedDuringLoad.current.get(row.id) ?? row : row,
      );
      setItems(rows);
      setTracking((ids) => ids.filter((id) =>
        !rows.some((row) => row.id === id && row.status?.state !== 'Creating'),
      ));
      setTotal(data.pagination?.totalItems ?? data.items?.length ?? 0);
    } catch (e) {
      if (seq !== requestSeq.current) return;
      setItems([]);
      setTotal(0);
      if (snapshotUnavailable(e)) {
        setUnavailable(true);
      } else {
        message.error(e instanceof Error ? e.message : 'Failed to load');
      }
    } finally {
      if (seq === requestSeq.current) setLoading(false);
    }
  }, [adminTenant, page, pageSize, user?.role]);

  useEffect(() => {
    void load();
  }, [load]);

  const onDelete = (id: string) => {
    const target = scope.current;
    Modal.confirm({
      title: 'Delete snapshot?',
      okType: 'danger',
      onOk: async () => {
        if (target !== scope.current) return;
        try {
          if (user?.role === 'admin' && adminTenant) {
            await adminApi.deleteSnapshot(id, adminTenant);
          } else {
            await snapshotApi.remove(id);
          }
          if (scope.current !== target) return;
          finishTracking(id);
          message.success('Deleted');
          await load();
        } catch (e) {
          if (scope.current === target) message.error(e instanceof Error ? e.message : 'Failed to delete');
        }
      },
    });
  };

  const onCreate = async (values: { sandboxId: string; name?: string; description?: string }) => {
    if (user?.role === 'admin' && !adminTenant) {
      message.warning('Select a tenant');
      return;
    }
    const target = scope.current;
    const sandboxId = values.sandboxId.trim();
    const payloadBody: { name?: string; description?: string } = {};
    if (values.name?.trim()) payloadBody.name = values.name.trim();
    if (values.description?.trim()) payloadBody.description = values.description.trim();
    const body = Object.keys(payloadBody).length > 0 ? payloadBody : undefined;
    try {
      const snapshot = adminTenant
        ? await adminApi.createSnapshot(sandboxId, adminTenant, body)
        : await sandboxApi.createSnapshot(sandboxId, body);
      if (scope.current !== target) return;
      if (snapshot.status?.state === 'Creating') {
        setTracking((ids) => ids.includes(snapshot.id) ? ids : [...ids, snapshot.id]);
      }
      message.success('Snapshot creation requested');
      setCreateOpen(false);
      await load();
    } catch (e) {
      if (scope.current !== target) return;
      message.error(e instanceof Error ? e.message : 'Failed to create');
    }
  };

  const onPreheat = async (row: Snapshot) => {
    setCatalogingId(row.id);
    try {
      const item =
        user?.role === 'admin' && adminTenant
          ? await adminApi.snapshotCatalogImage(row.id, adminTenant)
          : await snapshotApi.catalogImage(row.id);
      setPreheatImage(item);
    } catch (e) {
      message.error(e instanceof Error ? e.message : 'Failed to prepare image for preheat');
    } finally {
      setCatalogingId(null);
    }
  };

  const columns: ColumnsType<Snapshot> = [
    { title: 'ID', dataIndex: 'id' },
    { title: 'Name', dataIndex: 'name', render: (v) => v ?? '—' },
    { title: 'Description', dataIndex: 'description', ellipsis: true, render: (v) => v || '—' },
    {
      title: 'Image',
      dataIndex: 'image',
      ellipsis: true,
      render: (v: string | undefined) => (v ? <Typography.Text copyable>{v}</Typography.Text> : '—'),
    },
    { title: 'Source Sandbox', dataIndex: 'sandboxId' satisfies keyof Snapshot },
    {
      title: 'Status',
      render: (_, r) => <SandboxStateTag state={r.status?.state} />,
    },
    {
      title: 'Created At',
      dataIndex: 'createdAt',
      render: (v: string | undefined) => formatDateTime(v),
    },
    {
      title: 'Actions',
      render: (_, r) => (
        <Space size="small">
          {r.status?.state === 'Ready' && (
            <Button
              size="small"
              loading={catalogingId === r.id}
              onClick={() => void onPreheat(r)}
            >
              Preheat
            </Button>
          )}
          <Button danger size="small" onClick={() => onDelete(r.id)}>
            Delete
          </Button>
        </Space>
      ),
    },
  ];

  return (
    <div>
      <Space style={{ marginBottom: 16, width: '100%', justifyContent: 'space-between' }}>
        <Typography.Title level={4} style={{ margin: 0 }}>
          Snapshots
        </Typography.Title>
        <Space>
          {user?.role === 'admin' && (
            <Input
              placeholder="Tenant name"
              style={{ width: 160 }}
              value={tenantInput}
              onChange={(e) => setTenantInput(e.target.value)}
              onPressEnter={() => applyTenant(tenantInput.trim() || undefined)}
            />
          )}
          {(user?.role === 'tenant' || (user?.role === 'admin' && adminTenant)) && (
            <Button type="primary" onClick={() => setCreateOpen(true)}>
              Create from Sandbox
            </Button>
          )}
        </Space>
      </Space>

      {user?.role === 'admin' && !adminTenant && (
        <Typography.Paragraph type="secondary">Admins must select a tenant first so the BFF can use its Lifecycle key.</Typography.Paragraph>
      )}

      {unavailable && (
        <Typography.Paragraph type="secondary">
          The snapshot API is unavailable or not enabled for the current runtime.
        </Typography.Paragraph>
      )}

      {tracking.map((id) => (
        <SnapshotProgress key={id} id={id} tenant={adminTenant} onDone={finishTracking} />
      ))}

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
          onChange: (nextPage, nextSize) => {
            setPage(nextPage);
            setPageSize(nextSize);
          },
        }}
      />

      <Modal title="Create Snapshot from Sandbox" open={createOpen} onCancel={() => setCreateOpen(false)} footer={null}>
        <Form layout="vertical" onFinish={onCreate}>
          <Form.Item name="sandboxId" label="Sandbox ID" rules={[{ required: true }]}>
            <Input />
          </Form.Item>
          <Form.Item name="name" label="Name (optional)">
            <Input />
          </Form.Item>
          <Form.Item name="description" label="Description (optional)">
            <Input.TextArea rows={2} maxLength={2000} />
          </Form.Item>
          <Button type="primary" htmlType="submit" block>
            Create
          </Button>
        </Form>
      </Modal>
      <ImagePreheatDialog
        image={preheatImage}
        open={preheatImage !== null}
        isAdmin={user?.role === 'admin'}
        lockedTenant={user?.role === 'admin' ? adminTenant : undefined}
        onClose={() => setPreheatImage(null)}
      />
    </div>
  );
}
