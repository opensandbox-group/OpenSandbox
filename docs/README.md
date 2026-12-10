# OpenSandbox Docs Site

This directory hosts the Fumadocs (Next.js + React + Tailwind CSS) documentation and landing site for OpenSandbox, exported statically to `docs/out/` for GitHub Pages.

## Local development

```bash
nvm use 22
cd docs
pnpm install
pnpm docs:dev
```

## Build

```bash
nvm use 22
cd docs
pnpm install
pnpm docs:build
```

## Notes

- Site content is maintained directly under `docs/` (`getting-started/`, `architecture/`, `guides/`, `sdks/`, `api/`, `cli/`, `deployment/`, `examples/`, `community/`, `reference/`) — not auto-generated from monorepo READMEs.
- Existing Markdown container syntax (`::: tip`, `::: warning`, `::: info`, `::: code-group`) and Mermaid fenced blocks are supported automatically by the Markdown compiler in `docs/src/lib/markdown.tsx`.
- See `AGENTS.md` → "Documentation Rules" for content ownership and conventions.
