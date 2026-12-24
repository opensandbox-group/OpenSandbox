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
 * Domain models for sandbox lifecycle.
 *
 * IMPORTANT:
 * - These are NOT OpenAPI-generated types.
 * - They are intentionally stable and JS-friendly.
 *
 * The internal OpenAPI schemas may change frequently; adapters map responses into these models.
 */

export type SandboxId = string;

/**
 * Registry authentication accepts only username and password on the lifecycle API.
 * Additional properties are forwarded as supplied and rejected with HTTP 400.
 */
export interface ImageAuth extends Record<string, unknown> {
  username?: string;
  password?: string;
  /** @deprecated Use password for registry tokens; the lifecycle API rejects this key. */
  token?: string;
}

export interface ImageSpec {
  uri: string;
  auth?: ImageAuth;
}

export interface PlatformSpec extends Record<string, unknown> {
  /**
   * Target operating system for sandbox provisioning.
   */
  os: "linux" | "windows";
  /**
   * Target CPU architecture for sandbox provisioning.
   */
  arch: "amd64" | "arm64";
}

export type ResourceLimits = Record<string, string>;

export type NetworkRuleAction = "allow" | "deny";

/**
 * An egress rule: `target`, `ports`, or both. The union encodes that
 * invariant at compile time (`target` used to be required).
 *
 * - `target`: FQDN, wildcard domain ("*.example.com"), IP, or CIDR.
 * - `ports`: TCP destination ports (each 1-65535, at least one, at most 256
 *   per rule — enforced server-side). Without a target the rule applies
 *   across all IPv4/IPv6 destinations, but under `defaultAction: deny` the
 *   DNS proxy only matches domain rules, so hostname lookups still fail —
 *   this shape serves direct-IP clients.
 * - A domain `target` combined with `ports` is rejected (domain rules have
 *   no port dimension).
 */
export type NetworkRule = (
  | { action: NetworkRuleAction; target: string; ports?: number[] }
  | { action: NetworkRuleAction; target?: string; ports: number[] }
) & Record<string, unknown>;

export interface NetworkPolicy extends Record<string, unknown> {
  /**
   * Default action when no egress rule matches. Defaults to "deny".
   */
  defaultAction?: NetworkRuleAction;
  /**
   * List of egress rules evaluated in order.
   */
  egress?: NetworkRule[];
}


export interface CredentialProxyConfig extends Record<string, unknown> {
  /**
   * Enable transparent MITM support required by Credential Vault injection.
   */
  enabled?: boolean;
}

export interface InlineCredentialSource extends Record<string, unknown> {
  /**
   * Credential source type. Defaults to "inline" when omitted.
   */
  type?: "inline";
  /**
   * Write-only inline credential value. This field is accepted in create/patch
   * requests and is never present in Credential Vault state responses.
   */
  value: string;
  endpoint?: never;
}

export interface ExchangeCredentialSource extends Record<string, unknown> {
  type: "exchange";
  /**
   * Header-resolver endpoint (`unix:///path` or `https://host[:port]`).
   */
  endpoint: string;
  value?: never;
}

export interface Credential extends Record<string, unknown> {
  /**
   * Sandbox-local credential name.
   */
  name: string;
  /**
   * Write-only credential source (inline material or exchange endpoint).
   */
  source: InlineCredentialSource | ExchangeCredentialSource;
}

export type CredentialMatchScheme = "https" | "http";

export interface CredentialMatch extends Record<string, unknown> {
  /**
   * URL schemes to match. Defaults to HTTPS in the sidecar.
   */
  schemes?: CredentialMatchScheme[];
  /**
   * @deprecated Port is derived from scheme (https→443, http→80). Values other than 80 or 443 are rejected by the server.
   */
  ports?: number[];
  /**
   * Exact FQDNs or leftmost-label wildcards.
   */
  hosts: string[];
  /**
   * HTTP methods to match.
   */
  methods?: string[];
  /**
   * Request paths to match.
   */
  paths?: string[];
}

export type CredentialSubstitutionSurface = "path" | "query" | "header" | "body";

export interface CredentialSubstitution extends Record<string, unknown> {
  /**
   * Name of the sandbox-local credential used as the replacement value.
   */
  credential: string;
  /**
   * Literal placeholder to replace.
   */
  placeholder: string;
  /**
   * Request surfaces where the placeholder may be replaced.
   */
  in: CredentialSubstitutionSurface[];
}

export interface CustomHeaderEntry extends Record<string, unknown> {
  /**
   * Header name to inject.
   */
  name: string;
  /**
   * Name of the sandbox-local credential to inject as this header value.
   */
  credential: string;
}

interface CredentialAuthSubstitutions {
  substitutions?: CredentialSubstitution[];
  bodyDigest?: never;
}

export type CredentialAuth =
  | ({
      type: "bearer";
      credential: string;
    } & CredentialAuthSubstitutions)
  | ({
      type: "basic";
      /**
       * Credential containing pre-encoded base64(username:password).
       */
      credential: string;
    } & CredentialAuthSubstitutions)
  | ({
      type: "apiKey";
      name: string;
      credential: string;
    } & CredentialAuthSubstitutions)
  | ({
      type: "customHeaders";
      headers: CustomHeaderEntry[];
    } & CredentialAuthSubstitutions)
  | ({
      type: "passthrough";
    } & CredentialAuthSubstitutions)
  /**
   * Typeless exchange form: a credential reference and an optional body digest.
   * Static-only fields are `never` so they stay compile errors here.
   */
  | ({ credential: string } & {
      bodyDigest?: "sha256";
      type?: never;
      name?: never;
      headers?: never;
      substitutions?: never;
    });

export interface CredentialBinding extends Record<string, unknown> {
  /**
   * Sandbox-local binding name.
   */
  name: string;
  /**
   * Request match for this binding.
   */
  match: CredentialMatch;
  /**
   * Auth injection rule for this binding.
   */
  auth: CredentialAuth;
}

export interface CredentialMetadata {
  name: string;
  /**
   * Source type only (`inline` or `exchange`); never source material.
   */
  sourceType: string;
  revision: number;
}

export interface CredentialAuthMetadata {
  /**
   * Static auth kind; omitted for the typeless exchange form.
   */
  type?: string;
  /**
   * Public auth parameter name, such as an API key header name.
   */
  name?: string;
  /**
   * Exchange-sourced credential reference, typeless form only.
   */
  credential?: string;
  bodyDigest?: "sha256";
}

export interface CredentialBindingMetadata {
  name: string;
  revision: number;
  match?: CredentialMatch;
  /**
   * Sanitized auth metadata. Plaintext credential references and values are not returned.
   */
  auth?: CredentialAuthMetadata;
}

export interface CredentialVaultState {
  revision: number;
  credentials: CredentialMetadata[];
  bindings: CredentialBindingMetadata[];
}

export interface CredentialListResponse {
  revision: number;
  credentials: CredentialMetadata[];
}

export interface CredentialBindingListResponse {
  revision: number;
  bindings: CredentialBindingMetadata[];
}

export interface CredentialMutationSet extends Record<string, unknown> {
  add?: Credential[];
  replace?: Credential[];
  delete?: string[];
}

export interface CredentialBindingMutationSet extends Record<string, unknown> {
  add?: CredentialBinding[];
  replace?: CredentialBinding[];
  delete?: string[];
}

export interface CredentialVaultCreateRequest extends Record<string, unknown> {
  credentials: Credential[];
  bindings: CredentialBinding[];
}

export interface CredentialVaultPatchRequest extends Record<string, unknown> {
  /**
   * Optional optimistic concurrency guard.
   */
  expectedRevision?: number;
  credentials?: CredentialMutationSet;
  bindings?: CredentialBindingMutationSet;
}


/**
 * Host path bind mount backend.
 *
 * Maps a directory on the host filesystem into the container.
 * Only available when the runtime supports host mounts.
 */
export interface Host extends Record<string, unknown> {
  /**
   * Absolute path on the host filesystem to mount.
   * Must start with '/' (Unix) or a drive letter such as 'C:\' or 'D:/'
   * (Windows), and be under an allowed prefix.
   */
  path: string;
}

/**
 * Platform-managed named volume backend.
 *
 * Runtime-neutral abstraction for referencing a pre-existing named volume:
 * - Kubernetes: maps to a PersistentVolumeClaim in the same namespace.
 * - Docker: maps to a Docker named volume.
 */
export interface PVC extends Record<string, unknown> {
  /**
   * Name of the platform volume.
   * In Kubernetes this is the PVC name; in Docker this is the named volume name.
   */
  claimName: string;
  /**
   * When true (default), auto-create the volume if it does not exist.
   */
  createIfNotExists?: boolean;
  /**
   * When true, the auto-created volume (Docker named volume or Kubernetes PVC)
   * is removed on sandbox deletion. Pre-existing volumes are never removed.
   */
  deleteOnSandboxTermination?: boolean;
  /**
   * Kubernetes StorageClass name for auto-created PVCs.
   * Null means use cluster default. Ignored for Docker.
   */
  storageClass?: string | null;
  /**
   * Capacity request for auto-created PVCs (e.g. "1Gi").
   * Ignored for Docker.
   */
  storage?: string | null;
  /**
   * Access modes for auto-created PVCs (e.g. ["ReadWriteOnce"]).
   * Ignored for Docker.
   */
  accessModes?: string[] | null;
}

/**
 * Alibaba Cloud OSS mount backend via ossfs.
 *
 * The runtime mounts a host-side OSS path under `storage.ossfs_mount_root`
 * so the container sees the bucket contents at the specified mount path.
 *
 * In Docker runtime, OSSFS backend requires OpenSandbox Server to run on a Linux host with FUSE support.
 */
export interface OSSFS extends Record<string, unknown> {
  /**
   * OSS bucket name.
   */
  bucket: string;
  /**
   * OSS endpoint (e.g., "oss-cn-hangzhou.aliyuncs.com").
   */
  endpoint: string;
  /**
   * ossfs major version used by runtime mount integration.
   * @default "2.0"
   */
  version?: "1.0" | "2.0";
  /**
   * Additional ossfs mount options.
   *
   * - `1.0`: mounts with `ossfs ... -o <option>`
   * - `2.0`: mounts with `ossfs2 mount ... -c <config-file>` and encodes options as `--<option>` lines in the config file
   */
  options?: string[];
  /**
   * OSS access key ID for inline credentials mode.
   */
  accessKeyId: string;
  /**
   * OSS access key secret for inline credentials mode.
   */
  accessKeySecret: string;
}

/**
 * Storage mount definition for a sandbox.
 *
 * Each volume entry contains:
 * - A unique name identifier
 * - Exactly one backend (host, pvc, ossfs) with backend-specific fields
 * - Common mount settings (mountPath, readOnly, subPath)
 */
export interface Volume extends Record<string, unknown> {
  /**
   * Unique identifier for the volume within the sandbox.
   */
  name: string;
  /**
   * Host path bind mount backend (mutually exclusive with pvc, ossfs).
   */
  host?: Host;
  /**
   * Kubernetes PVC mount backend (mutually exclusive with host, ossfs).
   */
  pvc?: PVC;
  /**
   * Alibaba Cloud OSSFS mount backend (mutually exclusive with host, pvc).
   */
  ossfs?: OSSFS;
  /**
   * Absolute path inside the container where the volume is mounted.
   */
  mountPath: string;
  /**
   * If true, the volume is mounted as read-only. Defaults to false (read-write).
   */
  readOnly?: boolean;
  /**
   * Optional subdirectory under the backend path to mount.
   */
  subPath?: string;
}

export type SandboxState =
  | "Pending"
  | "Creating"
  | "Running"
  | "Pausing"
  | "Paused"
  | "Resuming"
  | "Stopping"
  | "Terminated"
  | "Failed"
  | "Deleting"
  | "Deleted"
  | "Error"
  | (string & {});

export interface SandboxStatus extends Record<string, unknown> {
  state: SandboxState;
  reason?: string;
  message?: string;
}

/**
 * Current runtime-confirmed Pool allocation for a sandbox.
 */
export interface AllocationSummary extends Record<string, unknown> {
  /**
   * Confirmed allocation mode.
   */
  mode: "pool";
  /**
   * Concrete Pool reference currently allocated to the sandbox.
   */
  poolRef: string;
  /**
   * Current confirmed allocation state.
   */
  state: "allocated";
}

export interface SandboxInfo extends Record<string, unknown> {
  id: SandboxId;
  image?: ImageSpec;
  snapshotId?: string;
  platform?: PlatformSpec;
  entrypoint: string[];
  metadata?: Record<string, string>;
  extensions?: Record<string, string>;
  status: SandboxStatus;
  /**
   * Current runtime-confirmed Pool allocation, when available.
   */
  allocation?: AllocationSummary;
  /**
   * Sandbox creation time.
   */
  createdAt: Date;
  /**
   * Sandbox expiration time (server-side TTL).
   */
  expiresAt: Date | null;
}

export interface LifecycleHook extends Record<string, unknown> {
  /** Command and arguments executed without implicit shell expansion. */
  command: string[];
  /** Maximum execution time in seconds, up to 3 hours (10800 seconds). Defaults to 60. */
  timeoutSeconds?: number;
}

export interface PeriodicLifecycleHook extends Record<string, unknown> {
  /** Name unique among periodic hooks in this sandbox. */
  name: string;
  /** Five-field cron expression or descriptor such as `@hourly` or `@every 30s`. */
  schedule: string;
  /** Command and arguments executed without implicit shell expansion. */
  command: string[];
  /** Maximum execution time in seconds, up to 300. Defaults to 60. */
  timeoutSeconds?: number;
}

/**
 * A hook the server triggers when the sandbox pauses or resumes and waits for
 * before completing the transition (OSEP-0020). Docker backend only.
 */
export interface TransitionLifecycleHook extends Record<string, unknown> {
  /** Command and arguments executed without implicit shell expansion. */
  command: string[];
  /** Maximum execution time in seconds, up to 300. Defaults to 60. */
  timeoutSeconds?: number;
  /**
   * `Abort` (the default) cancels the transition when the hook fails, times out,
   * or cannot be run, leaving the sandbox in its previous state; `Continue`
   * completes the transition anyway.
   */
  failurePolicy?: "Abort" | "Continue";
}

/**
 * Application-declared activity probe (OSEP-0024).
 *
 * Endpoint inside the sandbox that answers `{"active": bool, "message"?: string}`
 * with 200 while work is in progress. When the sandbox is otherwise idle, the
 * server issues `GET {path}` on `{port}`; a busy answer counts as activity and
 * resets the idle clock, while an explicit "not active", any failure, or a
 * timeout records nothing.
 */
export interface ActivityProbe extends Record<string, unknown> {
  /** Sandbox port serving the probe endpoint. */
  port: number;
  /**
   * Absolute HTTP path of the probe endpoint. Must start with `/` and must not
   * contain whitespace or control characters.
   */
  path: string;
  /** Probe request budget in seconds (1-10). Defaults to 2. */
  timeoutSeconds?: number;
}

/**
 * Idle behavior declared by the sandbox (OSEP-0024, fast-sandbox only).
 *
 * With `idleTimeoutSeconds`, the sandbox is auto-paused after that many seconds
 * without ingress-observed activity. Without it, the policy is wake-only: the
 * sandbox is never auto-paused, but a (manually) paused sandbox wakes on access.
 * Omitting the whole policy preserves non-automated behavior exactly.
 */
export interface IdlePolicy extends Record<string, unknown> {
  /**
   * Idle threshold X in seconds (30-86400): the sandbox is auto-paused after X
   * continuously idle seconds. Required together with `onIdle`; absent together
   * with it means a wake-only policy.
   */
  idleTimeoutSeconds?: number;
  /**
   * Action taken at the idle threshold. Only `pause` exists today. Required
   * with, and only valid with, `idleTimeoutSeconds`.
   */
  onIdle?: "pause";
  /** Whether incoming traffic may wake the sandbox from `Paused`. Defaults to true. */
  wakeOnAccess?: boolean;
  /** Application-declared activity probe (relevant only with auto-pause). */
  activeProbe?: ActivityProbe;
}

/**
 * Renew-on-access behavior (OSEP-0009): observed access moves the expiration
 * to `max(now + extendSeconds, current)`. Control-plane policy; supersedes the
 * deprecated `extensions["access.renew.extend.seconds"]` key.
 */
export interface RenewalPolicy extends Record<string, unknown> {
  /**
   * Extension window X in seconds (300-86400) for each access-driven renewal.
   */
  extendSeconds: number;
}

/** Extensible container for sandbox lifecycle configuration. */
export interface SandboxLifecycle extends Record<string, unknown> {
  /**
   * Runs after execd is ready and before the user entrypoint on every container
   * start. A failed or timed-out hook prevents the user entrypoint from starting.
   */
  preStart?: LifecycleHook;
  /**
   * Runs when a pause is requested and finishes before the sandbox freezes. Under
   * the default `failurePolicy: "Abort"` a failed hook cancels the pause and the
   * sandbox keeps running. Docker backend only.
   */
  prePause?: TransitionLifecycleHook;
  /**
   * Runs after a resume thaws the sandbox, once lifecycle startup has succeeded.
   * Under the default `failurePolicy: "Abort"` a failed hook pauses the sandbox
   * again. Docker backend only.
   */
  postResume?: TransitionLifecycleHook;
  /**
   * Scheduled hooks run while the sandbox is running. Runs of the same named hook
   * never overlap; a scheduled run is skipped while its previous run is active.
   */
  periodic?: PeriodicLifecycleHook[];
  /**
   * Auto-pause and wake-on-access behavior (OSEP-0024). Supported only by the
   * fast-sandbox backend; other backends reject the field. Control-plane
   * policy: it never reaches the guest.
   */
  idlePolicy?: IdlePolicy;
  /**
   * Renew-on-access behavior (OSEP-0009). Control-plane policy; supersedes
   * the deprecated `extensions["access.renew.extend.seconds"]` key.
   */
  renewalPolicy?: RenewalPolicy;
}

export interface CreateSandboxRequest extends Record<string, unknown> {
  image?: ImageSpec;
  snapshotId?: string;
  entrypoint?: string[];
  platform?: PlatformSpec;
  /**
   * Whether to require secure access headers for sandbox endpoint access.
   */
  secureAccess?: boolean;
  /**
   * Timeout in seconds (server semantics).
   */
  timeout?: number | null;
  resourceLimits?: ResourceLimits;
  resourceRequests?: ResourceLimits;
  env?: Record<string, string>;
  metadata?: Record<string, string>;
  lifecycle?: SandboxLifecycle;
  /**
   * Optional outbound network policy for the sandbox.
   */
  networkPolicy?: NetworkPolicy;
  /**
   * Optional Credential Vault proxy startup settings.
   */
  credentialProxy?: CredentialProxyConfig;
  /**
   * Optional list of volume mounts for persistent storage.
   */
  volumes?: Volume[];
  extensions?: Record<string, unknown>;
}

export interface CreateSandboxFromTemplateRequest extends Record<string, unknown> {
  /**
   * Succeeded fsb template to create the sandbox from.
   *
   * Template mode fixes the workload shape on the server: env overrides,
   * metadata, network policy, extensions and the idle policy may accompany
   * the template id, and the timeout is required. Without `env` or
   * `extensions["bootstrap.execd.runtime-init"] = "enable"`, template creates
   * remain compatible with legacy pools. Passing `env` requires that opt-in
   * extension on a runtime-init-capable pool.
   */
  templateId: string;
  /**
   * Sandbox timeout in seconds (server semantics). Required in template mode.
   */
  timeout: number;
  /** Env applies only to new commands/sessions without restarting the entrypoint. */
  env?: Record<string, string>;
  metadata?: Record<string, string>;
  /**
   * Optional outbound network policy for the sandbox.
   */
  networkPolicy?: NetworkPolicy;
  /**
   * Optional idle behavior (OSEP-0024, fast-sandbox only). Control-plane
   * state, not workload shape, so template mode accepts it.
   */
  idlePolicy?: IdlePolicy;
  /**
   * Opaque extension parameters passed through to the server as-is.
   */
  extensions?: Record<string, string>;
}

export interface CreateSandboxResponse extends Record<string, unknown> {
  id: SandboxId;
  status: SandboxStatus;
  platform?: PlatformSpec;
  metadata?: Record<string, string>;
  extensions?: Record<string, string>;
  /**
   * Sandbox expiration time after creation.
   */
  expiresAt: Date | null;
  /**
   * Sandbox creation time.
   */
  createdAt: Date;
  entrypoint: string[];
}

export type SnapshotState = "Creating" | "Deleting" | "Ready" | "Failed" | string;

/**
 * Artifact class of a snapshot: `full` is the runtime's most complete capture
 * (memory and process state on the fast-sandbox backend; filesystem-only on
 * Docker and Kubernetes), `rootfsOnly` preserves only the writable filesystem.
 */
export type SnapshotMode = "full" | "rootfsOnly";

export interface SnapshotStatus extends Record<string, unknown> {
  state: SnapshotState;
  reason?: string;
  message?: string;
  lastTransitionAt?: Date;
}

export interface SnapshotInfo extends Record<string, unknown> {
  id: string;
  sandboxId: SandboxId;
  name?: string;
  /**
   * Artifact class of the snapshot. Built-in HTTP responses always populate
   * it (absent fields are normalized to `full`), but it stays optional so
   * custom `Sandboxes` adapters and existing fixtures keep type-checking.
   */
  mode?: SnapshotMode;
  status: SnapshotStatus;
  createdAt: Date;
}

export interface CreateSnapshotRequest extends Record<string, unknown> {
  name?: string;
  /**
   * What the snapshot persists. Omit to let the server apply its default
   * (`full`) — the field stays off the wire for servers that predate it.
   */
  mode?: SnapshotMode;
}

export interface ListSnapshotsResponse extends Record<string, unknown> {
  items: SnapshotInfo[];
  pagination?: PaginationInfo;
}

export interface PaginationInfo extends Record<string, unknown> {
  page: number;
  pageSize: number;
  totalItems: number;
  totalPages: number;
  hasNextPage: boolean;
}

export interface ListSandboxesResponse extends Record<string, unknown> {
  items: SandboxInfo[];
  pagination?: PaginationInfo;
}

export type SandboxMetadataPatch = Record<string, string | null>;

export interface RenewSandboxExpirationRequest {
  expiresAt: string;
}

export interface RenewSandboxExpirationResponse extends Record<string, unknown> {
  /**
   * Updated expiration time (if the server returns it).
   */
  expiresAt?: Date;
}

export interface Endpoint extends Record<string, unknown> {
  endpoint: string;
  /**
   * Headers that must be included on every request targeting this endpoint
   * (e.g. when the server requires them for routing or auth). Omit or empty if not required.
   */
  headers?: Record<string, string>;
  /**
   * Origin of the sandbox taken from the server's `OPEN-SANDBOX-ORIGIN`
   * response header (see {@link SandboxOrigin}). Omitted when the server
   * does not send it.
   */
  origin?: string;
}

/**
 * Origin backing a sandbox.
 *
 * The protocol defines a single origin value: `template` (reported by the
 * server via the `OPEN-SANDBOX-ORIGIN` response header, and set locally when
 * the sandbox was explicitly created from a template). Anything else -
 * including sandboxes created from an image or a snapshot - is `unknown`.
 *
 * The server may introduce new values in future versions; treat a missing or
 * unknown value as "not template-backed" and keep using the egress sidecar.
 */
export enum SandboxOrigin {
  /**
   * Runs on a fsb golden-image template (no sandbox-side egress sidecar;
   * egress policy and the Credential Vault go through the lifecycle
   * control plane).
   */
  TEMPLATE = "template",
  /**
   * The origin could not be determined (create from an image or snapshot,
   * or an older server that does not send the header).
   */
  UNKNOWN = "unknown",
}

export interface ListSandboxesParams {
  /**
   * Filter by lifecycle state (the API supports multiple `state` query params).
   * Example: `{ states: ["Running", "Paused"] }`
   */
  states?: string[];
  /**
   * Filter by metadata key-value pairs.
   * NOTE: This will be encoded to a single `metadata` query parameter as described in the spec.
   */
  metadata?: Record<string, string>;
  page?: number;
  pageSize?: number;
}

export interface ListSnapshotsParams {
  sandboxId?: SandboxId;
  name?: string;
  states?: string[];
  page?: number;
  pageSize?: number;
}
