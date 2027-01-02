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

import type { BreadcrumbProps } from 'antd';
import { Link } from 'react-router-dom';

import type { Translate } from '../i18n';

function crumbLink(to: string, label: string) {
  return <Link to={to}>{label}</Link>;
}

function shortId(id: string, max = 12): string {
  if (id.length <= max) return id;
  return `${id.slice(0, max)}…`;
}

const PLATFORM_PATHS = [
  '/platform/settings',
  '/platform/health',
  '/platform/version',
  '/platform/k8s/workloads',
  '/platform/k8s/events',
] as const;

function platformCrumbLabel(pathname: string, t: Translate): string | null {
  switch (pathname) {
    case '/platform/settings':
      return t('nav.systemSettings');
    case '/platform/health':
      return t('nav.componentHealth');
    case '/platform/version':
      return t('nav.version');
    case '/platform/k8s/workloads':
      return t('nav.k8sWorkloads');
    case '/platform/k8s/events':
      return t('nav.k8sEvents');
    default:
      return null;
  }
}

/** Header breadcrumbs aligned with extended console routes. */
export function buildRouteBreadcrumbs(
  pathname: string,
  params: { id?: string },
  isAdmin: boolean,
  t: Translate,
): BreadcrumbProps['items'] {
  const home = { title: crumbLink('/', t('common.overview')) };
  const runningListPath = isAdmin ? '/admin/sandboxes' : '/sandboxes';
  const runningLabel = isAdmin ? t('nav.sandboxesAllTenants') : t('nav.sandboxes');
  const sandboxGroup = { title: t('nav.sandboxMenu') };

  if (pathname === '/' || pathname === '') {
    return [{ title: t('common.overview') }];
  }

  if (pathname === runningListPath) {
    return [home, sandboxGroup, { title: runningLabel }];
  }

  if (pathname === '/sandboxes/new') {
    return [
      home,
      { title: crumbLink('/sandboxes', runningLabel) },
      { title: t('common.createSandbox') },
    ];
  }

  if (pathname.startsWith('/sandboxes/') && params.id) {
    return [
      home,
      { title: crumbLink(runningListPath, runningLabel) },
      { title: shortId(params.id) },
    ];
  }

  if (pathname === '/history/sandboxes') {
    return [home, sandboxGroup, { title: t('nav.applyHistory') }];
  }

  if (pathname === '/history/label-stats') {
    return [home, sandboxGroup, { title: t('nav.labelStats') }];
  }

  if (pathname === '/history/resource-recommendations') {
    return [home, sandboxGroup, { title: t('nav.resourceRecommendations') }];
  }

  if (pathname.startsWith('/history/resource-recommendations/')) {
    return [
      home,
      sandboxGroup,
      { title: crumbLink('/history/resource-recommendations', t('nav.resourceRecommendations')) },
      { title: t('breadcrumb.recommendationDetail') },
    ];
  }

  const imageGroup = { title: t('nav.imageMenu') };

  if (pathname === '/images/list') {
    return [home, imageGroup, { title: t('nav.imageCatalog') }];
  }

  if (pathname === '/history/images') {
    return [home, imageGroup, { title: t('nav.imageRunStats') }];
  }

  if (pathname === '/history/mirror-accel') {
    return [home, imageGroup, { title: t('nav.mirrorAccel') }];
  }

  if (pathname === '/images/sandbox-build') {
    return [home, imageGroup, { title: t('nav.imageBuild') }];
  }

  if (pathname === '/history/usage') {
    return [home, { title: t('nav.usageAllocation') }];
  }

  if (pathname === '/snapshots') {
    return [home, imageGroup, { title: t('nav.snapshotHistory') }];
  }

  if (pathname === '/pools') {
    return [home, { title: t('nav.pool') }];
  }

  if (pathname === '/diagnostics') {
    return [home, { title: t('nav.diagnostics') }];
  }

  if ((PLATFORM_PATHS as readonly string[]).includes(pathname)) {
    const platformLabel = platformCrumbLabel(pathname, t);
    if (platformLabel) {
      return [home, { title: t('nav.platform') }, { title: platformLabel }];
    }
  }

  return [home, { title: pathname }];
}
