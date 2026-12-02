# OpenSandbox agent plugin

Skills shared by the agents marketplace (and optionally Claude Code / Codex) for working with OpenSandbox: local install, CLI and SDK workflows, MCP tools, troubleshooting, benchmarks, PR review, and release notes.

Primary install path is the agents marketplace at [`.agents/plugins/marketplace.json`](../../.agents/plugins/marketplace.json). See the root [README](../../README.md#agent-skills) for install commands.

This plugin packages existing repo skills under `.agents/skills/` plus the CLI skill sources under `cli/src/opensandbox_cli/skills/`, and adds install / SDK / MCP skills (12 skills total; use `sandbox-troubleshooting` for diagnostics). The bundled MCP server config is [`.mcp.json`](.mcp.json), which runs `opensandbox-mcp` via `uvx --from opensandbox-mcp` (requires [uv](https://docs.astral.sh/uv/) on the host) and forwards `OPEN_SANDBOX_API_KEY` / `OPEN_SANDBOX_DOMAIN`.
