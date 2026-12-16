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


import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { ApiError, adminApi } from '../api/client';
import { I18nProvider } from '../i18n';
import { deferred, type Deferred } from '../test/deferred';
import { SnapshotsPage } from './SnapshotsPage';

vi.mock('../auth/AuthContext', () => ({ useAuth: () => ({ user: { role: 'admin' } }) }));
vi.mock('../api/client', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../api/client')>()),
  adminApi: { listSnapshots: vi.fn(), deleteSnapshot: vi.fn(), createSnapshot: vi.fn() },
}));

type ListResponse = Awaited<ReturnType<typeof adminApi.listSnapshots>>;

const page = (tenant: string): ListResponse =>
  ({
    items: [{ id: `snap-${tenant}`, sandboxId: 'sbx' }],
    pagination: { totalItems: 45 },
  }) as ListResponse;

let pending: Deferred<ListResponse>[];

function selectTenant(value: string) {
  const input = screen.getByPlaceholderText('Tenant name');
  fireEvent.change(input, { target: { value } });
  fireEvent.keyDown(input, { key: 'Enter', code: 'Enter', keyCode: 13 });
  fireEvent.keyUp(input, { key: 'Enter', code: 'Enter', keyCode: 13 });
}

const renderPage = () =>
  render(
    <I18nProvider>
      <SnapshotsPage />
    </I18nProvider>,
  );

const pageThree = () => document.querySelector('.ant-pagination-item-3');

describe('SnapshotsPage', () => {
  beforeEach(() => {
    pending = [];
    vi.mocked(adminApi.listSnapshots).mockReset().mockImplementation(() => {
      const d = deferred<ListResponse>();
      pending.push(d);
      return d.promise;
    });
  });

  it('drops a late response after the tenant is cleared', async () => {
    renderPage();
    selectTenant('alpha');
    await waitFor(() => expect(pending).toHaveLength(1));

    selectTenant('');
    await act(async () => pending[0].resolve(page('alpha')));

    expect(screen.queryByText('snap-alpha')).toBeNull();
    expect(pageThree()).toBeNull();
  });

  it('hides the previous tenant rows while the next tenant loads', async () => {
    renderPage();
    selectTenant('alpha');
    await waitFor(() => expect(pending).toHaveLength(1));
    await act(async () => pending[0].resolve(page('alpha')));
    expect(await screen.findByText('snap-alpha')).toBeTruthy();

    selectTenant('beta');

    await waitFor(() => expect(screen.queryByText('snap-alpha')).toBeNull());
    expect(pageThree()).toBeNull();
  });

  it('clears rows and total when a load fails', async () => {
    renderPage();
    selectTenant('alpha');
    await waitFor(() => expect(pending).toHaveLength(1));
    await act(async () => pending[0].resolve(page('alpha')));
    expect(await screen.findByText('snap-alpha')).toBeTruthy();
    expect(pageThree()).not.toBeNull();

    fireEvent.click(document.querySelector('.ant-pagination-item-2')!);
    await waitFor(() => expect(pending).toHaveLength(2));
    await act(async () => pending[1].reject(new ApiError('INTERNAL', 'boom', 500)));

    expect(screen.queryByText('snap-alpha')).toBeNull();
    expect(pageThree()).toBeNull();
  });
});
