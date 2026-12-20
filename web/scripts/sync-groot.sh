#!/usr/bin/env bash
# groot-go only (never synced to projects). Refresh the vendored groot UI
# (web/vendor/groot) from a groot checkout. Projects built on groot-go get
# it from groot-go with `go run ./.groot sync`, like the rest of the kit.
#
#   web/scripts/sync-groot.sh [path/to/groot]     (default: ../groot next to this repo)
#
# Copied whole, unchanged — groot-go's Go server speaks groot's /api/v1, so
# groot's pages run on it as they are:
#   @groot/ui           packages/ui/{src,vendor}
#   @groot/shell        packages/shell/src (auth, passkeys, settings, MCP,
#                       OAuth consent, storage, layout, ⌘K, API client)
#   @groot/jobs         packages/jobs/src/client, plus the type-only files it
#                       imports (lifecycle.ts, server/wire-types.ts, server/schema.ts)
#   @groot/core         the zod schemas the shell's forms import (*.schema.ts)
set -euo pipefail

here="$(cd "$(dirname "$0")/.." && pwd)"
groot="${1:-$here/../../groot}"
[ -d "$groot/packages/ui/src" ] || { echo "groot checkout not found at $groot" >&2; exit 1; }
dest="$here/vendor/groot"

CORE_FILES=(
  auth/auth.schema.ts mcp/mcp.schema.ts passkey/passkey.schema.ts
  settings/app-settings.schema.ts storage/storage.schema.ts
)
JOBS_FILES=(lifecycle.ts server/wire-types.ts server/schema.ts)

rm -rf "$dest/ui" "$dest/shell" "$dest/jobs" "$dest/core"
mkdir -p "$dest/ui" "$dest/shell" "$dest/jobs/src" "$dest/core/src"
cp -R "$groot/packages/ui/src" "$groot/packages/ui/vendor" "$dest/ui/"
cp -R "$groot/packages/shell/src" "$dest/shell/"
cp -R "$groot/packages/jobs/src/client" "$dest/jobs/src/"
for f in "${JOBS_FILES[@]}"; do
  mkdir -p "$dest/jobs/src/$(dirname "$f")"
  cp "$groot/packages/jobs/src/$f" "$dest/jobs/src/$f"
done
for f in "${CORE_FILES[@]}"; do
  mkdir -p "$dest/core/src/$(dirname "$f")"
  cp "$groot/packages/core/src/$f" "$dest/core/src/$f"
done
# Tests and per-package configs stay in groot.
find "$dest" \( -name '*.test.ts' -o -name '*.test.tsx' -o -name 'tsconfig.json' \) -delete

rev="$(git -C "$groot" rev-parse --short HEAD 2>/dev/null || echo unknown)"
ver="$(node -p "require('$groot/package.json').version" 2>/dev/null || echo unknown)"
printf '%s\n' "groot $ver ($rev)" > "$dest/VERSION"
echo "Copied groot $ver ($rev) into web/vendor/groot."
echo "Now: pnpm --dir web typecheck && pnpm --dir web build"
