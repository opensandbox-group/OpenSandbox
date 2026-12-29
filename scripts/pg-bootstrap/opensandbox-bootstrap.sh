#!/usr/bin/env bash

# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Copyright (c) 2026 Huawei Technologies Co., Ltd.
# openFuyao is licensed under Mulan PSL v2.
# You can use this software according to the terms and conditions of the Mulan PSL v2.
# You may obtain a copy of Mulan PSL v2 at:
#          http://license.coscl.org.cn/MulanPSL2
# THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
# EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
# MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
# See the Mulan PSL v2 for more details.

# Idempotent PostgreSQL bootstrap for the OpenSandbox snapshot store.
#
# The application never creates databases: CREATE DATABASE cannot run inside a
# transaction and requires CREATEDB, which the runtime service account should
# not have. Run this once as a DBA, or apply the same statements from your
# provisioning system. It is safe to re-run.
#
# Required environment:
#   PGHOST, PGPORT (default 5432), PGADMIN (default postgres), PGPASSWORD
#   OPENSANDBOX_USER, OPENSANDBOX_PASSWORD
# Optional:
#   OPENSANDBOX_DB (default opensandbox)
set -euo pipefail

: "${PGHOST:?PGHOST is required}"
: "${PGADMIN:=postgres}"
: "${PGPASSWORD:?PGPASSWORD is required for the admin connection}"
: "${OPENSANDBOX_USER:?OPENSANDBOX_USER is required}"
: "${OPENSANDBOX_PASSWORD:?OPENSANDBOX_PASSWORD is required}"
PGPORT="${PGPORT:-5432}"
OPENSANDBOX_DB="${OPENSANDBOX_DB:-opensandbox}"

command -v psql >/dev/null 2>&1 || {
  echo "psql is required (install postgresql-client)" >&2
  exit 1
}

psql_admin() {
  PGPASSWORD="$PGPASSWORD" psql -v ON_ERROR_STOP=1 \
    -h "$PGHOST" -p "$PGPORT" -U "$PGADMIN" -d postgres "$@"
}

role_exists() {
  # psql does not expand :'var' variables in -c commands; feed the statement on
  # stdin so the variable is substituted.
  [ "$(psql_admin -v role="$1" -tA <<'SQL'
SELECT 1 FROM pg_roles WHERE rolname = :'role';
SQL
)" = "1" ]
}

database_exists() {
  [ "$(psql_admin -v db="$1" -tA <<'SQL'
SELECT 1 FROM pg_database WHERE datname = :'db';
SQL
)" = "1" ]
}

if role_exists "$OPENSANDBOX_USER"; then
  echo "role $OPENSANDBOX_USER already exists; refreshing password"
  psql_admin -v user="$OPENSANDBOX_USER" -v password="$OPENSANDBOX_PASSWORD" <<'SQL'
ALTER ROLE :"user" WITH LOGIN PASSWORD :'password';
SQL
else
  echo "creating role $OPENSANDBOX_USER"
  psql_admin -v user="$OPENSANDBOX_USER" -v password="$OPENSANDBOX_PASSWORD" <<'SQL'
CREATE ROLE :"user" WITH LOGIN PASSWORD :'password';
SQL
fi

if database_exists "$OPENSANDBOX_DB"; then
  echo "database $OPENSANDBOX_DB already exists"
else
  echo "creating database $OPENSANDBOX_DB"
  psql_admin -v db="$OPENSANDBOX_DB" -v user="$OPENSANDBOX_USER" <<'SQL'
CREATE DATABASE :"db" OWNER :"user";
SQL
fi

PGPASSWORD="$PGPASSWORD" psql -v ON_ERROR_STOP=1 \
  -h "$PGHOST" -p "$PGPORT" -U "$PGADMIN" -d "$OPENSANDBOX_DB" \
  -v db="$OPENSANDBOX_DB" -v user="$OPENSANDBOX_USER" <<'SQL'
GRANT CONNECT, CREATE ON DATABASE :"db" TO :"user";
GRANT USAGE, CREATE ON SCHEMA public TO :"user";
SQL

echo "OpenSandbox PostgreSQL bootstrap complete"
