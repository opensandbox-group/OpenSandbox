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

import { ConnectionConfig, type ConnectionConfigOptions } from "./config/connection.js";
import { createDefaultAdapterFactory } from "./factory/defaultAdapterFactory.js";
import type { AdapterFactory } from "./factory/adapterFactory.js";
import type { Diagnostics } from "./services/diagnostics.js";
import type { DiagnosticContext, DiagnosticContent } from "./models/diagnostics.js";
import { requireDiagnostics } from "./adapters/diagnosticsAdapter.js";

import type {
  CreateSnapshotRequest,
  ListSandboxesResponse,
  ListSnapshotsParams,
  ListSnapshotsResponse,
  RenewSandboxExpirationResponse,
  SandboxId,
  SandboxInfo,
  SandboxMetadataPatch,
  SnapshotInfo,
} from "./models/sandboxes.js";
import type {
  CreateTemplateRequest,
  ListTemplatesParams,
  ListTemplatesResponse,
  TemplateInfo,
} from "./models/templates.js";
import type { Sandboxes } from "./services/sandboxes.js";

export interface SandboxManagerOptions {
  /**
   * Connection configuration for calling the OpenSandbox Lifecycle API.
   */
  connectionConfig?: ConnectionConfig | ConnectionConfigOptions;
  /**
   * Advanced override: inject a custom adapter factory (custom transports, dependency injection).
   */
  adapterFactory?: AdapterFactory;
}

export interface SandboxFilter {
  /**
   * Filter by sandbox lifecycle states.
   */
  states?: string[];
  /**
   * Filter by metadata key-value pairs.
   */
  metadata?: Record<string, string>;
  /**
   * Pagination page number (1-indexed).
   */
  page?: number;
  /**
   * Number of items per page.
   */
  pageSize?: number;
}

/**
 * Administrative interface for managing sandboxes (list/get/pause/resume/kill/renew).
 *
 * For interacting *inside* a sandbox, use {@link Sandbox}.
 */
export class SandboxManager {
  private readonly diagnostics?: Diagnostics;
  private readonly sandboxes: Sandboxes;
  private readonly connectionConfig: ConnectionConfig;
  /** True when this manager allocated (and may close) the transport. */
  private readonly ownsTransport: boolean;

  private constructor(opts: {
    sandboxes: Sandboxes;
    diagnostics?: Diagnostics;
    connectionConfig: ConnectionConfig;
    ownsTransport: boolean;
  }) {
    this.sandboxes = opts.sandboxes;
    this.diagnostics = opts.diagnostics;
    this.connectionConfig = opts.connectionConfig;
    this.ownsTransport = opts.ownsTransport;
  }

  static create(opts: SandboxManagerOptions = {}): SandboxManager {
    const baseConnectionConfig = opts.connectionConfig instanceof ConnectionConfig
      ? opts.connectionConfig
      : new ConnectionConfig(opts.connectionConfig);
    const connectionConfig = baseConnectionConfig.withTransportIfMissing();
    // Caller-initialized transports are closed by their owner (mirrors Sandbox).
    const ownsTransport = connectionConfig !== baseConnectionConfig;
    const lifecycleBaseUrl = connectionConfig.getBaseUrl();
    const adapterFactory = opts.adapterFactory ?? createDefaultAdapterFactory();
    let sandboxes: Sandboxes;
    let diagnostics: Diagnostics | undefined;
    try {
      ({ sandboxes, diagnostics } = adapterFactory.createLifecycleStack({
        connectionConfig,
        lifecycleBaseUrl,
      }));
    } catch (err) {
      if (ownsTransport) {
        void connectionConfig.closeTransport().catch(() => undefined);
      }
      throw err;
    }
    return new SandboxManager({ sandboxes, diagnostics, connectionConfig, ownsTransport });
  }

  listSandboxInfos(filter: SandboxFilter = {}): Promise<ListSandboxesResponse> {
    return this.sandboxes.listSandboxes({
      states: filter.states,
      metadata: filter.metadata,
      page: filter.page,
      pageSize: filter.pageSize,
    });
  }

  getSandboxInfo(sandboxId: SandboxId): Promise<SandboxInfo> {
    return this.sandboxes.getSandbox(sandboxId);
  }

  getDiagnosticContext(sandboxId: SandboxId): Promise<DiagnosticContext> {
    return requireDiagnostics(this.diagnostics).getContext(sandboxId);
  }

  getDiagnosticLogs(sandboxId: SandboxId, scope: string): Promise<DiagnosticContent> {
    return requireDiagnostics(this.diagnostics).getLogs(sandboxId, scope);
  }

  getDiagnosticEvents(sandboxId: SandboxId, scope: string): Promise<DiagnosticContent> {
    return requireDiagnostics(this.diagnostics).getEvents(sandboxId, scope);
  }

  patchSandboxMetadata(
    sandboxId: SandboxId,
    patch: SandboxMetadataPatch,
  ): Promise<SandboxInfo> {
    return this.sandboxes.patchSandboxMetadata(sandboxId, patch);
  }

  /**
   * Request irreversible sandbox termination. Resolves when deletion is accepted;
   * runtime cleanup may continue afterward.
   */
  killSandbox(sandboxId: SandboxId, signal?: AbortSignal): Promise<void> {
    return this.sandboxes.deleteSandbox(sandboxId, signal);
  }

  pauseSandbox(sandboxId: SandboxId): Promise<void> {
    return this.sandboxes.pauseSandbox(sandboxId);
  }

  resumeSandbox(sandboxId: SandboxId, timeoutSeconds?: number): Promise<void> {
    return timeoutSeconds === undefined
      ? this.sandboxes.resumeSandbox(sandboxId)
      : this.sandboxes.resumeSandbox(sandboxId, undefined, timeoutSeconds);
  }

  /**
   * Renew expiration by setting expiresAt to now + timeoutSeconds, or pass
   * `null` to clear automatic expiration and switch to manual cleanup mode.
   */
  async renewSandbox(
    sandboxId: SandboxId,
    timeoutSeconds: number | null,
  ): Promise<RenewSandboxExpirationResponse> {
    if (timeoutSeconds === null) {
      return await this.sandboxes.renewSandboxExpiration(sandboxId, { expiresAt: null });
    }
    if (typeof timeoutSeconds !== "number" || !Number.isFinite(timeoutSeconds) || timeoutSeconds <= 0) {
      throw new Error(
        `timeoutSeconds must be a positive finite number or null, got ${timeoutSeconds}`,
      );
    }
    const expiresAt = new Date(Date.now() + timeoutSeconds * 1000).toISOString();
    return await this.sandboxes.renewSandboxExpiration(sandboxId, { expiresAt });
  }

  createSnapshot(sandboxId: SandboxId, req?: CreateSnapshotRequest): Promise<SnapshotInfo> {
    return this.sandboxes.createSnapshot(sandboxId, req);
  }

  getSnapshot(snapshotId: string): Promise<SnapshotInfo> {
    return this.sandboxes.getSnapshot(snapshotId);
  }

  listSnapshots(filter: ListSnapshotsParams = {}): Promise<ListSnapshotsResponse> {
    return this.sandboxes.listSnapshots(filter);
  }

  deleteSnapshot(snapshotId: string): Promise<void> {
    return this.sandboxes.deleteSnapshot(snapshotId);
  }

  /**
   * Create a fsb template (golden-image build).
   *
   * The build is asynchronous: the response starts at `status.phase: Pending`;
   * poll `getTemplate` until `Succeeded` (or `Failed`).
   */
  createTemplate(req: CreateTemplateRequest): Promise<TemplateInfo> {
    return this.sandboxes.createTemplate(req);
  }

  /**
   * Get a template with its latest build status by id.
   */
  getTemplate(templateId: string): Promise<TemplateInfo> {
    return this.sandboxes.getTemplate(templateId);
  }

  /**
   * List templates with metadata filtering and pagination options.
   */
  listTemplates(filter: ListTemplatesParams = {}): Promise<ListTemplatesResponse> {
    return this.sandboxes.listTemplates(filter);
  }

  /**
   * Delete a template by id. Running sandboxes are unaffected.
   */
  deleteTemplate(templateId: string): Promise<void> {
    return this.sandboxes.deleteTemplate(templateId);
  }

  /**
   * Release the HTTP agent resources allocated for this manager instance.
   *
   * Caller-initialized configs stay caller-owned — close them yourself via
   * `connectionConfig.closeTransport()`.
   */
  async close(): Promise<void> {
    // Shared (caller-initialized) transports are closed by their owner.
    if (this.ownsTransport) {
      await this.connectionConfig.closeTransport();
    }
  }
}
