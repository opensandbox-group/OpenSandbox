# OpenSandbox agent plugin

Skills shared by the agents marketplace (and optionally Claude Code / Codex) for working with OpenSandbox: local install, CLI and SDK workflows, MCP tools, troubleshooting, benchmarks, PR review, and release notes.

Primary install path is the agents marketplace at [`.agents/plugins/marketplace.json`](../../.agents/plugins/marketplace.json). See the root [README](../../README.md#agent-skills) for install commands.

This plugin packages existing repo skills under `.agents/skills/` and `skills/`, plus the CLI skill sources under `cli/src/opensandbox_cli/skills/`, and adds install / SDK / MCP skills. The bundled MCP server config is [`.mcp.json`](.mcp.json) (`opensandbox-mcp` with `OPEN_SANDBOX_API_KEY` and `OPEN_SANDBOX_DOMAIN`).
