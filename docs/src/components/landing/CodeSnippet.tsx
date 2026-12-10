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

interface CodeLinesProps {
  lines: string[];
  showLineNumbers?: boolean;
}

const TOKEN_RE =
  /(\#.*$|\/\/.*$|"[^"]*"|'[^']*'|\b(?:from|import|await|async|try|finally|const|let|val|var|using|if|return|true|false|uvx|helm|pip|npm|go|dotnet)\b)/gm;

function renderHighlightedLine(line: string) {
  if (!line) return " ";
  const parts: Array<{ text: string; cls: string }> = [];
  let lastIndex = 0;

  for (const match of line.matchAll(TOKEN_RE)) {
    const idx = match.index ?? 0;
    if (idx > lastIndex) {
      parts.push({ text: line.slice(lastIndex, idx), cls: "text-[#edf3fa]" });
    }
    const token = match[0];
    let cls = "text-[#edf3fa]";
    if (token.startsWith("#") || token.startsWith("//")) {
      cls = "text-[#8396b0]";
    } else if (token.startsWith('"') || token.startsWith("'")) {
      cls = "text-[#ffc45c]";
    } else {
      cls = "text-[#67cef7]";
    }
    parts.push({ text: token, cls });
    lastIndex = idx + token.length;
  }

  if (lastIndex < line.length) {
    parts.push({ text: line.slice(lastIndex), cls: "text-[#edf3fa]" });
  }

  return parts.map((part, i) => (
    <span key={i} className={part.cls}>
      {part.text}
    </span>
  ));
}

export function CodeLines({ lines, showLineNumbers = true }: CodeLinesProps) {
  return (
    <pre className="overflow-x-auto font-mono text-[12.5px] leading-6">
      <code>
        {lines.map((line, idx) => (
          <div key={idx} className="flex gap-4">
            {showLineNumbers ? (
              <span className="w-4 shrink-0 select-none text-right text-[#5f7491]">
                {idx + 1}
              </span>
            ) : null}
            <span className="whitespace-pre">{renderHighlightedLine(line)}</span>
          </div>
        ))}
      </code>
    </pre>
  );
}
