---
title: Snapshot Store Migration
description: Migrate existing server snapshot catalog records from SQLite to PostgreSQL using opensandbox-server migrate-snapshots.
---

# Snapshot Store Migration

By default, `opensandbox-server` stores snapshot catalog records in local SQLite (`~/.opensandbox/opensandbox.db`). Switching `[store].type` to `"postgresql"` starts with a clean PostgreSQL catalog and does not automatically read your old SQLite file ([PR #1653](https://github.com/opensandbox-group/OpenSandbox/pull/1653)).

Use `opensandbox-server migrate-snapshots` to copy existing snapshot metadata from SQLite into PostgreSQL before switching `[store]`.

## 1. Stop Snapshot Writes & Run Dry-Run

Pause snapshot creation (or stop `opensandbox-server`) so the source SQLite database stays quiescent, then preview the migration with `--dry-run` (opens SQLite read-only and performs zero writes on PostgreSQL):

```bash
opensandbox-server migrate-snapshots \
  --from ~/.opensandbox/opensandbox.db \
  --to postgresql://user:password@localhost:5432/opensandbox \
  --dry-run
```

## 2. Copy Snapshot Records

Run without `--dry-run` to create the `snapshots` schema (if absent) and copy records idempotently:

```bash
opensandbox-server migrate-snapshots \
  --from ~/.opensandbox/opensandbox.db \
  --to postgresql://user:password@localhost:5432/opensandbox
# → Snapshots migrated: total=42, migrated=42, skipped=0
```

Existing snapshot IDs in PostgreSQL are skipped automatically, making re-runs safe (`migrated=0, skipped=42`), and naive UTC timestamps from SQLite are normalized to UTC `TIMESTAMPTZ`.

## 3. Switch Server Configuration & Verify

Update your server TOML (injecting `OPENSANDBOX_STORE_POSTGRESQL_DSN` via environment variable or Kubernetes Secret in production — see [Kubernetes Deployment](/deployment/#use-postgresql-for-server-persistence)) and restart `opensandbox-server`:

```toml
[store]
type = "postgresql"
```

Verify that migrated snapshots appear and restore cleanly:

```bash
osb snapshot list -o json
osb sandbox create --snapshot-id <migrated-snapshot-id> -o json
```
