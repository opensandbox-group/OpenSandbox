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

import { useEffect, useId, useState } from "react";

interface MermaidDiagramProps {
  code: string;
}

export function MermaidDiagram({ code }: MermaidDiagramProps) {
  const reactId = useId().replace(/:/g, "");
  const [isDark, setIsDark] = useState(true);
  const [svg, setSvg] = useState<string>("");
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const sync = () => {
      setIsDark(document.documentElement.classList.contains("dark"));
    };
    sync();
    const observer = new MutationObserver(sync);
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["class"],
    });
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    let cancelled = false;

    async function renderDiagram() {
      try {
        const mermaid = (await import("mermaid")).default;
        mermaid.initialize({
          startOnLoad: false,
          securityLevel: "loose",
          theme: isDark ? "dark" : "default",
          themeVariables: isDark
            ? {
                primaryColor: "#0e1522",
                primaryTextColor: "#ffffff",
                primaryBorderColor: "#67cef7",
                lineColor: "#93a5be",
                secondaryColor: "#141f30",
                tertiaryColor: "#0a0f18",
                background: "#05070b",
                mainBkg: "#0e1522",
                nodeBorder: "#67cef7",
                clusterBkg: "#0a0f18",
                clusterBorder: "#3c5273",
                actorBorder: "#67cef7",
                actorBkg: "#0e1522",
                actorTextColor: "#ffffff",
                signalColor: "#c4d0e0",
                signalTextColor: "#ffffff",
                noteBkgColor: "#141f30",
                noteBorderColor: "#ffad2e",
                noteTextColor: "#ffffff",
                fontFamily: "JetBrains Mono, ui-monospace, monospace",
              }
            : {
                primaryColor: "#eff6ff",
                primaryTextColor: "#0f172a",
                primaryBorderColor: "#0c53a3",
                lineColor: "#475569",
              },
        });
        const { svg: rendered } = await mermaid.render(
          `os-mermaid-${reactId}-${isDark ? "dark" : "light"}`,
          code,
        );
        if (!cancelled) {
          setSvg(rendered);
          setError(null);
        }
      } catch (err) {
        if (!cancelled) {
          setError(err instanceof Error ? err.message : "Failed to render diagram");
        }
      }
    }

    renderDiagram();
    return () => {
      cancelled = true;
    };
  }, [code, reactId, isDark]);

  if (error) {
    return (
      <div className="my-6 rounded-xl border border-rose-500/40 bg-rose-950/20 p-4 font-mono text-xs text-rose-300">
        <div className="mb-2 font-semibold">Mermaid render fallback</div>
        <pre className="overflow-x-auto whitespace-pre-wrap text-fd-muted-foreground">{code}</pre>
      </div>
    );
  }

  return (
    <div className="my-6 overflow-x-auto border border-fd-border bg-fd-card os-subtle-dots p-5">
      {svg ? (
        <div
          className="flex justify-center [&_svg]:max-w-full [&_svg]:h-auto"
          dangerouslySetInnerHTML={{ __html: svg }}
        />
      ) : (
        <div className="flex h-36 items-center justify-center font-mono text-xs text-fd-muted-foreground">
          Rendering diagram...
        </div>
      )}
    </div>
  );
}
