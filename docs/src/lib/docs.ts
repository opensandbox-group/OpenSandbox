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

import fs from "node:fs";
import path from "node:path";
import matter from "gray-matter";

const DOCS_ROOT = process.cwd();

const CONTENT_DIRS = [
  "getting-started",
  "architecture",
  "guides",
  "sdks",
  "api",
  "cli",
  "deployment",
  "examples",
  "community",
  "reference",
] as const;

export interface DocEntry {
  slug: string[];
  url: string;
  relativePath: string;
  title: string;
  description: string;
  content: string;
  plainText: string;
  section: string;
}

let cachedDocs: DocEntry[] | null = null;

function walkMarkdown(dir: string, out: string[] = []): string[] {
  if (!fs.existsSync(dir)) return out;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      walkMarkdown(full, out);
    } else if (entry.isFile() && entry.name.endsWith(".md")) {
      out.push(full);
    }
  }
  return out;
}

function fileToSlug(relativePath: string): string[] {
  const normalized = relativePath.replace(/\\/g, "/").replace(/\.md$/, "");
  const parts = normalized.split("/").filter(Boolean);
  if (parts[parts.length - 1] === "index") {
    parts.pop();
  }
  return parts;
}

function stripMarkdownForSearch(md: string): string {
  return md
    .replace(/```[\s\S]*?```/g, " ")
    .replace(/^:::.*$/gm, " ")
    .replace(/!\[[^\]]*\]\([^)]*\)/g, " ")
    .replace(/\[([^\]]+)\]\([^)]*\)/g, "$1")
    .replace(/<[^>]+>/g, " ")
    .replace(/[#>*`_~|]/g, " ")
    .replace(/\s+/g, " ")
    .trim();
}

function inferTitle(slug: string[], content: string): string {
  const h1 = content.match(/^#\s+(.+)$/m);
  if (h1) return h1[1].trim();
  const last = slug[slug.length - 1] || "Documentation";
  return last
    .split("-")
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(" ");
}

export function getAllDocs(): DocEntry[] {
  if (cachedDocs && process.env.NODE_ENV === "production") {
    return cachedDocs;
  }

  const entries: DocEntry[] = [];
  for (const dir of CONTENT_DIRS) {
    const files = walkMarkdown(path.join(DOCS_ROOT, dir));
    for (const filePath of files) {
      const relativePath = path.relative(DOCS_ROOT, filePath).replace(/\\/g, "/");
      const raw = fs.readFileSync(filePath, "utf8");
      const { data, content } = matter(raw);
      const slug = fileToSlug(relativePath);
      if (slug.length === 0) continue;

      const title =
        typeof data.title === "string" && data.title.trim()
          ? data.title.trim()
          : inferTitle(slug, content);
      const description =
        typeof data.description === "string" ? data.description.trim() : "";

      entries.push({
        slug,
        url: `/${slug.join("/")}`,
        relativePath,
        title,
        description,
        content,
        plainText: stripMarkdownForSearch(content),
        section: slug[0],
      });
    }
  }

  entries.sort((a, b) => a.url.localeCompare(b.url));
  cachedDocs = entries;
  return entries;
}

export function getDocBySlug(slug: string[]): DocEntry | undefined {
  const target = `/${slug.join("/")}`;
  return getAllDocs().find((doc) => doc.url === target);
}

export function getDocSlugs(): string[][] {
  return getAllDocs().map((doc) => doc.slug);
}
