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

import { useEffect, useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { ArrowLeft, ArrowRight } from "lucide-react";

const BASE_PATH = process.env.NEXT_PUBLIC_BASE_PATH || "";

const EXACT_LEGACY: Record<string, string> = {
  "/overview/home": "/",
  "/overview/architecture": "/architecture",
  "/overview/credential-vault": "/guides/credential-vault",
  "/overview/release-verification": "/community/release-verification",
  "/design/single-host-network": "/architecture/network/single-host-network",
  "/single_host_network": "/architecture/network/single-host-network",
  "/kubernetes/development": "/deployment",
  "/server/readme": "/architecture/control-plane/server",
  "/server/development": "/architecture/control-plane/server",
  "/specs/readme": "/api",
  "/secure-container": "/guides/secure-container",
  "/architecture/network/network-isolation": "/guides/network-security",
  "/guides/network-isolation": "/guides/network-security",
  "/pause-resume": "/guides/pause-resume",
  "/guides/component-telemetry": "/guides/telemetry",
  "/execd-path-migration": "/reference/execd-path-migration",
};

function resolveLegacyPath(rawPath: string): string | null {
  const base = BASE_PATH.replace(/\/$/, "");
  let p = rawPath;
  if (base && p.startsWith(base)) {
    p = p.slice(base.length);
  }
  p = p.replace(/\.html$/i, "").replace(/\/+$/, "").toLowerCase();
  const hadZh = /^\/zh(?=\/|$)/.test(p);
  p = p.replace(/^\/zh(?=\/|$)/, "");
  if (hadZh && (p === "" || p === "/")) return "/";
  if (EXACT_LEGACY[p]) return EXACT_LEGACY[p];
  if (p.startsWith("/kubernetes/")) return "/architecture/control-plane/operator";
  if (p.startsWith("/sdks/code-interpreter/")) {
    return p.replace(/\/(readme|development)$/, "");
  }
  const sdk = p.match(/^\/sdks\/(?:sandbox\/)?([^/]+)\//);
  if (sdk) return `/sdks/${sdk[1]}`;
  if (hadZh) return p || "/";
  return null;
}

export default function NotFound() {
  const router = useRouter();
  const [checked, setChecked] = useState(false);

  useEffect(() => {
    const target = resolveLegacyPath(window.location.pathname);
    if (target && target !== window.location.pathname.replace(/\/+$/, "")) {
      router.replace(target);
      return;
    }
    setChecked(true);
  }, [router]);

  if (!checked) {
    return (
      <main className="flex min-h-screen items-center justify-center bg-[#090c11] font-mono text-xs text-[#94a3b8]">
        Resolving route...
      </main>
    );
  }

  return (
    <main className="relative flex min-h-screen flex-col items-center justify-center overflow-hidden bg-[#05070b] px-6 text-white">
      <div className="pointer-events-none absolute inset-0 os-blueprint-grid opacity-80" />
      <div className="os-corner-frame relative z-10 w-full max-w-lg border border-[#3f5578] bg-[#0b111b] p-8">
        <div className="inline-flex items-center gap-2 border border-[#3c5273] bg-[#05070b] px-3 py-1 font-mono text-xs font-medium text-[#9ae2ff]">
          <span className="size-1.5 bg-[#ffad2e]" />
          404 · Page not found
        </div>
        <h1 className="mt-4 text-3xl font-semibold tracking-tight text-white">
          We couldn&apos;t find that page
        </h1>
        <p className="mt-3 text-sm leading-relaxed text-[#c4d0e0]">
          The documentation path you requested does not exist or has moved.
          Return home or head to the Quick Start guide.
        </p>
        <div className="mt-7 flex flex-wrap gap-3">
          <Link
            href="/"
            className="inline-flex h-10 items-center gap-2 rounded-none bg-[#67cef7] px-4 font-mono text-xs font-bold uppercase text-[#040c14] transition-colors hover:bg-[#8be0ff]"
          >
            <ArrowLeft className="size-4" />
            Return home
          </Link>
          <Link
            href="/getting-started"
            className="inline-flex h-10 items-center gap-2 rounded-none border border-[#4a6287] bg-[#101826] px-4 font-mono text-xs font-semibold uppercase text-white transition-colors hover:border-[#67cef7]"
          >
            Quick Start
            <ArrowRight className="size-4" />
          </Link>
        </div>
      </div>
    </main>
  );
}
