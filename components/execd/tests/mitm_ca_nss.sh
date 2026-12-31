#!/bin/bash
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

# Regression tests for missing NSS tools and database selection.

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
BOOTSTRAP="$ROOT_DIR/bootstrap.sh"
TESTDIR="$(mktemp -d)"
trap 'rm -rf "$TESTDIR"' EXIT

mkdir -p "$TESTDIR/home" "$TESTDIR/empty-bin"
printf '%s\n' 'test certificate' > "$TESTDIR/mitm-ca.pem"

# Load the production helpers without executing the rest of bootstrap.sh.
awk '
  /^(_mitm_ca_nss_directory|trust_mitm_ca_nss|_mitm_ca_nss_state)\(\) \{/ { capture = 1 }
  capture { print }
  /^}/ { capture = 0 }
' "$BOOTSTRAP" > "$TESTDIR/trust_mitm_ca_nss.sh"
# shellcheck source=/dev/null
. "$TESTDIR/trust_mitm_ca_nss.sh"

assert_missing_certutil_warns() {
  label="$1"
  home_mode="$2"
  stderr="$TESTDIR/stderr-$label"

  set +e
  case "$home_mode" in
    valid)
      HOME="$TESTDIR/home" PATH="$TESTDIR/empty-bin" \
        trust_mitm_ca_nss "$TESTDIR/mitm-ca.pem" 2> "$stderr"
      ;;
    unset)
      (unset HOME; PATH="$TESTDIR/empty-bin" \
        trust_mitm_ca_nss "$TESTDIR/mitm-ca.pem") 2> "$stderr"
      ;;
    nonexistent)
      HOME="$TESTDIR/missing-home" PATH="$TESTDIR/empty-bin" \
        trust_mitm_ca_nss "$TESTDIR/mitm-ca.pem" 2> "$stderr"
      ;;
    *)
      echo "FAIL: unknown HOME mode $home_mode" >&2
      exit 1
      ;;
  esac
  status=$?
  set -e

  if [ "$status" -ne 0 ]; then
    echo "FAIL: $label made NSS trust setup fail with status $status" >&2
    exit 1
  fi
  if ! grep -q 'certutil not found' "$stderr"; then
    echo "FAIL: $label did not emit an actionable warning" >&2
    exit 1
  fi
  if ! grep -q 'nss-tools' "$stderr"; then
    echo "FAIL: $label did not name the Alpine nss-tools package" >&2
    exit 1
  fi
  if ! grep -q 'libnss3-tools' "$stderr"; then
    echo "FAIL: $label did not name the Debian/Ubuntu libnss3-tools package" >&2
    exit 1
  fi
}

assert_missing_certutil_warns 'valid HOME' valid
assert_missing_certutil_warns 'unset HOME' unset
assert_missing_certutil_warns 'nonexistent HOME' nonexistent

echo "PASS: missing certutil warns with package guidance and remains best-effort"

# Simulate the SQL NSS database so these cases run without certutil.
mkdir -p "$TESTDIR/bin" "$TESTDIR/xdg/pki/nssdb"
cat > "$TESTDIR/bin/certutil" <<'STUB'
#!/bin/sh
set -eu
db="${3#sql:}"
case "$1" in
  -N) touch "$db/cert9.db" ;;
  -D) rm -f "$db/imported.pem" ;;
  -A) cp "$9" "$db/imported.pem" ;;
  -L) cat "$db/imported.pem" ;;
  *) exit 1 ;;
esac
STUB
chmod +x "$TESTDIR/bin/certutil"
export PATH="$TESTDIR/bin:$PATH"
export HOME="$TESTDIR/home"

# Use PEM boundaries so the production state check can compare the CA content.
CA="$TESTDIR/mitm-ca.pem"
printf '%s\n' '-----BEGIN CERTIFICATE-----' 'generation-one' '-----END CERTIFICATE-----' > "$CA"

# A non-default XDG path must be reused without creating a shadowing legacy DB.
export XDG_DATA_HOME="$TESTDIR/xdg"
xdg_db="$XDG_DATA_HOME/pki/nssdb"
trust_mitm_ca_nss "$CA"
cmp "$CA" "$xdg_db/imported.pem"
test ! -e "$HOME/.pki/nssdb"
test "$(_mitm_ca_nss_state "$CA")" = "ok:sql:$xdg_db"

# Without an override, Chromium's standard XDG path must also be reused.
unset XDG_DATA_HOME
xdg_db="$HOME/.local/share/pki/nssdb"
mkdir -p "$xdg_db"
trust_mitm_ca_nss "$CA"
test "$(_mitm_ca_nss_state "$CA")" = "ok:sql:$xdg_db"
test ! -e "$HOME/.pki/nssdb"

# Both install and state must still prefer an existing legacy directory.
legacy_db="$HOME/.pki/nssdb"
mkdir -p "$legacy_db"
trust_mitm_ca_nss "$CA"
cmp "$CA" "$legacy_db/imported.pem"
test "$(_mitm_ca_nss_state "$CA")" = "ok:sql:$legacy_db"

# Fresh homes keep the legacy default for older Chromium releases.
mkdir "$TESTDIR/fresh-home"
HOME="$TESTDIR/fresh-home" trust_mitm_ca_nss "$CA"
cmp "$CA" "$TESTDIR/fresh-home/.pki/nssdb/imported.pem"

echo "PASS: NSS path precedence"
