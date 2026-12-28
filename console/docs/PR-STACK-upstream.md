# Upstream PR stack (extended console)

This document tracks how fork-only work on `custom-console-upstream` is split into reviewable pull requests against [opensandbox-group/OpenSandbox](https://github.com/opensandbox-group/OpenSandbox) `main`, with **English-first i18n** on the existing `console/web/src/i18n/` stack (`en.ts` is the typed key source; `zh-CN.ts` mirrors keys).

## Guardrails

- Each PR branches from **latest** `upstream/main`; never open one PR from `custom-1.2.0-fix` as a whole.
- Keep `custom-1.2.0-fix` as a read-only archive; use worktrees for parallel PR branches.
- Stage **named paths or hunks only** (no `git add -A`).
- **Do not** merge fork sync scripts (`scripts/sync-upstream-*.sh`, `docs/guides/fork-sync-workflow.md`) into feature PRs unless proposing them explicitly as tooling.
- Server lifecycle persistence on upstream is **`[store.lifecycle_history]`** (OSEP-0029); do not re-introduce `lifecycle_audit` naming.

## i18n acceptance (every feature PR)

1. No new user-visible literal strings in JSX/TS (use `useI18n()` + `t('…')`).
2. Add keys to `console/web/src/i18n/en.ts` and `console/web/src/i18n/zh-CN.ts` (same keys).
3. Ant Design `ConfigProvider` / Table `locale` / empty states use `t()`.
4. BFF: prefer stable error codes or English operator messages; translate in the SPA.
5. Run `cd console/web && npm run build` before push.

**PR0 (shell)** — restore `I18nProvider`, `LanguageSelect`, extended nav/breadcrumb keys, `RequireAdmin` on admin routes. Feature pages may still contain legacy Chinese until their PR migrates copy.

## PR sequence

| PR | Theme | Suggested branch name | Depends on |
|----|--------|----------------------|------------|
| **0** | i18n shell + `lifecycle_history` doc alignment | `feat/console-i18n-shell` | `upstream/main` |
| **1** | History, usage, label stats, resource recommendations | `feat/console-history-analytics` | PR0 (nav keys); server `lifecycle_history` on `main` |
| **2** | Platform settings + Grafana monitor embed | `feat/console-platform-grafana` | PR0 |
| **3** | Image catalog, node preheat, snapshot records, image stats | `feat/console-image-catalog` | PR0 |
| **4** | Remote sandbox image build (context storage + builder) | `feat/console-image-build` | PR0; optional after PR3 |
| **5** | Sandbox lifecycle UX (create, list, detail, admin list, overview) | `feat/console-lifecycle-ux` | PR0; soft dependency on PR3 for create-time catalog |

PR1–PR4 can be developed in parallel after PR0 lands on your fork; merge order above reduces product gaps (history before heavy create-flow references).

## Per-PR scope (primary paths)

### PR0 — shell

- `console/web/src/App.tsx` — `I18nProvider`, `antdLocales`, extended routes, `RequireAdmin`
- `console/web/src/layout/AppLayout.tsx` — `LanguageSelect`, `t('nav.*')`
- `console/web/src/layout/routeBreadcrumbs.tsx` — `t()` for crumbs
- `console/web/src/i18n/en.ts`, `zh-CN.ts` — `nav.*`, `breadcrumb.*` for extended menu
- `console/docs/07-sandbox-history.md`, `00-design-principles.md`, `bff/.env.example` — `lifecycle_history` naming

### PR1 — history & analytics

- BFF: `console/bff/app/history/**`, `routes/history.py`, `resource_recommendation.py`, `recommendation_*`, history-related tests
- BFF hooks: `routes/sandboxes.py` / `routes/admin.py` `history_tasks` (include only with this PR)
- Web: `SandboxHistoryPage`, `TenantUsagePage`, `LabelStatsPage`, `SandboxResourceRecommendationPage`, `MirrorAccelPage`, `SandboxLabelTags`, `08-label-stats.md`
- i18n prefixes: `history.*`, `usage.*`, `labelStats.*`, `recommendation.*`
- `main.py`: register `history.router`, lifespan `init_history_pool` / reconcile task

### PR2 — platform & Grafana

- BFF: `platform_settings.py`, `grafana_monitor.py`, `grafana_proxy.py`, `monitor_context.py`, `routes/platform.py` (settings + monitor proxy), tests
- Web: `platform/SystemSettingsPage.tsx`, sandbox detail monitor tab wiring
- i18n prefixes: `platform.settings.*`, `grafana.*`

### PR3 — images & preheat & snapshot records

- BFF: `image_catalog.py`, `image_preheat*.py`, `snapshot_records.py`, `routes/images.py`, snapshot route extensions, tests
- Web: `SandboxImageListPage`, `SandboxImageStatsPage`, `ImagePreheat*`, `SnapshotsPage` (console record columns)
- Design: `docs/superpowers/specs/2026-10-14-console-image-preheat-design.md`
- i18n prefixes: `images.*`, `preheat.*`, `snapshots.*`

### PR4 — image build

- BFF: `build_context/**`, `routes/build_contexts.py`, tests
- Web: `SandboxImageBuildPage`, `buildContext*`, `buildImageName`
- Design: `2026-10-13` / `2026-10-16` build specs under `docs/superpowers/specs/`
- i18n prefixes: `imageBuild.*`

### PR5 — lifecycle UX

- Web (main delta): `SandboxCreatePage`, `SandboxDetailPage`, `SandboxListPage`, `AdminSandboxesPage`, `OverviewPage`, `createdTrend`, `sandboxCreatePayload`
- i18n prefixes: `sandboxCreate.*` (extend existing), `sandboxDetail.*`, `sandboxList.*`, `overview.*` (extend)
- Cherry-pick only sandboxes/BFF changes tied to create/list/detail; do not duplicate PR1 history module

### Shared / last touch

- `console/docs/05-feature-matrix.md` — update rows **per PR** (avoid five-way conflict on one huge edit)
- `docs/guides/developer-console.md` — only when a merged capability needs user-facing site docs (repo `AGENTS.md` anti-bloat rule)

## Verification checklist (each PR)

- `cd console/bff` — targeted `pytest` for touched tests
- `cd console/web` — `npm run build` and `npm test` if web tests changed
- PR body: motivation, new env vars table, PostgreSQL tables, RBAC needs, Test plan, OSEP/reference links

## Fork workflow

1. `git fetch upstream main`
2. `git worktree add ../OpenSandbox-pr1 -b feat/console-history-analytics upstream/main`
3. Cherry-pick or copy paths from `custom-console-upstream` per table above; migrate i18n for that slice
4. Push to `comqx/OpenSandbox` and `gh pr create --base main --repo opensandbox-group/OpenSandbox`