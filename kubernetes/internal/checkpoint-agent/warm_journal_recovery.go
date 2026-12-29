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

package checkpointagent

import (
	"context"
	"errors"
	"reflect"
	"slices"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

// The caller holds the mapping UID lock. API status alone is never a receipt:
// reconstruct the protocol-1 candidate from the sealed source, then require
// the exact final runtime commit and all owned assets before any disk write.
func (w *WarmAgent) recoverMissingWarmJournal(ctx context.Context, current *sandboxv1alpha1.WarmMapping, journal WarmJournal, owner WarmOwner, runtime *ContainerdWarmRuntime) (WarmRecord, error) {
	publication, err := w.verifyPublicationPolicy(ctx, owner, false, warmNeedsCleanup(current) || current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed)
	if err != nil {
		return WarmRecord{}, err
	}
	record := WarmRecord{Version: 1, Owner: owner, Content: publication.Content, CompletionFenceVersion: 1, CompletionRecovery: true}
	return w.finishWarmReconstruction(ctx, current, journal, record, runtime, true)
}

func (w *WarmAgent) finishWarmReconstruction(ctx context.Context, current *sandboxv1alpha1.WarmMapping, journal WarmJournal, record WarmRecord, runtime *ContainerdWarmRuntime, missing bool) (WarmRecord, error) {
	owner, err := w.recordedOwner(current)
	if err != nil || !reflect.DeepEqual(owner, record.Owner) {
		return WarmRecord{}, errors.Join(err, errors.New("warm reconstruction owner changed"))
	}
	allowDeleting := warmNeedsCleanup(current) || current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed
	publication, err := w.verifyPublicationPolicy(ctx, owner, false, allowDeleting)
	if err != nil {
		return WarmRecord{}, err
	}
	if !reflect.DeepEqual(publication.Content, record.Content) {
		return WarmRecord{}, errors.New("warm reconstruction differs from the independent sealed publication")
	}
	proof := record
	proof.MutationsStarted = true
	if err := runtime.RecoverCompletion(ctx, proof); err != nil {
		return WarmRecord{}, err
	}
	latest, err := w.currentMapping(ctx, current)
	if err != nil || !sameWarmOperation(latest, current) || !slices.Contains(latest.Finalizers, snapshotuse.WarmConsumerFinalizer) {
		return WarmRecord{}, errors.Join(err, errors.New("warm reconstruction lost its persisted consumer fence"))
	}
	// Runtime verification can outlive source replacement/deletion. Recheck
	// both authoritative bindings before syncing any reconstructed receipt.
	if _, err := w.readSourcePolicy(ctx, owner, false, allowDeleting); err != nil {
		return WarmRecord{}, err
	}
	if missing {
		if err := journal.createRecoveryIntent(ctx, record); err != nil {
			return WarmRecord{}, err
		}
	}
	if !record.MutationsStarted {
		record.MutationsStarted = true
		if err := journal.Save(ctx, record); err != nil {
			return WarmRecord{}, err
		}
	}
	record.MutationsFinished = true
	if err := journal.Save(ctx, record); err != nil {
		return WarmRecord{}, err
	}
	return record, nil
}
