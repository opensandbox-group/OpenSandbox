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

import { ConfigProvider } from 'antd';
import { BrowserRouter, Navigate, Route, Routes } from 'react-router-dom';

import { AuthProvider, RequireAdmin, RequireAuth } from './auth/AuthContext';
import { I18nProvider, antdLocales, useI18n } from './i18n';
import { AppLayout } from './layout/AppLayout';
import { AdminSandboxesPage } from './pages/AdminSandboxesPage';
import { DiagnosticsPage } from './pages/DiagnosticsPage';
import { LabelStatsPage } from './pages/LabelStatsPage';
import { LoginPage } from './pages/LoginPage';
import { MirrorAccelPage } from './pages/MirrorAccelPage';
import { OverviewPage } from './pages/OverviewPage';
import { PoolsPage } from './pages/PoolsPage';
import { SandboxCreatePage } from './pages/SandboxCreatePage';
import { SandboxDetailPage } from './pages/SandboxDetailPage';
import { SandboxHistoryPage } from './pages/SandboxHistoryPage';
import { SandboxImageBuildPage } from './pages/SandboxImageBuildPage';
import { SandboxImageListPage } from './pages/SandboxImageListPage';
import { SandboxImageStatsPage } from './pages/SandboxImageStatsPage';
import { SandboxListPage } from './pages/SandboxListPage';
import { SandboxResourceRecommendationPage } from './pages/SandboxResourceRecommendationPage';
import { SandboxShellPage } from './pages/SandboxShellPage';
import { SnapshotsPage } from './pages/SnapshotsPage';
import { TenantUsagePage } from './pages/TenantUsagePage';
import { ComponentHealthPage } from './pages/platform/ComponentHealthPage';
import { K8sEventsPage } from './pages/platform/K8sEventsPage';
import { K8sWorkloadsPage } from './pages/platform/K8sWorkloadsPage';
import { SystemSettingsPage } from './pages/platform/SystemSettingsPage';
import { VersionPage } from './pages/platform/VersionPage';

const consoleTheme = {
  token: {
    borderRadius: 8,
    colorPrimary: '#1677ff',
    fontSize: 14,
  },
  components: {
    Menu: {
      itemHeight: 40,
      itemMarginInline: 8,
      iconSize: 16,
    },
    Card: {
      borderRadiusLG: 10,
      paddingLG: 20,
    },
    Table: {
      headerBg: '#fafafa',
    },
    Breadcrumb: {
      fontSize: 14,
    },
  },
};

function ConsoleApp() {
  const { locale } = useI18n();

  return (
    <ConfigProvider locale={antdLocales[locale]} theme={consoleTheme}>
      <BrowserRouter>
        <AuthProvider>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route
              element={
                <RequireAuth>
                  <AppLayout />
                </RequireAuth>
              }
            >
              <Route index element={<OverviewPage />} />
              <Route path="sandboxes" element={<SandboxListPage />} />
              <Route path="sandboxes/new" element={<SandboxCreatePage />} />
              <Route path="sandboxes/:id/shell" element={<SandboxShellPage />} />
              <Route path="history/sandboxes" element={<SandboxHistoryPage />} />
              <Route path="history/label-stats" element={<LabelStatsPage />} />
              <Route path="history/resource-recommendations" element={<SandboxResourceRecommendationPage />} />
              <Route
                path="history/resource-recommendations/:runId"
                element={<SandboxResourceRecommendationPage />}
              />
              <Route path="history/mirror-accel" element={<MirrorAccelPage />} />
              <Route path="images/list" element={<SandboxImageListPage />} />
              <Route path="history/images" element={<SandboxImageStatsPage />} />
              <Route path="images/sandbox-build" element={<SandboxImageBuildPage />} />
              <Route path="history/usage" element={<TenantUsagePage />} />
              <Route path="sandboxes/:id" element={<SandboxDetailPage />} />
              <Route
                path="admin/sandboxes"
                element={
                  <RequireAdmin>
                    <AdminSandboxesPage />
                  </RequireAdmin>
                }
              />
              <Route path="snapshots" element={<SnapshotsPage />} />
              <Route
                path="pools"
                element={
                  <RequireAdmin>
                    <PoolsPage />
                  </RequireAdmin>
                }
              />
              <Route path="diagnostics" element={<DiagnosticsPage />} />
              <Route
                path="platform/settings"
                element={
                  <RequireAdmin>
                    <SystemSettingsPage />
                  </RequireAdmin>
                }
              />
              <Route path="platform/health" element={<ComponentHealthPage />} />
              <Route path="platform/version" element={<VersionPage />} />
              <Route
                path="platform/k8s/workloads"
                element={
                  <RequireAdmin>
                    <K8sWorkloadsPage />
                  </RequireAdmin>
                }
              />
              <Route
                path="platform/k8s/events"
                element={
                  <RequireAdmin>
                    <K8sEventsPage />
                  </RequireAdmin>
                }
              />
            </Route>
            <Route path="*" element={<Navigate to="/" replace />} />
          </Routes>
        </AuthProvider>
      </BrowserRouter>
    </ConfigProvider>
  );
}

export default function App() {
  return (
    <I18nProvider>
      <ConsoleApp />
    </I18nProvider>
  );
}