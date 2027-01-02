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

# verify/vault.sh — credential-vault lifecycle + MITM CA chain (OSEP-0022)
#
# Stage 1: vault lifecycle over the server relay. Coverage (all assertions
# on the live egress sidecar via the fastlet Actions channel; log markers
# are read from the pool's egress containers):
#
#   1. Subject registration: the sandbox is created with a create-carried
#      default-deny egress policy (allow ext.test) — a policy-less create
#      produces no egress binding at all, so the subject would never
#      register. The verify waits for the egress log marker
#      "subject s-<uid>: data-plane-ready, policy active".
#   2. Vault create over the server relay: POST
#      /sandboxes/{id}/credential-vault (inline credential `tok` + an
#      apiKey binding for host ext.test) must ack with a numeric revision.
#   3. Create-only invariant: a duplicate POST must be rejected with 409.
#   4. Pause/resume vault transfer: pause exports the vault into the
#      checkpoint bundle ("vault exported to snapshot bundle" marker);
#      the pause's REMOVE_BINDING purges the subject, so on resume the
#      import lands through the unregistered branch and the file reloads
#      at the SET_BINDING replay ("vault reloaded from file" marker). The
#      relay GET must report the SAME revision across the round trip.
#   5. Egress crash recovery: the egress process is pkilled in every pool
#      pod; when the containers come back (fresh instanceId -> SET_BINDING
#      replay -> vault file reload by incarnation) the relay must still
#      report the original revision. Skipped on pods without pkill.
#   6. Delete/re-create: DELETE -> GET 404; a fresh POST starts again at
#      revision 1.
#   7. Cleanup: kill the sandbox and wait until GET 404s.
#
# Stage 2: MITM CA chain verify (OSEP-0022 trust anchor) — proves the chain
# `up` provisions: pinned CA Secret -> template bake -> egress mitmdump:
#
#   1. Three-way fingerprint pinning on the S3 publication path: the
#      published artifact manifest's platform.egressMitmCA.certSha256 ==
#      the egress /healthz mitmCaFingerprint == the pinned Secret
#      fingerprint (content, not name). An oci:// manifestRef lives in the
#      in-cluster registry, out of rc's reach — there the assertion is the
#      /healthz leg plus the behavioral chain below (a guest accepts the
#      MITM certificate only because it chains to the template-baked CA).
#   2. Negative control before the vault exists: a guest HTTPS request to
#      the CA-signed TLS echo endpoint passes through the shared mitmdump
#      opaquely, TLS verified against the template-baked CA (no -k), and
#      no X-Api-Key appears.
#   3. Positive: after binding a vault credential to the SNI, the same
#      guest-originated request reflects the injected X-Api-Key —
#      observed by the echo endpoint, outside the sandbox.
#   4. Pause/resume: the request keeps passing after checkpoint/restore —
#      trust (baked CA in the rootfs) and vault travel with the snapshot.
#
# Stage 3: exchange resolver verify (OSEP-0025) — the full chain no other
# fast-sandbox e2e carries end to end: server relay PUT (exchange credential
# + typeless binding) -> fastlet relay -> egress -> per-request _resolve ->
# the T6 stub resolver -> injected headers observed by the echo endpoint on
# a guest request. The stub runs over a UDS inside every pool egress
# container (guests have no filesystem path to it — R4 by construction).
# Asserts: subject == CR name (D11), destination-bound signature (path
# includes the query), fail-closed 407 with the static binding unaffected,
# fresh resolve after recovery and after pause/resume (R12: the vault
# travels as config, never material).
#
# The CA/echo material is provisioned by `up` (mitm_ca_up / mitm_echo_up):
# this file reads the pinned fingerprint from $WORK/mitm-ca/fingerprint and
# re-derives the echo endpoint's kind-network IP from the live container, so
# both stages run against a live stack from a prior `up`.
#
# NOTE: integration-env.sh (the monolith CI drives) carries working copies
# of these stages; keep the two in sync until the split layout becomes the
# single home.
#
# Housekeeping: the artifact store is pruned at entry — stale checkpoint /
# template sets are removed, the baseline golden template set and the
# indexes pointing into it are preserved.
#
# Standalone against a live stack from `integration-env.sh up`.

source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lib.sh"

# MITM chain material config (mirrors integration-env.sh; lib.sh does not
# carry env-side MITM state).
MITM_CA_DIR="$WORK/mitm-ca"
MITM_CA_FINGERPRINT_FILE="$MITM_CA_DIR/fingerprint"
MITM_CA_FINGERPRINT=""
MITM_ECHO_CONTAINER="${MITM_ECHO_CONTAINER:-fast-sandbox-env-mitm-echo}"
MITM_ECHO_DOMAIN="${MITM_ECHO_DOMAIN:-echo.test}"
MITM_ECHO_PORT=443
MITM_ECHO_IP=""
VAULT_KEYRING_SECRET="${VAULT_KEYRING_SECRET:-opensandbox-egress-vault-keyring-v1}"
VAULT_KEYRING_INITIAL_KID="${VAULT_KEYRING_INITIAL_KID:-pool-kek-v1}"
VAULT_KEYRING_DIR="$WORK/vault-keyring"

# --- stage: vault lifecycle (OSEP-0022: egress-held vault over the relay)

# Status-code-returning variant of server_api for negative-path assertions
# (curl -f hides the status).
# The vault stage's sandbox must ride the subject-scoped egress log markers
# (export/import/registration), so every log assertion goes through this.
vault_log_contains() { # <fixed-substring>
	kubectl -n "$RESOURCE_NS" logs -l app=sandbox-fastlet -c egress --tail=800 2>/dev/null \
		| grep -qF "$1"
}

vault_revision_is() { # <expected-revision>
	local out
	out="$(server_api GET "/sandboxes/$VERIFY_ID/credential-vault" 2>/dev/null)" || return 1
	[[ "$(printf '%s' "$out" | jq -r '.revision // empty')" == "$1" ]]
}

pool_pods() {
	kubectl -n "$RESOURCE_NS" get pods \
		-l "app=sandbox-fastlet,fast-sandbox.io/pool=$POOL_NAME" \
		-o jsonpath='{.items[*].metadata.name}' 2>/dev/null
}

egress_containers_ready() {
	local pods pod
	pods="$(pool_pods)"
	[[ -n "$pods" ]] || return 1
	for pod in $pods; do
		kubectl -n "$RESOURCE_NS" get pod "$pod" -o jsonpath='{range .status.containerStatuses[*]}{.name}{"="}{.ready}{" "}{end}' 2>/dev/null \
			| grep -q 'egress=true' || return 1
	done
}

egress_vault_keyring_matches() { # [expected-active-kid] [required-kid]
	local want_active="${1:-}" want_present="${2:-}"
	local pods pod out healthz
	pods="$(pool_pods)" || return 1
	[[ -n "$pods" ]] || return 1
	for pod in $pods; do
		out="$(kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- \
			curl -fsS -m 5 "http://127.0.0.1:18080/_fastlet/v1/actions/status" 2>/dev/null)" || return 1
		printf '%s' "$out" | jq -e \
			--arg active "$want_active" \
			--arg present "$want_present" '
			.vaultActiveKid as $cur |
			.ready == true and
			.vaultTransfer == true and
			.scopedStateTransfer == true and
			.vaultSealed == true and
			($cur | type == "string" and length > 0) and
			(.vaultKeyIds | type == "array" and index($cur) != null) and
			((.vaultKeyringReloadError // "") == "") and
			($active == "" or $cur == $active) and
			($present == "" or (.vaultKeyIds | index($present) != null))
		' >/dev/null 2>&1 || return 1
		healthz="$(kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- \
			curl -fsS -m 5 "http://127.0.0.1:18080/healthz" 2>/dev/null)" || return 1
		printf '%s' "$healthz" | jq -e '(.vaultKeyringReloadError // "") == ""' >/dev/null 2>&1 || return 1
	done
}

egress_vault_sealed_ready() {
	egress_vault_keyring_matches "" ""
}

vault_assert_sealed_envelope() { # <raw-bytes> <expected-scope> <expected-kid> <forbidden-secret>
	local raw="$1" scope="$2" kid="$3" secret="$4"
	[[ -n "$raw" ]] || return 1
	printf '%s' "$raw" | jq -e --arg scope "$scope" --arg kid "$kid" '
		.v == 2 and
		.format == "opensandbox.vault.sealed.v1" and
		.alg == "AES-256-GCM" and
		.scope == $scope and
		.kid == $kid and
		(.wrappedDek | type == "string" and length > 0) and
		(.dekNonce | type == "string" and length > 0) and
		(.nonce | type == "string" and length > 0) and
		(.ciphertext | type == "string" and length > 0)
	' >/dev/null 2>&1 || return 1
	if [[ -n "$secret" ]] && printf '%s' "$raw" | grep -qF "$secret"; then
		return 1
	fi
	if printf '%s' "$raw" | grep -qF '"credentials"'; then
		return 1
	fi
	if printf '%s' "$raw" | grep -qF 'X-Api-Key'; then
		return 1
	fi
	return 0
}

vault_local_file_is_sealed() { # <sandbox-uid> <expected-kid> <forbidden-secret>
	local uid="$1" kid="$2" secret="$3"
	local pods pod raw found=0
	pods="$(pool_pods)" || return 1
	[[ -n "$pods" ]] || return 1
	for pod in $pods; do
		raw="$(kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- \
			cat "/var/lib/opensandbox-egress/vault/$uid.json" 2>/dev/null)" || continue
		[[ -n "$raw" ]] || continue
		vault_assert_sealed_envelope "$raw" "local" "$kid" "$secret" || return 1
		found=$((found + 1))
	done
	[[ "$found" -ge 1 ]]
}

vault_checkpoint_bundle() { # <sandbox-id> -> vault.json bytes from S3 checkpoint
	local ref key
	ref="$(kubectl -n "$RESOURCE_NS" get sandbox "$1" -o jsonpath='{.status.runtime.checkpoint.manifestRef}' 2>/dev/null)" || return 1
	[[ "$ref" == "s3://$RUSTFS_BUCKET/"* ]] || return 1
	key="${ref#s3://$RUSTFS_BUCKET/}"
	key="${key%/*}/vault.json"
	rc cat "chain/$RUSTFS_BUCKET/$key" 2>/dev/null
}

vault_template_snapshot_bundle() { # <snapshot-id> -> vault.json bytes from S3 template snapshot
	local cr ref key
	cr="osb-snap-$(printf '%s' "$1" | tr -d '-')"
	ref="$(kubectl -n "$RESOURCE_NS" get sandboxsnapshot "$cr" -o jsonpath='{.status.manifestRef}' 2>/dev/null)" || return 1
	[[ "$ref" == "s3://$RUSTFS_BUCKET/"* ]] || return 1
	key="${ref#s3://$RUSTFS_BUCKET/}"
	key="${key%/*}/vault.json"
	rc cat "chain/$RUSTFS_BUCKET/$key" 2>/dev/null
}

vault_bundle_uploaded() { # <reader> <id> -> true once vault.json bytes are readable
	local bundle
	bundle="$("$1" "$2")" || return 1
	[[ -n "$bundle" ]]
}

vault_egress_restart_total() {
	local pods pod count total=0
	pods="$(pool_pods)" || return 1
	[[ -n "$pods" ]] || return 1
	for pod in $pods; do
		count="$(kubectl -n "$RESOURCE_NS" get pod "$pod" \
			-o jsonpath='{.status.containerStatuses[?(@.name=="egress")].restartCount}' 2>/dev/null)" || return 1
		[[ "$count" =~ ^[0-9]+$ ]] || return 1
		total=$((total + count))
	done
	printf '%s' "$total"
}

vault_keyring_prepare_rotation_step1() { # <keyring-json> <active-kid> <next-kid> <next-key>
	# Prune inactive verifier-generated rotation keys (pool-kek-rot-*) from
	# earlier runs against the same $WORK so repeated runs stay well below
	# credentialvault.MaxVaultKeyringKeys while preserving the active key and
	# all non-verifier keys.
	printf '%s' "$1" | jq -c \
		--arg active "$2" \
		--arg kid "$3" \
		--arg key "$4" \
		'.keys = ((.keys | with_entries(select(.key == $active or (.key | startswith("pool-kek-rot-") | not)))) + {($kid): $key})'
}

vault_keyring_apply_secret() { # <keyring-json>
	local json="$1" tmp
	mkdir -p "$GEN_DIR"
	tmp="$(mktemp "$GEN_DIR/vault-keyring.XXXXXX")"
	chmod 0600 "$tmp"
	printf '%s' "$json" > "$tmp"
	if ! kubectl -n "$RESOURCE_NS" create secret generic "$VAULT_KEYRING_SECRET" \
		--from-file=keyring.json="$tmp" \
		--dry-run=client -o yaml | kubectl apply -f - >/dev/null; then
		rm -f "$tmp"
		return 1
	fi
	if [[ -d "$VAULT_KEYRING_DIR" ]]; then
		cp "$tmp" "$VAULT_KEYRING_DIR/keyring.json"
		chmod 0600 "$VAULT_KEYRING_DIR/keyring.json"
	fi
	rm -f "$tmp"
}

vault_snapshot_ready() { # <snapshot-id>
	[[ "$(osb_api snapshot get "$1" -o json 2>/dev/null | jq -r '.status.state // empty')" == "Ready" ]]
}

vault_snapshot_published() { # <snapshot-id>
	local out state reason
	out="$(server_api GET "/snapshots/$1" 2>/dev/null)" || return 1
	state="$(printf '%s' "$out" | jq -r '.status.state // empty')"
	reason="$(printf '%s' "$out" | jq -r '.status.reason // empty')"
	[[ "$state" == "Failed" || ( "$state" == "Ready" && "$reason" != "snapshot_runtime_publishing" ) ]]
}

vault_lifecycle_verify() {
	local template_id="${1:-$TEMPLATE_ID}"
	local created vault_body ack rev sandbox_uid source_id
	local vault_secret="sekrit-vault-e2e"
	local keyring_json initial_kid next_kid next_key step1_json step2_json
	local checkpoint_ref checkpoint_bundle restarts_before restarts_after
	local snap_out vault_snap_id snap_state snap_cr snap_ref snap_bundle
	local clone_created clone_id clone_uid
	# The pause here publishes a checkpoint set (vault + policy bundles):
	# drop stale ones from earlier runs before this verify adds its own.
	prune_artifact_store

	# 0) OSEP-0040 pre-check: every pool egress container reports sealed vault
	#    storage + scoped state transfer + the Secret's activeKid.
	keyring_json="$(kubectl -n "$RESOURCE_NS" get secret "$VAULT_KEYRING_SECRET" \
		-o jsonpath='{.data.keyring\.json}' 2>/dev/null | base64 -d)" \
		|| fail "vault verify: Secret $VAULT_KEYRING_SECRET missing or unreadable (run up first)"
	initial_kid="$(printf '%s' "$keyring_json" | jq -r '.activeKid // empty')"
	[[ -n "$initial_kid" ]] || fail "vault verify: Secret $VAULT_KEYRING_SECRET has no activeKid"
	wait_for "pool egress containers sealed with activeKid=$initial_kid (OSEP-0040)" 60 \
		egress_vault_keyring_matches "$initial_kid" "$initial_kid"
	pass "egress vault encryption active across pool (activeKid=$initial_kid)"

	log "verify (vault): creating a sandbox via the opensandbox CLI (templateId=$template_id)"
	# The policy rides the create: a policy-less create produces no egress
	# binding at all, so the subject would never register.
	jq -n '{defaultAction: "deny", egress: [{action: "allow", target: "ext.test"}]}' \
		> "$GEN_DIR/vault-policy.json"
	created="$(osb_api sandbox create --template "$template_id" --timeout 1h \
		--metadata origin=fast-sandbox-env-vault \
		--network-policy-file "$GEN_DIR/vault-policy.json" \
		--skip-health-check -o json 2>/dev/null)" \
		|| fail "vault verify: sandbox create failed"
	source_id="$(printf '%s' "$created" | jq -r '.id')"
	VERIFY_ID="$source_id"
	wait_for "vault sandbox Running" 150 sandbox_running
	sandbox_uid="$(kubectl -n "$RESOURCE_NS" get sandbox "$VERIFY_ID" -o jsonpath='{.metadata.uid}' 2>/dev/null)"
	[[ -n "$sandbox_uid" ]] || fail "vault verify: sandbox CR carried no uid"
	# Registered and activated before the vault POST, else the relay 404s.
	# (The "(state=active)" re-delivery only follows a policy UPDATE; a
	# create-carried policy activates without it.)
	wait_for "vault subject registered on egress" 120 \
		vault_log_contains "subject s-$sandbox_uid: data-plane-ready, policy active"

	# 1) create-only: ack carries the revision; duplicate POST is 409;
	#    on-disk local vault file is AEAD-sealed with zero plaintext.
	vault_body="$(jq -n --arg v "$vault_secret" \
		'{credentials: [{name: "tok", source: {type: "inline", value: $v}}], bindings: [{name: "ext", match: {hosts: ["ext.test"]}, auth: {type: "apiKey", name: "X-Api-Key", credential: "tok"}}]}')"
	ack="$(server_api POST "/sandboxes/$VERIFY_ID/credential-vault" "$vault_body")" \
		|| fail "vault verify: POST credential-vault failed"
	rev="$(printf '%s' "$ack" | jq -r '.revision // empty')"
	[[ "$rev" =~ ^[0-9]+$ ]] || fail "vault verify: create ack carried no revision: $(printf '%s' "$ack" | head -c 200)"
	pass "vault created over the relay (ack revision $rev)"
	vault_local_file_is_sealed "$sandbox_uid" "$initial_kid" "$vault_secret" \
		|| fail "vault verify: local vault file for $sandbox_uid is not AEAD-sealed (scope=local, kid=$initial_kid, no plaintext)"
	pass "local vault file sealed at rest (scope=local, kid=$initial_kid, zero plaintext)"
	if server_api POST "/sandboxes/$VERIFY_ID/credential-vault" "$vault_body" >/dev/null 2>&1; then
		fail "vault verify: duplicate POST succeeded (create-only must 409)"
	fi
	[[ "$(server_api_status POST "/sandboxes/$VERIFY_ID/credential-vault" "$vault_body")" == "409" ]] \
		|| fail "vault verify: duplicate POST was not 409"
	pass "duplicate POST rejected (create-only 409)"

	# 2) pause/resume carries the sealed vault: export -> bundle -> import,
	#    with S3 checkpoint vault.json verified sealed (scope=checkpoint) on
	#    s3:// lanes and relay GET reporting the same revision after resume.
	osb_api sandbox pause "$VERIFY_ID" >/dev/null 2>&1 || fail "vault verify: pause failed"
	wait_for "vault sandbox Paused (checkpoint durable)" 240 sandbox_paused
	wait_for "vault exported into the checkpoint bundle" 120 \
		vault_log_contains "subject s-$sandbox_uid: vault exported to snapshot bundle"
	checkpoint_ref="$(kubectl -n "$RESOURCE_NS" get sandbox "$VERIFY_ID" -o jsonpath='{.status.runtime.checkpoint.manifestRef}' 2>/dev/null || true)"
	if [[ "$checkpoint_ref" == "s3://$RUSTFS_BUCKET/"* ]]; then
		# Paused means the checkpoint is resumable, not that its upload has
		# finished; wait for vault.json with a bound before reading it (#4351).
		wait_for "checkpoint vault.json uploaded to $checkpoint_ref" 120 \
			vault_bundle_uploaded vault_checkpoint_bundle "$VERIFY_ID"
		checkpoint_bundle="$(vault_checkpoint_bundle "$VERIFY_ID")" \
			|| fail "vault verify: failed to read checkpoint vault.json from $checkpoint_ref"
		vault_assert_sealed_envelope "$checkpoint_bundle" "checkpoint" "$initial_kid" "$vault_secret" \
			|| fail "vault verify: checkpoint vault.json is not AEAD-sealed (scope=checkpoint, kid=$initial_kid, no plaintext)"
		pass "checkpoint vault.json sealed at rest (scope=checkpoint, kid=$initial_kid, zero plaintext)"
	else
		log "verify (vault): checkpoint manifestRef is ${checkpoint_ref:-absent} (non-s3); verifying sealed import/reload on resume"
	fi
	pass "pause exported the vault bundle (subject sealed)"
	osb_api sandbox resume "$VERIFY_ID" --skip-health-check >/dev/null 2>&1 || fail "vault verify: resume failed"
	wait_for "vault sandbox Running (restored)" 240 sandbox_running
	# The pause's REMOVE_BINDING purges the subject, so the restore import
	# lands through the unregistered branch with explicit scope=checkpoint
	# and the file reloads at the SET_BINDING replay.
	wait_for "checkpoint sealed vault bundle imported with scope=checkpoint (kid=$initial_kid)" 120 \
		vault_log_contains "subject s-$sandbox_uid: sealed vault bundle landed for the next registration (kid=$initial_kid, scope=checkpoint,"
	wait_for "vault bundle reloaded from sealed file at re-registration (kid=$initial_kid)" 120 \
		vault_log_contains "subject s-$sandbox_uid: vault reloaded from file (sealed, kid=$initial_kid,"
	wait_for "vault revision preserved across pause/resume" 120 vault_revision_is "$rev"
	wait_for "restored local vault file sealed at rest (scope=local, kid=$initial_kid)" 30 \
		vault_local_file_is_sealed "$sandbox_uid" "$initial_kid" "$vault_secret"
	pass "vault survived pause/resume (sealed kid=$initial_kid, revision $rev preserved)"

	# 3) OSEP-0040 live zero-downtime key rotation (Step 1 pre-distribute ->
	#    Step 2 active cutover -> proactive live local file re-seal). Both
	#    keys stay in the Secret so subsequent stages remain race-free.
	next_kid="pool-kek-rot-$(openssl rand -hex 4)"
	next_key="$(openssl rand -base64 32 | tr -d '\n')"
	[[ -n "$next_key" ]] || fail "vault verify: failed to generate rotation key"
	restarts_before="$(vault_egress_restart_total)" \
		|| fail "vault verify: failed to read egress restart counts before rotation"
	step1_json="$(vault_keyring_prepare_rotation_step1 "$keyring_json" "$initial_kid" "$next_kid" "$next_key")"
	vault_keyring_apply_secret "$step1_json" \
		|| fail "vault verify: failed to apply keyring Step 1 pre-distribution Secret"
	wait_for "vault keyring Step 1 pre-distributed ($next_kid loaded, activeKid=$initial_kid)" 90 \
		egress_vault_keyring_matches "$initial_kid" "$next_kid"
	step2_json="$(printf '%s' "$step1_json" | jq -c --arg kid "$next_kid" '.activeKid = $kid')"
	vault_keyring_apply_secret "$step2_json" \
		|| fail "vault verify: failed to apply keyring Step 2 cutover Secret"
	wait_for "vault keyring Step 2 active cutover (activeKid=$next_kid, $initial_kid retained)" 90 \
		egress_vault_keyring_matches "$next_kid" "$initial_kid"
	restarts_after="$(vault_egress_restart_total)" \
		|| fail "vault verify: failed to read egress restart counts after rotation"
	[[ "$restarts_after" == "$restarts_before" ]] \
		|| fail "vault verify: egress restarted during live keyring rotation ($restarts_before -> $restarts_after)"
	wait_for "live local vault file proactively re-sealed under $next_kid" 30 \
		vault_local_file_is_sealed "$sandbox_uid" "$next_kid" "$vault_secret"
	wait_for "vault revision intact after live keyring rotation" 30 vault_revision_is "$rev"
	pass "live keyring rotation ($initial_kid -> $next_kid): zero restarts, live local vault file re-sealed"

	# 4) egress-restart recovery: crash the worker (fresh instanceId ->
	#    SET_BINDING replay -> sealed vault file reload under rotated kid).
	local pod restarted=0
	for pod in $(pool_pods); do
		if kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- sh -c 'command -v pkill >/dev/null' 2>/dev/null; then
			kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- pkill -f '/opt/opensandbox-egress/egress' >/dev/null 2>&1 || true
			restarted=1
		else
			log "verify (vault): egress restart skipped on ${pod##*/} (pkill unavailable)"
		fi
	done
	if [[ "$restarted" == 1 ]]; then
		wait_for "pool egress containers back up" 180 egress_containers_ready
		wait_for "restarted egress loaded rotated keyring ($next_kid)" 60 \
			egress_vault_keyring_matches "$next_kid" "$initial_kid"
		wait_for "vault reloaded from sealed file after egress restart (kid=$next_kid)" 120 \
			vault_log_contains "subject s-$sandbox_uid: vault reloaded from file (sealed, kid=$next_kid,"
		wait_for "vault revision preserved after egress restart" 240 vault_revision_is "$rev"
		# Killing egress transiently clears the Sandbox CR Ready condition until
		# the controller re-observes the replayed binding; wait for the server's
		# Running view before snapshot create (which returns 409 otherwise).
		wait_for "vault sandbox Running after egress restart" 120 sandbox_running
		pass "vault reloaded from sealed file after egress restart (kid=$next_kid, revision $rev preserved)"
	fi

	# 5) template snapshot carry (OSEP-0040 scope=template): seal-free export
	#    keeps source live, S3 vault.json is sealed with scope=template, and a
	#    clone sandbox with a distinct UID inherits the sealed vault.
	snap_out="$(osb_api snapshot create "$source_id" --name env-vault-seal -o json 2>"$LOGS_DIR/vault-snapshot-create.err")" \
		|| fail "vault verify: template snapshot create failed for $source_id: $(tr '\n' ' ' < "$LOGS_DIR/vault-snapshot-create.err" 2>/dev/null | head -c 300)"
	vault_snap_id="$(printf '%s' "$snap_out" | jq -r '.id // empty')"
	[[ -n "$vault_snap_id" && "$vault_snap_id" != "null" ]] \
		|| fail "vault verify: template snapshot create carried no id"
	snap_state="$(printf '%s' "$snap_out" | jq -r '.status // empty')"
	if [[ "$snap_state" != "Ready" ]]; then
		wait_for "vault template snapshot $vault_snap_id Ready" 300 vault_snapshot_ready "$vault_snap_id"
	fi
	wait_for "vault template snapshot $vault_snap_id published" 300 vault_snapshot_published "$vault_snap_id"
	wait_for "template snapshot exported vault seal-free" 120 \
		vault_log_contains "subject s-$sandbox_uid: vault exported to snapshot bundle, seal-free (template carry)"
	wait_for "source sandbox Running after template snapshot" 120 sandbox_running
	snap_cr="osb-snap-$(printf '%s' "$vault_snap_id" | tr -d '-')"
	snap_ref="$(kubectl -n "$RESOURCE_NS" get sandboxsnapshot "$snap_cr" -o jsonpath='{.status.manifestRef}' 2>/dev/null || true)"
	if [[ "$snap_ref" == "s3://$RUSTFS_BUCKET/"* ]]; then
		# Snapshot publication can be reported before every object has landed;
		# wait for vault.json with a bound before reading it (#4351).
		wait_for "template snapshot vault.json uploaded to $snap_ref" 120 \
			vault_bundle_uploaded vault_template_snapshot_bundle "$vault_snap_id"
		snap_bundle="$(vault_template_snapshot_bundle "$vault_snap_id")" \
			|| fail "vault verify: failed to read template snapshot vault.json from $snap_ref"
		vault_assert_sealed_envelope "$snap_bundle" "template" "$next_kid" "$vault_secret" \
			|| fail "vault verify: template snapshot vault.json is not AEAD-sealed (scope=template, kid=$next_kid, no plaintext)"
		pass "template snapshot vault.json sealed at rest (scope=template, kid=$next_kid, zero plaintext)"
	else
		log "verify (vault): template snapshot manifestRef is ${snap_ref:-absent} (non-s3); verifying cross-UID sealed import on clone"
	fi
	clone_created="$(osb_api sandbox create --snapshot-id "$vault_snap_id" --timeout 1h \
		--resource cpu=1 --resource memory=512Mi --resource pids=128 \
		--skip-health-check -o json 2>/dev/null)" \
		|| fail "vault verify: clone create from snapshot $vault_snap_id failed"
	clone_id="$(printf '%s' "$clone_created" | jq -r '.id // empty')"
	[[ -n "$clone_id" && "$clone_id" != "null" ]] \
		|| fail "vault verify: clone create carried no id"
	VERIFY_ID="$clone_id"
	wait_for "vault template clone Running" 300 sandbox_running
	clone_uid="$(kubectl -n "$RESOURCE_NS" get sandbox "$clone_id" -o jsonpath='{.metadata.uid}' 2>/dev/null)"
	[[ -n "$clone_uid" && "$clone_uid" != "$sandbox_uid" ]] \
		|| fail "vault verify: clone UID invalid or reused source UID ($clone_uid vs $sandbox_uid)"
	wait_for "clone imported sealed template bundle with scope=template (kid=$next_kid)" 120 \
		vault_log_contains "subject s-$clone_uid: sealed vault bundle landed for the next registration (kid=$next_kid, scope=template,"
	wait_for "clone loaded sealed vault from template bundle (kid=$next_kid)" 120 \
		vault_log_contains "subject s-$clone_uid: vault reloaded from file (sealed, kid=$next_kid,"
	wait_for "clone inherited vault revision $rev" 120 vault_revision_is "$rev"
	wait_for "clone local vault file sealed at rest (scope=local, kid=$next_kid)" 30 \
		vault_local_file_is_sealed "$clone_uid" "$next_kid" "$vault_secret"
	pass "template snapshot clone inherited sealed vault across UIDs ($sandbox_uid -> $clone_uid, kid=$next_kid, rev=$rev)"
	osb_api sandbox kill "$clone_id" >/dev/null 2>&1 \
		|| log "verify cleanup: kill clone $clone_id failed"
	wait_for "vault template clone deleted" 120 verify_sandbox_gone
	osb_api snapshot delete "$vault_snap_id" >/dev/null 2>&1 \
		|| log "verify cleanup: snapshot delete $vault_snap_id failed"
	VERIFY_ID="$source_id"

	# 6) delete + re-create under the rotated active key.
	server_api DELETE "/sandboxes/$VERIFY_ID/credential-vault" >/dev/null \
		|| fail "vault verify: DELETE failed"
	[[ "$(server_api_status GET "/sandboxes/$VERIFY_ID/credential-vault")" == "404" ]] \
		|| fail "vault verify: GET after DELETE was not 404"
	pass "vault deleted (GET 404)"
	ack="$(server_api POST "/sandboxes/$VERIFY_ID/credential-vault" "$vault_body")" \
		|| fail "vault verify: re-create after DELETE failed"
	rev="$(printf '%s' "$ack" | jq -r '.revision // empty')"
	[[ "$rev" == "1" ]] || fail "vault verify: fresh vault revision is $rev, expected 1"
	vault_local_file_is_sealed "$sandbox_uid" "$next_kid" "$vault_secret" \
		|| fail "vault verify: re-created local vault file not sealed under rotated key $next_kid"
	pass "vault re-created and sealed under rotated key ($next_kid, fresh revision $rev)"

	osb_api sandbox kill "$VERIFY_ID" >/dev/null 2>&1 \
		|| log "verify cleanup: kill failed; remove $VERIFY_ID manually"
	wait_for "vault sandbox deleted" 120 verify_sandbox_gone
}

# --- stage: MITM CA chain verify (OSEP-0022: baked CA + injection + pinning)

# first_pool_pod -> one fastlet pod of the pool (the egress /healthz probe
# binds Pod loopback, so it must exec into a specific pod).
first_pool_pod() {
	kubectl -n "$RESOURCE_NS" get pods \
		-l "app=sandbox-fastlet,fast-sandbox.io/pool=$POOL_NAME" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null
}

# Cross-invocation state (up and the verify actions are separate processes;
# same pattern as require_template_id): the fingerprint pin lives in a file,
# the echo endpoint is re-derived from the live container.
load_mitm_ca_fingerprint() {
	if [[ -z "$MITM_CA_FINGERPRINT" && -s "$MITM_CA_FINGERPRINT_FILE" ]]; then
		MITM_CA_FINGERPRINT="$(cat "$MITM_CA_FINGERPRINT_FILE")"
	fi
	[[ -n "$MITM_CA_FINGERPRINT" ]] \
		|| die "no pinned MITM CA fingerprint at $MITM_CA_FINGERPRINT_FILE (run up first; mitm_ca_up stores it there)"
}

load_mitm_echo_endpoint() {
	MITM_ECHO_IP="$(docker inspect -f \
		'{{range $k,$v := .NetworkSettings.Networks}}{{$v.IPAddress}}{{end}}' \
		"$MITM_ECHO_CONTAINER" 2>/dev/null || true)"
	[[ -n "$MITM_ECHO_IP" ]] \
		|| die "TLS echo container $MITM_ECHO_CONTAINER is not running (run up first; mitm_echo_up starts it)"
}

# egress_mitm_ca_fingerprint -> the pinned CA fingerprint the egress exposes
# on /healthz (empty while the MITM addon is down/pending or not yet up).
egress_mitm_ca_fingerprint() {
	local pod out
	pod="$(first_pool_pod)"
	[[ -n "$pod" ]] || return 1
	out="$(kubectl -n "$RESOURCE_NS" exec "pod/$pod" -c egress -- \
		curl -fsS -m 5 "http://127.0.0.1:18080/healthz" 2>/dev/null)" || return 1
	printf '%s' "$out" | sed -n 's/.*"mitmCaFingerprint":"\([0-9a-f]*\)".*/\1/p'
}

# template_mitm_lineage_fingerprint [template-id] -> the certSha256 the
# builder stamped under platform.egressMitmCA in the published artifact-set
# manifest (empty when the manifest or the entry is missing).
template_mitm_lineage_fingerprint() {
	local tid manifest_ref manifest_json
	tid="${1:-$TEMPLATE_ID}"
	manifest_ref="$(osb_api template get "$tid" -o json 2>/dev/null | jq -r '.status.manifest_ref // empty')"
	[[ -n "$manifest_ref" ]] || return 0
	manifest_json="$(rc cat "chain/$RUSTFS_BUCKET/$(dirname "${manifest_ref#s3://$RUSTFS_BUCKET/}")/manifest.json" 2>/dev/null)" || return 0
	printf '%s' "$manifest_json" | jq -r '.platform.egressMitmCA.certificates[0].certSha256 // empty' 2>/dev/null
}

# Guest-side HTTPS request to the echo endpoint via `osb command run` (the
# only sandbox-reachable surface). The command must ride as separate words —
# the CLI joins argv with shlex.quote into one shell line, so a pre-quoted
# string would execute as a single program name (exit 127). `curl --resolve`
# pins the SNI to the echo domain — deliberately unresolvable DNS, the
# policy carries the IP-allow rule the resolved flow needs; the egress DNATs
# the allowed flow to the shared mitmdump, which matches the vault binding
# by SNI. TLS verification runs against the template-baked CA (no -k
# anywhere). The guest-side stderr (the first diagnostic for a broken TLS
# chain) is kept per attempt at $LOGS_DIR/mitm-guest-curl.err.
mitm_ca_guest_echo() {
	osb_api command run "$VERIFY_ID" -- \
		curl -fsS -m 20 --resolve "$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT:$MITM_ECHO_IP" \
		"https://$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT/echo" \
		2>"$LOGS_DIR/mitm-guest-curl.err"
}

# osb_command_succeeds <command words...>: wait_for probe variant — the
# guest command must exit 0.
osb_command_succeeds() {
	osb_api command run "$VERIFY_ID" -- "$@" >/dev/null 2>"$LOGS_DIR/mitm-guest-curl.err"
}

# mitm_ca_guest_header_is <key> <value>: the echo reflected the exact header.
# Scans line-by-line: the CLI stream may carry non-JSON framing.
mitm_ca_guest_header_is() { # <lowercase-key> <expected-value>
	local out line
	out="$(mitm_ca_guest_echo)" || return 1
	while IFS= read -r line; do
		[[ -n "$line" ]] || continue
		printf '%s' "$line" | jq -e --arg k "$1" --arg v "$2" '.[$k] == $v' >/dev/null 2>&1 && return 0
	done <<EOF
$out
EOF
	return 1
}

mitm_ca_chain_verify() {
	# Optional template override (the overlaybd second pass); default native.
	local template_id="${1:-$TEMPLATE_ID}"
	load_mitm_ca_fingerprint
	load_mitm_echo_endpoint
	local created sandbox_uid ack echo_secret
	log "verify (mitm-ca): fingerprint pinning (pinned Secret == egress /healthz, plus the manifest lineage on the S3 publication path)"
	local healthz_fp lineage_fp manifest_ref
	# Guarded so a failed probe lands on the crafted mismatch message (and
	# its diagnostics) instead of an ERR-trap abort.
	healthz_fp="$(egress_mitm_ca_fingerprint)" || true
	[[ "$healthz_fp" == "$MITM_CA_FINGERPRINT" ]] \
		|| fail "mitm-ca verify: egress /healthz fingerprint is '${healthz_fp:-empty}', want pinned $MITM_CA_FINGERPRINT"
	# The manifest lineage leg is only readable on the S3 publication path:
	# an oci:// manifestRef lives in the in-cluster registry, out of rc's
	# reach. There the pool-side pinning plus the behavioral chain below
	# (the guest accepts the MITM certificate only because it chains to the
	# template-baked CA) carry the assertion.
	manifest_ref="$(osb_api template get "$template_id" -o json 2>/dev/null | jq -r '.status.manifest_ref // empty')" || true
	if [[ "$manifest_ref" == s3://* ]]; then
		lineage_fp="$(template_mitm_lineage_fingerprint "$template_id")"
		[[ "$lineage_fp" == "$MITM_CA_FINGERPRINT" ]] \
			|| fail "mitm-ca verify: template manifest platform.egressMitmCA fingerprint is '${lineage_fp:-empty}', want pinned $MITM_CA_FINGERPRINT"
		pass "template↔pool CA pinning: manifest platform.egressMitmCA == egress /healthz == pinned (${MITM_CA_FINGERPRINT:0:16}…)"
	else
		pass "template↔pool CA pinning: egress /healthz == pinned (${MITM_CA_FINGERPRINT:0:16}…); ${manifest_ref:-no manifest_ref} — guest-side chain proven behaviorally below"
	fi

	# Sandbox policy: the domain allow covers the vault binding (binding
	# validation requires the host be policy-allowed), the IP allow covers
	# the --resolve flow at the nft layer (no DNS query ever happens).
	jq -n --arg ip "$MITM_ECHO_IP" --arg domain "$MITM_ECHO_DOMAIN" \
		'{defaultAction: "deny", egress: [{action: "allow", target: $ip}, {action: "allow", target: $domain}]}' \
		> "$GEN_DIR/mitm-ca-policy.json"
	log "verify (mitm-ca): creating a sandbox via the opensandbox CLI (templateId=$template_id, echo=$MITM_ECHO_IP)"
	created="$(osb_api sandbox create --template "$template_id" --timeout 1h \
		--metadata origin=fast-sandbox-env-mitm-ca \
		--network-policy-file "$GEN_DIR/mitm-ca-policy.json" \
		--skip-health-check -o json 2>/dev/null)" \
		|| fail "mitm-ca verify: sandbox create failed"
	VERIFY_ID="$(printf '%s' "$created" | jq -r '.id')"
	[[ -n "$VERIFY_ID" && "$VERIFY_ID" != "null" ]] || fail "mitm-ca verify: create response carried no id"
	wait_for "mitm-ca sandbox Running" 300 sandbox_running
	sandbox_uid="$(kubectl -n "$RESOURCE_NS" get sandbox "$VERIFY_ID" -o jsonpath='{.metadata.uid}' 2>/dev/null)"
	[[ -n "$sandbox_uid" ]] || fail "mitm-ca verify: sandbox CR carried no uid"
	wait_for "mitm-ca subject registered on egress" 120 \
		vault_log_contains "subject s-$sandbox_uid: data-plane-ready, policy active"

	# Negative control BEFORE the vault exists: the flow is allowed and
	# passes through the shared mitmdump opaquely (unbound SNI), TLS is
	# verified end-to-end against the template-baked CA — and no credential
	# header appears. Proves the header in the positive case comes from the
	# vault, not from anything ambient.
	wait_for "pre-vault guest HTTPS reaches the echo (passthrough, baked-CA verified)" 120 \
		osb_command_succeeds curl -fsS -m 20 \
		--resolve "$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT:$MITM_ECHO_IP" \
		"https://$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT/echo"
	local pre_vault_out
	pre_vault_out="$(mitm_ca_guest_echo)" \
		|| fail "mitm-ca verify: pre-vault guest HTTPS request failed (cannot assert header absence)"
	if printf '%s' "$pre_vault_out" | grep -qi 'x-api-key'; then
		fail "mitm-ca verify: x-api-key present before any vault binding existed"
	fi
	pass "pre-vault: guest HTTPS passthrough works, no credential injected"

	# Per-subject vault binding: SNI echo.test -> X-Api-Key.
	echo_secret="mitm-ca-e2e-$(openssl rand -hex 8)"
	local vault_body
	vault_body="$(jq -n --arg v "$echo_secret" --arg domain "$MITM_ECHO_DOMAIN" \
		'{credentials: [{name: "tok", source: {type: "inline", value: $v}}],
		  bindings: [{name: "echo", match: {hosts: [$domain]}, auth: {type: "apiKey", name: "X-Api-Key", credential: "tok"}}]}')"
	ack="$(server_api POST "/sandboxes/$VERIFY_ID/credential-vault" "$vault_body")" \
		|| fail "mitm-ca verify: POST credential-vault failed"
	[[ "$(printf '%s' "$ack" | jq -r '.revision // empty')" =~ ^[0-9]+$ ]] \
		|| fail "mitm-ca verify: vault create ack carried no revision: $(printf '%s' "$ack" | head -c 200)"
	pass "vault bound to SNI $MITM_ECHO_DOMAIN (X-Api-Key) over the relay"

	wait_for "guest HTTPS reflects the injected X-Api-Key (MITM decrypt + vault by SNI)" 120 \
		mitm_ca_guest_header_is "x-api-key" "$echo_secret"
	pass "credential injection observed by the echo endpoint on a guest-originated HTTPS request"

	# Pause/resume: trust travels with the snapshot (the baked CA is part of
	# the rootfs) and the vault is carried in the bundle — the same request
	# must keep working end to end after restore.
	osb_api sandbox pause "$VERIFY_ID" >/dev/null 2>&1 || fail "mitm-ca verify: pause failed"
	wait_for "mitm-ca sandbox Paused (checkpoint durable)" 240 sandbox_paused
	osb_api sandbox resume "$VERIFY_ID" --skip-health-check >/dev/null 2>&1 || fail "mitm-ca verify: resume failed"
	wait_for "mitm-ca sandbox Running (restored)" 240 sandbox_running
	wait_for "restored subject re-registered on egress" 120 \
		vault_log_contains "subject s-$sandbox_uid: vault reloaded from file"
	wait_for "post-resume guest HTTPS still MITM-injected (baked CA + vault survive the snapshot)" 180 \
		mitm_ca_guest_header_is "x-api-key" "$echo_secret"
	pass "paused/restored sandbox keeps passing TLS verification against the baked CA (injection intact)"

	osb_api sandbox kill "$VERIFY_ID" >/dev/null 2>&1 \
		|| log "verify cleanup: kill failed; remove $VERIFY_ID manually"
	wait_for "mitm-ca sandbox deleted" 120 verify_sandbox_gone
}

# --- stage: exchange resolver verify (OSEP-0025: per-request dynamic headers)

# The T6 stub (stdlib-only) delivered via kubectl cp into every pool egress
# container; the stub enforces the production 0710/0660 UDS layout itself.
EX_RESOLVER_SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)/components/egress/tests/resolver/resolver.py"
EX_RESOLVER_DIR="/tmp/osep25-resolver"
EX_RESOLVER_SOCK="$EX_RESOLVER_DIR/resolver.sock"
EX_RESOLVER_SCRIPT="/tmp/osep25-resolver.py"

exchange_pods=()

exchange_resolver_start_all() {
	local pod
	exchange_pods=()
	for pod in $(pool_pods); do
		kubectl -n "$RESOURCE_NS" cp "$EX_RESOLVER_SRC" "$pod:$EX_RESOLVER_SCRIPT" -c egress >/dev/null 2>&1 \
			|| fail "exchange verify: kubectl cp of the resolver stub failed on ${pod##*/}"
		kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- sh -c \
			"rm -f /tmp/osep25-resolver.log; nohup python3 $EX_RESOLVER_SCRIPT --uds $EX_RESOLVER_SOCK >/tmp/osep25-resolver.log 2>&1 &" \
			>/dev/null 2>&1
		exchange_pods+=("$pod")
	done
	[[ ${#exchange_pods[@]} -gt 0 ]] || fail "exchange verify: no pool pods found (run up first)"
}

exchange_resolver_ready_all() {
	local pod
	for pod in "${exchange_pods[@]}"; do
		kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- \
			grep -q "test resolver ready" /tmp/osep25-resolver.log >/dev/null 2>&1 || return 1
	done
}

exchange_resolver_stop_all() {
	local pod
	for pod in ${exchange_pods[@]:-}; do
		kubectl -n "$RESOURCE_NS" exec "$pod" -c egress -- \
			pkill -f osep25-resolver.py >/dev/null 2>&1 || true
	done
}

# Guest HTTPS GET to the echo, parameterized by path (the mitm-ca helpers
# hardcode /echo); TLS verifies against the template-baked CA (no -k).
exchange_guest_fetch() { # <path>
	osb_api command run "$VERIFY_ID" -- \
		curl -fsS -m 20 --resolve "$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT:$MITM_ECHO_IP" \
		"https://$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT$1" \
		2>"$LOGS_DIR/exchange-guest-curl.err"
}

exchange_guest_header_is() { # <lowercase-key> <expected-value> <path>
	local out line
	out="$(exchange_guest_fetch "$3")" || return 1
	while IFS= read -r line; do
		[[ -n "$line" ]] || continue
		printf '%s' "$line" | jq -e --arg k "$1" --arg v "$2" '.[$k] == $v' >/dev/null 2>&1 && return 0
	done <<EOF
$out
EOF
	return 1
}

# Buffered status, --http1.1: a fail-closed reply is a readable code, not
# a killed H2 stream.
exchange_guest_status() { # <path>
	osb_api command run "$VERIFY_ID" -- \
		curl -s --http1.1 -o /dev/null -w '%{http_code}' -m 20 \
		--resolve "$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT:$MITM_ECHO_IP" \
		"https://$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT$1"
}

exchange_vault_fails_closed() {
	if [[ "$(effective_egress_interception_mode)" == "credential-bound" ]]; then
		# Subject admission terminates the transport on resolve failure. Only
		# an empty reply/reset counts; timeouts and unreachable origins do not.
		local out
		out="$(osb_api command run "$VERIFY_ID" -- sh -c '
			code=$(curl -s --http1.1 -o /dev/null -w "%{http_code}" -m 20 --resolve "$1" "$2")
			rc=$?
			if [ "$code" = 000 ] && { [ "$rc" = 52 ] || [ "$rc" = 56 ]; }; then
				echo EXCHANGE_DENIED
			else
				printf "EXCHANGE_PROBE http_code=%s curl_rc=%s\n" "$code" "$rc"
			fi
		' sh "$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT:$MITM_ECHO_IP" "https://$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT/vault/echo?x=1" 2>>"$LOGS_DIR/exchange-guest-curl.err")" || return 1
		case "$out" in EXCHANGE_PROBE\ *) printf '%s\n' "$out" >>"$LOGS_DIR/exchange-guest-curl.err" ;; esac
		[[ "$out" == "EXCHANGE_DENIED" ]]
		return
	fi
	[[ "$(exchange_guest_status "/vault/echo?x=1")" == "407" ]]
}

exchange_resolver_verify() {
	# Optional template override (the overlaybd second pass); default native.
	local template_id="${1:-$TEMPLATE_ID}"
	load_mitm_echo_endpoint
	prune_artifact_store

	log "verify (exchange): starting the resolver stub in every pool egress container (UDS $EX_RESOLVER_SOCK)"
	exchange_resolver_start_all
	wait_for "resolver stub ready in every pool pod" 60 exchange_resolver_ready_all

	local created sandbox_uid ack rev static_secret sig vault_body
	jq -n --arg ip "$MITM_ECHO_IP" --arg domain "$MITM_ECHO_DOMAIN" \
		'{defaultAction: "deny", egress: [{action: "allow", target: $ip}, {action: "allow", target: $domain}]}' \
		> "$GEN_DIR/exchange-policy.json"
	log "verify (exchange): creating a sandbox via the opensandbox CLI (templateId=$template_id)"
	created="$(osb_api sandbox create --template "$template_id" --timeout 1h \
		--metadata origin=fast-sandbox-env-exchange \
		--network-policy-file "$GEN_DIR/exchange-policy.json" \
		--skip-health-check -o json 2>/dev/null)" \
		|| fail "exchange verify: sandbox create failed"
	VERIFY_ID="$(printf '%s' "$created" | jq -r '.id')"
	[[ -n "$VERIFY_ID" && "$VERIFY_ID" != "null" ]] || fail "exchange verify: create response carried no id"
	wait_for "exchange sandbox Running" 300 sandbox_running
	sandbox_uid="$(kubectl -n "$RESOURCE_NS" get sandbox "$VERIFY_ID" -o jsonpath='{.metadata.uid}' 2>/dev/null)"
	[[ -n "$sandbox_uid" ]] || fail "exchange verify: sandbox CR carried no uid"
	wait_for "exchange subject registered on egress" 120 \
		vault_log_contains "subject s-$sandbox_uid: data-plane-ready, policy active"

	# 1) mixed vault over the server relay: typeless exchange on /vault/*,
	#    static apiKey on /static/* (disjoint paths, same host).
	static_secret="exchange-static-$(openssl rand -hex 8)"
	vault_body="$(jq -n --arg domain "$MITM_ECHO_DOMAIN" --arg sock "unix://$EX_RESOLVER_SOCK" --arg v "$static_secret" \
		'{credentials: [{name: "spi-signer", source: {type: "exchange", endpoint: $sock}},
		  {name: "tok", source: {type: "inline", value: $v}}],
		  bindings: [{name: "ex-api", match: {hosts: [$domain], paths: ["/vault/*"]}, auth: {credential: "spi-signer"}},
		  {name: "ex-static", match: {hosts: [$domain], paths: ["/static/*"]}, auth: {type: "apiKey", name: "X-Api-Key", credential: "tok"}}]}')"
	ack="$(server_api POST "/sandboxes/$VERIFY_ID/credential-vault" "$vault_body")" \
		|| fail "exchange verify: POST credential-vault (exchange) failed"
	rev="$(printf '%s' "$ack" | jq -r '.revision // empty')"
	[[ "$rev" =~ ^[0-9]+$ ]] || fail "exchange verify: exchange vault ack carried no revision: $(printf '%s' "$ack" | head -c 200)"
	pass "exchange vault created over the relay (revision $rev; typeless auth + mixed static binding)"

	# Oracle: subject == CR name (D11); the authority carries the port; the
	# path is the full request target, query included.
	sig="$(printf '%s' "$VERIFY_ID|spi-signer|ex-api|$MITM_ECHO_DOMAIN:$MITM_ECHO_PORT|/vault/echo?x=1" \
		| openssl dgst -sha256 | awk '{print $NF}')"

	# 2) happy path: fresh headers observed by the echo, outside the sandbox.
	wait_for "guest HTTPS reflects the resolver subject (== CR name)" 120 \
		exchange_guest_header_is "x-test-subject" "$VERIFY_ID" "/vault/echo?x=1"
	wait_for "guest HTTPS reflects the destination-bound signature" 120 \
		exchange_guest_header_is "x-test-signature" "$sig" "/vault/echo?x=1"
	wait_for "guest HTTPS reflects the fresh resolver credential" 120 \
		exchange_guest_header_is "authorization" "Bearer test-spi-signer" "/vault/echo?x=1"
	pass "exchange happy path (subject == $VERIFY_ID, bound signature, fresh headers)"

	# 3) off-scope path on the same host: static credential only.
	wait_for "off-scope static path injects the static credential" 120 \
		exchange_guest_header_is "x-api-key" "$static_secret" "/static/echo"
	local static_out
	static_out="$(exchange_guest_fetch "/static/echo")" || fail "exchange verify: static probe failed"
	if printf '%s' "$static_out" | grep -qi 'x-test-subject'; then
		fail "exchange verify: resolver-derived header on the off-scope static path"
	fi
	pass "off-scope path stays static (resolver engaged only on /vault/*)"

	# 4) fail-closed: resolver down in every pod -> 407 (pull) or closed
	#    subject transport while the static binding keeps flowing.
	exchange_resolver_stop_all
	wait_for "resolver outage fails closed on the exchange path" 60 exchange_vault_fails_closed
	wait_for "static binding unaffected by the resolver outage" 120 \
		exchange_guest_header_is "x-api-key" "$static_secret" "/static/echo"
	pass "resolver outage fails closed while the static binding flows"

	# 5) recovery: the next resolve is fresh (a failure never poisons the
	#    following request).
	exchange_resolver_start_all
	wait_for "resolver stub restarted in every pool pod" 60 exchange_resolver_ready_all
	wait_for "post-outage resolve is fresh and correct again" 120 \
		exchange_guest_header_is "x-test-signature" "$sig" "/vault/echo?x=1"
	pass "no pollution after resolver recovery (same deterministic signature)"

	# 6) pause/resume: the vault travels the bundle as config (R12 —
	#    material never exists); revision preserved, restore resolves fresh.
	osb_api sandbox pause "$VERIFY_ID" >/dev/null 2>&1 || fail "exchange verify: pause failed"
	wait_for "exchange sandbox Paused (checkpoint durable)" 240 sandbox_paused
	osb_api sandbox resume "$VERIFY_ID" --skip-health-check >/dev/null 2>&1 || fail "exchange verify: resume failed"
	wait_for "exchange sandbox Running (restored)" 240 sandbox_running
	wait_for "restored exchange subject re-registered on egress" 120 \
		vault_log_contains "subject s-$sandbox_uid: vault reloaded from file"
	wait_for "exchange revision preserved across pause/resume" 120 vault_revision_is "$rev"
	wait_for "restored sandbox resolves fresh (config traveled; material never existed)" 180 \
		exchange_guest_header_is "x-test-signature" "$sig" "/vault/echo?x=1"
	pass "exchange vault survived pause/resume (revision $rev, fresh resolve)"

	osb_api sandbox kill "$VERIFY_ID" >/dev/null 2>&1 \
		|| log "verify cleanup: kill failed; remove $VERIFY_ID manually"
	wait_for "exchange sandbox deleted" 120 verify_sandbox_gone
	exchange_resolver_stop_all
}

# --- standalone entry

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
	resolve_osb
	require_template_id
	trap 'on_error vault-verify' ERR
	run_stage "vault lifecycle verify (CLI -> relay -> egress-held vault)" vault_lifecycle_verify
	run_stage "MITM CA chain verify (baked CA -> injection -> pinning)" mitm_ca_chain_verify
	# exchange_stage (lib.sh) runs in both interception modes.
	exchange_stage "exchange resolver verify (OSEP-0025: relay -> per-request resolve -> guest)" ""
	[[ "$(effective_egress_interception_mode)" != "credential-bound" ]] || stage_summary
fi
