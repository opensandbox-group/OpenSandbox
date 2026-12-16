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
import { MemoryRouter, Route, Routes, useNavigate, type NavigateFunction } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { ApiError, adminApi } from '../api/client';
import type { Sandbox } from '../api/types';
import { I18nProvider } from '../i18n';
import { deferred, type Deferred } from '../test/deferred';
import { SandboxDetailPage } from './SandboxDetailPage';

vi.mock('../auth/AuthContext', () => ({ useAuth: () => ({ user: { role: 'admin' } }) }));
vi.mock('../components/SandboxLogPanel', () => ({ SandboxLogPanel: () => null }));
vi.mock('../components/SandboxArchiveLogPanel', () => ({ SandboxArchiveLogPanel: () => null }));
vi.mock('../api/client', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../api/client')>()),
  adminApi: {
    getSandbox: vi.fn(),
    pauseSandbox: vi.fn(),
    resumeSandbox: vi.fn(),
    renewSandbox: vi.fn(),
    removeSandbox: vi.fn(),
    sandboxEndpoint: vi.fn(),
  },
}));

const sandbox = (id: string) =>
  ({
    id,
    image: { uri: `image-${id}` },
    status: { state: 'Running' },
    expiresAt: '2030-01-01T00:00:00Z',
  }) as Sandbox;

let gets: Record<string, Deferred<Sandbox>[]>;
let navigate: NavigateFunction;

function NavigateProbe() {
  navigate = useNavigate();
  return null;
}

function renderAt(path: string) {
  render(
    <I18nProvider>
      <MemoryRouter initialEntries={[path]}>
        <NavigateProbe />
        <Routes>
          <Route path="/sandboxes/:id" element={<SandboxDetailPage />} />
        </Routes>
      </MemoryRouter>
    </I18nProvider>,
  );
}

async function settle(id: string, value: Sandbox | Error, index = -1) {
  await waitFor(() => expect(gets[id]?.length ?? 0).toBeGreaterThan(0));
  const d = gets[id].at(index)!;
  await act(async () => (value instanceof Error ? d.reject(value) : d.resolve(value)));
}

describe('SandboxDetailPage', () => {
  beforeEach(() => {
    gets = {};
    vi.mocked(adminApi.getSandbox).mockReset().mockImplementation((id) => {
      const d = deferred<Sandbox>();
      (gets[id] ??= []).push(d);
      return d.promise;
    });
  });

  it('drops a late response for the previous sandbox', async () => {
    renderAt('/sandboxes/a?tenant=t1');
    await waitFor(() => expect(gets.a).toHaveLength(1));

    act(() => navigate('/sandboxes/b?tenant=t1'));
    await settle('b', sandbox('b'));
    expect(await screen.findByText('image-b')).toBeTruthy();

    await settle('a', sandbox('a'));
    expect(screen.queryByText('image-a')).toBeNull();
    expect(screen.getByText('image-b')).toBeTruthy();
  });

  it('clears the sandbox and disables Renew when a refresh fails', async () => {
    renderAt('/sandboxes/a?tenant=t1');
    await settle('a', sandbox('a'));
    expect(await screen.findByText('image-a')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(gets.a).toHaveLength(2));
    await settle('a', new ApiError('INTERNAL', 'boom', 500));

    expect(screen.queryByText('image-a')).toBeNull();
    expect((screen.getByRole('button', { name: 'Renew' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('ignores the reload of an action that finishes after switching sandbox', async () => {
    const pause = deferred<void>();
    vi.mocked(adminApi.pauseSandbox).mockReset().mockReturnValue(pause.promise as never);
    renderAt('/sandboxes/a?tenant=t1');
    await settle('a', sandbox('a'));
    fireEvent.click(await screen.findByRole('button', { name: 'Pause' }));

    act(() => navigate('/sandboxes/b?tenant=t1'));
    await waitFor(() => expect(gets.b).toHaveLength(1));
    await act(async () => pause.resolve());

    expect(gets.a).toHaveLength(1);
    await settle('b', sandbox('b'));
    expect(await screen.findByText('image-b')).toBeTruthy();
    expect(screen.queryByText('image-a')).toBeNull();
  });
});
