---
title: Playwright
description: Scrape web pages and capture full-page screenshots with headless Playwright and Chromium inside OpenSandbox.
---

# Playwright Example

Run headless Playwright + Chromium inside an OpenSandbox container (running as a non-root `playwright` user) to inspect page content and capture full-page screenshots.

## 1. Pull or Build the Playwright Image

```shell
docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/playwright:latest
# Or build locally: cd examples/playwright && docker build -t opensandbox/playwright:latest .
```

## 2. Start the Local Server & Run

```shell
uv pip install opensandbox-server opensandbox
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

In another terminal:

```shell
uv run python examples/playwright/main.py
```

The script navigates to the target page inside the sandbox, prints the title and body snippet, saves `/home/playwright/screenshot.png`, downloads it locally as `./screenshot.png`, and destroys the sandbox.

![Playwright screenshot](../public/images/playwright-screenshot.png)

## References

- [Playwright Documentation](https://playwright.dev/)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/playwright)
