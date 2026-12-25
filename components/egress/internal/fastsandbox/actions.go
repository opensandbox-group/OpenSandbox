// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Subjects remain deny-first until data-plane-ready succeeds; canceled lifecycle delivery cannot guarantee cleanup retries.
package fastsandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/alibaba/opensandbox/egress/internal/shared"
	"net/http"
	"os"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// newHandlerInstanceID mints this process's Handler incarnation id. It must
// be stable for the process lifetime and change across restarts: the Fastlet
// detects a changed instanceId, invalidates Binding readiness, and replays
// the latest SET_BINDING followed by the already-reached Hooks.
func newHandlerInstanceID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// The incarnation ID is not a secret; PID and time still distinguish restarts.
		return fmt.Sprintf("egress-%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return fmt.Sprintf("egress-%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
}

// handleActionsStatus serves GET /_fastlet/v1/actions/status: the Handler
// process incarnation probe. ready mirrors the healthz gate (false while the
// MITM stack is not ready or the vault recovery latch freezes writes);
// instanceId is the replay trigger. A per-subject degraded vault is
// deliberately not a readiness failure (it fails closed for that subject
// only) — it is listed in degradedVaults instead.
func (s *fastSandboxPolicyServer) handleActionsStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	shared.WriteJSON(w, http.StatusOK, s.actionStatusResponse())
}

type fastSandboxActionStatusResponse struct {
	actionhandler.StatusResponse
	SubjectLifecycleDegraded []string `json:"subjectLifecycleDegraded,omitempty"`
}

func (s *fastSandboxPolicyServer) actionStatusResponse() fastSandboxActionStatusResponse {
	recovery := s.vaultRecoveryActive()
	policyRecovery := s.policyRecoveryActive()
	degraded := s.degradedVaultUIDs()
	ready := true
	if s.mitmGate != nil && s.mitmGate.MitmPending() {
		ready = false
	}
	if recovery || policyRecovery {
		ready = false
	}
	resp := actionhandler.StatusResponse{
		APIVersion: constants.ActionsAPIVersion,
		Ready:      ready,
		InstanceID: s.instanceID,
		Recovery:   recovery,
		// Capability signal for the Fastlet's vault transfer: without vault
		// persistence there is no vault state to hand off, so the transfer
		// degrades (skips) rather than failing the checkpoint.
		VaultTransfer: s.vaultFiles != nil,
		// Capability signal for the Fastlet's policy transfer: without policy
		// persistence there is no recorded policy to hand off, so the
		// transfer degrades (skips) rather than failing the checkpoint.
		PolicyTransfer:      s.policyFiles != nil,
		PolicyRecovery:      policyRecovery,
		DegradedPolicies:    s.degradedPolicyUIDs(),
		DegradedVaults:      degraded,
		TemplateStateExport: true,
	}
	if s.mitmGate != nil {
		resp.MitmCaFingerprint = s.mitmGate.CAFingerprint()
		if reason, down := s.mitmGate.DownReason(); down {
			resp.MitmCaDown = true
			resp.MitmCaError = reason
		}
	}
	return fastSandboxActionStatusResponse{StatusResponse: resp, SubjectLifecycleDegraded: s.subjectLifecycleDegraded()}
}

const bindingProxyInstallationNotConfirmed = "Binding update: proxy installation not confirmed"

// handleActions serves POST /_fastlet/v1/actions. HTTP 200 is success; any
// other status is a failed attempt. Parse-level errors
// are 400 (permanently invalid input); enforcement failures are 500 (retried).
func (s *fastSandboxPolicyServer) handleActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := shared.ReadBodyWithLimit(r.Body, constants.MaxPolicyBodyBytes)
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to read action body: %v", err), http.StatusBadRequest)
		return
	}
	env, err := actionhandler.ParseEnvelope(body)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid action envelope: %v", err), http.StatusBadRequest)
		return
	}
	if env.Operation == actionhandler.OperationLifecycleHook && env.Hook != nil && env.Hook.Name == constants.HookDataPlaneReady {
		// Before the action gate: other subjects' actions must not queue
		// behind this wait.
		s.awaitSubjectReadyACK(r.Context(), subject.FromSandboxUID(env.Sandbox.UID), subject.FromRevision(env))
	}
	status, err, confirm := s.dispatchAction(r.Context(), env)
	if err == nil && confirm != nil {
		status, err = confirm()
	}
	if err != nil {
		shared.LogEgressUpdateFailedError(fmt.Sprintf("action %s for sandbox %s failed: %v", env.Operation, env.Sandbox.UID, err))
		http.Error(w, err.Error(), status)
		return
	}
	shared.WriteJSON(w, http.StatusOK, struct{}{})
}

// dispatchAction validates effect-free input before entering the cancellable
// action gate. Every runtime registry writer is reached through this gate;
// snapshot transfers retain their own Vault transaction/guard semantics.
// When credential-bound confirmation is required for a live update, dispatchAction
// returns a non-nil confirm callback that callers invoke after releasing actionGate.
func (s *fastSandboxPolicyServer) dispatchAction(ctx context.Context, env *actionhandler.Envelope) (int, error, func() (int, error)) {
	var pol *policy.NetworkPolicy
	switch env.Operation {
	case actionhandler.OperationVaultExport:
		status, err := s.applyVaultExport(env)
		return status, err, nil
	case actionhandler.OperationVaultImport:
		return s.applyVaultImport(ctx, env)
	case actionhandler.OperationPolicyExport:
		status, err := s.applyPolicyExport(env)
		return status, err, nil
	case actionhandler.OperationPolicyImport:
		return s.applyPolicyImport(ctx, env)
	case actionhandler.OperationSetBinding:
		if !env.Binding.IsRemoval() {
			input, err := env.Binding.InputString()
			if err != nil {
				return http.StatusBadRequest, err, nil
			}
			pol, err = policy.ParsePolicy(input)
			if err != nil {
				return http.StatusBadRequest, fmt.Errorf("invalid binding input policy: %v", err), nil
			}
		}
	case actionhandler.OperationLifecycleHook, actionhandler.OperationRemoveBinding:
	default:
		return http.StatusBadRequest, fmt.Errorf("unknown operation %q", env.Operation), nil
	}
	release, err := s.acquireAction(ctx)
	if err != nil {
		return http.StatusServiceUnavailable, fmt.Errorf("action canceled: %w", err), nil
	}
	defer release()
	switch env.Operation {
	case actionhandler.OperationSetBinding:
		return s.applySetBinding(ctx, env, pol)
	case actionhandler.OperationLifecycleHook:
		status, err := s.applyLifecycleHook(env)
		return status, err, nil
	default:
		status, err := s.applyRemoveBinding(env)
		return status, err, nil
	}
}

func (s *fastSandboxPolicyServer) confirmSnapshotAction(
	ctx context.Context,
	intent fastSandboxSubjectIntent,
	unconfirmedMsg string,
	onConfirmed func(),
) func() (int, error) {
	return func() (int, error) {
		if s.awaitVaultWriteACK(ctx, intent) {
			if onConfirmed != nil {
				onConfirmed()
			}
			return http.StatusOK, nil
		}
		return http.StatusServiceUnavailable, errors.New(unconfirmedMsg)
	}
}

// applySetBinding holds the action gate. The policy has already been parsed;
// same-fence network rejection precedes every effect, including Vault reload.
func (s *fastSandboxPolicyServer) applySetBinding(ctx context.Context, env *actionhandler.Envelope, pol *policy.NetworkPolicy) (int, error, func() (int, error)) {
	subj := subject.FromSandboxUID(env.Sandbox.UID)
	fence := subject.FromRevision(env)
	att := env.Network()
	// Serialize registration and rebind cleanup with policy and vault commits.
	unlockCommit := s.lockSubjectCommit(subj)
	defer unlockCommit()
	old, registered := s.reg.Fence(subj)
	oldState, _ := s.reg.Get(subj)
	if stale, ok := s.reg.Resolve(subject.SubjectKey{SourceIP: att.IP}); ok && stale != subj {
		var unlockStale func()
		if s.subjectCommitStripe(stale) != s.subjectCommitStripe(subj) {
			stripe := s.subjectCommitLock(stale)
			stripe.RLock()
			unlockStale = stripe.RUnlock
		}
		status, purgeErr := s.vaultPurgeStatus(stale)
		if unlockStale != nil {
			unlockStale()
		}
		if purgeErr != nil {
			return status, fmt.Errorf("stale subject cleanup blocked: %w", purgeErr), nil
		}
	}
	s.mu.RLock()
	tokenSnapshot := s.rebinds[subj]
	s.mu.RUnlock()
	mightPurge := (tokenSnapshot != nil && (!tokenSnapshot.expectedNew.Matches(fence) || !tokenSnapshot.purged)) || (tokenSnapshot == nil && registered && !old.Matches(fence))
	var (
		precheckedPurgeStatus int
		precheckedPurgeErr    error
	)
	if mightPurge {
		precheckedPurgeStatus, precheckedPurgeErr = s.vaultPurgeStatus(subj)
	}
	s.mu.Lock()
	// Waiting for an in-progress Vault commit may outlive the request too.
	if err := s.actionCanceled(ctx); err != nil {
		s.mu.Unlock()
		return http.StatusServiceUnavailable, fmt.Errorf("action canceled: %w", err), nil
	}
	oldAtt, knownNetwork := s.subjAtt[subj]
	knownNetwork = knownNetwork && oldAtt.IP.IsValid()
	token := s.rebinds[subj]
	// A previous attempt may have purged bookkeeping before old-IP removal
	// failed. Its token still carries the actual old network for comparisons.
	if !knownNetwork && token != nil && registered && token.old.Matches(old) && token.oldNetwork.IP.IsValid() {
		oldAtt, knownNetwork = token.oldNetwork, true
	}
	if token == nil && registered && old.Matches(fence) && !knownNetwork {
		if oldState == subject.StateActive {
			// Successful registration always records an attempt before becoming
			// active. Missing metadata here is an internal inconsistency, not a
			// reason to mutate a live subject or acknowledge an uninstalled update.
			s.mu.Unlock()
			return http.StatusInternalServerError, fmt.Errorf("active subject %s has no registered network", subj), nil
		}
	}
	willPurge := (token != nil && (!token.expectedNew.Matches(fence) || !token.purged)) || (token == nil && registered && !old.Matches(fence))
	if willPurge {
		if mightPurge {
			if precheckedPurgeErr != nil {
				s.mu.Unlock()
				return precheckedPurgeStatus, fmt.Errorf("subject rebind blocked: %w", precheckedPurgeErr), nil
			}
		} else if memStatus, memErr := s.vaultPurgeMemoryStatusLocked(subj); memErr != nil {
			s.mu.Unlock()
			return memStatus, fmt.Errorf("subject rebind blocked: %w", memErr), nil
		}
	}
	// A null binding may omit attachment only for its own known identity.
	// Never register a new fence using the previous instance's network.
	if env.Binding.IsRemoval() && env.Attachment == nil {
		if token != nil && token.expectedNew.Matches(fence) && token.newNetwork.IP.IsValid() {
			att = token.newNetwork
		} else if token == nil && registered && old.Matches(fence) {
			att = oldAtt
		} else if registered || token != nil {
			s.mu.Unlock()
			return http.StatusBadRequest, fmt.Errorf("attachment required for registration identity"), nil
		}
	}
	if (token != nil && token.expectedNew.Matches(fence) && !sameBindingNetwork(token.newNetwork, att)) ||
		(registered && old.Matches(fence) && knownNetwork && !sameBindingNetwork(oldAtt, att)) {
		s.mu.Unlock()
		return http.StatusConflict, fmt.Errorf("same-fence network change for subject %s", subj), nil
	}
	if token != nil && !token.expectedNew.Matches(fence) {
		// The latest valid, uncanceled SET supersedes an abandoned intent. Its
		// new token guards a full reset of actual residual state, even when the
		// previous registration failed before publishing any registry entry.
		token = &subjectRebind{old: old, expectedNew: fence, oldNetwork: oldAtt, newNetwork: att, needsReset: true}
		s.rebinds[subj] = token
	} else if token == nil && registered && !old.Matches(fence) {
		token = &subjectRebind{old: old, expectedNew: fence, oldNetwork: oldAtt, newNetwork: att, removeOld: !knownNetwork || oldAtt.IP != att.IP}
		s.rebinds[subj] = token
	}
	needsReset := token != nil && token.needsReset
	s.mu.Unlock()
	defer s.logPendingRebind(subj, token)
	if token != nil {
		if needsReset {
			if err := s.unloadEnforcement(subj); err != nil {
				return http.StatusInternalServerError, fmt.Errorf("superseded registration reset: %w", err), nil
			}
			s.reg.Unregister(subj)
			purgeStatus, purgeErr := s.vaultPurgeStatus(subj)
			s.mu.Lock()
			// The registry has retired this fence even if the local purge fails.
			s.recordSubjectIntentLocked(subj, token.old, true)
			if purgeErr == nil {
				purgeStatus, purgeErr = s.vaultPurgeMemoryStatusLocked(subj)
			}
			if purgeErr != nil { // preserve this exact token through C publication
				s.mu.Unlock()
				return normalizePurgeFailureStatus(purgeStatus), fmt.Errorf("subject reset purge: %w", purgeErr), nil
			}
			sandboxID := s.detachSubjectMemoryStateLocked(subj)
			token.needsReset = false
			token.oldRemoved = true
			token.purged = true
			s.mu.Unlock()
			s.purgeSubjectFiles(subj, sandboxID)
		}
		s.mu.RLock()
		needPurge := !token.purged
		s.mu.RUnlock()
		var (
			rebindPurgeStatus int
			rebindPurgeErr    error
		)
		if needPurge {
			rebindPurgeStatus, rebindPurgeErr = s.vaultPurgeStatus(subj)
		}
		var (
			doFilePurge bool
			sandboxID   string
		)
		s.mu.Lock()
		if !token.purged {
			if rebindPurgeErr == nil {
				rebindPurgeStatus, rebindPurgeErr = s.vaultPurgeMemoryStatusLocked(subj)
			}
			if rebindPurgeErr != nil {
				s.mu.Unlock()
				return normalizePurgeFailureStatus(rebindPurgeStatus), fmt.Errorf("subject rebind purge: %w", rebindPurgeErr), nil
			}
			sandboxID = s.detachSubjectMemoryStateLocked(subj)
			s.recordSubjectIntentLocked(subj, token.old, true)
			token.purged = true
			doFilePurge = true
		}
		removeOld := token.removeOld && !token.oldRemoved
		s.mu.Unlock()
		if doFilePurge {
			s.purgeSubjectFiles(subj, sandboxID)
		}
		if removeOld {
			nftCtx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
			err := s.nft.Remove(nftCtx, subj)
			cancel()
			if err != nil {
				return http.StatusInternalServerError, fmt.Errorf("old network removal: %w", err), nil
			}
			s.mu.Lock()
			token.oldRemoved = true
			s.mu.Unlock()
		}
	} else if registered && !knownNetwork {
		// Legacy/unknown attempt metadata cannot prove reset will remove old IP
		// dispatch. A conservative Remove is retryable; do not invent a network.
		if err := s.unloadEnforcement(subj); err != nil {
			return http.StatusInternalServerError, fmt.Errorf("unknown network removal: %w", err), nil
		}
		if err := s.reg.UnsetPolicy(subj); err != nil {
			return http.StatusInternalServerError, err, nil
		}
	}
	if !env.Binding.IsRemoval() {
		// Policy first: its reload result is the validation policy for the
		// vault reload (a template clone's vault hosts are covered by the
		// landed template policy, not by the replayed bootstrap input). A
		// degraded policy record degrades the VAULT with it (fail-closed,
		// file kept) instead of seeding the deny fallback — a deny-seeded
		// vault validation would quarantine a healthy vault.
		seed, policyDegraded := s.rehydratePolicyReload(subj, fence)
		if seed == nil {
			seed = pol
		}
		s.rehydrateVaultReload(subj, fence, seed, policyDegraded)
	}
	setBindingStarted := time.Now()
	installStarted := time.Now()
	// Record even failed first installs: partial kernel effects otherwise have
	// no network identity for a later same-fence retry or changed-fence rebind.
	s.recordBindingState(subj, att, env.Sandbox.Name)
	var victims []subject.Subject
	state, err := s.reg.RegisterAndEnforce(subj, subject.SubjectKey{SourceIP: att.IP}, fence, func() error {
		return s.OnRegistered(subj, att)
	}, func(stale subject.Subject) error {
		victims = append(victims, stale)
		return s.takeoverStaleSubject(stale)
	})
	// Callback teardown never takes mu. Only purge actual evictions after the
	// registry lock is released, even if successor enforcement failed. The
	// action gate prevents a victim being re-registered before this purge.
	for _, victim := range victims {
		if _, exists := s.reg.Fence(victim); !exists {
			// Serialize victim cleanup with any in-flight relay on victim's stripe.
			// actionGate serializes all SET_BINDING callers, so holding subj's stripe
			// while briefly acquiring a distinct victim stripe cannot form a cycle.
			var unlockVictim func()
			if s.subjectCommitStripe(victim) != s.subjectCommitStripe(subj) {
				stripe := s.subjectCommitLock(victim)
				stripe.Lock()
				unlockVictim = stripe.Unlock
			}
			s.mu.Lock()
			victimFence, known := s.subjFence[victim]
			// Actual eviction is known outside the callback, even if a
			// subsequent best-effort file purge refuses cleanup.
			if s.subjectDrain != nil && known {
				s.recordSubjectIntentLocked(victim, victimFence, true)
			}
			s.mu.Unlock()
			s.dropSubjectState(victim)
			if unlockVictim != nil {
				unlockVictim()
			}
		}
	}
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("deny-first install: %w", err), nil
	}
	denyFirstInstall := time.Since(installStarted)
	s.recordRegisteredFence(subj, fence)
	if env.Binding.IsRemoval() {
		// Binding removed from a still-live sandbox: drop the pending policy
		// (a re-added binding gets a fresh input — never apply the removed
		// binding's policy to a policy-less subject) and purge the recorded
		// policy, so deny-first is also the durable state.
		s.clearPendingPolicy(subj)
		if err := s.clearPolicyRecordLocked(subj); err != nil {
			// The durable removal did not confirm: fail the action so the
			// Fastlet's retry re-runs the purge/tombstone instead of acking
			// a removal whose file may still carry the removed policy.
			return http.StatusInternalServerError, fmt.Errorf("policy record removal: %w", err), nil
		}
		if state == subject.StateActive {
			if err := s.revertToDenyFirst(subj, att); err != nil {
				return http.StatusInternalServerError, err, nil
			}
		}
		s.finishRebind(subj, token)
		var confirm func() (int, error)
		s.mu.Lock()
		d := s.subjectDrain
		needConfirm := state == subject.StateActive || (d != nil && d.removalConfirmPending[subj].Matches(fence))
		if needConfirm && d != nil && d.tlsAdmission {
			if d.removalConfirmPending == nil {
				d.removalConfirmPending = make(map[subject.Subject]subject.Fencing)
			}
			d.removalConfirmPending[subj] = fence
			intent := s.recordSubjectSnapshotLocked(subj, fence)
			confirm = s.confirmSnapshotAction(ctx, intent, bindingProxyInstallationNotConfirmed, func() {
				s.mu.Lock()
				if d := s.subjectDrain; d != nil && d.removalConfirmPending[subj].Matches(fence) && d.registrations[subj] == intent.registration {
					delete(d.removalConfirmPending, subj)
				}
				s.mu.Unlock()
			})
		} else {
			s.recordSubjectSnapshotLocked(subj, fence)
		}
		s.mu.Unlock()
		log.Infof("subject %s: binding removed (deny-first)", subj)
		return http.StatusOK, nil, confirm
	}
	// Install the binding policy (or honor the file-backed record that
	// supersedes it) through the policy commit protocol.
	policyStarted := time.Now()
	if err := s.applyBindingPolicyLocked(subj, fence, pol, state == subject.StateActive); err != nil {
		log.Errorf("subject %s: binding policy commit failed: %v", subj, err)
		return http.StatusInternalServerError, fmt.Errorf("binding policy commit: %w", err), nil
	}
	var confirm func() (int, error)
	s.mu.Lock()
	intent := s.recordSubjectSnapshotLocked(subj, fence)
	if state == subject.StateActive && s.subjectDrain != nil && s.subjectDrain.tlsAdmission {
		confirm = s.confirmSnapshotAction(ctx, intent, bindingProxyInstallationNotConfirmed, nil)
	}
	s.mu.Unlock()
	s.finishRebind(subj, token)
	policyCommit := time.Since(policyStarted)
	log.Infof("subject %s: SET_BINDING applied (state=%s) total=%dms denyFirstInstall=%dms policyCommit=%dms",
		subj, state, time.Since(setBindingStarted).Milliseconds(), denyFirstInstall.Milliseconds(), policyCommit.Milliseconds())
	return http.StatusOK, nil, confirm
}

// applyLifecycleHook processes a reached lifecycle checkpoint. runtime-ready
// confirms the deny-first install (idempotent re-registration — a replay
// after an egress restart re-enters the subject through SET_BINDING first);
// data-plane-ready applies the pending policy and activates the subject.
//
// Both Hooks are fenced against the registered identity: a delayed Hook from
// a previous instance of the same UID must never consume the replacement
// sandbox's pending policy or activate it before its own data plane is ready
// (fail closed; the Fastlet retries with the current revision).
func (s *fastSandboxPolicyServer) applyLifecycleHook(env *actionhandler.Envelope) (int, error) {
	subj := subject.FromSandboxUID(env.Sandbox.UID)
	fence := subject.FromRevision(env)
	s.mu.Lock()
	rebinding := s.subjectRebindingLocked(subj)
	s.mu.Unlock()
	if rebinding {
		return http.StatusServiceUnavailable, fmt.Errorf("subject %s registration is unfinished", subj)
	}
	regFence, ok := s.reg.Fence(subj)
	if !ok {
		return http.StatusConflict, fmt.Errorf("%s for unregistered subject %s", env.Hook.Name, subj)
	}
	if !regFence.Matches(fence) {
		return http.StatusConflict, fmt.Errorf("stale %s (fence mismatch) for subject %s", env.Hook.Name, subj)
	}
	switch env.Hook.Name {
	case constants.HookRuntimeReady:
		return http.StatusOK, nil
	case constants.HookDataPlaneReady:
		// Serialized with the policy relay commits (policyCommitMu): a
		// relay write that passed its guards before this hook must either
		// land first (the activation below then applies the relayed
		// pending policy) or after (its apply-time state re-read then sees
		// Active and updates enforcement in place) — it can never land
		// after the activation as a pending-only write that nothing will
		// ever consume.
		unlockCommit := s.lockSubjectCommit(subj)
		defer unlockCommit()
		// A failed activation rollback must be retried before the ACK gate,
		// even while no child can acknowledge a snapshot. Do not infer this
		// from registry Active: a healthy active subject may await a new ACK.
		s.mu.Lock()
		retryRevert := s.fenceMatchesLocked(subj, fence) && s.subjectDrain != nil && s.subjectDrain.revertPending[subj]
		att := s.subjAtt[subj]
		s.mu.Unlock()
		if retryRevert {
			if err := s.revertToDenyFirst(subj, att); err != nil {
				log.Errorf("subject %s: data-plane-ready activation rollback failed, pending retry: %v", subj, err)
				return http.StatusInternalServerError, err
			}
			s.mu.Lock()
			delete(s.subjectDrain.revertPending, subj)
			s.mu.Unlock()
		}
		// Fence re-validation AND the pending peek under one s.mu hold
		// (policyCommitMu → s.mu, the established order): fenceMatchesLocked
		// reads subjFence, which terminal cleanup deletes under s.mu. An
		// unsynchronized read here would race that delete. The pre-lock fence check above cannot see a rebind or
		// removal that completes while this Hook waits on policyCommitMu —
		// a stale Hook must never activate the successor.
		s.mu.Lock()
		stale := !s.fenceMatchesLocked(subj, fence)
		pol := s.pendingPolicies[subj]
		acknowledged := s.subjectSnapshotAcknowledgedLocked(subj, fence)
		var checkedEpoch *fastSandboxSubjectEpoch
		var registration, authority, snapshotSeq uint64
		if d := s.subjectDrain; d != nil && acknowledged {
			checkedEpoch = d.current
			registration = d.registrations[subj]
			authority = d.authorityGenerations[subj]
			snapshotSeq = d.snapshots[subj].seq
		}
		att = s.subjAtt[subj]
		s.mu.Unlock()
		if stale {
			return http.StatusConflict, fmt.Errorf("stale %s (fence mismatch) for subject %s", env.Hook.Name, subj)
		}
		if pol == nil {
			// No pending policy: SET_BINDING has not landed (protocol
			// ordering violation) or the binding was removed. Fail closed —
			// the subject must never activate without its current policy.
			return http.StatusConflict, fmt.Errorf("data-plane-ready for subject %s with no pending policy", subj)
		}
		if !acknowledged {
			return http.StatusServiceUnavailable, fmt.Errorf("subject snapshot not acknowledged")
		}
		applyStarted := time.Now()
		if err := s.applyPolicy(subj, pol); err != nil {
			return http.StatusInternalServerError, fmt.Errorf("policy apply: %w", err)
		}
		// A replay can overlap confirmation of the identical snapshot queued by
		// the previous hook. Recheck the ACK against the same child, registration,
		// authority and immutable snapshot even if the wire decision epoch advanced.
		s.mu.Lock()
		if checkedEpoch != nil {
			d := s.subjectDrain
			acknowledged = d != nil && d.current == checkedEpoch &&
				d.registrations[subj] == registration && d.authorityGenerations[subj] == authority &&
				s.subjectSnapshotAcknowledgedLocked(subj, fence) && d.snapshots[subj].seq == snapshotSeq
		}
		s.mu.Unlock()
		if !acknowledged {
			// Keep pending policy for a retried hook. Kernel I/O stays outside mu;
			// the existing primitive resets nft before unsetting registry policy.
			if err := s.revertToDenyFirst(subj, att); err != nil {
				s.mu.Lock()
				if s.subjectDrain.revertPending == nil {
					s.subjectDrain.revertPending = make(map[subject.Subject]bool)
				}
				s.subjectDrain.revertPending[subj] = true
				s.mu.Unlock()
				log.Errorf("subject %s: data-plane-ready activation rollback failed, pending retry: %v", subj, err)
				return http.StatusInternalServerError, err
			}
			return http.StatusServiceUnavailable, fmt.Errorf("subject snapshot not acknowledged")
		}
		s.mu.Lock()
		if s.subjectDrain != nil {
			delete(s.subjectDrain.revertPending, subj)
			delete(s.subjectDrain.removalConfirmPending, subj)
		}
		s.mu.Unlock()
		s.recordBindingSnapshot(subj, fence)
		// The pending slot stays: it now mirrors what is enforced, so a
		// data-plane-ready replayed after a lost ack is idempotent (same
		// rationale as the relay PUT and policy import).
		log.Infof("subject %s: data-plane-ready, policy active applyPolicy=%dms", subj, time.Since(applyStarted).Milliseconds())
		return http.StatusOK, nil
	default:
		// Unreachable: ParseEnvelope validated the Hook name.
		return http.StatusBadRequest, fmt.Errorf("unknown lifecycle hook %q", env.Hook.Name)
	}
}

// applyRemoveBinding performs terminal cleanup. Missing Handler state is
// success; a fence mismatch (a stale removal for a previous instance of the
// same UID) is ignored so it can never unload the current sandbox's subject.
//
// The subject stays registered until enforcement removal succeeds: a
// transient failure returns 500 and the retried REMOVE_BINDING resumes
// cleanup instead of succeeding with stale rules left in the kernel.
//
// Final local purge follows Unregister. A relay that already validated the old
// fence may finish before this purge; later relay requests find no identity.
func (s *fastSandboxPolicyServer) applyRemoveBinding(env *actionhandler.Envelope) (int, error) {
	subj := subject.FromSandboxUID(env.Sandbox.UID)
	fence := subject.FromRevision(env)
	s.mu.Lock()
	token := s.rebinds[subj]
	s.mu.Unlock()
	if token != nil && !token.expectedNew.Matches(fence) {
		log.Infof("subject %s: stale REMOVE_BINDING ignored (pending rebind fence mismatch)", subj)
		return http.StatusOK, nil
	}
	defer s.logPendingRebind(subj, token)
	registeredFence, ok := s.reg.Fence(subj)
	if token == nil && ok && !registeredFence.Matches(fence) {
		log.Infof("subject %s: stale REMOVE_BINDING ignored (fence mismatch)", subj)
		return http.StatusOK, nil
	}
	rlock := s.rlockSubjectCommit(subj)
	purgeStatus, purgeErr := s.vaultPurgeStatus(subj)
	rlock()
	if purgeErr != nil {
		return purgeStatus, fmt.Errorf("binding removal blocked: %w", purgeErr)
	}
	if token == nil && !ok {
		unlockCommit := s.lockSubjectCommit(subj)
		s.dropSubjectState(subj)
		unlockCommit()
		return http.StatusOK, nil
	}
	// expectedNew REMOVE cancels an unfinished registration intent, including
	// prepublication failure where the registry still contains old (or no)
	// identity but kernel effects may remain. Failure retains token and state.
	if err := s.unloadEnforcement(subj); err != nil {
		return http.StatusInternalServerError, fmt.Errorf("enforcement removal: %w", err)
	}
	prev := s.reg.Unregister(subj)
	// Terminal file cleanup remains best-effort after Unregister. A failed
	// delete leaves the file fenced to the old identity; this acknowledgement
	// does not promise automatic cleanup retry.
	unlockCommit := s.lockSubjectCommit(subj)
	purgeStatus, purgeErr = s.vaultPurgeStatus(subj)
	s.mu.Lock()
	if s.subjectDrain != nil {
		// A pending rebind REMOVE may carry expectedNew while the actually
		// unregistered owner is still old. If already absent, retire only an
		// existing drain mirror, never the unregistered expectedNew fence.
		if ok {
			s.recordSubjectIntentLocked(subj, registeredFence, true)
		} else if mirroredFence, exists := s.subjectDrain.fences[subj]; exists {
			s.recordSubjectIntentLocked(subj, mirroredFence, true)
		}
	}
	if purgeErr == nil {
		purgeStatus, purgeErr = s.vaultPurgeMemoryStatusLocked(subj)
	}
	if purgeErr != nil {
		s.mu.Unlock()
		unlockCommit()
		return normalizePurgeFailureStatus(purgeStatus), fmt.Errorf("terminal state purge: %w", purgeErr)
	}
	sandboxID := s.detachSubjectMemoryStateLocked(subj)
	cleared := token != nil && s.rebinds[subj] == token
	if cleared {
		delete(s.rebinds, subj)
	}
	s.mu.Unlock()
	s.purgeSubjectFiles(subj, sandboxID)
	unlockCommit()
	if cleared {
		log.Infof("subject_rebind_cleared")
	}
	log.Infof("subject %s: REMOVE_BINDING complete (was %s)", subj, prev)
	return http.StatusOK, nil
}
