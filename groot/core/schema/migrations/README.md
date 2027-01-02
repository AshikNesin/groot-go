# Kit migrations

Applied by `schema.Migrate` in numeric order and recorded in
`groot_migrations`. Timestamps are integer Unix milliseconds, as in groot.

| Number | Owner |
| ------ | ----- |
| 001    | core: users, kv |
| 002    | groot/core/passkey |
| 003    | groot/core/mcp: api_keys, oauth_clients, oauth_grants |
| 004    | groot/jobs |
| 005    | groot/core/storage (reserved; storage keeps no rows) |
| 006    | groot/core/settings (reserved; settings live in kv) |
| 007    | groot/jobs: the index a claim reads waiting jobs through |
| 008    | groot/jobs: the claim index again, led by the job's name |
| 009+   | next free |
