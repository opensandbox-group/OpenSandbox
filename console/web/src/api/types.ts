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

export type UserRole = 'tenant' | 'admin';

export interface SessionUser {
  role: UserRole;
  tenant?: string;
  namespace?: string;
}

export interface RuntimeSummary {
  wallClockSeconds?: number;
  remainingSeconds?: number;
  asOf?: string;
  basis?: string;
}

export interface SandboxStatus {
  state?: string;
  message?: string;
  lastTransitionAt?: string;
}

export interface Sandbox {
  id: string;
  createdAt?: string;
  expiresAt?: string;
  image?: { uri?: string };
  entrypoint?: string[];
  metadata?: Record<string, string>;
  status?: SandboxStatus;
  runtimeSummary?: RuntimeSummary;
  tenant?: string;
  namespace?: string;
}

export interface PaginatedSandboxes {
  items: Sandbox[];
  pagination?: {
    page?: number;
    pageSize?: number;
    totalItems?: number;
    capped?: boolean;
    tenantErrors?: { tenant: string; code: string; message: string }[];
  };
}

export interface RuntimeStats {
  runningCount: number;
  totalWallClockSeconds: number;
  avgWallClockSeconds: number;
  maxWallClockSeconds: number;
  expiringWithin30mCount: number;
  asOf: string;
}

export interface ResourceLimitsMap {
  cpu?: string;
  memory?: string;
  disk?: string;
  [key: string]: string | undefined;
}

export interface SandboxHistoryItem {
  sandboxId: string;
  tenant?: string;
  namespace?: string;
  state?: string;
  imageUri?: string;
  createdAt?: string;
  expiresAt?: string;
  endedAt?: string;
  deletedAt?: string;
  wallClockSeconds?: number;
  snapshotCount?: number;
  source?: string;
  firstRecordedAt?: string;
  lastSeenAt?: string;
  /** 创建时写入的 metadata，即沙箱标签 */
  metadata?: Record<string, string>;
  /** 创建时的 Kubernetes resourceLimits（来自历史入库） */
  resourceLimits?: ResourceLimitsMap;
  resourceRequests?: ResourceLimitsMap;
  cpuCores?: number;
  memoryGi?: number;
  createTimeoutSeconds?: number;
}

export interface HistoryTenantStatsRow {
  tenant: string;
  totalRecords: number;
  activeRecords: number;
  totalWallClockSeconds: number;
  avgWallClockSeconds: number;
}

export interface CreatedSeriesRow {
  tenant: string;
  counts: number[];
}

export interface CreatedSeriesResponse {
  enabled?: boolean;
  bucket?: 'day' | 'month';
  points?: string[];
  series?: CreatedSeriesRow[];
  totals?: number[];
  asOf?: string;
  period?: { from?: string; to?: string };
}

export interface LabelStatsSeriesRow {
  label: string;
  counts: number[];
}

export interface LabelStatsResponse {
  enabled?: boolean;
  bucket?: 'day' | 'month';
  labelKey?: string | null;
  keys?: string[];
  truncated?: boolean;
  points?: string[];
  series?: LabelStatsSeriesRow[];
  totals?: number[];
  asOf?: string;
  period?: { from?: string; to?: string };
}

export interface SandboxHistoryStats {
  enabled?: boolean;
  totalRecords?: number;
  activeRecords?: number;
  totalWallClockSeconds?: number;
  avgWallClockSeconds?: number;
  asOf?: string;
  period?: { from?: string; to?: string };
  tenants?: HistoryTenantStatsRow[];
}

export interface ImageStatsRow {
  imageUri: string;
  sandboxCount: number;
  activeCount: number;
  tenantCount: number;
  sharePercent: number;
  lastUsedAt?: string;
}

export interface ImageStatsResponse {
  enabled?: boolean;
  asOf?: string;
  totalRecords?: number;
  distinctImages?: number;
  items: ImageStatsRow[];
}

export interface SandboxHistoryListResponse {
  items: SandboxHistoryItem[];
  period?: { from?: string; to?: string };
  pagination?: {
    page?: number;
    pageSize?: number;
    totalItems?: number;
    totalPages?: number;
    hasNextPage?: boolean;
  };
}

export interface TenantUsageSharePercent {
  time?: number;
  cpu?: number;
  memory?: number;
  /** Equal-weight mean of time/cpu/memory shares; sums to ~100% across tenants. */
  composite?: number;
}

export interface TenantUsageRow {
  tenant: string;
  sandboxCount: number;
  overlapSeconds: number;
  cpuCoreSeconds: number;
  memoryGiSeconds: number;
  sharePercent?: TenantUsageSharePercent;
}

export interface TenantUsageResponse {
  enabled?: boolean;
  basis?: string;
  coverageNote?: string;
  shareFormula?: Record<string, string>;
  period?: { from?: string; to?: string };
  totals?: {
    sandboxCount?: number;
    overlapSeconds?: number;
    cpuCoreSeconds?: number;
    memoryGiSeconds?: number;
    /** Rows counted in sandbox/time totals but missing create-time limits for CPU or memory. */
    limitsMissing?: number;
  };
  tenants?: TenantUsageRow[];
}

export interface Snapshot {
  id: string;
  name?: string;
  description?: string;
  image?: string;
  sandboxId?: string;
  sourceSandboxId?: string;
  tenant?: string;
  status?: { state?: string; message?: string };
  createdAt?: string;
}

export interface SnapshotListResponse {
  items: Snapshot[];
  pagination?: {
    totalItems?: number;
    tenantErrors?: { tenant: string; code: string; message: string }[];
  };
}

export interface PoolItem {
  name: string;
  namespace?: string;
  status?: { state?: string; message?: string };
  spec?: Record<string, unknown>;
}

/** Lifecycle pool create/update body. `name` is required; other fields follow the pool spec. */
export interface PoolUpsertRequest {
  name: string;
  [key: string]: unknown;
}

export interface K8sWorkloadRow {
  tenant?: string;
  namespace?: string;
  name?: string;
  sandboxId?: string;
  phase?: string;
  nodeName?: string;
  podIP?: string;
  startTime?: string;
  ready?: boolean | string;
}

export interface K8sEventRow {
  tenant?: string;
  namespace?: string;
  type?: string;
  reason?: string;
  message?: string;
  count?: number;
  lastTimestamp?: string;
  involvedObject?: { kind?: string; name?: string };
}

export interface K8sListResponse<T> {
  items: T[];
  totalItems?: number;
  disabled?: boolean;
  message?: string;
  errorCode?: string;
}

export interface PoolListResponse {
  items: PoolItem[];
}

export interface DiagnosticContentResponse {
  sandboxId?: string;
  kind?: string;
  scope?: string;
  delivery?: string;
  content?: string;
  contentUrl?: string;
  contentLength?: number;
  truncated?: boolean;
  warnings?: string[];
  archive?: {
    objectKey?: string;
    prefix?: string;
    markerStatus?: string | null;
    objectSizeBytes?: number;
  };
}

export interface PlatformSummary {
  asOf?: string;
  server?: {
    health?: { status?: string };
    healthError?: string | null;
    version?: Record<string, unknown>;
    versionError?: string | null;
  };
  components?: Record<string, {
    status?: string;
    note?: string;
    readyPods?: number;
    totalPods?: number;
    sampleReasons?: string[];
  }>;
}

export interface ApiErrorBody {
  code?: string;
  message?: string;
}

export interface ResourceRecommendationDistributionPoint {
  p50?: number;
  p95?: number;
  max?: number;
}

export interface ResourceRecommendationResponse {
  period?: { from?: string; to?: string };
  sandboxCount?: number;
  sandboxCountWithMetrics?: number;
  sampleCount?: { cpu?: number; memory?: number };
  percentile?: number;
  cpuPercentile?: number;
  memoryPercentile?: number;
  cpuBaseCores?: number;
  memoryBaseBytes?: number;
  requests?: { cpu?: string; memory?: string };
  limits?: { cpu?: string; memory?: string };
  aggregation?: string;
  schemaVersion?: number;
  confidence?: 'ok' | 'low' | string;
  warnings?: string[];
  distribution?: {
    sandboxCountQualified?: number;
    cpuRequestCores?: ResourceRecommendationDistributionPoint;
    memoryRequestBytes?: ResourceRecommendationDistributionPoint;
    cpuPeakCores?: ResourceRecommendationDistributionPoint;
    memoryPeakBytes?: ResourceRecommendationDistributionPoint;
  };
  excludedSandboxes?: { sandboxId: string; reason: string }[];
}

export interface ResourceRecommendationRunSummary {
  id: string;
  tenant?: string | null;
  label?: string;
  sandboxIdFilter?: string;
  windowLabel?: string;
  period?: { from?: string; to?: string };
  createdByRole?: string;
  createdByActor?: string;
  createdAt?: string;
  finishedAt?: string;
  status?: 'pending' | 'running' | 'succeeded' | 'failed' | string;
  errorCode?: string;
  errorMessage?: string;
  requests?: { cpu?: string; memory?: string };
  limits?: { cpu?: string; memory?: string };
  sampleCount?: { cpu?: number; memory?: number };
  sandboxCount?: number;
  sandboxCountWithMetrics?: number;
  percentile?: number;
  cpuPercentile?: number;
  memoryPercentile?: number;
}

export interface ResourceRecommendationRunDetail extends ResourceRecommendationRunSummary {
  result: ResourceRecommendationResponse;
}

export interface ResourceRecommendationRunListResponse {
  items: ResourceRecommendationRunSummary[];
  pagination?: {
    page?: number;
    pageSize?: number;
    totalItems?: number;
    totalPages?: number;
    hasNextPage?: boolean;
  };
}

export interface ResourceRecommendationSettings {
  enabled?: boolean;
  prometheusUrl?: string;
  memoryPromql?: string;
  cpuPromql?: string;
  cpuPeakPromql?: string;
  percentile?: number;
  cpuPercentile?: number;
  memoryPercentile?: number;
  cpuLimitRatio?: number;
  cpuLimitFloor?: string;
  memoryLimitRatio?: number;
  memoryLimitFloor?: string;
  schemaVersion?: number;
}

export interface PlatformGrafanaSettings {
  enabled?: boolean;
  baseUrl?: string;
  dashboardSlug?: string;
  dashboardUid?: string;
  refresh?: string;
  embedMode?: 'direct' | 'proxy';
  varNamespace?: string;
  varPod?: string;
  varNode?: string;
  varDatasource?: string;
  datasourceUid?: string;
  authProxyEnabled?: boolean;
  authProxyUserHeader?: string;
  embedExpandRows?: boolean;
  resourceRecommendation?: ResourceRecommendationSettings;
  persisted?: boolean;
  source?: string;
}

export interface SandboxMonitorPod {
  name?: string;
  namespace?: string;
  nodeName?: string;
  phase?: string;
}

export interface SandboxMonitorResponse {
  enabled?: boolean;
  message?: string;
  embedMode?: string;
  iframeUrl?: string;
  externalUrl?: string;
  datasourceVar?: string;
  datasourceUid?: string;
  namespace?: string;
  tenant?: string;
  sandboxId?: string;
  pods?: SandboxMonitorPod[];
  timeRange?: { from?: string; to?: string };
  warnings?: string[];
}

export interface SandboxImageCatalogItem {
  id: string;
  displayName: string;
  imageUri: string;
  scenarios: string[];
  systemPackages: string[];
  runtimePackages: string[];
  maintainer: string;
  createdBy?: string;
  updatedBy?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface SandboxImageCatalogResponse {
  items: SandboxImageCatalogItem[];
  persisted?: boolean;
  source?: string;
}

export interface SandboxImageCatalogInput {
  displayName: string;
  imageUri: string;
  scenarios: string[];
  systemPackages: string[];
  runtimePackages: string[];
  maintainer?: string;
}

export interface PreheatNodeStatus {
  nodeName: string;
  podName: string;
  state: 'pulling' | 'succeeded' | 'failed';
  message: string;
}

export interface PreheatNodeTaint {
  key: string;
  value?: string;
  effect?: string;
}

export interface PreheatNode {
  name: string;
  taints?: PreheatNodeTaint[];
}

export interface PreheatNodesResponse {
  tenant: string;
  namespace: string;
  nodes: PreheatNode[];
}

export interface PreheatHistoryItem {
  id: string;
  preheatId: string;
  imageId: string;
  imageUri: string;
  tenant: string;
  namespace: string;
  nodeName: string;
  podName: string;
  state: 'pulling' | 'succeeded' | 'failed';
  message: string;
  createdBy?: string;
  createdAt?: string;
  finishedAt?: string;
}

export interface PreheatHistoryResponse {
  persisted: boolean;
  items: PreheatHistoryItem[];
}

export interface PreheatStatusResponse {
  preheatId: string;
  tenant: string;
  namespace: string;
  imageUri?: string;
  nodes: PreheatNodeStatus[];
}

export interface BuildContextManifestFile {
  encoding: 'utf-8' | 'base64';
  size: number;
  sha256?: string;
  ossKey?: string;
}

export interface BuildContextManifest {
  version: number;
  dockerfile: string;
  buildVersion?: string;
  remark?: string;
  files: Record<string, BuildContextManifestFile>;
}

export interface BuildJob {
  taskId: string;
  imageName: string;
  basicStruct: string;
  status: 'building' | 'success' | 'failed' | 'cleaned' | string;
  message: string;
  createdAt?: string;
  finishedAt?: string | null;
}

export interface BuildContextItem {
  id: string;
  tenantId: string;
  displayName: string;
  buildVersion?: string;
  remark?: string;
  status: string;
  manifest: BuildContextManifest;
  dockerfilePath: string;
  tarOssKey?: string | null;
  tarSha256?: string | null;
  tarSizeBytes?: number | null;
  latestBuild?: BuildJob | null;
  createdBy?: string;
  updatedBy?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface BuildContextListResponse {
  persisted: boolean;
  source: string;
  items: BuildContextItem[];
}

export interface BuildContextFileResponse {
  path: string;
  encoding: 'utf-8' | 'base64';
  content: string;
}

