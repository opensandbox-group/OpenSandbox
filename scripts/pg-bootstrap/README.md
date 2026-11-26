# OpenSandbox PostgreSQL bootstrap and preflight

The OpenSandbox snapshot store uses PostgreSQL for Flux multi-instance
deployments. The server creates the `snapshots` table and its migration ledger,
but it never creates the database: `CREATE DATABASE` cannot run inside a
transaction and requires `CREATEDB`, which the runtime account should not have.

## Bootstrap

Run once as a DBA. It is idempotent and safe to re-run.

```bash
export PGHOST=pg.example.com
export PGPORT=5432
export PGADMIN=postgres
export PGPASSWORD='<admin-password>'
export OPENSANDBOX_USER=opensandbox
export OPENSANDBOX_PASSWORD='<app-password>'
export OPENSANDBOX_DB=opensandbox

./scripts/pg-bootstrap/opensandbox-bootstrap.sh
```

The script creates the role, the database and the `CONNECT/CREATE` grants.
PostgreSQL 15+ revokes `CREATE` on `public` by default, so the script grants it
explicitly.

## Preflight

Run against the application DSN before installing or upgrading:

```bash
export OPENSANDBOX_DSN='postgres://opensandbox:<password>@pg.example.com:5432/opensandbox?sslmode=require'
./scripts/pg-bootstrap/opensandbox-preflight.sh
```

It is read-only. It reports database `CONNECT`, `public` schema `USAGE/CREATE`,
server version and `max_connections`. Set `REQUIRE_CREATE=true` only when the
runtime account is expected to perform startup DDL.

## Production migration

Enable the chart migration init container and disable startup DDL:

```yaml
server:
  autoMigrate: false
  postgresDSNSecret:
    name: opensandbox-postgresql
    key: dsn
  migrate:
    enabled: true
    postgresDSNSecret:
      name: opensandbox-postgresql-migration
      key: dsn
```

The init container runs:

```text
opensandbox-server --config /etc/opensandbox/config.toml migrate-db
```

The migration records `opensandbox_schema_migrations` with a checksum. Repeated
runs are no-ops; an edited migration fails fast. The server container starts
with `autoMigrate=false` and only verifies the schema.
