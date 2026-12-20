# Changelog

`go run ./.groot sync` shows the sections between a project's version and the
one it syncs to. Each `## x.y.z` heading matches `.groot/VERSION`.

## 0.1.0

- First release: the groot feature set in Go.
  - **Kit:**
    - server, config, api, auth (users, JWT sessions, admin key)
    - passkey, mcp (Streamable HTTP, OAuth 2.1, API keys)
    - jobs (queue, retries, cron, dashboard API), storage, settings
    - kv, ratelimit, logger (OTLP export), notify (Pushover), ai, schema, sqlitedb, spa
  - **UI:** groot 3.6.0's shell, jobs dashboard and UI kit, vendored unchanged.
  - **Example app:** groot's todos (routes, jobs, MCP tools).
  - **Sync tool (`.groot`):** `check`, `sync`, `resolve`, `upstream`, `adopt`, `init`, `version`.
