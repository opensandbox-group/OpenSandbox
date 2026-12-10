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

"use client";

import { useState } from "react";
import Link from "next/link";
import { ArrowRight, ArrowUpRight, Check, Copy } from "lucide-react";
import { CodeLines } from "@/components/landing/CodeSnippet";

const GITHUB_URL = "https://github.com/opensandbox-group/OpenSandbox";
const BASE_PATH = process.env.NEXT_PUBLIC_BASE_PATH || "";

const SDKS = [
  {
    name: "Python",
    command: "pip install opensandbox",
    link: "/sdks/python",
    code: [
      "from opensandbox import Sandbox",
      "",
      'sandbox = await Sandbox.create("alpine")',
      'res = await sandbox.commands.run("uname -a")',
    ],
  },
  {
    name: "TypeScript",
    command: "npm install @alibaba-group/opensandbox",
    link: "/sdks/javascript",
    code: [
      'import { Sandbox } from "@alibaba-group/opensandbox";',
      "",
      'const sandbox = await Sandbox.create({ image: "alpine" });',
      'const res = await sandbox.commands.run("uname -a");',
    ],
  },
  {
    name: "Java / Kotlin",
    command: 'implementation("com.alibaba.opensandbox:sandbox:{latest_version}")',
    hint: "Add to build.gradle.kts and replace {latest_version} with a published version.",
    link: "/sdks/kotlin",
    code: [
      'val sandbox = Sandbox.builder().image("alpine").build()',
      'val res = sandbox.commands().run("uname -a")',
    ],
  },
  {
    name: "Go",
    command: "go get github.com/alibaba/OpenSandbox/sdks/sandbox/go",
    link: "/sdks/go",
    code: [
      'sbx, err := opensandbox.Create(ctx, opensandbox.WithImage("alpine"))',
      'res, err := sbx.Commands.Run(ctx, "uname -a")',
    ],
  },
  {
    name: "C# / .NET",
    command: "dotnet add package Alibaba.OpenSandbox",
    link: "/sdks/csharp",
    code: [
      'await using var sandbox = await Sandbox.CreateAsync("alpine");',
      'var res = await sandbox.Commands.RunAsync("uname -a");',
    ],
  },
];

const WORKLOAD_ROWS = [
  {
    id: "agents",
    title: "Coding agents",
    meta: "Claude Code · Codex CLI · DeerFlow · Gemini CLI",
    detail: "Isolated git repos, shells, and file tools via execd PTY.",
    link: "/examples/claude-code",
  },
  {
    id: "browsers",
    title: "Browsers & full desktops",
    meta: "Playwright · Chrome · VS Code · Linux / Windows Desktop",
    detail: "Direct CDP and VNC endpoints routed through OpenSandbox Ingress.",
    link: "/examples/playwright",
  },
  {
    id: "code",
    title: "Code & data analysis",
    meta: "Code Interpreter SDK · Persistent Python kernels",
    detail: "Run model-generated scripts and collect rich stdout and chart artifacts.",
    link: "/examples/code-interpreter",
  },
  {
    id: "eval",
    title: "Evaluation & RL training",
    meta: "Harbor · Client Pool · Batch creation",
    detail: "Dedicated sandbox per rollout with warm pools and snapshot restores.",
    link: "/examples/harbor-evaluation",
  },
] as const;

const VAULT_POLICY = [
  "# Real secrets stay in the host egress sidecar",
  "network_policy = {",
  '    "defaultAction": "deny",',
  '    "egress": [{"action": "allow", "target": "api.anthropic.com"}],',
  "}",
];

const RUNTIME_MODES = {
  docker: {
    label: "Local Docker",
    subtitle: "Zero-cluster setup on your laptop or dev machine",
    command: [
      "# Generate local Docker config & launch",
      "uvx opensandbox-server init-config ~/.sandbox.toml --example docker",
      "uvx opensandbox-server",
    ],
    nodes: [
      { title: "Your Agent", sub: "Python / TS / Go SDK" },
      { title: "opensandbox-server", sub: "localhost:8080" },
      { title: "Docker Engine", sub: "Isolated containers" },
    ],
  },
  kubernetes: {
    label: "Kubernetes Cluster",
    subtitle: "Multi-tenant production scale with Operator & Firecracker",
    command: [
      "# Deploy umbrella chart with controller, ingress & egress",
      "helm install opensandbox manifests/charts/opensandbox \\",
      '  --namespace opensandbox --create-namespace',
    ],
    nodes: [
      { title: "Control Plane", sub: "Server + K8s Operator" },
      { title: "Warm Pools", sub: "Pods & Firecracker VMs" },
      { title: "Ingress / Egress", sub: "Per-sandbox boundaries" },
    ],
  },
} as const;

export function LandingSections() {
  const [activeWorkload, setActiveWorkload] = useState<string>("agents");
  const [runtimeMode, setRuntimeMode] = useState<"docker" | "kubernetes">("docker");
  const [selectedSdk, setSelectedSdk] = useState(0);
  const [copiedServer, setCopiedServer] = useState(false);
  const [copiedSdk, setCopiedSdk] = useState(false);

  const currentSdk = SDKS[selectedSdk];
  const currentRuntime = RUNTIME_MODES[runtimeMode];
  const serverBootCmd = `uvx opensandbox-server init-config ~/.sandbox.toml --example docker\nuvx opensandbox-server`;

  async function copyText(text: string, setter: (v: boolean) => void) {
    try {
      await navigator.clipboard.writeText(text);
      setter(true);
      setTimeout(() => setter(false), 2000);
    } catch {
      // Ignore clipboard failures.
    }
  }

  return (
    <div className="bg-[#05070b] text-white">
      {/* Quiet full-width SDK ecosystem ribbon */}
      <div className="border-b border-[#25344b] bg-[#080c13]">
        <div className="mx-auto flex max-w-6xl flex-wrap items-center justify-between gap-4 px-6 py-5 sm:px-8">
          <span className="text-xs font-medium text-[#93a5be]">
            Works with your language & agent stack
          </span>
          <div className="flex flex-wrap items-center gap-x-6 gap-y-2 text-sm font-medium text-[#c4d0e0]">
            {SDKS.map((sdk) => (
              <Link
                key={sdk.name}
                href={sdk.link}
                className="transition-colors hover:text-[#67cef7]"
              >
                {sdk.name}
              </Link>
            ))}
            <span className="hidden h-3.5 w-px bg-[#334663] sm:inline-block" />
            <Link href="/cli" className="font-mono text-xs text-[#67cef7] hover:text-white">
              osb CLI
            </Link>
            <Link href="/sdks/mcp" className="font-mono text-xs text-[#ffad2e] hover:text-white">
              MCP Server
            </Link>
          </div>
        </div>
      </div>

      {/* BAND 1 (Editorial Left | Vector Architecture Right): Workloads */}
      <section className="border-b border-[#25344b] py-24 sm:py-32">
        <div className="mx-auto grid max-w-6xl grid-cols-1 items-center gap-14 px-6 sm:px-8 lg:grid-cols-12">
          <div className="lg:col-span-6">
            <p className="inline-flex items-center gap-2 text-xs font-semibold uppercase tracking-[0.14em] text-[#67cef7]">
              <span className="size-1.5 bg-[#67cef7]" />
              Workloads
            </p>
            <h2 className="mt-4 text-3xl font-semibold tracking-[-0.03em] text-white sm:text-5xl sm:leading-[1.1]">
              One workspace for code, browsers, and agents.
            </h2>
            <p className="mt-5 text-base leading-relaxed text-[#c4d0e0]">
              Whether an agent is patching a repository, driving headless
              Chrome, running Python notebooks, or evaluating hundreds of RL
              rollouts in parallel, every task runs inside the same clean
              isolation contract.
            </p>

            {/* Clean editorial interactive list — no card wall */}
            <div className="mt-8 divide-y divide-[#25344b] border-y border-[#25344b]">
              {WORKLOAD_ROWS.map((row) => {
                const active = activeWorkload === row.id;
                return (
                  <Link
                    key={row.id}
                    href={row.link}
                    onMouseEnter={() => setActiveWorkload(row.id)}
                    onFocus={() => setActiveWorkload(row.id)}
                    className={`group flex items-start justify-between gap-4 py-4 transition-colors ${
                      active ? "text-white" : "text-[#c4d0e0] hover:text-white"
                    }`}
                  >
                    <div className="flex items-start gap-3">
                      <span
                        className={`mt-2 size-1.5 shrink-0 transition-colors ${
                          active ? "bg-[#67cef7]" : "bg-[#3f5578]"
                        }`}
                      />
                      <div>
                        <div className="text-sm font-semibold">{row.title}</div>
                        <div className="mt-0.5 text-xs text-[#93a5be]">{row.meta}</div>
                      </div>
                    </div>
                    <ArrowUpRight className="mt-1 size-4 shrink-0 text-[#7b91b0] transition-colors group-hover:text-[#67cef7]" />
                  </Link>
                );
              })}
            </div>

            <div className="mt-6">
              <Link
                href="/examples"
                className="inline-flex items-center gap-1.5 text-sm font-medium text-[#67cef7] transition-colors hover:text-[#9ae2ff]"
              >
                <span>Browse all 30+ examples</span>
                <ArrowRight className="size-4" />
              </Link>
            </div>
          </div>

          {/* Right: Hard-lined Layered Workload Blueprint SVG */}
          <div className="lg:col-span-6">
            <div className="os-corner-frame border border-[#3a4f70] bg-[#0a1019] p-6">
              <div className="mb-4 flex items-center justify-between font-mono text-xs text-[#93a5be]">
                <span className="font-semibold text-white">Isolated Runtime Profiles</span>
                <span className="text-[#67cef7]">Unified Lifecycle API</span>
              </div>
              <div className="os-subtle-dots border border-[#25344b] bg-[#06090f] p-4">
                <svg
                  viewBox="0 0 480 310"
                  fill="none"
                  className="h-auto w-full"
                  role="img"
                  aria-label="OpenSandbox workload isolation blueprint"
                >
                  {[
                    { id: "agents", y: 18, title: "Coding Agents", spec: "Claude Code · Codex · execd PTY", badge: "SHELL + FS", accent: "#67cef7" },
                    { id: "browsers", y: 82, title: "Browsers & Desktops", spec: "Playwright · Chrome · VNC", badge: "CDP :9222", accent: "#ffad2e" },
                    { id: "code", y: 146, title: "Code Interpreter", spec: "Stateful Python & Shell Kernels", badge: "JUPYTER", accent: "#67cef7" },
                    { id: "eval", y: 210, title: "Evaluation & RL Pools", spec: "Harbor · Warm Batch Scheduling", badge: "POOL x128", accent: "#ffad2e" },
                  ].map((lane) => {
                    const isActive = activeWorkload === lane.id;
                    return (
                      <g key={lane.id}>
                        <rect
                          x="18"
                          y={lane.y}
                          width="444"
                          height="50"
                          fill={isActive ? "#111b2b" : "#0b111b"}
                          stroke={isActive ? lane.accent : "#2f415e"}
                          strokeWidth={isActive ? "1.6" : "1"}
                        />
                        <rect
                          x="18"
                          y={lane.y}
                          width="4"
                          height="50"
                          fill={isActive ? lane.accent : "#334663"}
                        />
                        <text x="36" y={lane.y + 22} fill="#ffffff" fontSize="12" fontWeight="600" fontFamily="sans-serif">
                          {lane.title}
                        </text>
                        <text x="36" y={lane.y + 39} fill="#9fb2c9" fontSize="10" fontFamily="monospace">
                          {lane.spec}
                        </text>
                        <rect
                          x="362"
                          y={lane.y + 13}
                          width="86"
                          height="24"
                          fill="#05080e"
                          stroke={isActive ? lane.accent : "#334663"}
                        />
                        <text
                          x="405"
                          y={lane.y + 29}
                          textAnchor="middle"
                          fill={isActive ? lane.accent : "#b4c3d6"}
                          fontSize="9.5"
                          fontWeight="600"
                          fontFamily="monospace"
                        >
                          {lane.badge}
                        </text>
                      </g>
                    );
                  })}

                  {/* Unified foundation plane */}
                  <line x1="240" y1="260" x2="240" y2="274" stroke="#67cef7" strokeWidth="1.5" />
                  <rect x="18" y="274" width="444" height="26" fill="#0e1726" stroke="#67cef7" strokeWidth="1.2" />
                  <text x="240" y="291" textAnchor="middle" fill="#e2e8f0" fontSize="10" fontWeight="600" fontFamily="monospace">
                    OpenSandbox Lifecycle · Execd · Ingress · Egress
                  </text>
                </svg>
              </div>
              <p className="mt-4 text-xs text-[#b4c3d6]">
                {WORKLOAD_ROWS.find((w) => w.id === activeWorkload)?.detail}
              </p>
            </div>
          </div>
        </div>
      </section>

      {/* BAND 2 (Visual Left | Editorial Right): Fast Sandbox MicroVM Speed */}
      <section className="border-b border-[#25344b] bg-[#080d14] py-24 sm:py-32">
        <div className="mx-auto grid max-w-6xl grid-cols-1 items-center gap-14 px-6 sm:px-8 lg:grid-cols-12">
          {/* Left: Precision Millisecond Timeline Ruler */}
          <div className="order-2 lg:order-1 lg:col-span-6">
            <div className="os-corner-frame border border-[#3a4f70] bg-[#0a1019] p-6">
              <div className="mb-5 flex items-center justify-between font-mono text-xs">
                <span className="font-semibold text-white">Warm Restore Latency Scale</span>
                <span className="text-[#ffad2e]">Firecracker + OverlayBD</span>
              </div>

              {/* Millisecond Ruler SVG */}
              <div className="border border-[#25344b] bg-[#05080e] p-5">
                <svg
                  viewBox="0 0 460 185"
                  fill="none"
                  className="h-auto w-full"
                  role="img"
                  aria-label="Firecracker warm restore latency comparison timeline"
                >
                  {/* Ruler axis */}
                  <line x1="16" y1="26" x2="444" y2="26" stroke="#334663" strokeWidth="1" />
                  {[
                    { x: 16, label: "0ms" },
                    { x: 123, label: "300ms" },
                    { x: 230, label: "600ms" },
                    { x: 337, label: "900ms" },
                    { x: 444, label: "1200ms" },
                  ].map((tick) => (
                    <g key={tick.label}>
                      <line x1={tick.x} y1="20" x2={tick.x} y2="32" stroke="#4a6287" strokeWidth="1" />
                      <text x={tick.x} y="14" textAnchor={tick.x === 16 ? "start" : tick.x === 444 ? "end" : "middle"} fill="#8fa3bf" fontSize="9" fontFamily="monospace">
                        {tick.label}
                      </text>
                    </g>
                  ))}

                  {/* Row 1: P50 64ms */}
                  <text x="16" y="58" fill="#ffffff" fontSize="10.5" fontWeight="600" fontFamily="monospace">
                    Firecracker Warm Restore (P50)
                  </text>
                  <rect x="16" y="66" width="428" height="16" fill="#0d1522" stroke="#25344b" />
                  <rect x="16" y="66" width="24" height="16" fill="#67cef7" />
                  <text x="48" y="78" fill="#9ae2ff" fontSize="10" fontWeight="700" fontFamily="monospace">
                    64 ms
                  </text>

                  {/* Row 2: P99 125.4ms */}
                  <text x="16" y="108" fill="#ffffff" fontSize="10.5" fontWeight="600" fontFamily="monospace">
                    10 Concurrent Restores (P99)
                  </text>
                  <rect x="16" y="116" width="428" height="16" fill="#0d1522" stroke="#25344b" />
                  <rect x="16" y="116" width="46" height="16" fill="#ffad2e" />
                  <text x="70" y="128" fill="#ffc45c" fontSize="10" fontWeight="700" fontFamily="monospace">
                    125.4 ms
                  </text>

                  {/* Row 3: Cold Pod ~1200ms */}
                  <text x="16" y="158" fill="#93a5be" fontSize="10.5" fontFamily="monospace">
                    Typical Cold Pod + Image Pull
                  </text>
                  <rect x="16" y="166" width="428" height="14" fill="#2b3d57" />
                </svg>
              </div>

              {/* Clean horizontal 3-stage pipeline */}
              <div className="mt-5 grid grid-cols-3 divide-x divide-[#2b3c56] border border-[#2b3c56] bg-[#0d1420] text-center font-mono text-[11px]">
                <div className="px-2 py-2.5 text-[#c4d0e0]">Cached template</div>
                <div className="px-2 py-2.5 text-[#ffc45c]">Restore microVM</div>
                <div className="px-2 py-2.5 font-semibold text-emerald-300">Exec ready</div>
              </div>
            </div>
          </div>

          {/* Right: Spacious Editorial Narrative & Bare Typography Metrics */}
          <div className="order-1 lg:order-2 lg:col-span-6">
            <p className="inline-flex items-center gap-2 text-xs font-semibold uppercase tracking-[0.14em] text-[#ffad2e]">
              <span className="size-1.5 bg-[#ffad2e]" />
              Fast Sandbox Runtime
            </p>
            <h2 className="mt-4 text-3xl font-semibold tracking-[-0.03em] text-white sm:text-5xl sm:leading-[1.1]">
              MicroVM isolation at container speed.
            </h2>
            <p className="mt-5 text-base leading-relaxed text-[#c4d0e0]">
              Restore high-density Firecracker microVMs on Kubernetes from
              pre-warmed template capacity in tens of milliseconds. Pause idle
              sandboxes with full RAM and disk snapshots and wake them
              instantly on incoming traffic.
            </p>

            {/* Bare editorial numbers — separated by single crisp vertical hairline */}
            <div className="mt-9 flex flex-wrap items-baseline gap-10 border-t border-[#25344b] pt-8">
              <div>
                <div className="font-mono text-5xl font-bold tracking-tight text-white">
                  64<span className="ml-1 text-2xl font-medium text-[#67cef7]">ms</span>
                </div>
                <div className="mt-1.5 text-xs text-[#93a5be]">P50 serial warm creation</div>
              </div>
              <div className="hidden h-12 w-px bg-[#2b3c56] sm:block" />
              <div>
                <div className="font-mono text-5xl font-bold tracking-tight text-white">
                  125.4<span className="ml-1 text-2xl font-medium text-[#ffad2e]">ms</span>
                </div>
                <div className="mt-1.5 text-xs text-[#93a5be]">P99 · 10 concurrent restores</div>
              </div>
            </div>

            <div className="mt-8 flex flex-wrap items-center gap-6">
              <Link
                href="/architecture/fast-sandbox"
                className="inline-flex items-center gap-1.5 text-sm font-medium text-[#67cef7] transition-colors hover:text-[#9ae2ff]"
              >
                <span>Explore Fast Sandbox</span>
                <ArrowRight className="size-4" />
              </Link>
              <a
                href={`${GITHUB_URL}/tree/main/benchmark`}
                target="_blank"
                rel="noopener noreferrer"
                className="text-sm text-[#c4d0e0] underline decoration-[#4a6287] underline-offset-4 transition-colors hover:text-white"
              >
                Read benchmark conditions ↗
              </a>
            </div>
          </div>
        </div>
      </section>

      {/* BAND 3 (Editorial Left | Credential Vault Vector Diagram Right): Security Boundaries */}
      <section className="border-b border-[#25344b] py-24 sm:py-32">
        <div className="mx-auto grid max-w-6xl grid-cols-1 items-center gap-14 px-6 sm:px-8 lg:grid-cols-12">
          <div className="lg:col-span-5">
            <p className="inline-flex items-center gap-2 text-xs font-semibold uppercase tracking-[0.14em] text-[#67cef7]">
              <span className="size-1.5 bg-[#67cef7]" />
              Security Boundaries
            </p>
            <h2 className="mt-4 text-3xl font-semibold tracking-[-0.03em] text-white sm:text-5xl sm:leading-[1.1]">
              Call APIs without ever exposing a secret.
            </h2>
            <p className="mt-5 text-base leading-relaxed text-[#c4d0e0]">
              Enforce default-deny outbound policies with kernel drop telemetry,
              and let Credential Vault inject real authentication headers inside
              the host-side egress sidecar — so prompt injection or untrusted
              code can never read real API keys.
            </p>

            <div className="mt-8 flex flex-wrap items-center gap-6">
              <Link
                href="/guides/credential-vault"
                className="inline-flex items-center gap-1.5 text-sm font-medium text-[#67cef7] transition-colors hover:text-[#9ae2ff]"
              >
                <span>Credential Vault guide</span>
                <ArrowRight className="size-4" />
              </Link>
              <Link
                href="/guides/network-security"
                className="inline-flex items-center gap-1.5 text-sm font-medium text-[#c4d0e0] transition-colors hover:text-white"
              >
                <span>Network security</span>
                <ArrowUpRight className="size-4" />
              </Link>
            </div>
          </div>

          <div className="lg:col-span-7">
            <div className="os-corner-frame border border-[#3a4f70] bg-[#0a1019]">
              <div className="border-b border-[#25344b] bg-[#05080e] p-5">
                <svg
                  viewBox="0 0 560 176"
                  fill="none"
                  className="h-auto w-full"
                  role="img"
                  aria-label="Credential Vault host-side secret injection diagram"
                >
                  {/* Sandbox Untrusted Zone */}
                  <rect x="12" y="20" width="154" height="136" fill="#0d1522" stroke="#3f5578" strokeWidth="1.2" />
                  <rect x="12" y="20" width="154" height="3" fill="#67cef7" />
                  <text x="26" y="44" fill="#9ae2ff" fontSize="9.5" fontWeight="700" fontFamily="monospace">
                    SANDBOX (UNTRUSTED)
                  </text>
                  <text x="26" y="70" fill="#ffffff" fontSize="11.5" fontWeight="600" fontFamily="sans-serif">
                    Agent Process
                  </text>
                  <rect x="24" y="84" width="130" height="26" fill="#05080e" stroke="#2f415e" />
                  <text x="89" y="101" textAnchor="middle" fill="#93a5be" fontSize="8.5" fontFamily="monospace">
                    API_KEY=&quot;placeholder&quot;
                  </text>
                  <text x="26" y="136" fill="#8fa3bf" fontSize="9" fontFamily="monospace">
                    0 real secrets in env
                  </text>

                  {/* Arrow 1 */}
                  <line x1="166" y1="88" x2="210" y2="88" stroke="#67cef7" strokeWidth="1.5" />
                  <polygon points="210,88 202,83 202,93" fill="#67cef7" />

                  {/* Host Egress Sidecar Wall */}
                  <rect x="210" y="14" width="176" height="148" fill="#161410" stroke="#ffad2e" strokeWidth="1.6" />
                  <rect x="210" y="14" width="176" height="3" fill="#ffad2e" />
                  <text x="224" y="38" fill="#ffc45c" fontSize="9.5" fontWeight="700" fontFamily="monospace">
                    HOST EGRESS SIDECAR
                  </text>
                  <text x="224" y="64" fill="#ffffff" fontSize="11.5" fontWeight="600" fontFamily="sans-serif">
                    Policy + Vault Broker
                  </text>
                  <rect x="224" y="78" width="148" height="24" fill="#0b0f17" stroke="#67cef7" strokeOpacity="0.6" />
                  <text x="232" y="94" fill="#9ae2ff" fontSize="8.8" fontFamily="monospace">
                    + Inject real auth header
                  </text>
                  <rect x="224" y="112" width="148" height="24" fill="#1f1114" stroke="#f87171" strokeOpacity="0.6" />
                  <text x="232" y="128" fill="#fca5a5" fontSize="8.8" fontFamily="monospace">
                    ✕ Drop 169.254.169.254
                  </text>

                  {/* Arrow 2 */}
                  <line x1="386" y1="88" x2="426" y2="88" stroke="#34d399" strokeWidth="1.5" />
                  <polygon points="426,88 418,83 418,93" fill="#34d399" />

                  {/* Allowed External API */}
                  <rect x="426" y="42" width="122" height="92" fill="#0c1816" stroke="#34d399" strokeWidth="1.3" />
                  <text x="487" y="70" textAnchor="middle" fill="#6ee7b7" fontSize="9" fontWeight="700" fontFamily="monospace">
                    ALLOWLISTED
                  </text>
                  <text x="487" y="93" textAnchor="middle" fill="#ffffff" fontSize="11" fontWeight="600" fontFamily="monospace">
                    api.anthropic.com
                  </text>
                  <text x="487" y="115" textAnchor="middle" fill="#34d399" fontSize="9.5" fontFamily="monospace">
                    HTTPS 200 OK
                  </text>
                </svg>
              </div>
              <div className="p-5">
                <CodeLines lines={VAULT_POLICY} showLineNumbers={false} />
              </div>
            </div>
          </div>
        </div>
      </section>

      {/* BAND 4 (Interactive Runtime Visual Left | Editorial Right): Docker ⇄ Kubernetes */}
      <section className="border-b border-[#25344b] bg-[#080d14] py-24 sm:py-32">
        <div className="mx-auto grid max-w-6xl grid-cols-1 items-center gap-14 px-6 sm:px-8 lg:grid-cols-12">
          <div className="order-2 lg:order-1 lg:col-span-7">
            <div className="os-corner-frame border border-[#3a4f70] bg-[#0a1019]">
              <div className="flex items-center justify-between border-b border-[#25344b] bg-[#0e1522] px-4">
                <div className="flex items-center gap-1" role="tablist" aria-label="Deployment runtime">
                  {(["docker", "kubernetes"] as const).map((key) => {
                    const active = runtimeMode === key;
                    return (
                      <button
                        key={key}
                        type="button"
                        role="tab"
                        aria-selected={active}
                        onClick={() => setRuntimeMode(key)}
                        className={`relative h-11 px-4 text-xs font-semibold transition-colors ${
                          active
                            ? "text-white after:absolute after:inset-x-0 after:bottom-0 after:h-[2px] after:bg-[#67cef7]"
                            : "text-[#93a5be] hover:text-white"
                        }`}
                      >
                        {RUNTIME_MODES[key].label}
                      </button>
                    );
                  })}
                </div>
                <span className="hidden font-mono text-[11px] text-[#93a5be] sm:inline">
                  Identical SDK contract
                </span>
              </div>

              <div className="p-6">
                <p className="text-xs text-[#b4c3d6]">{currentRuntime.subtitle}</p>
                <div className="mt-4 grid grid-cols-1 gap-3 sm:grid-cols-3">
                  {currentRuntime.nodes.map((node, i) => (
                    <div
                      key={node.title}
                      className="border border-[#2f415e] bg-[#060a11] p-3.5"
                    >
                      <div className="flex items-center justify-between font-mono text-[10px] text-[#67cef7]">
                        <span>LAYER {i + 1}</span>
                        <span className={i === 1 ? "size-1.5 bg-[#ffad2e]" : "size-1.5 bg-[#67cef7]"} />
                      </div>
                      <div className="mt-2 text-sm font-semibold text-white">{node.title}</div>
                      <div className="mt-0.5 font-mono text-[11px] text-[#93a5be]">{node.sub}</div>
                    </div>
                  ))}
                </div>
                <div className="mt-5 border border-[#25344b] bg-[#05080e] p-4">
                  <CodeLines lines={[...currentRuntime.command]} showLineNumbers={false} />
                </div>
              </div>
            </div>
          </div>

          <div className="order-1 lg:order-2 lg:col-span-5">
            <p className="inline-flex items-center gap-2 text-xs font-semibold uppercase tracking-[0.14em] text-[#67cef7]">
              <span className="size-1.5 bg-[#ffad2e]" />
              Portability
            </p>
            <h2 className="mt-4 text-3xl font-semibold tracking-[-0.03em] text-white sm:text-5xl sm:leading-[1.1]">
              Develop locally. Scale on Kubernetes.
            </h2>
            <p className="mt-5 text-base leading-relaxed text-[#c4d0e0]">
              Prototype on your laptop with Docker and ship to production
              Kubernetes clusters without changing a single line of agent code.
              OpenSandbox keeps lifecycle, execd, ingress, and snapshot APIs
              consistent across runtimes.
            </p>
            <div className="mt-8 flex flex-wrap items-center gap-6">
              <Link
                href="/architecture"
                className="inline-flex items-center gap-1.5 text-sm font-medium text-[#67cef7] transition-colors hover:text-[#9ae2ff]"
              >
                <span>Architecture overview</span>
                <ArrowRight className="size-4" />
              </Link>
              <Link
                href="/deployment"
                className="inline-flex items-center gap-1.5 text-sm font-medium text-[#c4d0e0] transition-colors hover:text-white"
              >
                <span>Kubernetes deployment</span>
                <ArrowUpRight className="size-4" />
              </Link>
            </div>
          </div>
        </div>
      </section>

      {/* BAND 5: Airy 2-Column Quick Start Launchpad */}
      <section className="border-b border-[#25344b] py-24 sm:py-28">
        <div className="mx-auto max-w-6xl px-6 sm:px-8">
          <div className="flex flex-wrap items-end justify-between gap-6">
            <div className="max-w-xl">
              <p className="inline-flex items-center gap-2 text-xs font-semibold uppercase tracking-[0.14em] text-[#67cef7]">
                <span className="size-1.5 bg-[#67cef7]" />
                Quick Start
              </p>
              <h2 className="mt-3 text-3xl font-semibold tracking-[-0.03em] text-white sm:text-4xl">
                Start your first sandbox in under a minute.
              </h2>
            </div>
            <Link
              href="/getting-started"
              className="inline-flex h-10 items-center gap-2 bg-[#67cef7] px-5 text-sm font-semibold text-[#040c14] transition-colors hover:bg-[#8be0ff]"
            >
              <span>Follow quick start</span>
              <ArrowRight className="size-4" />
            </Link>
          </div>

          <div className="mt-12 grid grid-cols-1 gap-8 lg:grid-cols-12">
            {/* Step 1 */}
            <div className="border border-[#334663] bg-[#0a1019] p-6 lg:col-span-5">
              <div className="flex items-center justify-between gap-2">
                <div>
                  <h3 className="text-sm font-semibold text-white">1. Start the local server</h3>
                  <p className="mt-0.5 text-xs text-[#93a5be]">Requires Docker + Python 3.10+</p>
                </div>
                <button
                  type="button"
                  onClick={() => copyText(serverBootCmd, setCopiedServer)}
                  className="inline-flex h-8 items-center gap-1.5 border border-[#334663] bg-[#101826] px-2.5 font-mono text-xs text-[#d6e1ee] transition-colors hover:border-[#67cef7] hover:text-white"
                >
                  {copiedServer ? <Check className="size-3.5 text-emerald-400" /> : <Copy className="size-3.5" />}
                  <span>{copiedServer ? "Copied" : "Copy"}</span>
                </button>
              </div>
              <div className="mt-5 border border-[#25344b] bg-[#05080e] p-4">
                <CodeLines
                  lines={[
                    "# Initialize Docker configuration",
                    "uvx opensandbox-server init-config \\",
                    "  ~/.sandbox.toml --example docker",
                    "",
                    "# Launch lifecycle server",
                    "uvx opensandbox-server",
                  ]}
                  showLineNumbers={false}
                />
              </div>
            </div>

            {/* Step 2 */}
            <div className="border border-[#334663] bg-[#0a1019] p-6 lg:col-span-7">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h3 className="text-sm font-semibold text-white">2. Install your SDK</h3>
                <Link
                  href={currentSdk.link}
                  className="inline-flex items-center gap-1 text-xs font-medium text-[#67cef7] hover:text-[#9ae2ff]"
                >
                  <span>{currentSdk.name} guide</span>
                  <ArrowUpRight className="size-3.5" />
                </Link>
              </div>

              <div
                className="mt-4 flex flex-wrap border-b border-[#2b3c56]"
                role="tablist"
                aria-label="SDK language"
              >
                {SDKS.map((sdk, index) => {
                  const active = index === selectedSdk;
                  return (
                    <button
                      key={sdk.name}
                      type="button"
                      role="tab"
                      aria-selected={active}
                      onClick={() => {
                        setSelectedSdk(index);
                        setCopiedSdk(false);
                      }}
                      className={`relative h-9 px-3.5 text-xs font-medium transition-colors ${
                        active
                          ? "text-white after:absolute after:inset-x-0 after:bottom-0 after:h-[2px] after:bg-[#67cef7]"
                          : "text-[#93a5be] hover:text-white"
                      }`}
                    >
                      {sdk.name}
                    </button>
                  );
                })}
              </div>

              <div className="mt-4 flex items-center justify-between gap-3 border border-[#25344b] bg-[#05080e] px-4 py-3 font-mono text-xs">
                <code className="overflow-x-auto text-[#9ae2ff]">{currentSdk.command}</code>
                <button
                  type="button"
                  onClick={() => copyText(currentSdk.command, setCopiedSdk)}
                  className="inline-flex h-7 shrink-0 items-center gap-1.5 border border-[#334663] bg-[#101826] px-2.5 text-[11px] text-[#d6e1ee] transition-colors hover:border-[#67cef7] hover:text-white"
                >
                  {copiedSdk ? <Check className="size-3 text-emerald-400" /> : <Copy className="size-3" />}
                  <span>{copiedSdk ? "Copied" : "Copy"}</span>
                </button>
              </div>

              {currentSdk.hint ? (
                <p className="mt-2 text-xs text-[#93a5be]">{currentSdk.hint}</p>
              ) : null}

              <div className="mt-3 border border-[#25344b] bg-[#05080e] p-4">
                <CodeLines lines={currentSdk.code} showLineNumbers={false} />
              </div>
            </div>
          </div>
        </div>
      </section>

      {/* Clean Full-Width Multi-Column Footer */}
      <footer className="bg-[#05070b]">
        <div className="mx-auto max-w-6xl px-6 py-16 sm:px-8">
          <div className="grid grid-cols-1 gap-10 border-b border-[#25344b] pb-12 md:grid-cols-12">
            <div className="md:col-span-5">
              <Link href="/" className="inline-flex items-center gap-2.5">
                {/* eslint-disable-next-line @next/next/no-img-element */}
                <img
                  src={`${BASE_PATH}/images/logo.svg`}
                  alt="OpenSandbox"
                  width={26}
                  height={26}
                  className="size-[26px]"
                />
                <span className="text-base font-semibold tracking-tight text-white">
                  OpenSandbox
                </span>
              </Link>
              <p className="mt-3 max-w-sm text-sm leading-relaxed text-[#b4c3d6]">
                Universal open-source sandbox infrastructure for AI
                applications. Apache 2.0 licensed, built in the open.
              </p>
            </div>

            <div className="grid grid-cols-2 gap-8 sm:grid-cols-3 md:col-span-7">
              <div>
                <h3 className="text-xs font-semibold uppercase tracking-wider text-white">
                  Documentation
                </h3>
                <ul className="mt-3 space-y-2.5 text-sm text-[#b4c3d6]">
                  <li><Link href="/getting-started" className="hover:text-[#67cef7]">Quick Start</Link></li>
                  <li><Link href="/architecture" className="hover:text-[#67cef7]">Architecture</Link></li>
                  <li><Link href="/architecture/fast-sandbox" className="hover:text-[#67cef7]">Fast Sandbox</Link></li>
                  <li><Link href="/deployment" className="hover:text-[#67cef7]">Deployment</Link></li>
                </ul>
              </div>
              <div>
                <h3 className="text-xs font-semibold uppercase tracking-wider text-white">
                  Developers
                </h3>
                <ul className="mt-3 space-y-2.5 text-sm text-[#b4c3d6]">
                  <li><Link href="/sdks" className="hover:text-[#67cef7]">SDKs</Link></li>
                  <li><Link href="/cli" className="hover:text-[#67cef7]">CLI (osb)</Link></li>
                  <li><Link href="/sdks/mcp" className="hover:text-[#67cef7]">MCP Server</Link></li>
                  <li><Link href="/api" className="hover:text-[#67cef7]">OpenAPI Specs</Link></li>
                </ul>
              </div>
              <div>
                <h3 className="text-xs font-semibold uppercase tracking-wider text-white">
                  Community
                </h3>
                <ul className="mt-3 space-y-2.5 text-sm text-[#b4c3d6]">
                  <li>
                    <a href={GITHUB_URL} target="_blank" rel="noopener noreferrer" className="hover:text-[#67cef7]">
                      GitHub ↗
                    </a>
                  </li>
                  <li>
                    <a href="https://discord.gg/g7FuPs8YeD" target="_blank" rel="noopener noreferrer" className="hover:text-[#67cef7]">
                      Discord ↗
                    </a>
                  </li>
                  <li><Link href="/community/contributing" className="hover:text-[#67cef7]">Contributing</Link></li>
                  <li><Link href="/examples" className="hover:text-[#67cef7]">Examples</Link></li>
                </ul>
              </div>
            </div>
          </div>

          <div className="mt-8 flex flex-col gap-2 text-xs text-[#93a5be] sm:flex-row sm:items-center sm:justify-between">
            <p>Copyright © OpenSandbox a Series of LF Projects, LLC</p>
            <p>
              For web site terms of use, trademark policy and other project
              policies please see{" "}
              <a
                href="https://lfprojects.org/"
                target="_blank"
                rel="noopener noreferrer"
                className="text-[#c4d0e0] underline underline-offset-4 hover:text-[#67cef7]"
              >
                https://lfprojects.org/
              </a>
              .
            </p>
          </div>
        </div>
      </footer>
    </div>
  );
}
