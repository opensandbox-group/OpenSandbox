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

import type { BaseLayoutProps } from "fumadocs-ui/layouts/shared";

const BASE_PATH = process.env.NEXT_PUBLIC_BASE_PATH || "";

export function baseOptions(): BaseLayoutProps {
  return {
    githubUrl: "https://github.com/opensandbox-group/OpenSandbox",
    nav: {
      title: (
        <span className="inline-flex items-center gap-2.5 text-sm font-semibold tracking-tight text-fd-foreground">
          {/* eslint-disable-next-line @next/next/no-img-element */}
          <img
            src={`${BASE_PATH}/images/logo.svg`}
            alt="OpenSandbox"
            width={24}
            height={24}
            className="size-6 shrink-0"
          />
          <span>OpenSandbox</span>
        </span>
      ),
      url: "/",
    },
  };
}
