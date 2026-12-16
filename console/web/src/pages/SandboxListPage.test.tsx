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
import { MemoryRouter } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { ApiError, sandboxApi } from '../api/client';
import { I18nProvider } from '../i18n';
import { deferred, type Deferred } from '../test/deferred';
import { SandboxListPage } from './SandboxListPage';

vi.mock('../api/client', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../api/client')>()),
  sandboxApi: { list: vi.fn() },
}));

type ListResponse = Awaited<ReturnType<typeof sandboxApi.list>>;

let pending: Deferred<ListResponse>[];

describe('SandboxListPage', () => {
  beforeEach(() => {
    pending = [];
    vi.mocked(sandboxApi.list).mockReset().mockImplementation(() => {
      const d = deferred<ListResponse>();
      pending.push(d);
      return d.promise;
    });
  });

  it('clears rows and total when a load fails', async () => {
    render(
      <I18nProvider>
        <MemoryRouter>
          <SandboxListPage />
        </MemoryRouter>
      </I18nProvider>,
    );
    await waitFor(() => expect(pending).toHaveLength(1));
    await act(async () =>
      pending[0].resolve({ items: [{ id: 'sbx-1' }], pagination: { totalItems: 45 } } as ListResponse),
    );
    expect(await screen.findByText('sbx-1')).toBeTruthy();
    expect(document.querySelector('.ant-pagination-item-3')).not.toBeNull();

    fireEvent.click(document.querySelector('.ant-pagination-item-2')!);
    await waitFor(() => expect(pending).toHaveLength(2));
    await act(async () => pending[1].reject(new ApiError('INTERNAL', 'boom', 500)));

    expect(screen.queryByText('sbx-1')).toBeNull();
    expect(document.querySelector('.ant-pagination-item-3')).toBeNull();
  });
});
