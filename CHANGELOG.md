# Changelog

`go run ./.groot sync` shows the sections between a project's version and the
one it syncs to. Each `## x.y.z` heading matches `.groot/VERSION`.

## 0.3.2

- The UI is stored compressed. `precompress()` (`web/vite.groot.ts`) writes each text file under `assets/` as `.gz` and `.br` in place of the file, and `spa.Handler` sends the stored bytes to a browser that accepts them (a client that accepts neither gets the `.gz` unpacked). Add `precompress()` to the plugins in your `web/vite.config.ts`; without it nothing changes. `vite preview` cannot serve such a build: run the binary.
- The template loads each page when its route is first opened (`web/src/App.tsx`). With both, a first visit downloads 335 kB, down from 1,362 kB.
- `sqlitedb.Stmts` keeps a query prepared. The session lookup, which runs on every signed-in request, uses it.
- `api.OK`, `api.Fail` and `api.WriteError` encode a struct, not a map, and `api.Time` allocates once. The JSON is the same, byte for byte.

## 0.3.1

- `sqlitedb.Open` keeps a pool of 8 connections. It kept two and reopened the rest under load. With 256 clients, reads are about 4 times faster; with 64, writes are about twice as fast.
- A query now waits when all 8 are busy. Code that queries the `*sql.DB` while it still holds rows or a transaction can hang under load: finish with one first.
- `groot.mk` works with pnpm 12, which refused `--frozen-lockfile` because the lockfile doesn't list pnpm itself.

## 0.3.0

`kit/` is now `groot/`, laid out like groot's npm workspace so each import names its groot package:

- `kit/<pkg>` moved to `groot/core/<pkg>` (`@groot/core`): api, auth, config, kv, logger, mcp, passkey, ratelimit, schema, server, settings, spa, sqlitedb and storage.
- `kit/jobs` moved to `groot/jobs` (`@groot/jobs`) and `kit/ai` to `groot/ai` (`@groot/ai`).
- `kit/notify` is now `groot/core/notification`, package `notification`, groot's name for it.

Breaking for project code that imports these packages. After `make groot-sync`, which removes `kit/` and adds `groot/`, update your imports. In a module `M`:

```sh
grep -rl --include='*.go' 'M/kit/' . | xargs sed -i -E \
  -e 's#M/kit/notify#M/groot/core/notification#' \
  -e 's#M/kit/(jobs|ai)#M/groot/\1#' \
  -e 's#M/kit/#M/groot/core/#'
```

Then rename `notify.` to `notification.` where you use it, and run `gofmt -w`.

**From 0.2.x, sync twice.** The 0.2 sync tool that runs the first sync doesn't list `groot/**`: it deletes `kit/` and updates `.groot/` but adds no `groot/`. Restore the sync state and run the new tool:

```sh
make groot-sync
git checkout HEAD -- .groot/boilerplate-sync.json
make groot-sync
```

- **Sync tool:** sync now classifies with the `syncedPatterns` of both groot-go commits it syncs between, not just its own copy's. A later release that moves boilerplate syncs in one run.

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
