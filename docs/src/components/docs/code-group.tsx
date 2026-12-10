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

import type { ReactNode } from "react";
import {
  CodeBlockTab,
  CodeBlockTabs,
  CodeBlockTabsList,
  CodeBlockTabsTrigger,
} from "fumadocs-ui/components/codeblock";

export interface CodeGroupItem {
  label: string;
  content: ReactNode;
}

export function DocsCodeGroup({ items }: { items: CodeGroupItem[] }) {
  if (items.length === 0) return null;
  const defaultValue = items[0].label;

  return (
    <CodeBlockTabs defaultValue={defaultValue} className="my-5">
      <CodeBlockTabsList>
        {items.map((item) => (
          <CodeBlockTabsTrigger key={item.label} value={item.label}>
            {item.label}
          </CodeBlockTabsTrigger>
        ))}
      </CodeBlockTabsList>
      {items.map((item) => (
        <CodeBlockTab key={item.label} value={item.label}>
          {item.content}
        </CodeBlockTab>
      ))}
    </CodeBlockTabs>
  );
}
