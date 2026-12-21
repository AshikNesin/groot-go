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

Its packages live in `groot/`, laid out like groot's npm workspace, so an
import names its groot counterpart:

```go
import (
	"github.com/you/app/groot/core/auth" // @groot/core/auth
	"github.com/you/app/groot/jobs"      // @groot/jobs
	"github.com/you/app/groot/ai"        // @groot/ai
)
```

| Feature | Go package | groot |
| ------- | ---------- | ----- |
| App composition: CORS, body limit, probes, JSON 404 | `groot/core/server` | `@groot/core/app` |
| Env and config | `groot/core/config` | `@groot/core/env`, `config` |
| Envelope, errors, router, client IP | `groot/core/api` | `@groot/core/utils`, `errors` |
| Users, JWT sessions, admin key | `groot/core/auth` | `@groot/core/auth`, `session` |
| Passkeys (WebAuthn) | `groot/core/passkey` | `@groot/core/passkey` |
| MCP server, OAuth 2.1, API keys | `groot/core/mcp` | `@groot/core/mcp` |
| File storage: local disk, memory, ZIP | `groot/core/storage` | `@groot/core/storage` |
| App settings | `groot/core/settings` | `@groot/core/settings` |
| Key-value store with TTLs | `groot/core/kv` | `@groot/core/kv` |
| Rate limits | `groot/core/ratelimit` | `@groot/core/rate-limit` |
| Logging, request logs, OTLP export | `groot/core/logger` | `@groot/core/logger` |
| Pushover notifications | `groot/core/notification` | `@groot/core/notification` |
| Tables and migrations | `groot/core/schema`, `groot/core/sqlitedb` | `@groot/core/database` |
| SPA serving | `groot/core/spa` | `apps/web` static assets |
| Job queue: retries, cron, dashboard API | `groot/jobs` | `@groot/jobs` |
| LLM client (Anthropic, OpenAI-compatible) | `groot/ai` | `@groot/ai` |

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

`groot/core/config` lists them all.

## Staying in sync

Projects pull groot/ and UI updates with `make groot-sync`, which does a
three-way merge. They send groot/ fixes back with `make groot-upstream`. See
[docs/groot/sync.md](docs/groot/sync.md).

The vendored groot UI is refreshed from a groot checkout with
`web/scripts/sync-groot.sh` (in groot-go only).
