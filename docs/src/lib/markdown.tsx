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

import path from "node:path";
import type { ReactElement, ReactNode } from "react";
import { Children, isValidElement } from "react";
import { Fragment, jsx, jsxs } from "react/jsx-runtime";
import Link from "next/link";
import type { Element, ElementContent, Root, Text } from "hast";
import { toJsxRuntime } from "hast-util-to-jsx-runtime";
import rehypeRaw from "rehype-raw";
import rehypeSlug from "rehype-slug";
import remarkGfm from "remark-gfm";
import remarkParse from "remark-parse";
import remarkRehype from "remark-rehype";
import { bundledLanguages, createHighlighter, type BundledLanguage, type Highlighter } from "shiki";
import { unified } from "unified";
import { visit } from "unist-util-visit";
import type { TOCItemType } from "fumadocs-core/toc";
import { Callout, type CalloutType } from "fumadocs-ui/components/callout";
import { CodeBlock, Pre } from "fumadocs-ui/components/codeblock";
import { DocsCodeGroup, type CodeGroupItem } from "@/components/docs/code-group";
import { MermaidDiagram } from "@/components/docs/mermaid";

const BASE_PATH = process.env.NEXT_PUBLIC_BASE_PATH || "";

const LANG_ALIASES: Record<string, string> = {
  sh: "bash",
  shell: "bash",
  zsh: "bash",
  console: "bash",
  shellsession: "bash",
  yml: "yaml",
  py: "python",
  ts: "typescript",
  js: "javascript",
  kt: "kotlin",
  cs: "csharp",
  dockerfile: "docker",
  env: "dotenv",
  plain: "text",
  plaintext: "text",
  txt: "text",
  conf: "ini",
  cfg: "ini",
  hcl: "hcl",
  protobuf: "proto",
  golang: "go",
};

const PRELOAD_LANGS: BundledLanguage[] = [
  "bash",
  "python",
  "typescript",
  "javascript",
  "tsx",
  "jsx",
  "json",
  "jsonc",
  "yaml",
  "toml",
  "go",
  "kotlin",
  "java",
  "csharp",
  "docker",
  "sql",
  "markdown",
  "html",
  "css",
  "http",
  "diff",
  "ini",
  "dotenv",
  "xml",
  "powershell",
  "groovy",
  "rust",
  "c",
  "cpp",
  "nginx",
  "makefile",
  "hcl",
  "proto",
  "graphql",
  "regex",
];

let highlighterPromise: Promise<Highlighter> | null = null;

async function getHighlighter(): Promise<Highlighter> {
  if (!highlighterPromise) {
    highlighterPromise = createHighlighter({
      themes: ["github-light", "github-dark-default"],
      langs: PRELOAD_LANGS,
    });
  }
  return highlighterPromise;
}

function escapeAttr(value: string): string {
  return value
    .replace(/&/g, "&amp;")
    .replace(/"/g, "&quot;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");
}

function preprocessVitePressContainers(markdown: string): string {
  const lines = markdown.split(/\r?\n/);
  const output: string[] = [];
  let i = 0;
  let inFence = false;
  let fenceChar = "";
  let fenceLen = 0;

  while (i < lines.length) {
    const line = lines[i];

    const fenceMatch = line.match(/^(\s*)(`{3,}|~{3,})(.*)$/);
    if (fenceMatch) {
      const marker = fenceMatch[2];
      if (!inFence) {
        inFence = true;
        fenceChar = marker[0];
        fenceLen = marker.length;
      } else if (marker[0] === fenceChar && marker.length >= fenceLen && fenceMatch[3].trim() === "") {
        inFence = false;
      }
      output.push(line);
      i++;
      continue;
    }

    if (!inFence) {
      const openMatch = line.match(/^:::\s*(tip|warning|info|note|danger|code-group)(?:\s+(.*))?$/i);
      if (openMatch) {
        const kind = openMatch[1].toLowerCase();
        const title = (openMatch[2] || "").trim();
        const innerLines: string[] = [];
        i++;

        let innerFence = false;
        let innerChar = "";
        let innerLen = 0;

        while (i < lines.length) {
          const cur = lines[i];
          const innerFenceMatch = cur.match(/^(\s*)(`{3,}|~{3,})(.*)$/);
          if (innerFenceMatch) {
            const m = innerFenceMatch[2];
            if (!innerFence) {
              innerFence = true;
              innerChar = m[0];
              innerLen = m.length;
            } else if (m[0] === innerChar && m.length >= innerLen && innerFenceMatch[3].trim() === "") {
              innerFence = false;
            }
            innerLines.push(cur);
            i++;
            continue;
          }

          if (!innerFence && /^:::\s*$/.test(cur)) {
            i++;
            break;
          }
          innerLines.push(cur);
          i++;
        }

        if (kind === "code-group") {
          output.push(transformCodeGroup(innerLines));
        } else {
          const titleAttr = title ? ` data-title="${escapeAttr(title)}"` : "";
          output.push(`<div data-os-callout="${kind}"${titleAttr}>`);
          output.push("");
          output.push(...innerLines);
          output.push("");
          output.push("</div>");
        }
        continue;
      }
    }

    output.push(line);
    i++;
  }

  return output.join("\n");
}

function transformCodeGroup(innerLines: string[]): string {
  const tabs: Array<{ label: string; lang: string; code: string }> = [];
  let i = 0;

  while (i < innerLines.length) {
    const start = innerLines[i].match(/^(\s*)(`{3,}|~{3,})([^\n]*)$/);
    if (!start) {
      i++;
      continue;
    }
    const marker = start[2];
    const info = start[3].trim();
    const labelMatch = info.match(/\[([^\]]+)\]/);
    const langPart = info.replace(/\[[^\]]+\]/g, "").trim().split(/\s+/)[0] || "text";
    const label = labelMatch ? labelMatch[1].trim() : langPart.toUpperCase();
    const codeLines: string[] = [];
    i++;

    while (i < innerLines.length) {
      const end = innerLines[i].match(/^(\s*)(`{3,}|~{3,})\s*$/);
      if (end && end[2][0] === marker[0] && end[2].length >= marker.length) {
        i++;
        break;
      }
      codeLines.push(innerLines[i]);
      i++;
    }

    tabs.push({ label, lang: langPart, code: codeLines.join("\n") });
  }

  if (tabs.length === 0) {
    return innerLines.join("\n");
  }

  const renderedTabs = tabs.map((tab) => {
    return [
      `<div data-os-code-tab="${escapeAttr(tab.label)}">`,
      "",
      `\`\`\`${tab.lang}`,
      tab.code,
      "```",
      "",
      "</div>",
    ].join("\n");
  });

  return `<div data-os-code-group="true">\n\n${renderedTabs.join("\n\n")}\n\n</div>`;
}

function extractText(node: ElementContent | Element): string {
  if (node.type === "text") return node.value;
  if (node.type === "element") {
    return node.children.map((child) => extractText(child)).join("");
  }
  return "";
}

function normalizeDocHref(href: string, currentDocRelativePath: string): string {
  if (
    !href ||
    href.startsWith("#") ||
    href.startsWith("mailto:") ||
    href.startsWith("http://") ||
    href.startsWith("https://")
  ) {
    return href;
  }

  const [rawPath, hashPart] = href.split("#");
  const hash = hashPart ? `#${hashPart}` : "";

  if (!rawPath) return hash;

  // Keep standalone static HTML assets (like interactive Archify diagrams) intact.
  if (rawPath.endsWith(".html")) {
    const cleanHtml = rawPath.startsWith("/") ? rawPath : `/${rawPath}`;
    return `${BASE_PATH}${cleanHtml}${hash}`;
  }

  let resolved: string;
  if (rawPath.startsWith("/")) {
    resolved = rawPath;
  } else {
    const currentDir = path.posix.dirname(`/${currentDocRelativePath}`);
    resolved = path.posix.resolve(currentDir, rawPath);
  }

  resolved = resolved
    .replace(/\.md$/i, "")
    .replace(/\/index$/i, "")
    .replace(/\/+$/, "");

  if (!resolved) resolved = "/";
  return `${resolved}${hash}`;
}

function normalizeImageSrc(src: string): string {
  if (!src) return src;
  if (src.startsWith("http://") || src.startsWith("https://") || src.startsWith("data:")) {
    return src;
  }
  const publicMatch = src.match(/^(?:\.\.\/)+public\/(.+)$/);
  if (publicMatch) {
    return `${BASE_PATH}/${publicMatch[1]}`;
  }
  if (src.startsWith("/")) {
    return `${BASE_PATH}${src}`;
  }
  return src;
}

export interface CompiledMarkdown {
  content: ReactElement;
  toc: TOCItemType[];
  h1Title?: string;
}

export async function compileMarkdown(
  markdown: string,
  relativePath: string,
): Promise<CompiledMarkdown> {
  const preprocessed = preprocessVitePressContainers(markdown);
  const toc: TOCItemType[] = [];
  let h1Title: string | undefined;

  const highlighter = await getHighlighter();
  const loadedLangs = new Set(highlighter.getLoadedLanguages());

  const processor = unified()
    .use(remarkParse)
    .use(remarkGfm)
    .use(remarkRehype, { allowDangerousHtml: true })
    .use(rehypeRaw)
    .use(rehypeSlug);

  const mdast = processor.parse(preprocessed);
  const hast = (await processor.run(mdast)) as Root;

  // Strip the first leading H1 so we render Fumadocs's DocsTitle without duplication.
  const firstElementIdx = hast.children.findIndex((child) => child.type === "element");
  if (firstElementIdx !== -1) {
    const firstEl = hast.children[firstElementIdx];
    if (firstEl.type === "element" && firstEl.tagName === "h1") {
      h1Title = extractText(firstEl).trim();
      hast.children.splice(firstElementIdx, 1);
    }
  }

  // Extract TOC, normalize links/images, and prepare code/mermaid blocks.
  const codeBlocksToHighlight: Array<{
    parent: Element | Root;
    index: number;
    lang: string;
    code: string;
    title?: string;
  }> = [];

  visit(hast, "element", (node, index, parent) => {
    if (node.tagName === "h2" || node.tagName === "h3") {
      const id = typeof node.properties?.id === "string" ? node.properties.id : "";
      const title = extractText(node).trim();
      if (id && title) {
        toc.push({
          title,
          url: `#${id}`,
          depth: node.tagName === "h2" ? 2 : 3,
        });
      }
      return;
    }

    if (node.tagName === "img" && typeof node.properties?.src === "string") {
      node.properties.src = normalizeImageSrc(node.properties.src);
      return;
    }

    if (node.tagName === "a" && typeof node.properties?.href === "string") {
      node.properties.href = normalizeDocHref(node.properties.href, relativePath);
      return;
    }

    if (node.tagName === "pre" && parent && typeof index === "number") {
      const codeEl = node.children.find(
        (child): child is Element => child.type === "element" && child.tagName === "code",
      );
      if (!codeEl) return;

      const classList = Array.isArray(codeEl.properties?.className)
        ? codeEl.properties.className.map(String)
        : typeof codeEl.properties?.className === "string"
          ? [codeEl.properties.className]
          : [];
      const langClass = classList.find((cls) => cls.startsWith("language-"));
      const rawLang = langClass ? langClass.replace(/^language-/, "").toLowerCase() : "text";
      const code = extractText(codeEl).replace(/\n$/, "");

      if (rawLang === "mermaid") {
        parent.children[index] = {
          type: "element",
          tagName: "div",
          properties: {
            "data-os-mermaid": "true",
            "data-code": code,
          },
          children: [],
        };
        return;
      }

      const meta =
        typeof codeEl.data?.meta === "string"
          ? codeEl.data.meta
          : typeof codeEl.properties?.metastring === "string"
            ? codeEl.properties.metastring
            : "";
      const titleMatch = meta.match(/\[([^\]]+)\]/);
      codeBlocksToHighlight.push({
        parent: parent as Element | Root,
        index,
        lang: rawLang,
        code,
        title: titleMatch?.[1]?.trim(),
      });
    }
  });

  // Highlight code blocks with Shiki dual themes.
  for (const block of codeBlocksToHighlight) {
    const mapped = LANG_ALIASES[block.lang] || block.lang;
    let shikiLang: string = "text";

    if (loadedLangs.has(mapped)) {
      shikiLang = mapped;
    } else if (mapped in bundledLanguages) {
      try {
        await highlighter.loadLanguage(mapped as BundledLanguage);
        loadedLangs.add(mapped);
        shikiLang = mapped;
      } catch {
        shikiLang = "text";
      }
    }

    const highlightedRoot = highlighter.codeToHast(block.code, {
      lang: shikiLang,
      themes: {
        light: "github-light",
        dark: "github-dark-default",
      },
      defaultColor: false,
    });

    const preEl = highlightedRoot.children.find(
      (child): child is Element => child.type === "element" && child.tagName === "pre",
    );
    if (preEl) {
      preEl.properties = {
        ...preEl.properties,
        "data-os-codeblock": "true",
        "data-lang": block.lang !== "text" ? block.lang : undefined,
        "data-title": block.title,
      };
      block.parent.children[block.index] = preEl;
    }
  }

  const content = toJsxRuntime(hast, {
    Fragment,
    jsx,
    jsxs,
    components: {
      div(props: Record<string, unknown>) {
        const calloutKind = props["data-os-callout"] as string | undefined;
        if (calloutKind) {
          const title = props["data-title"] as string | undefined;
          const mappedType: CalloutType =
            calloutKind === "warning"
              ? "warn"
              : calloutKind === "danger"
                ? "error"
                : calloutKind === "tip"
                  ? "idea"
                  : "info";
          return (
            <Callout type={mappedType} title={title || undefined}>
              {props.children as ReactNode}
            </Callout>
          );
        }

        if (props["data-os-mermaid"]) {
          return <MermaidDiagram code={String(props["data-code"] || "")} />;
        }

        if (props["data-os-code-group"]) {
          const items: CodeGroupItem[] = [];
          Children.forEach(props.children as ReactNode, (child) => {
            if (!isValidElement(child)) return;
            const childProps = child.props as Record<string, unknown>;
            const label = childProps["data-os-code-tab"];
            if (typeof label === "string") {
              items.push({
                label,
                content: childProps.children as ReactNode,
              });
            }
          });
          if (items.length > 0) {
            return <DocsCodeGroup items={items} />;
          }
        }

        const { children, ...rest } = props;
        return <div {...rest}>{children as ReactNode}</div>;
      },

      pre(props: Record<string, unknown>) {
        const { children, className, style, ...rest } = props;
        const title = (props["data-title"] as string | undefined) || undefined;
        const lang = (props["data-lang"] as string | undefined) || undefined;
        const cleanRest = { ...rest };
        delete cleanRest["data-os-codeblock"];
        delete cleanRest["data-title"];
        delete cleanRest["data-lang"];

        return (
          <CodeBlock title={title || lang} allowCopy>
            <Pre className={className as string | undefined} style={style as React.CSSProperties | undefined} {...cleanRest}>
              {children as ReactNode}
            </Pre>
          </CodeBlock>
        );
      },

      a(props: Record<string, unknown>) {
        const href = typeof props.href === "string" ? props.href : "";
        const children = props.children as ReactNode;
        const isExternal = href.startsWith("http://") || href.startsWith("https://");
        const isStaticAsset = href.endsWith(".html");

        if (isExternal || isStaticAsset || href.startsWith("#") || href.startsWith("mailto:")) {
          return (
            <a
              href={href}
              target={isExternal || isStaticAsset ? "_blank" : undefined}
              rel={isExternal || isStaticAsset ? "noopener noreferrer" : undefined}
              className={props.className as string | undefined}
            >
              {children}
            </a>
          );
        }

        return (
          <Link href={href} className={props.className as string | undefined}>
            {children}
          </Link>
        );
      },

      img(props: Record<string, unknown>) {
        const src = typeof props.src === "string" ? props.src : "";
        const alt = typeof props.alt === "string" ? props.alt : "";
        const isSvg = src.toLowerCase().endsWith(".svg");
        return (
          // eslint-disable-next-line @next/next/no-img-element
          <img
            src={src}
            alt={alt}
            loading="lazy"
            className={`my-6 max-w-full border border-fd-border ${
              isSvg ? "bg-[#fafafa] p-3" : ""
            }`}
          />
        );
      },

      table(props: Record<string, unknown>) {
        const { children, ...rest } = props;
        return (
          <div className="os-table-wrap my-6 overflow-x-auto border border-fd-border">
            <table {...rest}>{children as ReactNode}</table>
          </div>
        );
      },
    },
  });

  return { content, toc, h1Title };
}
