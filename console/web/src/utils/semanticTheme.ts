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

import { SANDBOX_STATES } from './format';

/** Shared semantic colors for console log ANSI output, Ant Design tags, and related UI. */

export const LOG_ANSI = {
  reset: '\x1b[0m',
  dim: '\x1b[90m',
  red: '\x1b[31m',
  green: '\x1b[32m',
  yellow: '\x1b[33m',
  blue: '\x1b[34m',
  magenta: '\x1b[35m',
  cyan: '\x1b[36m',
} as const;

const TENANT_TAG_COLORS = [
  'blue',
  'geekblue',
  'purple',
  'cyan',
  'green',
  'orange',
  'gold',
  'magenta',
] as const;

export type TenantTagColor = (typeof TENANT_TAG_COLORS)[number];

const LABEL_TAG_COLORS = [
  'magenta',
  'red',
  'volcano',
  'orange',
  'gold',
  'lime',
  'green',
  'cyan',
  'blue',
  'geekblue',
  'purple',
] as const;

/** Map each label key to a stable tag color. */
export function labelTagColor(key: string): (typeof LABEL_TAG_COLORS)[number] {
  let h = 0;
  for (let i = 0; i < key.length; i++) h = (h * 33 + key.charCodeAt(i)) >>> 0;
  return LABEL_TAG_COLORS[h % LABEL_TAG_COLORS.length];
}

/** Map tenant names to stable tag colors across all tables. */
export function tenantTagColor(tenant: string): TenantTagColor {
  let h = 0;
  for (let i = 0; i < tenant.length; i++) h = (h * 31 + tenant.charCodeAt(i)) >>> 0;
  return TENANT_TAG_COLORS[h % TENANT_TAG_COLORS.length];
}

/** Matches Lifecycle enum values case-insensitively. */
export function normalizeSandboxState(state: string): string {
  const trimmed = state.trim();
  const canonical = SANDBOX_STATES.find((s) => s.toLowerCase() === trimmed.toLowerCase());
  return canonical ?? trimmed;
}

/** Map sandbox lifecycle status to Ant Design tag colors. Only Failed is an error; Terminated is a normal end state. */
export function sandboxStateTagColor(state?: string | null): string | undefined {
  if (!state?.trim()) return undefined;
  switch (normalizeSandboxState(state)) {
    case 'Running':
    case 'Ready':
    case 'Success':
      return 'success';
    case 'Failed':
      return 'error';
    case 'Terminated':
      return 'green';
    case 'Paused':
      return 'cyan';
    case 'Pending':
    case 'Pausing':
    case 'Resuming':
      return 'processing';
    case 'Stopping':
      return 'orange';
    default:
      return 'blue';
  }
}

/** Map log levels, including zap's warn and Python's single-letter I, to ANSI foreground colors. */
export function logLevelAnsi(level: string): string {
  const u = level.toUpperCase();
  if (
    u === 'ERROR' ||
    u === 'ERR' ||
    u === 'FATAL' ||
    u === 'PANIC' ||
    u === 'CRITICAL' ||
    u === 'E' ||
    u === 'C' ||
    u === 'F'
  ) {
    return LOG_ANSI.red;
  }
  if (u === 'WARN' || u === 'WARNING' || u === 'W') return LOG_ANSI.yellow;
  if (u === 'DEBUG' || u === 'TRACE' || u === 'D' || u === 'T') return LOG_ANSI.blue;
  if (u === 'INFO' || u === 'I') return LOG_ANSI.green;
  return LOG_ANSI.reset;
}
