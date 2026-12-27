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

import type { Execution } from "./execution.js";

/**
 * Domain models for execd interactions.
 *
 * IMPORTANT:
 * - These are NOT OpenAPI-generated types.
 * - They are intentionally stable and JS-friendly.
 */
export interface ServerStreamEvent extends Record<string, unknown> {
  type:
    | "init"
    | "stdout"
    | "stderr"
    | "result"
    | "execution_count"
    | "execution_complete"
    | "error"
    | string;
  timestamp?: number;
  text?: string;
  results?: Record<string, unknown>;
  error?: Record<string, unknown>;
}

export interface CodeContextRequest extends Record<string, unknown> {
  language: string;
}

export type SupportedLanguage =
  | "python"
  | "go"
  | "javascript"
  | "typescript"
  | "bash"
  | "java";

export interface RunCommandOpts {
  /**
   * Working directory for command execution (maps to API `cwd`).
   */
  workingDirectory?: string;
  /**
   * Run command in detached mode.
   */
  background?: boolean;
  /**
   * Cancel a foreground command when the HTTP/SSE client disconnects.
   * Default false keeps execution decoupled; ignored when background is true.
   */
  cancelOnDisconnect?: boolean;
  /**
   * Maximum execution time in seconds; server will terminate the command when reached.
   * Rounded to the nearest millisecond, with a minimum of 1 ms for positive values.
   * Must be finite and non-negative.
   * If omitted or zero, the server will not enforce any timeout.
   */
  timeoutSeconds?: number;
  /**
   * Unix user ID used to run the command process.
   */
  uid?: number;
  /**
   * Unix group ID used to run the command process. Requires `uid`.
   */
  gid?: number;
  /**
   * Environment variables injected into the command process.
   */
  envs?: Record<string, string>;
}

export interface CommandStatus {
  id?: string;
  content?: string;
  running?: boolean;
  exitCode?: number | null;
  error?: string;
  startedAt?: Date;
  finishedAt?: Date | null;
}

export interface CommandLogs {
  content: string;
  cursor?: number;
}

export type CommandExecution = Execution;

export interface LifecycleStartupStatus {
  state: "pending" | "running" | "succeeded" | "failed";
}

export interface LifecycleHookStatus {
  /** Start time of the most recent finished run, if any. */
  lastRunAt?: Date;
  /** Absent if the command could not start or was killed. */
  lastExitCode?: number;
  consecutiveFailures: number;
}

export interface PeriodicLifecycleHookStatus extends LifecycleHookStatus {
  name: string;
  /** Absent once the hook has been disabled. */
  nextRunAt?: Date;
}

/** Startup and hook results for the current execd process. */
export interface LifecycleStatus {
  startup: LifecycleStartupStatus;
  /** Only present after a configured preStart hook finishes. */
  preStart?: LifecycleHookStatus;
  /** Periodic hooks in configuration order, omitted when none are configured. */
  periodic?: PeriodicLifecycleHookStatus[];
}

export interface Metrics extends Record<string, unknown> {
  cpu_count?: number;
  cpu_used_pct?: number;
  cpu_nr_throttled?: number;
  cpu_throttled_usec?: number;
  workload_cpu_nr_throttled?: number;
  workload_cpu_throttled_usec?: number;
  mem_total_mib?: number;
  mem_used_mib?: number;
  timestamp?: number;
}

/**
 * Normalized, JS-friendly metrics.
 */
export interface SandboxMetrics {
  cpuCount: number;
  cpuUsedPercentage: number;
  /** Sandbox base throttled periods since the allocation baseline. */
  cpuNrThrottled?: number;
  /** Sandbox base throttled time in microseconds since the allocation baseline. */
  cpuThrottledUsec?: number;
  /** Workload throttled periods since the allocation baseline. */
  workloadCpuNrThrottled?: number;
  /** Workload throttled time in microseconds since the allocation baseline. */
  workloadCpuThrottledUsec?: number;
  /** Sandbox CPU some pressure avg10 percentage. */
  cpuSomePressureAvg10?: number;
  /** Sandbox memory full pressure avg10 percentage. */
  memFullPressureAvg10?: number;
  /** Sandbox I/O full pressure avg10 percentage. */
  ioFullPressureAvg10?: number;
  memoryTotalMiB: number;
  memoryUsedMiB: number;
  timestamp: number;
}

export type PingResponse = Record<string, unknown>;
