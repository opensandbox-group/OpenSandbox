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

/**
 * English message dictionary. These values intentionally match the console's
 * existing wording so selecting English does not change any displayed text.
 *
 * This object is the source of truth for message keys: both the locale
 * dictionaries and `t()` are typed from it, so a missing key fails the build.
 */
export const en = {
  'common.language': 'Language',
  'common.refresh': 'Refresh',
  'common.cancel': 'Cancel',
  'common.status': 'Status',
  'common.image': 'Image',
  'common.uptime': 'Uptime',
  'common.remaining': 'Remaining',
  'common.actions': 'Actions',
  'common.overview': 'Overview',
  'common.logs': 'Logs',
  'common.createSandbox': 'Create Sandbox',
  'common.renew': 'Renew',
  'common.delete': 'Delete',
  'common.pause': 'Pause',
  'common.resume': 'Resume',
  'common.shell': 'Shell',

  'nav.sandboxes': 'Sandboxes',
  'nav.sandboxesAllTenants': 'Sandboxes (All Tenants)',
  'nav.snapshots': 'Snapshots',
  'nav.pool': 'Pool',
  'nav.diagnostics': 'Diagnostics',
  'nav.platform': 'Platform',
  'nav.componentHealth': 'Component Health',
  'nav.version': 'Version',
  'nav.k8sWorkloads': 'K8s Workloads',
  'nav.k8sEvents': 'K8s Events',
  'nav.admin': 'Admin',
  'nav.platformFallback': 'platform',
  'nav.signOut': 'Sign Out',
  'nav.sandboxMenu': 'Sandboxes',
  'nav.applyHistory': 'Apply history',
  'nav.resourceRecommendations': 'Resource recommendations',
  'nav.labelStats': 'Label statistics',
  'nav.imageMenu': 'Sandbox images',
  'nav.imageCatalog': 'Image catalog',
  'nav.snapshotHistory': 'Snapshot images',
  'nav.imageRunStats': 'Image run statistics',
  'nav.mirrorAccel': 'Dependency mirrors',
  'nav.imageBuild': 'Build sandbox image',
  'nav.usageAllocation': 'Usage allocation',
  'nav.systemSettings': 'System settings',
  'breadcrumb.recommendationDetail': 'Run detail',

  // Login page.
  'login.title': 'OpenSandbox Console',
  'login.apiKeyNotice':
    'The API key is sent only to the BFF. The browser does not store the Lifecycle key.',
  'login.tenantTab': 'Tenant User',
  'login.tenantApiKey': 'Tenant API Key',
  'login.tenantApiKeyRequired': 'Enter an API key',
  'login.adminTab': 'Platform Admin',
  'login.adminToken': 'BFF Admin Token',
  'login.adminTokenRequired': 'Enter an admin token',
  'login.signIn': 'Sign In',
  'login.tenantSuccess': 'Tenant login successful',
  'login.adminSuccess': 'Admin login successful',
  'login.failed': 'Login failed',

  // Overview page.
  'overview.loadFailed': 'Failed to load overview',
  'overview.running': 'Running',
  'overview.averageUptime': 'Average Uptime',
  'overview.expiresIn30Minutes': 'Expires in 30 Minutes',
  'overview.maximumUptime': 'Maximum Uptime',
  'overview.totalWallClockTime': 'Total Wall-Clock Time',
  'overview.statsUpdatedAt': 'Stats Updated At',
  'overview.totalSandboxes': 'Total Sandboxes',

  // Sandbox list page.
  'sandboxList.title': 'Sandbox',
  'sandboxList.nameOrId': 'Name / ID',
  'sandboxList.createdAt': 'Created At',
  'sandboxList.filterByStatus': 'Filter by status',
  'sandboxList.loadFailed': 'Failed to load',

  // Sandbox create page.
  'sandboxCreate.created': 'Sandbox created',
  'sandboxCreate.failed': 'Failed to create',
  'sandboxCreate.imageUri': 'Image URI',
  'sandboxCreate.imageRequired': 'Enter an image',
  'sandboxCreate.entrypoint': 'Entrypoint (space-separated)',
  'sandboxCreate.entrypointRequired': 'Enter an entrypoint',
  'sandboxCreate.cpu': 'CPU',
  'sandboxCreate.cpuRequired': 'Enter CPU',
  'sandboxCreate.memory': 'Memory',
  'sandboxCreate.memoryRequired': 'Enter memory',
  'sandboxCreate.timeout': 'Timeout (seconds)',
  'sandboxCreate.environmentVariables': 'Environment Variables',
  'sandboxCreate.addEnvironmentVariable': 'Add Environment Variable',
  'sandboxCreate.metadata': 'Metadata',
  'sandboxCreate.addMetadata': 'Add Metadata',
  'sandboxCreate.submit': 'Submit',
  'sandboxCreate.valuePlaceholder': 'value',
  'sandboxCreate.namePlaceholder': 'name',

  // Sandbox detail page.
  'sandboxDetail.statusTimeout': 'Status refresh timed out. Refresh to check the latest sandbox state.',
  'sandboxDetail.loadFailed': 'Failed to load',
  'sandboxDetail.adminTenantWarning':
    'Admins must include the tenant= URL parameter to view details',
  'sandboxDetail.deleteTitle': 'Delete this sandbox?',
  'sandboxDetail.deleteContent': 'This action cannot be undone.',
  'sandboxDetail.deleted': 'Deleted',
  'sandboxDetail.deleteFailed': 'Failed to delete',
  'sandboxDetail.renewed': 'Renewed',
  'sandboxDetail.renewFailed': 'Failed to renew',
  'sandboxDetail.pauseRequested': 'Pause requested',
  'sandboxDetail.resumeRequested': 'Resume requested',
  'sandboxDetail.actionFailed': 'Action failed',
  'sandboxDetail.endpointFailed': 'Failed to get endpoint',
  'sandboxDetail.missingTenant': 'Missing tenant parameter',
  'sandboxDetail.missingTenantDescription':
    'Open this page from the All Tenants sandbox list, or visit {path}',
  'sandboxDetail.runtimeLogs': 'Runtime Logs',
  'sandboxDetail.liveLifecycle': 'Live (Lifecycle)',
  'sandboxDetail.archivedNodeAgent': 'Archived (Node Agent)',
  'sandboxDetail.endpoint': 'Endpoint',
  'sandboxDetail.message': 'Message',
  'sandboxDetail.getEndpoint': 'Get Endpoint',
  'sandboxDetail.renewDescription':
    'Adds the specified number of hours to the current expiresAt value. If no expiration is set, the duration starts now.',
  'sandboxDetail.hours': 'hours',

  // Sandbox lifecycle states (display only; API values stay canonical).
  'sandbox.status.pending': 'Pending',
  'sandbox.status.running': 'Running',
  'sandbox.status.pausing': 'Pausing',
  'sandbox.status.paused': 'Paused',
  'sandbox.status.resuming': 'Resuming',
  'sandbox.status.stopping': 'Stopping',
  'sandbox.status.terminated': 'Terminated',
  'sandbox.status.failed': 'Failed',

  // Diagnostic scopes (display only; API values stay canonical).
  'scope.container': 'container',
  'scope.lifecycle': 'lifecycle',
  'scope.runtime': 'runtime',
  'scope.network': 'network',
  'scope.process': 'process',
  'scope.all': 'all',

  // Live log panel.
  'logPanel.adminTenantWarning': 'Admins must specify a tenant to view logs',
  'logPanel.loadFailed': 'Failed to load logs',
  'logPanel.selectRefresh': 'Select “Refresh” to load logs',
  'logPanel.tooLarge': 'Log is too large. Download it to view.',
  'logPanel.download': 'Download logs ({length} bytes)',
  'logPanel.autoRefresh': 'Auto-refresh: 10s',
  'logPanel.truncated':
    'The server truncated the response. Use the CLI or increase the retention setting to retrieve the full log.',

  // Archived log panel.
  'archivePanel.adminTenantWarning': 'Admins must specify a tenant to view archived logs',
  'archivePanel.loadFailed': 'Failed to load archived logs',
  'archivePanel.notEnabled': 'Archived logs are not enabled',
  'archivePanel.enableHint':
    'Enable node-agent in the cluster and configure read-only OSS credentials in the BFF to use archived logs. The BFF cannot centrally read file sinks. You can still use the Live (Lifecycle) tab under Runtime Logs.',
  'archivePanel.retry': 'Retry',
  'archivePanel.refresh': 'Refresh Archive',
  'archivePanel.objectKey': 'OSS: {objectKey}',
  'archivePanel.truncated':
    'Content was truncated to maxBytes. Download the complete object from OSS.',
  'archivePanel.selectRefresh':
    'Select “Refresh Archive” to load logs from node-agent storage',

  // Log viewer search controls.
  'logViewer.searchPlaceholder': 'Search logs…',
  'logViewer.filterLinesTitle': 'Show matching lines only',
  'logViewer.previousMatch': 'Previous match',
  'logViewer.nextMatch': 'Next match',

  'mirrorAccel.notConfigured':
    'Set VITE_MIRROR_PIP_URL and/or VITE_MIRROR_NPM_URL at web build time to show dependency mirror URLs in the sidebar.',
  'mirrorAccel.description':
    'Optional in-cluster dependency mirror base URLs for sandboxes. Configure per deployment; not enabled in default upstream builds.',

  // Image catalog & preheat.
  'imageCatalog.title': 'Sandbox Image Catalog',
  'imageCatalog.subtitle': 'Shared base sandbox images. Tenants can select or copy URIs when creating sandboxes.',
  'imageCatalog.create': 'Add Image',
  'imageCatalog.edit': 'Edit',
  'imageCatalog.delete': 'Delete',
  'imageCatalog.deleteTitle': 'Delete this image?',
  'imageCatalog.deleteContent': 'Existing sandboxes are unaffected.',
  'imageCatalog.cancel': 'Cancel',
  'imageCatalog.more': 'More',
  'imageCatalog.preheat': 'Preheat Nodes',
  'imageCatalog.createSandbox': 'Create Sandbox',
  'imageCatalog.preheatHistory': 'Preheat History',
  'imageCatalog.readOnlyTitle': 'Catalog is read-only',
  'imageCatalog.readOnlyDesc': 'Enable BFF history DB or configure BFF_IMAGE_CATALOG_PATH to manage catalog images.',
  'imageCatalog.searchPlaceholder': 'Search name, image URI, scenario, or package',
  'imageCatalog.col.name': 'Name',
  'imageCatalog.col.uri': 'Image URI',
  'imageCatalog.col.scenarios': 'Scenarios',
  'imageCatalog.col.systemPackages': 'System Packages',
  'imageCatalog.col.runtimePackages': 'Runtime / Language',
  'imageCatalog.col.maintainer': 'Source',
  'imageCatalog.col.updatedAt': 'Updated At',
  'imageCatalog.col.actions': 'Actions',
  'imageCatalog.loadFailed': 'Failed to load image catalog',
  'imageCatalog.yamlParseFailed': 'Invalid YAML',
  'imageCatalog.updated': 'Image updated',
  'imageCatalog.created': 'Image added',
  'imageCatalog.saveFailed': 'Failed to save',
  'imageCatalog.deleted': 'Deleted',
  'imageCatalog.deleteFailed': 'Failed to delete',
  'imageCatalog.modalCreate': 'Add Sandbox Image',
  'imageCatalog.modalEdit': 'Edit Sandbox Image',

  // Image stats.
  'imageStats.title': 'Image Usage Stats',
  'imageStats.subtitle': 'Aggregated by image_uri from Console history DB across tenant sandbox runs.',
  'imageStats.disabledTitle': 'History stats disabled',
  'imageStats.disabledDesc': 'Configure BFF_HISTORY_ENABLED and BFF_HISTORY_DATABASE_URL.',
  'imageStats.loadFailed': 'Failed to load',
  'imageStats.allTime': 'All Time',
  'imageStats.byMonth': 'By Month',
  'imageStats.refresh': 'Refresh',
  'imageStats.viewHistory': 'View Apply History →',
  'imageStats.totalRecords': 'Total Records',
  'imageStats.distinctImages': 'Distinct Images',
  'imageStats.col.uri': 'Base Image',
  'imageStats.col.count': 'Runs',
  'imageStats.col.share': 'Share',
  'imageStats.col.active': 'Active',
  'imageStats.col.tenants': 'Tenants',
  'imageStats.col.lastUsed': 'Last Used',

  // Preheat dialog & history.
  'preheat.title': 'Node Preheat',
  'preheat.titleWithImage': 'Node Preheat · {name}',
  'preheat.start': 'Start Preheat',
  'preheat.cancel': 'Cancel',
  'preheat.started': 'Preheat started. Check Preheat History for progress.',
  'preheat.startFailed': 'Failed to start preheat',
  'preheat.loadNodesFailed': 'Failed to load nodes',
  'preheat.loadTenantsFailed': 'Failed to load tenants',
  'preheat.desc': 'Pull this image onto selected nodes without creating sandboxes. Check Preheat History for per-node status.',
  'preheat.tenantLabel': 'Tenant: {tenant}',
  'preheat.selectTenant': 'Select tenant',
  'preheat.selectTenantEmpty': 'Select a tenant first',
  'preheat.noNodes': 'No schedulable nodes',
  'preheat.col.node': 'Node',
  'preheat.col.taints': 'Taints',
  'preheat.noTaints': 'None',
  'preheat.historyTitle': 'Preheat History',
  'preheat.historyTitleWithImage': 'Preheat History · {name}',
  'preheat.historyLoadFailed': 'Failed to load preheat history',
  'preheat.historyUnavailable': 'Preheat history unavailable',
  'preheat.historyUnavailableDesc': 'Enable BFF history DB to view node preheat status.',
  'preheat.historyEmpty': 'No preheat records yet',
  'preheat.historyDisabled': 'History DB not enabled',
  'preheat.state.pulling': 'Pulling',
  'preheat.state.succeeded': 'Succeeded',
  'preheat.state.failed': 'Failed',
  'preheat.col.startedAt': 'Started At',
  'preheat.col.tenant': 'Tenant',
  'preheat.col.state': 'Status',
  'preheat.col.message': 'Message',
} as const;

export type MessageKey = keyof typeof en;

/** Shape every locale dictionary must implement. */
export type Messages = Record<MessageKey, string>;

export type TranslateParams = Record<string, string | number>;

export type Translate = (key: MessageKey, params?: TranslateParams) => string;
