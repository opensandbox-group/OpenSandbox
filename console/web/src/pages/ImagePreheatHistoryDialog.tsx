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

import { Alert, Modal, Table, Tag, Tooltip, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { useEffect, useRef, useState, type CSSProperties } from 'react';

import { imageCatalogApi } from '../api/client';
import type { PreheatHistoryItem, SandboxImageCatalogItem } from '../api/types';
import { useI18n, type MessageKey } from '../i18n';
import { formatDateTime } from '../utils/format';

const STATE_LABEL: Record<PreheatHistoryItem['state'], { key: MessageKey; color: string }> = {
  pulling: { key: 'preheat.state.pulling', color: 'processing' },
  succeeded: { key: 'preheat.state.succeeded', color: 'success' },
  failed: { key: 'preheat.state.failed', color: 'error' },
};

const MESSAGE_CELL_STYLE: CSSProperties = {
  display: '-webkit-box',
  WebkitBoxOrient: 'vertical',
  WebkitLineClamp: 3,
  overflow: 'hidden',
  wordBreak: 'break-all',
  overflowWrap: 'anywhere',
  whiteSpace: 'normal',
};

function PreheatMessage({ value }: { value?: string }) {
  const text = value?.trim();
  if (!text) return '—';
  return (
    <Tooltip
      title={<span style={{ wordBreak: 'break-all' }}>{text}</span>}
      overlayStyle={{ maxWidth: 560 }}
    >
      <span style={MESSAGE_CELL_STYLE}>{text}</span>
    </Tooltip>
  );
}

export function ImagePreheatHistoryDialog({
  image,
  open,
  onClose,
}: {
  image: SandboxImageCatalogItem | null;
  open: boolean;
  onClose: () => void;
}) {
  const { t } = useI18n();
  const [items, setItems] = useState<PreheatHistoryItem[]>([]);
  const [persisted, setPersisted] = useState(true);
  const [loading, setLoading] = useState(false);
  const itemsRef = useRef(items);
  itemsRef.current = items;

  useEffect(() => {
    if (!open || !image) return;
    let stopped = false;
    let inFlight = false;
    const load = async (quiet: boolean) => {
      if (inFlight) return;
      inFlight = true;
      if (!quiet) setLoading(true);
      try {
        const data = await imageCatalogApi.preheatHistory(image.id);
        if (stopped) return;
        setPersisted(data.persisted !== false);
        setItems(data.items ?? []);
      } catch (error) {
        if (!quiet && !stopped) message.error(error instanceof Error ? error.message : t('preheat.historyLoadFailed'));
      } finally {
        inFlight = false;
        if (!quiet && !stopped) setLoading(false);
      }
    };
    void load(false);
    const timer = window.setInterval(() => {
      if (itemsRef.current.some((item) => item.state === 'pulling')) void load(true);
    }, 3000);
    return () => {
      stopped = true;
      window.clearInterval(timer);
    };
  }, [open, image]);

  const columns: ColumnsType<PreheatHistoryItem> = [
    { title: t('preheat.col.startedAt'), dataIndex: 'createdAt', width: 184, render: (value?: string) => formatDateTime(value) },
    { title: t('preheat.col.tenant'), dataIndex: 'tenant', width: 120, ellipsis: true },
    { title: t('preheat.col.node'), dataIndex: 'nodeName', width: 188, ellipsis: true },
    {
      title: t('preheat.col.state'),
      dataIndex: 'state',
      width: 100,
      render: (state: PreheatHistoryItem['state']) => {
        const label = STATE_LABEL[state];
        return <Tag color={label.color}>{t(label.key)}</Tag>;
      },
    },
    {
      title: t('preheat.col.message'),
      dataIndex: 'message',
      onCell: () => ({ style: { overflow: 'hidden', wordBreak: 'break-all' } }),
      render: (value?: string) => <PreheatMessage value={value} />,
    },
  ];

  return (
    <Modal
      title={image ? t('preheat.historyTitleWithImage', { name: image.displayName }) : t('preheat.historyTitle')}
      open={open}
      width={860}
      footer={null}
      onCancel={onClose}
      destroyOnClose
      styles={{ body: { overflowX: 'hidden' } }}
    >
      {!persisted && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 12 }}
          message={t('preheat.historyUnavailable')}
          description={t('preheat.historyUnavailableDesc')}
        />
      )}
      <Table<PreheatHistoryItem>
        rowKey="id"
        size="small"
        tableLayout="fixed"
        loading={loading}
        columns={columns}
        dataSource={items}
        pagination={{ pageSize: 10, hideOnSinglePage: true }}
        locale={{ emptyText: persisted ? t('preheat.historyEmpty') : t('preheat.historyDisabled') }}
      />
    </Modal>
  );
}
