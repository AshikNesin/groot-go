# Changelog

`go run ./.groot sync` shows the sections between a project's version and the
one it syncs to. Each `## x.y.z` heading matches `.groot/VERSION`.

## 0.3.4

- A job claim reads only its own names' jobs. Migration 008 replaces `jobs_claim_idx` with one led by the name: a worker whose names were rare among 100,000 due jobs of other names read all of them (14 ms a claim, now 1.4 ms for 10 jobs over 10 priorities, 0.14 ms over one). A worker with more than 100 handlers claims the old way.
- Migrations: when several processes start at once, a file that can run twice (008 drops an index and creates it) is applied by one of them only. The file's record is written first, in its own transaction.
- `/mcp` client registration refuses a redirect URI that ends in a bare `#`, as it refuses one with a fragment.

## 0.3.3

Faster where the cost grew with the data, and the bugs that a search for unstated rules turned up.

**Faster**

- A job claim no longer reads every waiting job. Migration 007 adds `jobs_claim_idx`, and the claim walks the priorities through it. With 100,000 jobs waiting, a claim of 10 takes 0.23 ms, down from 43 ms. Past 32 distinct priorities waiting, it takes the rest the old way.
- `kv.List` and `kv.Clear` find a prefix's keys through the primary key, not by reading the table. With 100,000 keys, listing a namespace of 3 takes 0.02 ms, down from 13 ms.
- `/mcp` reads a JSON object in time proportional to its size. It was quadratic in the number of keys: a 1.8 MB body held a core for 34 s.
- `api.Time` encodes without parsing its layout.

**Changed: check your code**

- Logs mask a secret-named field (`password`, `otp`, `authorization`, ...) whatever its value. They masked strings only, as groot does, so `r.Header` logged its Authorization header (Go holds headers as lists) and a numeric one-time code logged in full.
- `storage.ValidKey` refuses a NUL byte and the names Local gives an upload in progress (`.<16 hex digits>.tmp`). `storage.Memory` refuses an invalid key in `Open`, `Head`, `Delete` and as `Copy`'s source, as `Local` always did.
- `storage.ErrInvalidKey` is a 400 and the new `storage.ErrNameTaken` a 409: on `Local`, a file and a folder cannot share a name, and that was a 500.
- `auth.HashPassword` refuses fewer than 1 iteration; `auth.VerifyPassword` refuses a stored hash that is not 32 bytes (a truncated one verified).
- `api.Decode` refuses a body with anything after its one JSON value.
- `ai.SchemaOf`: a `[]byte` is a base64 string, a `json.Number` a number and a `json:",string"` field a string, as encoding/json writes them. `GenerateObject` takes null for an optional field as absent. `Embed` returns an error when the reply lacks a vector.
- `sqlitedb.Collect` reads a query's rows into a slice; the kit's own list queries use it.

**Fixed**

- Jobs:
  - A cron schedule fires in both passes of the hour that repeats when clocks go back, unless it names one time of day, as croner does. An hourly schedule skipped an hour.
  - A cron step too large to add (`1/9223372036854775807`) made `ParseCron` panic.
  - Retrying or resuming a job whose singleton key another job has taken is a 409, not SQLite's error.
  - The example's todo-cleanup deleted every completed todo for a `daysToKeep` over 106,751.
- `/mcp`, against zod 4.6.7 and the SDK:
  - `1e999` is refused as zod refuses Infinity; it reached the tool as null.
  - `multipleOf` is zod's rule (0.3 is a multiple of 0.1).
  - An array over `maxItems` reports that alone.
  - Numbers from 1e-7 to 1e-6 print as JavaScript prints them.
  - An object's integer keys come first.
  - A loopback redirect may differ from the registered one in its port only, not by a fragment or credentials.
  - A tool that returns a nil `*ToolResult` no longer panics the request.
- `/mcp` refuses a body nested deeper than 10,000 on Go 1.26 too, where 4 MiB of `[` ran the stack out and ended the process.
- First-run setup: of several requests racing, the losers get the 403, never a 500.
- Storage (`Local`): a file name of 235 to 255 bytes can be stored, and a listing no longer shows an upload in progress.
- The request log records the response's status, not a 103 sent before it.
- OTLP protobuf strings are always UTF-8: one log line with a stray byte could make a collector refuse its whole batch.
- The UI is not sent in a coding the browser refused as `gzip;Q=0` or `gzip;q=0;x=1`.
- `api.Time` writes a year outside 0 to 9999 as JavaScript does (`+010000-...`).
- `api.Parse` names a received boolean `boolean`, and a body over the server's limit has one message however it was sent.
- The Dockerfile's frozen install works with pnpm 12: the fix of 0.3.1 never reached `make docker`. It is app-owned: add `ENV pnpm_config_pm_on_fail=ignore` to yours.

**Tests**

- Each package has an `invariants_test.go`: the rules the code relies on, each checked over its whole domain where that is finite, and by generated inputs or fuzzing where it is not. A `TestFixed_` test is a rule that did not hold.
- Each bug fixed in earlier releases has a property test (`.groot/regressions_test.go`, `groot/core/sqlitedb/regressions_test.go`).

**Known differences, kept** (the first three have a `TestKnownDifference_` test)

- `/mcp` echoes a lone surrogate escape (`"\ud800"`) as U+FFFD.
- `Local` cannot hold a file and a folder of one name; `Memory` can.
- `ai.SchemaOf` says array for a slice, so a nil slice, which marshals as null, is refused.
- A cron time inside the hour that clocks skip is skipped that day; croner runs some of those at the next valid time.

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
