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
import { ArrowRight, Menu, Search, X } from "lucide-react";
import { useSearchContext } from "fumadocs-ui/contexts/search";

const BASE_PATH = process.env.NEXT_PUBLIC_BASE_PATH || "";
const GITHUB_URL = "https://github.com/opensandbox-group/OpenSandbox";

const NAV_ITEMS = [
  { label: "Docs", href: "/getting-started" },
  { label: "Architecture", href: "/architecture" },
  { label: "Guides", href: "/guides" },
  { label: "SDKs & CLI", href: "/sdks" },
  { label: "Examples", href: "/examples" },
  { label: "API", href: "/api" },
];

export function CyberNavbar() {
  const { setOpenSearch } = useSearchContext();
  const [mobileOpen, setMobileOpen] = useState(false);

  return (
    <header className="sticky top-0 z-50 border-b border-[#25344b] bg-[#05070b]/92 backdrop-blur-md">
      <div className="mx-auto flex h-16 max-w-6xl items-center justify-between gap-4 px-6 sm:px-8">
        <div className="flex items-center gap-8">
          <Link href="/" className="inline-flex items-center gap-2.5">
            {/* eslint-disable-next-line @next/next/no-img-element */}
            <img
              src={`${BASE_PATH}/images/logo.svg`}
              alt="OpenSandbox"
              width={26}
              height={26}
              className="size-[26px] shrink-0"
            />
            <span className="text-[15px] font-semibold tracking-tight text-white">
              OpenSandbox
            </span>
          </Link>

          <nav aria-label="Primary" className="hidden items-center gap-6 lg:flex">
            {NAV_ITEMS.map((item) => (
              <Link
                key={item.href}
                href={item.href}
                className="text-sm font-medium text-[#b4c3d6] transition-colors hover:text-white"
              >
                {item.label}
              </Link>
            ))}
          </nav>
        </div>

        <div className="flex items-center gap-2.5">
          <button
            type="button"
            onClick={() => setOpenSearch(true)}
            className="inline-flex h-9 items-center gap-2.5 rounded-none border border-[#334663] bg-[#0b111b] px-3 text-xs text-[#c4d0e0] transition-colors hover:border-[#67cef7] hover:text-white"
            aria-label="Search documentation"
          >
            <Search className="size-3.5 text-[#67cef7]" />
            <span className="hidden sm:inline">Search docs</span>
            <kbd className="hidden border border-[#334663] bg-[#131d2d] px-1.5 py-0.5 font-mono text-[10px] text-[#c4d0e0] sm:inline">
              ⌘K
            </kbd>
          </button>

          <a
            href={GITHUB_URL}
            target="_blank"
            rel="noopener noreferrer"
            className="hidden h-9 items-center gap-1.5 rounded-none border border-[#334663] bg-[#0b111b] px-3 text-xs font-medium text-[#e2e8f0] transition-colors hover:border-[#67cef7] hover:text-white sm:inline-flex"
            aria-label="GitHub repository"
          >
            <svg viewBox="0 0 24 24" fill="currentColor" className="size-3.5" aria-hidden="true">
              <path d="M12 .75a11.25 11.25 0 0 0-3.56 21.92c.56.1.77-.24.77-.54v-2.1c-3.13.68-3.79-1.33-3.79-1.33-.51-1.3-1.25-1.64-1.25-1.64-1.03-.7.08-.69.08-.69 1.13.08 1.73 1.16 1.73 1.16 1.01 1.72 2.64 1.22 3.29.93.1-.73.4-1.22.72-1.5-2.5-.28-5.13-1.25-5.13-5.56 0-1.23.44-2.23 1.16-3.02-.12-.29-.5-1.43.11-2.98 0 0 .95-.3 3.1 1.15a10.8 10.8 0 0 1 5.64 0c2.15-1.46 3.1-1.15 3.1-1.15.61 1.55.23 2.69.11 2.98.72.79 1.16 1.79 1.16 3.02 0 4.32-2.63 5.27-5.14 5.55.4.35.76 1.03.76 2.08v3.1c0 .3.2.65.77.54A11.25 11.25 0 0 0 12 .75Z" />
            </svg>
            <span>GitHub</span>
          </a>

          <Link
            href="/getting-started"
            className="hidden h-9 items-center gap-1.5 rounded-none bg-[#67cef7] px-3.5 text-xs font-semibold text-[#040c14] transition-colors hover:bg-[#8be0ff] md:inline-flex"
          >
            <span>Get Started</span>
            <ArrowRight className="size-3.5" />
          </Link>

          <button
            type="button"
            onClick={() => setMobileOpen((v) => !v)}
            className="inline-flex h-9 w-9 items-center justify-center rounded-none border border-[#334663] text-[#d6e1ee] hover:border-[#67cef7] hover:text-white lg:hidden"
            aria-label="Toggle navigation menu"
            aria-expanded={mobileOpen}
          >
            {mobileOpen ? <X className="size-4" /> : <Menu className="size-4" />}
          </button>
        </div>
      </div>

      {mobileOpen ? (
        <div className="border-t border-[#25344b] bg-[#080d14] px-6 py-4 lg:hidden">
          <nav className="flex flex-col divide-y divide-[#1f2c40]">
            {NAV_ITEMS.map((item) => (
              <Link
                key={item.href}
                href={item.href}
                onClick={() => setMobileOpen(false)}
                className="py-2.5 text-sm text-[#e2e8f0] hover:text-[#67cef7]"
              >
                {item.label}
              </Link>
            ))}
            <a
              href={GITHUB_URL}
              target="_blank"
              rel="noopener noreferrer"
              className="pt-3 text-sm text-[#67cef7]"
            >
              View on GitHub ↗
            </a>
          </nav>
        </div>
      ) : null}
    </header>
  );
}
