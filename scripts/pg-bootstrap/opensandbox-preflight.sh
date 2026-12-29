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

# Read-only PostgreSQL preflight for the OpenSandbox snapshot store.
#
# Required:
#   OPENSANDBOX_DSN=postgres://user:password@host:5432/opensandbox?sslmode=require
# Optional:
#   REQUIRE_CREATE=true  -> fail when public-schema CREATE is missing
set -euo pipefail

: "${OPENSANDBOX_DSN:?OPENSANDBOX_DSN is required}"
REQUIRE_CREATE="${REQUIRE_CREATE:-false}"

command -v psql >/dev/null 2>&1 || {
  echo "psql is required (install postgresql-client)" >&2
  exit 1
}

query() {
  psql "$OPENSANDBOX_DSN" -v ON_ERROR_STOP=1 -tAc "$1"
}

echo "connection:"
query "SELECT current_database(), current_user, version()"
echo

connect=$(query "SELECT has_database_privilege(current_user, current_database(), 'CONNECT')")
usage=$(query "SELECT has_schema_privilege(current_user, 'public', 'USAGE')")
create=$(query "SELECT has_schema_privilege(current_user, 'public', 'CREATE')")
max_connections=$(query "SHOW max_connections")

echo "database CONNECT: $connect"
echo "public schema USAGE: $usage"
echo "public schema CREATE: $create"
echo "max_connections: $max_connections"

if [ "$connect" != "t" ]; then
  echo "FAIL: the application role cannot CONNECT to the database" >&2
  exit 1
fi
if [ "$usage" != "t" ]; then
  echo "FAIL: the application role has no USAGE on schema public" >&2
  exit 1
fi
if [ "$REQUIRE_CREATE" = "true" ] && [ "$create" != "t" ]; then
  echo "FAIL: REQUIRE_CREATE=true and the application role has no CREATE on schema public" >&2
  exit 1
fi
if [ "$create" != "t" ]; then
  echo "WARN: no CREATE on public; run DDL from the migration init container instead of the runtime account"
fi

echo "OpenSandbox PostgreSQL preflight OK"
