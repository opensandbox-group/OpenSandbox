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

import { Select, message } from 'antd';
import { useEffect, useMemo, useState } from 'react';

import { adminApi } from '../api/client';
import type { ConsoleTenant } from '../api/types';

/** Select value meaning no tenant filter (all tenants). */
export const ALL_TENANTS = '__all__';

export function tenantFilterToQuery(value: string): string | undefined {
  return value === ALL_TENANTS ? undefined : value;
}

type Props = {
  value?: string;
  onChange: (value: string, tenant?: ConsoleTenant) => void;
  width?: number;
  placeholder?: string;
  /** When false, the list has no "All tenants" option and a tenant must be chosen. */
  includeAll?: boolean;
};

export function AdminTenantSelect({
  value,
  onChange,
  width = 240,
  placeholder,
  includeAll = true,
}: Props) {
  const [tenants, setTenants] = useState<ConsoleTenant[]>([]);

  useEffect(() => {
    void (async () => {
      try {
        const data = await adminApi.listTenants();
        setTenants(data.items ?? []);
      } catch (error) {
        setTenants([]);
        message.error(error instanceof Error ? error.message : 'Failed to load tenants');
      }
    })();
  }, []);

  const options = useMemo(() => {
    const choices = tenants.map((t) => ({
      label: t.namespace ? `${t.name} (${t.namespace})` : t.name,
      value: t.name,
    }));
    return includeAll ? [{ label: 'All tenants', value: ALL_TENANTS }, ...choices] : choices;
  }, [tenants, includeAll]);

  return (
    <Select
      showSearch
      style={{ width }}
      value={value}
      onChange={(name) => onChange(name, tenants.find((t) => t.name === name))}
      options={options}
      optionFilterProp="label"
      placeholder={placeholder ?? 'All tenants'}
    />
  );
}
