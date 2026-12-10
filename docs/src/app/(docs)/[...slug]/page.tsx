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

import type { Metadata } from "next";
import { notFound } from "next/navigation";
import {
  DocsBody,
  DocsDescription,
  DocsPage,
  DocsTitle,
  EditOnGitHub,
} from "fumadocs-ui/layouts/notebook/page";
import { getDocBySlug, getDocSlugs } from "@/lib/docs";
import { compileMarkdown } from "@/lib/markdown";

export const dynamicParams = false;

export function generateStaticParams() {
  return getDocSlugs().map((slug) => ({ slug }));
}

export async function generateMetadata(props: {
  params: Promise<{ slug: string[] }>;
}): Promise<Metadata> {
  const { slug } = await props.params;
  const doc = getDocBySlug(slug);
  if (!doc) return {};
  return {
    title: doc.title,
    description: doc.description || "OpenSandbox documentation",
  };
}

export default async function DocPage(props: {
  params: Promise<{ slug: string[] }>;
}) {
  const { slug } = await props.params;
  const doc = getDocBySlug(slug);
  if (!doc) notFound();

  const { content, toc, h1Title } = await compileMarkdown(
    doc.content,
    doc.relativePath,
  );

  return (
    <DocsPage
      toc={toc}
      tableOfContent={{
        style: "clerk",
      }}
    >
      <DocsTitle className="font-semibold tracking-tight">
        {h1Title || doc.title}
      </DocsTitle>
      {doc.description ? <DocsDescription>{doc.description}</DocsDescription> : null}
      <DocsBody>{content}</DocsBody>
      <div className="mt-10 flex flex-wrap items-center justify-between gap-4 border-t border-fd-border pt-6 text-xs text-fd-muted-foreground">
        <EditOnGitHub
          href={`https://github.com/opensandbox-group/OpenSandbox/edit/main/docs/${doc.relativePath}`}
        />
        <span className="font-mono text-[11px] opacity-80">
          Copyright © OpenSandbox a Series of LF Projects, LLC
        </span>
      </div>
    </DocsPage>
  );
}
