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

import { Alert, Button, Input, Modal, Space, Table, Typography, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { useEffect, useState } from 'react';

import { AdminTenantSelect } from '../components/AdminTenantSelect';
import { SandboxStateTag } from '../components/SemanticTags';
import { ApiError, poolApi } from '../api/client';
import type { ConsoleTenant, PoolItem, PoolUpsertRequest } from '../api/types';
import { useAuth } from '../auth/AuthContext';

export function PoolsPage() {
  const { user } = useAuth();
  const [tenant, setTenant] = useState<ConsoleTenant>();
  if (user?.role !== 'admin') {
    return <Typography.Text type="secondary">The Pools page is only available to admins.</Typography.Text>;
  }

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Typography.Title level={4} style={{ margin: 0 }}>Pools</Typography.Title>
        <AdminTenantSelect
          value={tenant?.name}
          onChange={(_, selected) => setTenant(selected)}
          includeAll={false}
          placeholder="Select a tenant"
        />
      </Space>
      {tenant && <TenantPools key={JSON.stringify([tenant.name, tenant.namespace])} tenant={tenant} />}
    </div>
  );
}

function TenantPools({ tenant }: { tenant: ConsoleTenant }) {
  const [modal, modalContext] = Modal.useModal();
  const [loading, setLoading] = useState(false);
  const [items, setItems] = useState<PoolItem[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<PoolItem | null>(null);
  const [jsonBody, setJsonBody] = useState('{\n  "name": "example-pool"\n}');

  const load = async () => {
    setLoading(true);
    setError(null);
    try {
      const data = await poolApi.list(tenant);
      setItems(data.items ?? []);
    } catch (e) {
      setItems([]);
      if (e instanceof ApiError && (e.status === 501 || e.status === 404)) {
        setError('The Pool API is unavailable in the current runtime');
      } else {
        setError(e instanceof Error ? e.message : 'Failed to load');
      }
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, [tenant]);

  const openCreate = () => {
    setEditing(null);
    setJsonBody('{\n  "name": "my-pool"\n}');
    setModalOpen(true);
  };

  const openEdit = async (name: string) => {
    try {
      const pool = await poolApi.get(tenant, name);
      setEditing(pool);
      setJsonBody(JSON.stringify(pool, null, 2));
      setModalOpen(true);
    } catch (e) {
      message.error(e instanceof Error ? e.message : 'Failed to load pools');
    }
  };

  const onSubmit = async () => {
    let parsed: unknown;
    try {
      parsed = JSON.parse(jsonBody);
    } catch {
      message.error('Invalid JSON format');
      return;
    }
    if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
      message.error('JSON must be an object');
      return;
    }
    const body = parsed as PoolUpsertRequest;
    if (!editing && (typeof body.name !== 'string' || !body.name)) {
      message.error('The body must include name');
      return;
    }
    try {
      if (editing) {
        await poolApi.update(tenant, editing.name, body);
        message.success('Updated');
      } else {
        await poolApi.create(tenant, body);
        message.success('Created');
      }
      setModalOpen(false);
      await load();
    } catch (e) {
      message.error(e instanceof Error ? e.message : 'Failed to submit');
    }
  };

  const onDelete = (name: string) => {
    modal.confirm({
      title: `Delete pool ${name} in ${tenant.namespace}?`,
      okType: 'danger',
      onOk: async () => {
        try {
          await poolApi.remove(tenant, name);
          message.success('Deleted');
          await load();
        } catch (e) {
          message.error(e instanceof Error ? e.message : 'Failed to delete');
        }
      },
    });
  };

  const columns: ColumnsType<PoolItem> = [
    { title: 'Name', dataIndex: 'name' },
    { title: 'Namespace', render: () => tenant.namespace },
    {
      title: 'Status',
      render: (_, r) => <SandboxStateTag state={r.status?.state} />,
    },
    {
      title: 'Actions',
      render: (_, r) => (
        <Space>
          <Button size="small" onClick={() => void openEdit(r.name)}>
            Edit
          </Button>
          <Button danger size="small" onClick={() => onDelete(r.name)}>
            Delete
          </Button>
        </Space>
      ),
    },
  ];

  return (
    <div>
      {modalContext}
      <Button type="primary" style={{ marginBottom: 16 }} onClick={openCreate}>Create Pool</Button>
      {error && <Alert type="info" message={error} style={{ marginBottom: 16 }} />}
      <Table rowKey="name" loading={loading} columns={columns} dataSource={items} pagination={false} />

      <Modal
        title={editing ? `Edit Pool ${editing.name}` : 'Create Pool'}
        open={modalOpen}
        onOk={() => void onSubmit()}
        onCancel={() => setModalOpen(false)}
        width={720}
      >
        <Typography.Paragraph type="secondary">
          Submit Lifecycle Pool JSON in the format defined by the API. When editing, the GET response is authoritative.
        </Typography.Paragraph>
        <Input.TextArea rows={16} value={jsonBody} onChange={(e) => setJsonBody(e.target.value)} />
      </Modal>
    </div>
  );
}
