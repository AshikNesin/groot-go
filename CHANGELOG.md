# Changelog

`go run ./.groot sync` shows the sections between a project's version and the
one it syncs to. Each `## x.y.z` heading matches `.groot/VERSION`.

## 0.2.0

Closer to groot, on the wire:

- **kit/mcp** answers `/mcp` like the official MCP SDK groot runs (2.4.0), checked against the SDK's own responses:
  - MCP 2026-07-28 requests, with SSE once a tool sends a notification, and `subscriptions/listen`.
  - 2025-era clients over stateless SSE, or refused when `RejectLegacyClients` is set.
  - The SDK's status codes, headers, JSON-RPC errors, zod-style messages and output-schema checks.
  - New: `Service.NotifyToolsChanged`, `Service.Close` (call it on shutdown) and `mcp.Notify` for progress notifications from a tool.
  - The default `ServerName` is groot's (`"groot"`).
- **kit/logger** exports OTLP logs as protobuf by default, like groot; `OTEL_EXPORTER_OTLP_(LOGS_)PROTOCOL=http/json` switches to JSON.
  - It also follows the OTel exporter's retry rules, `Retry-After`, gzip, TLS and `OTEL_RESOURCE_ATTRIBUTES` handling.
  - `ExportOptions.ResourceAttributes` is now the raw variable string.
- **Example app:** the todo tools' schemas are exactly what groot's zod schemas list as, and `/mcp` streams are closed on shutdown.

## 0.1.1

- groot.mk no longer becomes the default goal of the Makefile that includes it:
  a bare `make` runs the project's first target again. Projects that set
  `.DEFAULT_GOAL` to work around it can drop that line.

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
