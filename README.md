# groot-go

groot-go is the Go twin of [groot](https://github.com/AshikNesin/groot), a
boilerplate for small self-hosted web apps. It is the same product on a
different stack:

- **Server:** Go's `net/http`, pure-Go SQLite (`modernc.org/sqlite`, no CGO)
  and numbered SQL migrations.
- **Delivery:** one static binary with the React UI embedded.
- **API:** groot's `/api/v1`, served by Go. groot's React shell and its jobs
  dashboard are vendored as they are (`web/vendor/groot`) and run on it
  unchanged.

| Feature | Go package | groot counterpart |
| ------- | ---------- | ----------------- |
| App composition: CORS, body limit, probes, JSON 404 | `kit/server` | `@groot/core/app` |
| Env and config | `kit/config` | `env.ts`, `config.ts` |
| Envelope, errors, router, client IP | `kit/api` | `utils/api-response`, `errors`, `client-address` |
| Users, JWT sessions, admin key | `kit/auth` | `auth`, `session` |
| Passkeys (WebAuthn) | `kit/passkey` | `passkey` |
| MCP server, OAuth 2.1, API keys | `kit/mcp` | `mcp` |
| Job queue: retries, cron, dashboard API | `kit/jobs` | `@groot/jobs` |
| File storage: local disk, memory, ZIP | `kit/storage` | `storage` |
| App settings | `kit/settings` | `settings` |
| Key-value store with TTLs | `kit/kv` | `kv` |
| Rate limits | `kit/ratelimit` | `rate-limit` |
| Logging, request logs, OTLP export | `kit/logger` | `logger` |
| Pushover notifications | `kit/notify` | `notification` |
| LLM client (Anthropic, OpenAI-compatible) | `kit/ai` | `@groot/ai` |
| Kit tables and migrations | `kit/schema`, `kit/sqlitedb` | `database` |
| SPA serving | `kit/spa` | `static-assets` |

The example app in `app/` is groot's todo feature: CRUD routes, two
background jobs and MCP tools.

## Quick start

```sh
git clone https://github.com/AshikNesin/groot-go myapp && cd myapp
go run ./.groot init -module github.com/you/myapp   # rename, fresh git history
make build && ./bin/myapp                            # http://localhost:3000
make dev                                             # Go + Vite with live reload on :5173
make test
```

Configuration uses groot's environment variables, read from the environment
or a `.env` file:

- `PORT`, `ORIGIN`, `DATABASE_URL`, `UPLOADS_DIR`
- `JWT_SECRET_KEY`, `ADMIN_AUTH_KEY`: both required in production
- `RP_ID`, `CORS_ALLOWED_ORIGINS`, `TRUSTED_PROXIES`
- `LOG_LEVEL`, `OTEL_*`, `PUSHOVER_*`, `DEFAULT_MODEL`

`kit/config` lists them all.

## Staying in sync

Projects pull kit and UI updates with `make groot-sync`, which does a
three-way merge. They send kit fixes back with `make groot-upstream`. See
[docs/groot/sync.md](docs/groot/sync.md).

The vendored groot UI is refreshed from a groot checkout with
`web/scripts/sync-groot.sh` (in groot-go only).
