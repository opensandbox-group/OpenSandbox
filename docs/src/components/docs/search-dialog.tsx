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

import DefaultSearchDialog from "fumadocs-ui/components/dialog/search-default";
import type { SharedProps } from "fumadocs-ui/contexts/search";

const BASE_PATH = process.env.NEXT_PUBLIC_BASE_PATH || "";

export function StaticSearchDialog(props: SharedProps) {
  return (
    <DefaultSearchDialog
      {...props}
      type="static"
      api={`${BASE_PATH}/search.json`}
      links={[
        ["Quick Start", "/getting-started"],
        ["Architecture", "/architecture"],
        ["Fast Sandbox", "/architecture/fast-sandbox"],
        ["Credential Vault", "/guides/credential-vault"],
        ["Python SDK", "/sdks/python"],
        ["CLI Reference", "/cli"],
      ]}
    />
  );
}
