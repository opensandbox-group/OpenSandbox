# OpenSandbox AGENTS

Use this file as the root router for the monorepo. Prefer the nearest `AGENTS.md` in the directory tree for task-specific instructions.

## Repository Map

- `server/`: FastAPI lifecycle control plane, Docker/Kubernetes runtime integration, snapshot metadata, and server tests
- `components/execd/`: in-sandbox execution daemon
- `components/egress/`: per-sandbox network egress policy sidecar
- `components/ingress/`: ingress gateway and endpoint routing
- `components/internal/`: shared Go helpers used by runtime components
- `sdks/`: sandbox, code-interpreter, and MCP SDKs plus generated clients
- `specs/`: public OpenAPI contracts and examples
- `kubernetes/`: Kubernetes operator, CRDs, task-executor, and Kind e2e tests
- `manifests/charts/`: Helm charts (base, controller, server, ingress-gateway, node-agent, fast-sandbox, opensandbox umbrella)
- `cli/`: `osb` command-line client and bundled CLI skills
- `console/`: developer console (React SPA + FastAPI BFF), optional K8s examples; no server/spec changes
- `tests/`: cross-language end-to-end SDK tests
- `benchmark/`: `opensandbox-bench` measurement harness, reference profiles, and archived baseline reports; verified by real-cluster runs, not unit tests
- `docs/`, `examples/`, `oseps/`: documentation, samples, and proposals

## Routing

- For `server/**`, or lifecycle server behavior, sandbox creation flow, or user-visible server config, read `server/AGENTS.md`.
- For `sdks/**`, or SDK generation, handwritten adapters, or cross-language SDK alignment, read `sdks/AGENTS.md`.
- For `specs/**`, or API contract, schema, or example changes, read `specs/AGENTS.md`.
- For `kubernetes/**`, or CRDs, controller behavior, task execution, Helm/Kustomize deployment, pool scheduling, pause/resume snapshots, or Kind e2e tests, read `kubernetes/AGENTS.md`.
- For cross-cutting changes spanning spec, server, and SDKs, start with `specs/AGENTS.md` and then read affected consumer guides.
- For runtime component changes under `components/**`, read the nearest `README.md` or `DEVELOPMENT.md`; keep component APIs aligned with `specs/` and SDK consumers.
- For CLI changes under `cli/**`, read `cli/README.md` and verify command help/output behavior alongside unit tests.
- For console changes under `console/**`, read `console/README.md` and `docs/guides/developer-console.md`; run `console/web` build and keep BFF env docs aligned with `console/k8s/*.example.yaml`.
- For cross-language e2e tests under `tests/**`, read the language-local README and keep test assumptions aligned with current server and SDK behavior.
- For `benchmark/**`, or the `opensandbox-bench` CLI, profiles, and archived reports, read `benchmark/AGENTS.md`; do not add unit tests or mocks there.
- For areas without a local `AGENTS.md`, use the nearest `README.md`, `DEVELOPMENT.md`, and CI workflow as the next source of truth.

## Working Principles

- Think before coding: state assumptions, surface ambiguity, and ask or push back when the request has conflicting interpretations.
- Simplicity first: implement the smallest solution that satisfies the request; avoid speculative features, one-off abstractions, and unnecessary configurability.
- Surgical changes: touch only files and lines needed for the task, match local style, and do not refactor or delete unrelated pre-existing code.
- Meaningful comments only: explain why, not what — add or keep comments only for non-obvious invariants, constraints, edge cases, workarounds, or required public API docs; omit comments that merely narrate self-explanatory code or change history, avoid boilerplate and commented-out code, and update or remove touched comments when behavior changes.
- Goal-driven execution: translate non-trivial work into verifiable success criteria, add or update focused tests when behavior changes, and loop until checks pass or blockers are clear. Under `benchmark/`, verify with real-cluster runs instead of tests (see `benchmark/AGENTS.md`).

## Guardrails

Always:

- Treat `specs/*` as public contract sources.
- Keep spec, implementation, SDKs, examples, config, and CLI behavior aligned when user-visible behavior changes; touch `docs/` only when existing docs become factually inaccurate or a genuinely new user-facing capability or config surface is added (see Documentation Rules).
- When changing `specs/*`, also update or verify affected server, SDK, and release outputs when practical (and `docs/` only when existing user-facing docs become inaccurate or incomplete).
- When changing CRDs or Kubernetes public behavior, update or verify generated manifests, Helm/Kustomize deployment output, and server Kubernetes integration when practical (and `docs/` only when existing user-facing docs become inaccurate or incomplete).
- Prefer additive, backward-compatible changes for public interfaces.
- Regenerate derived outputs when the source-of-truth file changes.
- Mention unrun or blocked verification in the final handoff.
- Prefer file-scoped or package-scoped checks before full-suite validation.

Ask first:

- Breaking public API, SDK, config, protocol, or CLI changes
- Breaking CRD, annotation, label, Helm values, or Kubernetes deployment changes
- Intentional drift between a public contract and its implementation
- User-visible config or behavior changes without a clear migration story

Never:

- Edit generated output as the only fix.
- Mix unrelated component work into the same change.
- Modify or append to `docs/` alongside code PRs when existing documentation is already factually accurate.

## Documentation Rules

### When to touch `docs/` (anti-bloat rule)

- **Default: do not touch `docs/` on code PRs.** If existing documentation remains factually accurate, leave `docs/` untouched during bug fixes, refactors, performance optimizations, edge-case hardening, or internal behavior adjustments.
- **Edit `docs/` only when**: (1) a change makes existing user-facing text, API/SDK signatures, CLI flags, Helm values, config defaults, or compatibility statements factually wrong, (2) a PR introduces a genuinely new user-facing feature, CLI command, SDK capability, or operator configuration surface, or (3) the user explicitly requests documentation updates.
- **Never use `docs/` as a PR changelog**: do not append bugfix postmortems, edge-case caveats, internal retry/timeout/locking mechanics, source file trees, benchmark logs, or CI/acceptance verification notes to `docs/`.

### Authoring principles — user perspective, accuracy, and zero redundancy

- **User perspective first**: write for application developers (SDKs, CLI, MCP) and cluster administrators (Helm, `config.toml`), not codebase internals. Lead with what the feature solves, prerequisites, and runnable usage; omit internal module/class narration and change history.
- **Zero redundancy**: explain each concept once in its canonical page and link to it from elsewhere. Never duplicate multi-paragraph explanations, warnings, or configuration tables across guides, SDKs, architecture pages, and examples.
- **Verified accuracy**: verify every code snippet, import path, type/field name, CLI flag, Helm value path, default, and backend compatibility claim against the codebase (`specs/`, `sdks/`, `server/`, `cli/`, `manifests/charts/`). Show explicit remote sandbox cleanup (`destroy()` in Python; `kill()` + `close()` in TypeScript, Go, Kotlin/Java, and C#) rather than context managers that only close local HTTP clients, and never combine mutually exclusive backend options (such as Fast-Sandbox-only `idlePolicy` with container-only `renewalPolicy` or lifecycle hooks) in a single call.
- **Usage code groups**: include language SDK tabs and `CLI (osb)` tabs where supported; omit raw `curl` / bash HTTP request tabs in usage guides unless the page specifically documents wire protocols or operator health checks.

### Content ownership and section boundaries

| Content type | Source of truth | Rule |
|---|---|---|
| Root README | repo root `README.md` | GitHub homepage |
| SDK, CLI, Helm, and other publishable package READMEs | package directory | Keep install, quick start, and package entry points; no long-form docs |
| Non-publishable component/module READMEs | component/module directory | Keep minimal pointers to `docs/` when a docs page exists |
| Examples | `docs/examples/` + runnable code under `examples/` | Concise runnable walkthroughs (`Overview → Prerequisites → Setup & Run`) in `docs/examples/`, free of internal proxy URLs or obsolete workarounds; keep example READMEs as thin pointers |
| OSEPs | `oseps/` | Proposals live only here; there is no docs-site page |
| CONTRIBUTING, CODE_OF_CONDUCT, DEVELOPMENT | repo root / component directory | `docs/community/` links to them, does not duplicate them |

- **`docs/architecture/` (high-level design only)**: cover system boundaries, component responsibilities, core control/data flows, and architectural trade-offs only. Never put CLI flag tables, environment-variable matrices, source file trees, low-level lock/state-machine mechanics, or operational runbooks in `docs/architecture/`.
- **`docs/guides/` (categorized user & operator guides)**: keep task-oriented guides organized under the five sidebar categories (*Lifecycle, Templates & Snapshots*, *Workload Isolation & Runtimes*, *Access Control & Outbound Credentials*, *Platform Administration & Cluster Security*, *Observability & Auditing*). Do not mix architecture internals, acceptance test reports, or benchmark write-ups into `docs/guides/`.
- **`docs/sdks/` (unified language reference)**: follow the shared per-language skeleton (*Installation → Quick Start → Core Operations → Advanced Workflows → Configuration & Retries*) and link to `/guides/` rather than duplicating feature guides.

**When handling localized READMEs**: do not add new localized copies for SDKs, examples, or non-special modules.

**When linking from README files to docs**: prefer repository-relative `docs/*.md` links (they match the checked-out branch/tag); use `https://open-sandbox.ai` only as a public site entry point, not as the only source link from versioned code directories.

### Docs site structure

```
docs/
  getting-started/     # Quick start, installation, configuration
  architecture/        # High-level architecture design and principles only (overview, control-plane/, data-plane/, network/, fast-sandbox/)
  deployment/          # Deployment and operations (Kubernetes install, ACK deployment)
  guides/              # Categorized user-facing usage and operator guides
  sdks/                # SDK reference (one page per language + MCP & observability)
  api/                 # OpenAPI spec reference and implementation compatibility
  cli/                 # CLI reference (osb)
  benchmarks/          # Performance baselines, benchmark suites, and opensandbox-bench overview
  examples/            # Concise runnable walkthroughs (one page per example)
  community/           # Contributing, code of conduct, versioning, release automation & verification
  reference/           # Migration guides
```

### Docs conventions

- Engine & language: VitePress (`docs/.vitepress/config.mts`, static config with no build-time code generation). All published `docs/` pages must be written in English.
- All images go in `docs/public/images/`. Reference them with a document-relative path to that directory (for example, `../public/images/filename` from `docs/guides/`) so they render in both repository previews and VitePress.
- Every page must have YAML frontmatter with `title` and `description`.
- Internal links use VitePress absolute paths (e.g., `/sdks/python`, `/guides/credential-vault`).
- Links to source code or specs use full GitHub URLs.
- Only use supported VitePress custom containers: `::: info`, `::: tip`, `::: warning`, `::: danger`, `::: details`, and `::: code-group` — never use unsupported GitHub-alert names (`::: note`, `::: important`, `::: caution`), which render as raw literal text.
- Wrap inline backtick code containing `{{ ... }}` (such as Go or Docker templates) in `<code v-pre>...</code>` or place it in fenced code blocks so Vue template compilation does not fail.
- Build and verify: `cd docs && pnpm docs:build` — must complete with zero errors, and all internal routes and `#anchor` targets must resolve cleanly whenever headings or pages change.
- The README.md in `docs/` is for docs-site contributors only (how to run dev server), and must stay excluded from the published site.
- Markdown prose style, for all `.md` files in the repo: do not hard-wrap prose — a sentence or paragraph is written on a single line and editors soft-wrap. One line per list item and per blockquote paragraph.
- Hard breaks (two trailing spaces or a trailing backslash) are only for intentional rendering, never for prose wrapping. Keep verbatim blocks untouched: code blocks, tables, YAML frontmatter, HTML blocks, ASCII diagrams. Never reflow generated markdown (e.g., helm-docs chart READMEs under `manifests/charts/*/README.md`) — change its source template and regenerate instead.
- Never insert a blank line inside a paragraph, and never reflow or re-structure unrelated markdown while editing a file. When generating markdown programmatically, join soft-wrapped lines with a single space (no space between adjacent CJK characters).

## Review Focus

- Prioritize breaking changes in specs, SDK interfaces, config, CLI behavior, and protocols; flag protocol changes that are unnecessary, inconsistent, or hard to implement.
- Flag changes that break source-of-truth boundaries or intended layering.
- Call out missing tests and compatibility risks explicitly (for `benchmark/`, call out missing real-cluster runs instead; see `benchmark/AGENTS.md`).
