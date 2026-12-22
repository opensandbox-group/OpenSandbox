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

import type {
  DiagnosticContentResponse,
  PaginatedSandboxes,
  K8sEventRow,
  K8sListResponse,
  K8sWorkloadRow,
  PlatformGrafanaSettings,
  PlatformSummary,
  SandboxImageCatalogInput,
  SandboxImageCatalogItem,
  SandboxImageCatalogResponse,
  PreheatHistoryResponse,
  PreheatNodesResponse,
  PreheatStatusResponse,
  BuildContextItem,
  BuildContextListResponse,
  BuildJob,
  BuildContextFileResponse,
  SandboxMonitorResponse,
  PoolListResponse,
  PoolItem,
  RuntimeStats,
  Sandbox,
  SessionUser,
  Snapshot,
  SnapshotListResponse,
} from './types';

export class ApiError extends Error {
  readonly code: string;
  readonly status: number;

  constructor(code: string, message: string, status: number) {
    super(message);
    this.code = code;
    this.status = status;
  }
}

let onUnauthorized: (() => void) | null = null;

export function setUnauthorizedHandler(handler: () => void) {
  onUnauthorized = handler;
}

async function parseBody(res: Response): Promise<unknown> {
  const text = await res.text();
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch {
    return { message: text };
  }
}

function extractError(body: unknown, fallback: string): { code: string; message: string } {
  if (body && typeof body === 'object') {
    const record = body as Record<string, unknown>;
    const detail = record.detail;
    if (detail && typeof detail === 'object') {
      const d = detail as Record<string, unknown>;
      return {
        code: String(d.code ?? 'ERROR'),
        message: String(d.message ?? fallback),
      };
    }
    return {
      code: String(record.code ?? 'ERROR'),
      message: String(record.message ?? fallback),
    };
  }
  return { code: 'ERROR', message: fallback };
}

export async function apiRequest<T>(
  path: string,
  init: RequestInit = {},
): Promise<T> {
  const headers = new Headers(init.headers);
  if (init.body && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }

  const res = await fetch(path, {
    ...init,
    credentials: 'include',
    headers,
  });

  if (res.status === 401) {
    onUnauthorized?.();
    throw new ApiError('UNAUTHORIZED', 'Session required', 401);
  }

  if (res.status === 204) {
    return undefined as T;
  }

  const body = await parseBody(res);
  if (!res.ok) {
    const err = extractError(body, res.statusText);
    throw new ApiError(err.code, err.message, res.status);
  }

  return body as T;
}

export function isNotFound(err: unknown): boolean {
  return err instanceof ApiError && err.status === 404;
}

function downloadBlob(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = filename;
  anchor.click();
  URL.revokeObjectURL(url);
}

function filenameFromContentDisposition(header: string | null, fallback: string): string {
  if (!header) return fallback;
  const quoted = /filename="([^"]+)"/.exec(header);
  if (quoted?.[1]) return quoted[1];
  const bare = /filename=([^;]+)/.exec(header);
  return bare?.[1]?.trim() || fallback;
}

export async function downloadArchiveLogs(sandboxId: string, tenant?: string): Promise<void> {
  const path =
    tenant != null && tenant.trim() !== ''
      ? `/api/admin/sandboxes/${encodeURIComponent(sandboxId)}/logs/archive/download?${new URLSearchParams({ tenant: tenant.trim() })}`
      : `/api/sandboxes/${encodeURIComponent(sandboxId)}/logs/archive/download`;

  const res = await fetch(path, { credentials: 'include' });
  if (res.status === 401) {
    onUnauthorized?.();
    throw new ApiError('UNAUTHORIZED', 'Session required', 401);
  }
  if (!res.ok) {
    const body = await parseBody(res);
    const err = extractError(body, res.statusText);
    throw new ApiError(err.code, err.message, res.status);
  }
  const blob = await res.blob();
  const filename = filenameFromContentDisposition(
    res.headers.get('Content-Disposition'),
    `${sandboxId}-archive.log`,
  );
  downloadBlob(blob, filename);
}

export const authApi = {
  me: () => apiRequest<SessionUser>('/api/auth/me'),
  loginTenant: (apiKey: string) =>
    apiRequest<SessionUser>('/api/auth/tenant', {
      method: 'POST',
      body: JSON.stringify({ apiKey }),
    }),
  loginAdmin: (adminToken: string) =>
    apiRequest<SessionUser>('/api/auth/admin', {
      method: 'POST',
      body: JSON.stringify({ adminToken }),
    }),
  logout: () => apiRequest<{ ok: boolean }>('/api/auth/logout', { method: 'POST' }),
};

export const sandboxApi = {
  list: (query: Record<string, string | number | undefined>) => {
    const params = new URLSearchParams();
    Object.entries(query).forEach(([k, v]) => {
      if (v !== undefined && v !== '') params.set(k, String(v));
    });
    const qs = params.toString();
    return apiRequest<PaginatedSandboxes>(`/api/sandboxes${qs ? `?${qs}` : ''}`);
  },
  get: (id: string) => apiRequest<Sandbox>(`/api/sandboxes/${encodeURIComponent(id)}`),
  create: (body: Record<string, unknown>) =>
    apiRequest<Sandbox>('/api/sandboxes', { method: 'POST', body: JSON.stringify(body) }),
  remove: (id: string) =>
    apiRequest<void>(`/api/sandboxes/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  renewExpiration: (id: string, expiresAt: string) =>
    apiRequest<{ expiresAt: string }>(
      `/api/sandboxes/${encodeURIComponent(id)}/renew-expiration`,
      { method: 'POST', body: JSON.stringify({ expiresAt }) },
    ),
  pause: (id: string) =>
    apiRequest<unknown>(`/api/sandboxes/${encodeURIComponent(id)}/pause`, { method: 'POST' }),
  resume: (id: string) =>
    apiRequest<unknown>(`/api/sandboxes/${encodeURIComponent(id)}/resume`, { method: 'POST' }),
  endpoint: (id: string, port: number) =>
    apiRequest<Record<string, unknown>>(
      `/api/sandboxes/${encodeURIComponent(id)}/endpoints/${port}`,
    ),
  diagnosticLogs: (id: string, scope: string) =>
    apiRequest<DiagnosticContentResponse>(
      `/api/sandboxes/${encodeURIComponent(id)}/diagnostics/logs?scope=${encodeURIComponent(scope)}`,
    ),
  diagnosticEvents: (id: string, scope: string) =>
    apiRequest<DiagnosticContentResponse>(
      `/api/sandboxes/${encodeURIComponent(id)}/diagnostics/events?scope=${encodeURIComponent(scope)}`,
    ),
  archiveLogs: (id: string, maxBytes?: number) => {
    const params = new URLSearchParams();
    if (maxBytes) params.set('maxBytes', String(maxBytes));
    const qs = params.toString();
    return apiRequest<DiagnosticContentResponse>(
      `/api/sandboxes/${encodeURIComponent(id)}/logs/archive${qs ? `?${qs}` : ''}`,
    );
  },
  createSnapshot: (id: string, body?: { name?: string; description?: string }) =>
    apiRequest<Snapshot>(`/api/sandboxes/${encodeURIComponent(id)}/snapshots`, {
      method: 'POST',
      body: JSON.stringify(body ?? {}),
    }),
};

export const adminApi = {
  diagnosticLogs: (sandboxId: string, tenant: string, scope: string) => {
    const params = new URLSearchParams({ tenant, scope });
    return apiRequest<DiagnosticContentResponse>(
      `/api/admin/sandboxes/${encodeURIComponent(sandboxId)}/diagnostics/logs?${params}`,
    );
  },
  diagnosticEvents: (sandboxId: string, tenant: string, scope: string) => {
    const params = new URLSearchParams({ tenant, scope });
    return apiRequest<DiagnosticContentResponse>(
      `/api/admin/sandboxes/${encodeURIComponent(sandboxId)}/diagnostics/events?${params}`,
    );
  },
  archiveLogs: (sandboxId: string, tenant: string, maxBytes?: number) => {
    const params = new URLSearchParams({ tenant });
    if (maxBytes) params.set('maxBytes', String(maxBytes));
    return apiRequest<DiagnosticContentResponse>(
      `/api/admin/sandboxes/${encodeURIComponent(sandboxId)}/logs/archive?${params}`,
    );
  },
  listTenants: () =>
    apiRequest<{ items: { name: string; namespace?: string }[] }>('/api/admin/tenants'),
  sandboxes: (query: Record<string, string | number | undefined>) => {
    const params = new URLSearchParams();
    Object.entries(query).forEach(([k, v]) => {
      if (v !== undefined && v !== '') params.set(k, String(v));
    });
    const qs = params.toString();
    return apiRequest<PaginatedSandboxes>(`/api/admin/sandboxes${qs ? `?${qs}` : ''}`);
  },
  runtimeStats: () => apiRequest<RuntimeStats>('/api/admin/stats/runtime'),
  platformSummary: () => apiRequest<PlatformSummary>('/api/admin/platform/summary'),
  getSandbox: (id: string, tenant: string) =>
    apiRequest<Sandbox>(
      `/api/admin/sandboxes/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}`,
    ),
  removeSandbox: (id: string, tenant: string) =>
    apiRequest<void>(
      `/api/admin/sandboxes/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}`,
      { method: 'DELETE' },
    ),
  renewSandbox: (id: string, tenant: string, expiresAt: string) =>
    apiRequest<{ expiresAt: string }>(
      `/api/admin/sandboxes/${encodeURIComponent(id)}/renew-expiration?tenant=${encodeURIComponent(tenant)}`,
      { method: 'POST', body: JSON.stringify({ expiresAt }) },
    ),
  pauseSandbox: (id: string, tenant: string) =>
    apiRequest<unknown>(
      `/api/admin/sandboxes/${encodeURIComponent(id)}/pause?tenant=${encodeURIComponent(tenant)}`,
      { method: 'POST' },
    ),
  resumeSandbox: (id: string, tenant: string) =>
    apiRequest<unknown>(
      `/api/admin/sandboxes/${encodeURIComponent(id)}/resume?tenant=${encodeURIComponent(tenant)}`,
      { method: 'POST' },
    ),
  sandboxEndpoint: (id: string, tenant: string, port: number) =>
    apiRequest<Record<string, unknown>>(
      `/api/admin/sandboxes/${encodeURIComponent(id)}/endpoints/${port}?tenant=${encodeURIComponent(tenant)}`,
    ),
  createSnapshot: (sandboxId: string, tenant: string, body?: { name?: string; description?: string }) => {
    const params = new URLSearchParams({ tenant });
    return apiRequest<Snapshot>(
      `/api/admin/sandboxes/${encodeURIComponent(sandboxId)}/snapshots?${params}`,
      { method: 'POST', body: JSON.stringify(body ?? {}) },
    );
  },
  listSnapshots: (tenant?: string, query?: Record<string, string | number | undefined>) => {
    const params = new URLSearchParams();
    if (tenant) params.set('tenant', tenant);
    Object.entries(query ?? {}).forEach(([key, value]) => {
      if (value !== undefined && value !== '') params.set(key, String(value));
    });
    const qs = params.toString();
    return apiRequest<SnapshotListResponse>(`/api/admin/snapshots${qs ? `?${qs}` : ''}`);
  },
  getSnapshot: (id: string, tenant: string, signal: AbortSignal) =>
    apiRequest<Snapshot>(
      `/api/admin/snapshots/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}`,
      { signal },
    ),
  deleteSnapshot: (snapshotId: string, tenant: string) =>
    apiRequest<void>(
      `/api/admin/snapshots/${encodeURIComponent(snapshotId)}?tenant=${encodeURIComponent(tenant)}`,
      { method: 'DELETE' },
    ),
  snapshotCatalogImage: (snapshotId: string, tenant: string) =>
    apiRequest<SandboxImageCatalogItem>(
      `/api/admin/snapshots/${encodeURIComponent(snapshotId)}/catalog-image?tenant=${encodeURIComponent(tenant)}`,
      { method: 'POST' },
    ),
  k8sWorkloads: (query: Record<string, string | undefined>) => {
    const params = new URLSearchParams();
    Object.entries(query).forEach(([k, v]) => {
      if (v) params.set(k, v);
    });
    const qs = params.toString();
    return apiRequest<K8sListResponse<K8sWorkloadRow>>(
      `/api/admin/k8s/workloads${qs ? `?${qs}` : ''}`,
    );
  },
  sandboxMonitor: (sandboxId: string, tenant: string) =>
    apiRequest<SandboxMonitorResponse>(
      `/api/admin/sandboxes/${encodeURIComponent(sandboxId)}/monitor?tenant=${encodeURIComponent(tenant)}`,
    ),
  k8sEvents: (query: Record<string, string | undefined>) => {
    const params = new URLSearchParams();
    Object.entries(query).forEach(([k, v]) => {
      if (v) params.set(k, v);
    });
    const qs = params.toString();
    return apiRequest<K8sListResponse<K8sEventRow>>(
      `/api/admin/k8s/events${qs ? `?${qs}` : ''}`,
    );
  },
};

export const snapshotApi = {
  get: (id: string, signal: AbortSignal) =>
    apiRequest<Snapshot>(`/api/snapshots/${encodeURIComponent(id)}`, { signal }),
  list: (query?: Record<string, string>) => {
    const params = new URLSearchParams(query);
    const qs = params.toString();
    return apiRequest<SnapshotListResponse>(`/api/snapshots${qs ? `?${qs}` : ''}`);
  },
  remove: (id: string) =>
    apiRequest<void>(`/api/snapshots/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  catalogImage: (id: string) =>
    apiRequest<SandboxImageCatalogItem>(`/api/snapshots/${encodeURIComponent(id)}/catalog-image`, {
      method: 'POST',
    }),
};

export const poolApi = {
  list: () => apiRequest<PoolListResponse>('/api/pools'),
  get: (name: string) => apiRequest<PoolItem>(`/api/pools/${encodeURIComponent(name)}`),
  create: (body: Record<string, unknown>) =>
    apiRequest<PoolItem>('/api/pools', { method: 'POST', body: JSON.stringify(body) }),
  update: (name: string, body: Record<string, unknown>) =>
    apiRequest<PoolItem>(`/api/pools/${encodeURIComponent(name)}`, {
      method: 'PUT',
      body: JSON.stringify(body),
    }),
  remove: (name: string) =>
    apiRequest<void>(`/api/pools/${encodeURIComponent(name)}`, { method: 'DELETE' }),
};

function tenantQueryParam(tenant?: string): string {
  if (!tenant) {
    return '';
  }
  return `?tenant=${encodeURIComponent(tenant)}`;
}

export const buildContextApi = {
  list: (tenant?: string) =>
    apiRequest<BuildContextListResponse>(`/api/images/build-contexts${tenantQueryParam(tenant)}`),
  create: (
    body: {
      displayName: string;
      dockerfilePath?: string;
      buildVersion?: string;
      remark?: string;
    },
    tenant?: string,
  ) =>
    apiRequest<BuildContextItem>(`/api/images/build-contexts${tenantQueryParam(tenant)}`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  get: (id: string, tenant?: string) =>
    apiRequest<BuildContextItem>(
      `/api/images/build-contexts/${encodeURIComponent(id)}${tenantQueryParam(tenant)}`,
    ),
  patch: (
    id: string,
    body: {
      displayName?: string;
      dockerfilePath?: string;
      buildVersion?: string;
      remark?: string;
    },
    tenant?: string,
  ) =>
    apiRequest<BuildContextItem>(
      `/api/images/build-contexts/${encodeURIComponent(id)}${tenantQueryParam(tenant)}`,
      { method: 'PATCH', body: JSON.stringify(body) },
    ),
  putFile: (
    id: string,
    path: string,
    body: { encoding: 'utf-8' | 'base64'; content: string },
    tenant?: string,
  ) =>
    apiRequest<{ path: string; sha256: string; size: number }>(
      `/api/images/build-contexts/${encodeURIComponent(id)}/files/${path
        .split('/')
        .map(encodeURIComponent)
        .join('/')}${tenantQueryParam(tenant)}`,
      { method: 'PUT', body: JSON.stringify(body) },
    ),
  getFile: (id: string, path: string, tenant?: string) =>
    apiRequest<BuildContextFileResponse>(
      `/api/images/build-contexts/${encodeURIComponent(id)}/files/${path
        .split('/')
        .map(encodeURIComponent)
        .join('/')}${tenantQueryParam(tenant)}`,
    ),
  buildTar: (id: string, tenant?: string) =>
    apiRequest<{ tarSha256: string; tarSizeBytes: number; downloadUrl: string }>(
      `/api/images/build-contexts/${encodeURIComponent(id)}/tar${tenantQueryParam(tenant)}`,
      { method: 'POST' },
    ),
  getTarUrl: (id: string, tenant?: string) =>
    apiRequest<{ downloadUrl: string; tarSha256?: string; tarSizeBytes?: number }>(
      `/api/images/build-contexts/${encodeURIComponent(id)}/tar${tenantQueryParam(tenant)}`,
    ),
  deleteFile: (id: string, path: string, tenant?: string) =>
    apiRequest<void>(
      `/api/images/build-contexts/${encodeURIComponent(id)}/files/${path
        .split('/')
        .map(encodeURIComponent)
        .join('/')}${tenantQueryParam(tenant)}`,
      { method: 'DELETE' },
    ),
  remove: (id: string, tenant?: string) =>
    apiRequest<void>(
      `/api/images/build-contexts/${encodeURIComponent(id)}${tenantQueryParam(tenant)}`,
      { method: 'DELETE' },
    ),
  submitBuild: (
    id: string,
    body: { imageName: string; basicStruct: '1' | '2' },
    tenant?: string,
  ) =>
    apiRequest<BuildJob & { contextId: string }>(
      `/api/images/build-contexts/${encodeURIComponent(id)}/builds${tenantQueryParam(tenant)}`,
      { method: 'POST', body: JSON.stringify(body) },
    ),
};

export const imageCatalogApi = {
  list: () => apiRequest<SandboxImageCatalogResponse>('/api/images/catalog'),
  create: (body: SandboxImageCatalogInput) =>
    apiRequest<SandboxImageCatalogItem>('/api/images/catalog', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  update: (id: string, body: SandboxImageCatalogInput) =>
    apiRequest<SandboxImageCatalogItem>(`/api/images/catalog/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  remove: (id: string) =>
    apiRequest<void>(`/api/images/catalog/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  preheatNodes: (id: string, tenant?: string) => {
    const params = new URLSearchParams();
    if (tenant) params.set('tenant', tenant);
    const qs = params.toString();
    return apiRequest<PreheatNodesResponse>(
      `/api/images/catalog/${encodeURIComponent(id)}/preheat/nodes${qs ? `?${qs}` : ''}`,
    );
  },
  startPreheat: (id: string, nodeNames: string[], tenant?: string) =>
    apiRequest<PreheatStatusResponse>(`/api/images/catalog/${encodeURIComponent(id)}/preheat`, {
      method: 'POST',
      body: JSON.stringify({ nodeNames, ...(tenant ? { tenant } : {}) }),
    }),
  preheatHistory: (id: string) =>
    apiRequest<PreheatHistoryResponse>(`/api/images/catalog/${encodeURIComponent(id)}/preheats`),
};

export const platformApi = {
  version: () => apiRequest<Record<string, unknown>>('/api/version'),
  bffHealth: () => apiRequest<{ status: string }>('/health'),
};

export const platformSettingsApi = {
  get: () => apiRequest<PlatformGrafanaSettings>('/api/admin/platform/settings'),
  update: (body: Partial<PlatformGrafanaSettings>) =>
    apiRequest<PlatformGrafanaSettings>('/api/admin/platform/settings', {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
};

export const monitorApi = {
  getSandboxMonitor: (sandboxId: string) =>
    apiRequest<SandboxMonitorResponse>(
      `/api/sandboxes/${encodeURIComponent(sandboxId)}/monitor`,
    ),
};

export const historyApi = {
  getSandbox: (sandboxId: string, tenant?: string) => {
    const qs = tenant ? `?tenant=${encodeURIComponent(tenant)}` : '';
    return apiRequest<import('./types').SandboxHistoryItem>(
      `/api/history/sandboxes/${encodeURIComponent(sandboxId)}${qs}`,
    );
  },
  listSandboxes: (query?: Record<string, string | number | boolean | undefined>) => {
    const params = new URLSearchParams();
    Object.entries(query ?? {}).forEach(([k, v]) => {
      if (v !== undefined && v !== '') params.set(k, String(v));
    });
    const qs = params.toString();
    return apiRequest<import('./types').SandboxHistoryListResponse>(
      `/api/history/sandboxes${qs ? `?${qs}` : ''}`,
    );
  },
  createdSeries: (query: { from: string; to: string; bucket: 'day' | 'month'; tenant?: string }) => {
    const params = new URLSearchParams({
      from: query.from,
      to: query.to,
      bucket: query.bucket,
    });
    if (query.tenant) params.set('tenant', query.tenant);
    return apiRequest<import('./types').CreatedSeriesResponse>(`/api/history/created-series?${params}`);
  },
  labelStats: (query: {
    from: string;
    to: string;
    bucket: 'day' | 'month';
    tenant?: string;
    labelKey?: string;
    labelValue?: string;
  }) => {
    const params = new URLSearchParams({
      from: query.from,
      to: query.to,
      bucket: query.bucket,
    });
    if (query.tenant) params.set('tenant', query.tenant);
    if (query.labelKey) params.set('labelKey', query.labelKey);
    if (query.labelValue) params.set('labelValue', query.labelValue);
    return apiRequest<import('./types').LabelStatsResponse>(`/api/history/label-stats?${params}`);
  },
  stats: (query?: { tenant?: string; from?: string; to?: string }) => {
    const params = new URLSearchParams();
    if (query?.tenant) params.set('tenant', query.tenant);
    if (query?.from) params.set('from', query.from);
    if (query?.to) params.set('to', query.to);
    const qs = params.toString();
    return apiRequest<import('./types').SandboxHistoryStats>(
      `/api/history/stats${qs ? `?${qs}` : ''}`,
    );
  },
  usage: (query: { from: string; to: string; tenant?: string }) => {
    const params = new URLSearchParams({ from: query.from, to: query.to });
    if (query.tenant) params.set('tenant', query.tenant);
    return apiRequest<import('./types').TenantUsageResponse>(`/api/history/usage?${params}`);
  },
  imageStats: (query?: { from?: string; to?: string; tenant?: string }) => {
    const params = new URLSearchParams();
    if (query?.from) params.set('from', query.from);
    if (query?.to) params.set('to', query.to);
    if (query?.tenant) params.set('tenant', query.tenant);
    const qs = params.toString();
    return apiRequest<import('./types').ImageStatsResponse>(
      `/api/history/images/stats${qs ? `?${qs}` : ''}`,
    );
  },
  resourceRecommendations: (query?: {
    window?: '7d' | '15d';
    from?: string;
    to?: string;
    label?: string;
    sandboxId?: string;
    tenant?: string;
  }) => {
    const params = new URLSearchParams();
    if (query?.from && query?.to) {
      params.set('from', query.from);
      params.set('to', query.to);
    } else {
      params.set('window', query?.window ?? '7d');
    }
    if (query?.label) params.set('label', query.label);
    if (query?.sandboxId) params.set('sandboxId', query.sandboxId);
    if (query?.tenant) params.set('tenant', query.tenant);
    return apiRequest<import('./types').ResourceRecommendationResponse>(
      `/api/history/resource-recommendations?${params.toString()}`,
    );
  },
  resourceRecommendationQueryParams: (query?: {
    window?: '7d' | '15d';
    from?: string;
    to?: string;
    label?: string;
    sandboxId?: string;
    tenant?: string;
  }) => {
    const params = new URLSearchParams();
    if (query?.from && query?.to) {
      params.set('from', query.from);
      params.set('to', query.to);
    } else if (query?.window) {
      params.set('window', query.window);
    } else if (!query?.from) {
      params.set('window', '7d');
    }
    if (query?.label) params.set('label', query.label);
    if (query?.sandboxId) params.set('sandboxId', query.sandboxId);
    if (query?.tenant) params.set('tenant', query.tenant);
    return params;
  },
  createResourceRecommendationRun: (query?: {
    window?: '7d' | '15d';
    from?: string;
    to?: string;
    label?: string;
    sandboxId?: string;
    tenant?: string;
  }) => {
    const params = historyApi.resourceRecommendationQueryParams(query);
    return apiRequest<import('./types').ResourceRecommendationRunDetail>(
      `/api/history/resource-recommendation-runs?${params.toString()}`,
      { method: 'POST' },
    );
  },
  listResourceRecommendationRuns: (query?: { page?: number; pageSize?: number; tenant?: string }) => {
    const params = new URLSearchParams();
    if (query?.page) params.set('page', String(query.page));
    if (query?.pageSize) params.set('pageSize', String(query.pageSize));
    if (query?.tenant) params.set('tenant', query.tenant);
    const qs = params.toString();
    return apiRequest<import('./types').ResourceRecommendationRunListResponse>(
      `/api/history/resource-recommendation-runs${qs ? `?${qs}` : ''}`,
    );
  },
  getResourceRecommendationRun: (runId: string, query?: { tenant?: string }) => {
    const params = new URLSearchParams();
    if (query?.tenant) params.set('tenant', query.tenant);
    const qs = params.toString();
    return apiRequest<import('./types').ResourceRecommendationRunDetail>(
      `/api/history/resource-recommendation-runs/${encodeURIComponent(runId)}${qs ? `?${qs}` : ''}`,
    );
  },
};
