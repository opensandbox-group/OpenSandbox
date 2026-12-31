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
import { Alert, Button, Dropdown, Input, Modal, Space, Table, Tag, Typography, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { useCallback, useEffect, useMemo, useState } from 'react';
import { useNavigate } from 'react-router-dom';

import { imageCatalogApi } from '../api/client';
import type { SandboxImageCatalogItem } from '../api/types';
import { ImagePreheatDialog } from './ImagePreheatDialog';
import { ImagePreheatHistoryDialog } from './ImagePreheatHistoryDialog';
import { useAuth } from '../auth/AuthContext';
import { useI18n } from '../i18n';
import { YamlCodeEditor } from '../components/YamlCodeEditor';
import { formatDateTime } from '../utils/format';
import { imageCatalogYamlTemplate, parseImageCatalogYaml } from '../utils/imageCatalogYaml';

function PackageList({ items, color }: { items?: string[]; color: string }) {
  const list = items ?? [];
  if (list.length === 0) return <>—</>;
  return (
    <Space size={[4, 4]} wrap>
      {list.map((item) => (
        <Tag key={item} color={color} style={{ margin: 0 }}>
          {item}
        </Tag>
      ))}
    </Space>
  );
}

export function SandboxImageListPage() {
  const navigate = useNavigate();
  const { user } = useAuth();
  const { t } = useI18n();
  const isAdmin = user?.role === 'admin';
  const [items, setItems] = useState<SandboxImageCatalogItem[]>([]);
  const [persisted, setPersisted] = useState(true);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [keyword, setKeyword] = useState('');
  const [open, setOpen] = useState(false);
  const [editing, setEditing] = useState<SandboxImageCatalogItem | null>(null);
  const [yamlText, setYamlText] = useState('');
  const [yamlError, setYamlError] = useState<string | null>(null);
  const [preheatImage, setPreheatImage] = useState<SandboxImageCatalogItem | null>(null);
  const [historyImage, setHistoryImage] = useState<SandboxImageCatalogItem | null>(null);

  const defaultMaintainer = user?.role === 'admin' ? '平台' : (user?.tenant ?? '');

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const data = await imageCatalogApi.list();
      setItems(data.items ?? []);
      setPersisted(data.persisted !== false);
    } catch (error) {
      message.error(error instanceof Error ? error.message : t('imageCatalog.loadFailed'));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const filtered = useMemo(() => {
    const query = keyword.trim().toLowerCase();
    if (!query) return items;
    return items.filter((item) =>
      [
        item.displayName,
        item.imageUri,
        item.maintainer,
        ...item.scenarios,
        ...item.systemPackages,
        ...item.runtimePackages,
      ]
        .join('\n')
        .toLowerCase()
        .includes(query),
    );
  }, [items, keyword]);

  const openCreate = () => {
    setEditing(null);
    setYamlError(null);
    setYamlText(imageCatalogYamlTemplate({ maintainer: defaultMaintainer }));
    setOpen(true);
  };

  const openEdit = (row: SandboxImageCatalogItem) => {
    setEditing(row);
    setYamlError(null);
    setYamlText(imageCatalogYamlTemplate(row));
    setOpen(true);
  };

  const onSubmit = async () => {
    let values;
    try {
      values = parseImageCatalogYaml(yamlText);
      setYamlError(null);
    } catch (error) {
      setYamlError(error instanceof Error ? error.message : t('imageCatalog.yamlParseFailed'));
      return;
    }
    setSaving(true);
    try {
      if (editing) {
        await imageCatalogApi.update(editing.id, values);
        message.success(t('imageCatalog.updated'));
      } else {
        await imageCatalogApi.create(values);
        message.success(t('imageCatalog.created'));
      }
      setOpen(false);
      await load();
    } catch (error) {
      message.error(error instanceof Error ? error.message : t('imageCatalog.saveFailed'));
    } finally {
      setSaving(false);
    }
  };

  const onDelete = async (row: SandboxImageCatalogItem) => {
    try {
      await imageCatalogApi.remove(row.id);
      message.success(t('imageCatalog.deleted'));
      await load();
    } catch (error) {
      message.error(error instanceof Error ? error.message : t('imageCatalog.deleteFailed'));
    }
  };

  const columns: ColumnsType<SandboxImageCatalogItem> = [
      {
        title: t('imageCatalog.col.name'),
        dataIndex: 'displayName',
        width: 160,
      },
      {
        title: t('imageCatalog.col.uri'),
        dataIndex: 'imageUri',
        onCell: () => ({ style: { whiteSpace: 'nowrap' } }),
        render: (uri: string) => (
          <Typography.Text copyable={{ text: uri }} style={{ fontSize: 13, whiteSpace: 'nowrap' }}>
            {uri}
          </Typography.Text>
        ),
      },
      {
        title: t('imageCatalog.col.scenarios'),
        dataIndex: 'scenarios',
        width: 240,
        render: (scenarios?: string[]) => <PackageList items={scenarios} color="blue" />,
      },
      {
        title: t('imageCatalog.col.systemPackages'),
        dataIndex: 'systemPackages',
        width: 240,
        render: (packages?: string[]) => <PackageList items={packages} color="orange" />,
      },
      {
        title: t('imageCatalog.col.runtimePackages'),
        dataIndex: 'runtimePackages',
        width: 260,
        render: (packages?: string[]) => <PackageList items={packages} color="green" />,
      },
      {
        title: t('imageCatalog.col.maintainer'),
        dataIndex: 'maintainer',
        width: 120,
      },
      {
        title: t('imageCatalog.col.updatedAt'),
        dataIndex: 'updatedAt',
        width: 180,
        render: (value?: string) => formatDateTime(value),
      },
      {
        title: t('imageCatalog.col.actions'),
        key: 'actions',
        width: 220,
        fixed: 'right',
        render: (_value, row) => (
          <Space size="small">
            <Button type="link" size="small" onClick={() => setPreheatImage(row)}>
              {t('imageCatalog.preheat')}
            </Button>
            <Button
              type="link"
              size="small"
              onClick={() => navigate(`/sandboxes/new?image=${encodeURIComponent(row.imageUri)}`)}
            >
              {t('imageCatalog.createSandbox')}
            </Button>
            <Dropdown
              trigger={['click']}
              menu={{
                items: [
                  {
                    key: 'history',
                    label: t('imageCatalog.preheatHistory'),
                    onClick: () => setHistoryImage(row),
                  },
                  ...(isAdmin
                    ? [
                        {
                          key: 'edit',
                          label: t('imageCatalog.edit'),
                          disabled: !persisted,
                          onClick: () => openEdit(row),
                        },
                        {
                          key: 'delete',
                          label: t('imageCatalog.delete'),
                          danger: true,
                          disabled: !persisted,
                          onClick: () => {
                            Modal.confirm({
                              title: t('imageCatalog.deleteTitle'),
                              content: t('imageCatalog.deleteContent'),
                              okText: t('imageCatalog.delete'),
                              okButtonProps: { danger: true },
                              cancelText: t('imageCatalog.cancel'),
                              onOk: () => onDelete(row),
                            });
                          },
                        },
                      ]
                    : []),
                ],
              }}
            >
              <Button type="link" size="small">
                {t('imageCatalog.more')}
              </Button>
            </Dropdown>
          </Space>
        ),
      },
  ];

  return (
    <div>
      <div style={{ display: 'flex', justifyContent: 'space-between', gap: 16, alignItems: 'flex-start' }}>
        <div>
          <Typography.Title level={4} style={{ marginTop: 0 }}>
            {t('imageCatalog.title')}
          </Typography.Title>
          <Typography.Paragraph type="secondary">
            {t('imageCatalog.subtitle')}
          </Typography.Paragraph>
        </div>
        {isAdmin && (
          <Button type="primary" icon={<PlusOutlined />} disabled={!persisted} onClick={openCreate}>
            {t('imageCatalog.create')}
          </Button>
        )}
      </div>

      {!persisted && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 16 }}
          message={t('imageCatalog.readOnlyTitle')}
          description={t('imageCatalog.readOnlyDesc')}
        />
      )}

      <Input.Search
        allowClear
        placeholder={t('imageCatalog.searchPlaceholder')}
        style={{ maxWidth: 420, marginBottom: 16 }}
        value={keyword}
        onChange={(event) => setKeyword(event.target.value)}
      />

      <Table<SandboxImageCatalogItem>
        rowKey="id"
        loading={loading}
        columns={columns}
        dataSource={filtered}
        pagination={{ pageSize: 20, hideOnSinglePage: true }}
        scroll={{ x: 'max-content' }}
        locale={{ emptyText: persisted ? '还没有镜像。点击右上角录入，供研发选用。' : '目录为空' }}
      />

      <Modal
        title={editing ? t('imageCatalog.modalEdit') : t('imageCatalog.modalCreate')}
        open={open}
        confirmLoading={saving}
        onOk={() => void onSubmit()}
        onCancel={() => setOpen(false)}
        okText="保存"
        destroyOnClose
        width={760}
      >
        <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
          字段已经写好。只改冒号后面的值，绿色斜体的备注可以保留。
        </Typography.Paragraph>
        {yamlError && (
          <Alert type="error" showIcon style={{ marginBottom: 12 }} message={yamlError} />
        )}
        <YamlCodeEditor value={yamlText} onChange={setYamlText} />
      </Modal>
      <ImagePreheatDialog
        image={preheatImage}
        open={preheatImage !== null}
        isAdmin={user?.role === 'admin'}
        onClose={() => setPreheatImage(null)}
      />
      <ImagePreheatHistoryDialog
        image={historyImage}
        open={historyImage !== null}
        onClose={() => setHistoryImage(null)}
      />
    </div>
  );
}
