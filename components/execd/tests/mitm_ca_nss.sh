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

# Regression tests for missing NSS tools, database selection and user ownership.

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
BOOTSTRAP="$ROOT_DIR/bootstrap.sh"
TESTDIR="$(mktemp -d)"
trap 'rm -rf "$TESTDIR"' EXIT

mkdir -p "$TESTDIR/home" "$TESTDIR/empty-bin"
printf '%s\n' 'test certificate' > "$TESTDIR/mitm-ca.pem"

# Load the production helpers without executing the rest of bootstrap.sh.
awk '
  /^(_mitm_ca_nss_run|_mitm_ca_nss_directory|trust_mitm_ca_nss|_mitm_ca_nss_state)\(\) \{/ { capture = 1 }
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

# Record the effective HOME and simulate the SQL NSS database so these cases
# run without certutil or root privileges on the CI runner.
mkdir -p "$TESTDIR/bin" "$TESTDIR/browser-home" "$TESTDIR/xdg/pki/nssdb"
export NSS_TEST_BROWSER_HOME="$TESTDIR/browser-home"
export NSS_TEST_TRACE="$TESTDIR/trace"
cat > "$TESTDIR/bin/runuser" <<'STUB'
#!/bin/sh
[ "$1" = -u ] && [ "$2" = browser ] && [ "$3" = -- ] || exit 1
shift 3
HOME="$NSS_TEST_BROWSER_HOME" exec "$@"
STUB
cat > "$TESTDIR/bin/certutil" <<'STUB'
#!/bin/sh
set -eu
db="${3#sql:}"
printf '%s %s %s\n' "$1" "$HOME" "$db" >> "$NSS_TEST_TRACE"
case "$1" in
  -N) touch "$db/cert9.db" ;;
  -D) rm -f "$db/imported.pem" ;;
  -A) [ "$7" = C,, ] && cp "$9" "$db/imported.pem" ;;
  -L) cat "$db/imported.pem" ;;
  *) exit 1 ;;
esac
STUB
chmod +x "$TESTDIR/bin/runuser" "$TESTDIR/bin/certutil"
export PATH="$TESTDIR/bin:$PATH"
export HOME="$TESTDIR/home"
unset OPENSANDBOX_MITM_CA_NSS_USER XDG_DATA_HOME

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

# Both install and state must still prefer an existing legacy directory.
legacy_db="$HOME/.pki/nssdb"
mkdir -p "$legacy_db"
trust_mitm_ca_nss "$CA"
cmp "$CA" "$legacy_db/imported.pem"
test "$(_mitm_ca_nss_state "$CA")" = "ok:sql:$legacy_db"

# Fresh homes keep the legacy default for older Chromium releases.
unset XDG_DATA_HOME
mkdir "$TESTDIR/fresh-home"
HOME="$TESTDIR/fresh-home" trust_mitm_ca_nss "$CA"
cmp "$CA" "$TESTDIR/fresh-home/.pki/nssdb/imported.pem"

# A root-started image can target a separate user. Verify its default XDG
# directory is reused for both the first import and the rotated certificate.
export OPENSANDBOX_MITM_CA_NSS_USER=browser
: > "$NSS_TEST_TRACE"
browser_db="$NSS_TEST_BROWSER_HOME/.local/share/pki/nssdb"
mkdir -p "$browser_db"
trust_mitm_ca_nss "$CA"
test "$(_mitm_ca_nss_state "$CA")" = "ok:sql:$browser_db"
test ! -e "$NSS_TEST_BROWSER_HOME/.pki/nssdb"
printf '%s\n' '-----BEGIN CERTIFICATE-----' 'generation-two' '-----END CERTIFICATE-----' > "$CA"
test "$(_mitm_ca_nss_state "$CA")" = "missing:sql:$browser_db"
trust_mitm_ca_nss "$CA"
test "$(_mitm_ca_nss_state "$CA")" = "ok:sql:$browser_db"
test "$(grep -Fc -- "-A $NSS_TEST_BROWSER_HOME $browser_db" "$NSS_TEST_TRACE")" -eq 2
test "$(grep -Fc -- "-L $NSS_TEST_BROWSER_HOME $browser_db" "$NSS_TEST_TRACE")" -eq 3
test ! "$(grep -F -- " $HOME " "$NSS_TEST_TRACE" || true)"

# When the selected user is unavailable, the caller must retry and avoid a
# successful trust marker. Falling back to the bootstrap user's store is wrong.
export OPENSANDBOX_MITM_CA_NSS_USER=missing-user
trust_mitm_ca_nss "$CA" 2> "$TESTDIR/stderr-missing-user"
test "$_MITM_CA_NSS_FAILED" -eq 1
test "$(_mitm_ca_nss_state "$CA")" = 'missing:home'
grep -q 'OPENSANDBOX_MITM_CA_NSS_USER' "$TESTDIR/stderr-missing-user"

echo "PASS: NSS path precedence, configured user, and CA replacement"
