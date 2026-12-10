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

interface PlaygroundMode {
  id: string;
  label: string;
  filename: string;
  runtimeLabel: string;
  resultLine: string;
  latencyTag: string;
  activeLayer: "exec" | "microvm" | "vault" | "ingress";
  code: string[];
  diagramCaption: string;
}

const MODES: PlaygroundMode[] = [
  {
    id: "exec",
    label: "Code execution",
    filename: "sandbox.py",
    runtimeLabel: "Container + execd PTY",
    resultLine: "Hello OpenSandbox!  ·  exit 0",
    latencyTag: "64 ms",
    activeLayer: "exec",
    diagramCaption: "SDK commands stream directly to the in-sandbox execd daemon over isolated channels.",
    code: [
      "from opensandbox import Sandbox",
      "",
      'sandbox = await Sandbox.create("alpine")',
      "try:",
      "    res = await sandbox.commands.run(",
      '        "echo \'Hello OpenSandbox!\'"',
      "    )",
      "finally:",
      "    await sandbox.destroy()",
    ],
  },
  {
    id: "microvm",
    label: "Fast MicroVM",
    filename: "fast_sandbox.py",
    runtimeLabel: "Firecracker + OverlayBD",
    resultLine: "microVM restored with full RAM + rootfs state",
    latencyTag: "64 ms P50",
    activeLayer: "microvm",
    diagramCaption: "Warm Firecracker microVMs restore from cached templates and pause/resume without state loss.",
    code: [
      "sandbox = await Sandbox.create(",
      '    "opensandbox/code-interpreter:v1",',
      '    metadata={"pool": "warm-firecracker"},',
      ")",
      "await sandbox.pause()   # checkpoint RAM + disk",
      "await sandbox.resume()  # restore in milliseconds",
    ],
  },
  {
    id: "vault",
    label: "Credential Vault",
    filename: "credential_vault.py",
    runtimeLabel: "Host-side Egress Broker",
    resultLine: "200 OK via api.anthropic.com  ·  0 secret bytes in sandbox",
    latencyTag: "Default Deny",
    activeLayer: "vault",
    diagramCaption: "Outbound HTTPS requests receive real credentials inside the host egress sidecar — never inside the sandbox.",
    code: [
      "sandbox = await Sandbox.create(",
      '    "opensandbox/claude-code",',
      "    network_policy={",
      '        "defaultAction": "deny",',
      '        "egress": [{',
      '            "action": "allow",',
      '            "target": "api.anthropic.com",',
      "        }],",
      "    },",
      ")",
    ],
  },
  {
    id: "browser",
    label: "Browser & Desktop",
    filename: "playwright_agent.ts",
    runtimeLabel: "Unified Ingress Gateway",
    resultLine: "CDP session connected -> Chromium 134 headless",
    latencyTag: "Port :9222",
    activeLayer: "ingress",
    diagramCaption: "Browser CDP, VS Code, and desktop VNC ports route cleanly through OpenSandbox Ingress.",
    code: [
      "const sbx = await Sandbox.create({",
      '  image: "opensandbox/playwright",',
      "});",
      "const ep = await sbx.getEndpoint(9222);",
      "const browser = await chromium.connectOverCDP(ep.url);",
      'await (await browser.newPage()).goto("https://open-sandbox.ai");',
    ],
  },
];

export function HeroTopology() {
  const [activeId, setActiveId] = useState(MODES[0].id);
  const [copiedBoot, setCopiedBoot] = useState(false);
  const active = MODES.find((m) => m.id === activeId) ?? MODES[0];

  async function copyQuickCmd() {
    try {
      await navigator.clipboard.writeText("uvx opensandbox-server");
      setCopiedBoot(true);
      setTimeout(() => setCopiedBoot(false), 2000);
    } catch {
      // Ignore clipboard failures.
    }
  }

  return (
    <section className="relative overflow-hidden border-b border-[#25344b] bg-[#05070b] pb-24 pt-20 sm:pb-28 sm:pt-24">
      {/* Subtle architectural grid & soft OpenSandbox blue/amber top glow */}
      <div className="pointer-events-none absolute inset-0" aria-hidden="true">
        <div className="absolute inset-0 os-blueprint-grid opacity-70" />
        <div
          className="absolute inset-x-0 top-0 h-[420px]"
          style={{
            background:
              "radial-gradient(ellipse 52% 45% at 42% 0%, rgba(103, 206, 247, 0.14), transparent 72%), radial-gradient(ellipse 42% 40% at 64% 0%, rgba(255, 173, 46, 0.08), transparent 72%)",
          }}
        />
      </div>

      <div className="relative z-10 mx-auto max-w-6xl px-6 sm:px-8">
        {/* Centered spacious editorial hero header */}
        <div className="mx-auto max-w-3xl text-center">
          <a
            href="https://aaif.io/projects/opensandbox"
            target="_blank"
            rel="noopener noreferrer"
            className="inline-flex items-center gap-2.5 border border-[#334663] bg-[#0b111b] px-3.5 py-1.5 text-xs font-medium text-[#e2e8f0] transition-colors hover:border-[#67cef7] hover:text-white"
          >
            <span className="flex items-center gap-1" aria-hidden="true">
              <span className="size-1.5 bg-[#67cef7]" />
              <span className="size-1.5 bg-[#ffad2e]" />
            </span>
            <span>An Agentic AI Foundation (AAIF) Project</span>
            <ArrowUpRight className="size-3.5 text-[#67cef7]" />
          </a>

          <h1 className="mt-7 text-5xl font-bold leading-[1.04] tracking-[-0.035em] text-white sm:text-7xl lg:text-[5.25rem]">
            <span className="block">Your agents.</span>
            <span className="block bg-gradient-to-r from-[#67cef7] via-[#d2f2ff] to-[#ffad2e] bg-clip-text text-transparent">
              Your sandboxes.
            </span>
          </h1>

          <p className="mx-auto mt-6 max-w-2xl text-base leading-relaxed text-[#c4d0e0] sm:text-lg">
            Open-source sandbox infrastructure for AI applications. Execute
            code, automate browsers, and protect credentials across Docker and
            Kubernetes with a single unified API.
          </p>

          <div className="mt-9 flex flex-wrap items-center justify-center gap-3">
            <Link
              href="/getting-started"
              className="inline-flex h-11 items-center gap-2 rounded-none bg-[#67cef7] px-6 text-sm font-semibold text-[#040c14] transition-colors hover:bg-[#8be0ff]"
            >
              <span>Start building</span>
              <ArrowRight className="size-4" />
            </Link>

            <a
              href={GITHUB_URL}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex h-11 items-center gap-2 rounded-none border border-[#3f5578] bg-[#0c131f] px-5 text-sm font-medium text-white transition-colors hover:border-[#67cef7]"
            >
              <svg viewBox="0 0 24 24" fill="currentColor" className="size-4 text-[#c4d0e0]" aria-hidden="true">
                <path d="M12 .75a11.25 11.25 0 0 0-3.56 21.92c.56.1.77-.24.77-.54v-2.1c-3.13.68-3.79-1.33-3.79-1.33-.51-1.3-1.25-1.64-1.25-1.64-1.03-.7.08-.69.08-.69 1.13.08 1.73 1.16 1.73 1.16 1.01 1.72 2.64 1.22 3.29.93.1-.73.4-1.22.72-1.5-2.5-.28-5.13-1.25-5.13-5.56 0-1.23.44-2.23 1.16-3.02-.12-.29-.5-1.43.11-2.98 0 0 .95-.3 3.1 1.15a10.8 10.8 0 0 1 5.64 0c2.15-1.46 3.1-1.15 3.1-1.15.61 1.55.23 2.69.11 2.98.72.79 1.16 1.79 1.16 3.02 0 4.32-2.63 5.27-5.14 5.55.4.35.76 1.03.76 2.08v3.1c0 .3.2.65.77.54A11.25 11.25 0 0 0 12 .75Z" />
              </svg>
              <span>View on GitHub</span>
            </a>

            <div className="inline-flex h-11 items-center gap-2.5 border border-[#334663] bg-[#0a1019] px-3.5 font-mono text-xs text-white">
              <span className="font-bold text-[#ffad2e] select-none">$</span>
              <code>uvx opensandbox-server</code>
              <button
                type="button"
                onClick={copyQuickCmd}
                className="inline-flex h-7 items-center gap-1 border-l border-[#334663] pl-2.5 text-[11px] text-[#c4d0e0] transition-colors hover:text-[#67cef7]"
                aria-label="Copy server start command"
              >
                {copiedBoot ? (
                  <>
                    <Check className="size-3 text-emerald-400" />
                    <span className="text-emerald-300">Copied</span>
                  </>
                ) : (
                  <>
                    <Copy className="size-3" />
                    <span>Copy</span>
                  </>
                )}
              </button>
            </div>
          </div>
        </div>

        {/* Full-Width Interactive Playground: Code (Left) ↔ Isometric Isolation Architecture (Right) */}
        <div className="os-corner-frame mt-16 border border-[#3a4f70] bg-[#0a1019]">
          {/* Clean Horizontal Mode Tabs */}
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-[#2b3c56] bg-[#0e1522] px-5">
            <div className="flex flex-wrap items-center gap-1" role="tablist" aria-label="Sandbox scenarios">
              {MODES.map((mode) => {
                const selected = mode.id === active.id;
                return (
                  <button
                    key={mode.id}
                    type="button"
                    role="tab"
                    aria-selected={selected}
                    onClick={() => setActiveId(mode.id)}
                    className={`relative h-12 px-4 text-sm font-medium transition-colors ${
                      selected
                        ? "text-white after:absolute after:inset-x-0 after:bottom-0 after:h-[2px] after:bg-[#67cef7]"
                        : "text-[#9fb2c9] hover:text-white"
                    }`}
                  >
                    {mode.label}
                  </button>
                );
              })}
            </div>
            <div className="hidden items-center gap-2.5 py-2 font-mono text-xs sm:flex">
              <span className="text-[#93a5be]">{active.runtimeLabel}</span>
              <span className="border border-[#67cef7]/60 bg-[#67cef7]/12 px-2 py-0.5 font-semibold text-[#9ae2ff]">
                {active.latencyTag}
              </span>
            </div>
          </div>

          {/* 2-Column Split: Code Panel | Custom Hard-Lined Isolation Blueprint */}
          <div className="grid grid-cols-1 divide-y divide-[#2b3c56] lg:grid-cols-12 lg:divide-x lg:divide-y-0">
            {/* Left: Real Syntax-Highlighted Code + Result Strip */}
            <div className="flex flex-col justify-between bg-[#06090f] lg:col-span-6">
              <div className="p-6">
                <div className="mb-4 flex items-center justify-between font-mono text-xs text-[#93a5be]">
                  <span className="font-semibold text-white">{active.filename}</span>
                  <span>Apache 2.0 · Multi-language SDK</span>
                </div>
                <CodeLines lines={active.code} />
              </div>
              <div className="flex items-center justify-between gap-3 border-t border-[#25344b] bg-[#0b111b] px-6 py-3.5 font-mono text-xs">
                <div className="flex items-center gap-2.5 overflow-x-auto">
                  <span className="size-2 shrink-0 bg-emerald-400" />
                  <span className="truncate text-emerald-300">{active.resultLine}</span>
                </div>
                <span className="inline-block h-3.5 w-2 shrink-0 bg-[#67cef7] os-blink-cursor" />
              </div>
            </div>

            {/* Right: Hard-Lined OpenSandbox Isometric Architecture Diagram */}
            <div className="flex flex-col justify-between bg-[#0a1019] p-6 lg:col-span-6">
              <div className="os-subtle-dots flex flex-1 items-center justify-center border border-[#25344b] bg-[#060a11] p-4">
                <svg
                  viewBox="0 0 540 245"
                  fill="none"
                  className="h-auto w-full"
                  role="img"
                  aria-label="OpenSandbox layered isolation architecture diagram"
                >
                  {/* Structural horizontal flow lines */}
                  <line x1="120" y1="122" x2="188" y2="122" stroke="#67cef7" strokeWidth="1.5" />
                  <polygon points="188,122 180,117 180,127" fill="#67cef7" />
                  <line x1="354" y1="122" x2="414" y2="122" stroke="#ffad2e" strokeWidth="1.5" />
                  <polygon points="414,122 406,117 406,127" fill="#ffad2e" />

                  {/* Vertical Ingress connection from top */}
                  <line
                    x1="271"
                    y1="52"
                    x2="271"
                    y2="82"
                    stroke={active.activeLayer === "ingress" ? "#67cef7" : "#3f5578"}
                    strokeWidth="1.5"
                    strokeDasharray={active.activeLayer === "ingress" ? undefined : "3 3"}
                  />

                  {/* Top Node: Ingress Gateway */}
                  <rect
                    x="191"
                    y="14"
                    width="160"
                    height="38"
                    fill={active.activeLayer === "ingress" ? "#112236" : "#0b111b"}
                    stroke={active.activeLayer === "ingress" ? "#67cef7" : "#334663"}
                    strokeWidth={active.activeLayer === "ingress" ? "1.8" : "1.2"}
                  />
                  <text x="271" y="31" textAnchor="middle" fill="#ffffff" fontSize="10.5" fontWeight="600" fontFamily="monospace">
                    Ingress Gateway
                  </text>
                  <text x="271" y="44" textAnchor="middle" fill="#9ae2ff" fontSize="8.5" fontFamily="monospace">
                    CDP · VNC · HTTP Endpoints
                  </text>

                  {/* Left Node: AI Agent & SDK */}
                  <rect x="14" y="84" width="106" height="76" fill="#0d1522" stroke="#3f5578" strokeWidth="1.2" />
                  <rect x="14" y="84" width="106" height="3" fill="#67cef7" />
                  <text x="67" y="114" textAnchor="middle" fill="#ffffff" fontSize="11.5" fontWeight="700" fontFamily="monospace">
                    AI Agent
                  </text>
                  <text x="67" y="131" textAnchor="middle" fill="#b4c3d6" fontSize="9" fontFamily="monospace">
                    SDK · CLI · MCP
                  </text>
                  <text x="67" y="148" textAnchor="middle" fill="#67cef7" fontSize="8.5" fontFamily="monospace">
                    Unified API
                  </text>

                  {/* Center Node: Isolated Sandbox Core (Isometric Cube accent) */}
                  <rect
                    x="188"
                    y="82"
                    width="166"
                    height="82"
                    fill={active.activeLayer === "exec" || active.activeLayer === "microvm" ? "#101c2d" : "#0d1420"}
                    stroke={active.activeLayer === "microvm" ? "#ffad2e" : "#67cef7"}
                    strokeWidth="1.8"
                  />
                  <rect
                    x="188"
                    y="82"
                    width="166"
                    height="3"
                    fill={active.activeLayer === "microvm" ? "#ffad2e" : "#67cef7"}
                  />
                  <text x="271" y="109" textAnchor="middle" fill="#ffffff" fontSize="12" fontWeight="700" fontFamily="monospace">
                    Isolated Sandbox
                  </text>
                  <text x="271" y="127" textAnchor="middle" fill="#9ae2ff" fontSize="9.5" fontFamily="monospace">
                    {active.activeLayer === "microvm" ? "Firecracker MicroVM" : "Container / execd PTY"}
                  </text>
                  <text x="271" y="146" textAnchor="middle" fill="#ffc45c" fontSize="8.5" fontFamily="monospace">
                    {active.activeLayer === "microvm" ? "Pause · Resume · Snapshots" : "FS · Shell · Code Kernel"}
                  </text>

                  {/* Right Node: Egress & Credential Vault */}
                  <rect
                    x="414"
                    y="84"
                    width="112"
                    height="76"
                    fill={active.activeLayer === "vault" ? "#1c1810" : "#0d1522"}
                    stroke={active.activeLayer === "vault" ? "#ffad2e" : "#3f5578"}
                    strokeWidth={active.activeLayer === "vault" ? "1.8" : "1.2"}
                  />
                  <rect x="414" y="84" width="112" height="3" fill="#ffad2e" />
                  <text x="470" y="113" textAnchor="middle" fill="#ffffff" fontSize="11" fontWeight="700" fontFamily="monospace">
                    Egress Vault
                  </text>
                  <text x="470" y="130" textAnchor="middle" fill="#ffc45c" fontSize="8.5" fontFamily="monospace">
                    Default-Deny
                  </text>
                  <text x="470" y="147" textAnchor="middle" fill="#b4c3d6" fontSize="8.5" fontFamily="monospace">
                    TLS Secret Inject
                  </text>

                  {/* Bottom Infrastructure Bar: Docker & Kubernetes */}
                  <line x1="271" y1="164" x2="271" y2="192" stroke="#3f5578" strokeWidth="1.5" />
                  <rect x="74" y="192" width="394" height="38" fill="#0b111b" stroke="#334663" strokeWidth="1.2" />
                  <text x="271" y="215" textAnchor="middle" fill="#c4d0e0" fontSize="10" fontFamily="monospace">
                    Runtime Plane:  Local Docker  |  Kubernetes Cluster  |  Fast Sandbox KVM
                  </text>
                </svg>
              </div>
              <p className="mt-4 text-xs leading-relaxed text-[#b4c3d6]">
                {active.diagramCaption}
              </p>
            </div>
          </div>
        </div>
      </div>
    </section>
  );
}
