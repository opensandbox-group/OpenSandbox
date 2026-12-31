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

import { Alert, Button, Card, Col, Descriptions, InputNumber, Modal, Row, Space, Tabs, Tag, Typography, message } from 'antd';
import { useEffect, useMemo, useReducer, useRef, useState } from 'react';
import { useNavigate, useParams, useSearchParams } from 'react-router-dom';

import { adminApi, sandboxApi } from '../api/client';
import { SandboxArchiveLogPanel } from '../components/SandboxArchiveLogPanel';
import { SandboxLogPanel } from '../components/SandboxLogPanel';
import { SandboxMonitorPanel } from '../components/SandboxMonitorPanel';
import type { Sandbox } from '../api/types';
import { useAuth } from '../auth/AuthContext';
import { statusLabel, useI18n } from '../i18n';
import { formatDuration, sandboxDisplayName } from '../utils/format';
import { ShellLink } from '../components/ShellLink';

const POLL_INTERVAL_MS = 2_000;
const POLL_TIMEOUT_MS = 120_000;

export function SandboxDetailPage() {
  const { id } = useParams<{ id: string }>();
  const [searchParams] = useSearchParams();
  const tenant = searchParams.get('tenant') ?? '';
  if (!id) return null;
  return <SandboxDetail key={JSON.stringify([id, tenant])} id={id} adminTenant={tenant} />;
}

function SandboxDetail({ id, adminTenant }: { id: string; adminTenant: string }) {
  const [searchParams] = useSearchParams();
  const navigate = useNavigate();
  const { user } = useAuth();
  const { t } = useI18n();
  const isAdminProxy = user?.role === 'admin' && Boolean(adminTenant);
  const rawTab = searchParams.get('tab');
  const defaultTab = rawTab === 'logs' ? 'logs' : rawTab === 'monitor' ? 'monitor' : 'overview';
  const [sandbox, setSandbox] = useState<Sandbox | null>(null);
  const [loading, setLoading] = useState(true);
  const [renewOpen, setRenewOpen] = useState(false);
  const [renewHours, setRenewHours] = useState(1);
  const [endpointPort, setEndpointPort] = useState<number>(8080);
  const [endpointInfo, setEndpointInfo] = useState<Record<string, unknown> | null>(null);
  const [actionLoading, setActionLoading] = useState(false);
  const [renewLoading, setRenewLoading] = useState(false);
  const [deleteLoading, setDeleteLoading] = useState(false);
  const [endpointLoading, setEndpointLoading] = useState(false);

  const [revision, reload] = useReducer((n: number) => n + 1, 0);
  const [tracking, setTracking] = useState(false);
  const pendingFrom = useRef<string>();

  const api = useMemo(() => {
    if (isAdminProxy) {
      return {
        get: (signal: AbortSignal) => adminApi.getSandbox(id, adminTenant, signal),
        remove: () => adminApi.removeSandbox(id, adminTenant),
        renew: (expiresAt: string) => adminApi.renewSandbox(id, adminTenant, expiresAt),
        pause: () => adminApi.pauseSandbox(id, adminTenant),
        resume: () => adminApi.resumeSandbox(id, adminTenant),
        endpoint: (port: number) => adminApi.sandboxEndpoint(id, adminTenant, port),
      };
    }
    return {
      get: (signal: AbortSignal) => sandboxApi.get(id, signal),
      remove: () => sandboxApi.remove(id),
      renew: (expiresAt: string) => sandboxApi.renewExpiration(id, expiresAt),
      pause: () => sandboxApi.pause(id),
      resume: () => sandboxApi.resume(id),
      endpoint: (port: number) => sandboxApi.endpoint(id, port),
    };
  }, [adminTenant, id, isAdminProxy]);

  useEffect(() => {
    if (user?.role === 'admin' && !adminTenant) {
      message.warning(t('sandboxDetail.adminTenantWarning'));
      return;
    }

    const controller = new AbortController();
    const { signal } = controller;
    let timer: number | undefined;
    const deadline = window.setTimeout(() => {
      controller.abort();
      window.clearTimeout(timer);
      pendingFrom.current = undefined;
      setLoading(false);
      setTracking(false);
      message.warning(t('sandboxDetail.statusTimeout'));
    }, POLL_TIMEOUT_MS);

    async function readStatus() {
      try {
        const next = await api.get(signal);
        if (signal.aborted) return;
        setSandbox(next);
        setLoading(false);

        // A 202 can arrive before the controller publishes the intermediate state.
        const phase = next.status?.state;
        const wasTracking = !!pendingFrom.current || timer !== undefined;
        if (phase !== pendingFrom.current) pendingFrom.current = undefined;
        if (pendingFrom.current || phase === 'Pausing' || phase === 'Resuming') {
          setTracking(true);
          timer = window.setTimeout(readStatus, POLL_INTERVAL_MS);
          return;
        }
        if (wasTracking && phase === 'Failed') {
          message.error(next.status?.message || t('sandboxDetail.actionFailed'));
        }
      } catch (e) {
        if (signal.aborted) return;
        message.error(e instanceof Error ? e.message : t('sandboxDetail.loadFailed'));
      }
      window.clearTimeout(deadline);
      pendingFrom.current = undefined;
      setLoading(false);
      setTracking(false);
    }

    void readStatus();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
      window.clearTimeout(deadline);
    };
  }, [api, revision, user?.role, adminTenant, t]);

  const state = sandbox?.status?.state;

  const onDelete = () => {
    Modal.confirm({
      title: t('sandboxDetail.deleteTitle'),
      content: t('sandboxDetail.deleteContent'),
      // antd static methods do not read ConfigProvider, so the action labels
      // are passed explicitly to keep the dialog in one language.
      okText: t('common.delete'),
      cancelText: t('common.cancel'),
      okType: 'danger',
      onOk: async () => {
        setDeleteLoading(true);
        try {
          await api.remove();
          message.success(t('sandboxDetail.deleted'));
          navigate(isAdminProxy ? '/admin/sandboxes' : '/sandboxes');
        } catch (e) {
          message.error(e instanceof Error ? e.message : t('sandboxDetail.deleteFailed'));
          throw e;
        } finally {
          setDeleteLoading(false);
        }
      },
    });
  };

  const onRenew = async () => {
    const parsed = sandbox?.expiresAt ? Date.parse(sandbox.expiresAt) : Number.NaN;
    const base = Number.isNaN(parsed) ? Date.now() : parsed;
    const expiresAt = new Date(base + renewHours * 3_600_000).toISOString();
    setRenewLoading(true);
    try {
      await api.renew(expiresAt);
      message.success(t('sandboxDetail.renewed'));
      setRenewOpen(false);
      reload();
    } catch (e) {
      message.error(e instanceof Error ? e.message : t('sandboxDetail.renewFailed'));
    } finally {
      setRenewLoading(false);
    }
  };

  const onPauseResume = async (action: 'pause' | 'resume') => {
    setActionLoading(true);
    try {
      if (action === 'pause') await api.pause();
      else await api.resume();
      message.success(
        action === 'pause' ? t('sandboxDetail.pauseRequested') : t('sandboxDetail.resumeRequested'),
      );
      pendingFrom.current = state;
      setTracking(true);
      reload();
    } catch (e) {
      message.error(e instanceof Error ? e.message : t('sandboxDetail.actionFailed'));
    } finally {
      setActionLoading(false);
    }
  };

  const fetchEndpoint = async () => {
    setEndpointLoading(true);
    try {
      setEndpointInfo(await api.endpoint(endpointPort));
    } catch (e) {
      message.error(e instanceof Error ? e.message : t('sandboxDetail.endpointFailed'));
      setEndpointInfo(null);
    } finally {
      setEndpointLoading(false);
    }
  };

  if (user?.role === 'admin' && !adminTenant) {
    return (
      <Alert
        type="warning"
        showIcon
        message={t('sandboxDetail.missingTenant')}
        description={t('sandboxDetail.missingTenantDescription', {
          path: '/sandboxes/{id}?tenant=tenant-name',
        })}
      />
    );
  }

  const logTenant = isAdminProxy ? adminTenant : undefined;

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Typography.Title level={4} style={{ margin: 0 }}>
          {sandbox ? sandboxDisplayName(sandbox) : id}
        </Typography.Title>
        {state && <Tag color="blue">{statusLabel(t, state)}</Tag>}
        {isAdminProxy && <Tag>{adminTenant}</Tag>}
      </Space>

      <Tabs
        defaultActiveKey={defaultTab}
        items={[
          {
            key: 'overview',
            label: t('common.overview'),
            children: (
              <Row gutter={[16, 16]}>
                <Col span={24}>
                  <Card loading={loading} title={t('common.status')}>
                    <Descriptions column={1} bordered size="small">
                      <Descriptions.Item label="ID">{sandbox?.id}</Descriptions.Item>
                      <Descriptions.Item label={t('common.status')}>
                        {state ? statusLabel(t, state) : '—'}
                      </Descriptions.Item>
                      <Descriptions.Item label={t('sandboxDetail.message')}>
                        {sandbox?.status?.message ?? '—'}
                      </Descriptions.Item>
                      <Descriptions.Item label={t('common.uptime')}>
                        {formatDuration(sandbox?.runtimeSummary?.wallClockSeconds)}
                      </Descriptions.Item>
                      <Descriptions.Item label={t('common.remaining')}>
                        {sandbox?.runtimeSummary?.remainingSeconds !== undefined
                          ? formatDuration(sandbox.runtimeSummary.remainingSeconds)
                          : '—'}
                      </Descriptions.Item>
                      <Descriptions.Item label="expiresAt">{sandbox?.expiresAt ?? '—'}</Descriptions.Item>
                      <Descriptions.Item label={t('common.image')}>
                        {sandbox?.image?.uri ?? '—'}
                      </Descriptions.Item>
                      <Descriptions.Item label="entrypoint">
                        {sandbox?.entrypoint?.join(' ') ?? '—'}
                      </Descriptions.Item>
                    </Descriptions>
                    <Space style={{ marginTop: 16 }} wrap>
                      <Button onClick={() => setRenewOpen(true)}>{t('common.renew')}</Button>
                      <Button danger loading={deleteLoading} onClick={onDelete}>
                        {t('common.delete')}
                      </Button>
                      <Button
                        disabled={tracking || state !== 'Running'}
                        loading={actionLoading}
                        onClick={() => void onPauseResume('pause')}
                      >
                        {t('common.pause')}
                      </Button>
                      <Button
                        disabled={tracking || state !== 'Paused'}
                        loading={actionLoading}
                        onClick={() => void onPauseResume('resume')}
                      >
                        {t('common.resume')}
                      </Button>
                      <Button onClick={reload}>{t('common.refresh')}</Button>
                      <ShellLink
                        sandboxId={id}
                        state={tracking ? undefined : state}
                        tenant={isAdminProxy ? adminTenant : undefined}
                        variant="button"
                      />
                    </Space>
                  </Card>
                </Col>
                <Col span={24}>
                  <Card title={t('sandboxDetail.endpoint')}>
                    <Space wrap>
                      <InputNumber
                        min={1}
                        max={65535}
                        value={endpointPort}
                        onChange={(v) => setEndpointPort(v ?? 8080)}
                      />
                      <Button loading={endpointLoading} onClick={() => void fetchEndpoint()}>
                        {t('sandboxDetail.getEndpoint')}
                      </Button>
                    </Space>
                    {endpointInfo && (
                      <pre style={{ marginTop: 16, background: '#f5f5f5', padding: 12, overflow: 'auto' }}>
                        {JSON.stringify(endpointInfo, null, 2)}
                      </pre>
                    )}
                  </Card>
                </Col>
              </Row>
            ),
          },
          {
            key: 'logs',
            label: t('sandboxDetail.runtimeLogs'),
            children: (
              <Card title={t('common.logs')}>
                <Tabs
                  items={[
                    {
                      key: 'live',
                      label: t('sandboxDetail.liveLifecycle'),
                      children: <SandboxLogPanel sandboxId={id} tenant={logTenant} autoLoad />,
                    },
                    {
                      key: 'archive',
                      label: t('sandboxDetail.archivedNodeAgent'),
                      children: (
                        <SandboxArchiveLogPanel sandboxId={id} tenant={logTenant} autoLoad />
                      ),
                    },
                  ]}
                />
              </Card>
            ),
          },
          {
            key: 'monitor',
            label: 'Monitor',
            children: id ? <SandboxMonitorPanel sandboxId={id} tenant={logTenant} /> : null,
          },
        ]}
      />

      <Modal
        title={t('common.renew')}
        open={renewOpen}
        confirmLoading={renewLoading}
        onOk={() => void onRenew()}
        onCancel={() => setRenewOpen(false)}
      >
        <Typography.Paragraph>{t('sandboxDetail.renewDescription')}</Typography.Paragraph>
        <InputNumber
          min={1}
          value={renewHours}
          onChange={(v) => setRenewHours(v ?? 1)}
          addonAfter={t('sandboxDetail.hours')}
        />
      </Modal>
    </div>
  );
}
