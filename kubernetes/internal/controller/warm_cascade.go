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

package controller

import (
	"context"
	"errors"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// requestWarmDeletion asks consumers to clean their own assets. It never
// acknowledges node cleanup and never deletes restore or business workloads.
func (r *SandboxSnapshotReconciler) requestWarmDeletion(ctx context.Context, reader client.Reader, snapshot *sandboxv1alpha1.SandboxSnapshot) error {
	mappings := &sandboxv1alpha1.WarmMappingList{}
	if err := reader.List(ctx, mappings, client.InNamespace(snapshot.Namespace)); err != nil {
		return err
	}
	for i := range mappings.Items {
		m := &mappings.Items[i]
		used, err := snapshotuse.WarmMappingUsesSnapshot(m, snapshot)
		if err != nil {
			return err
		}
		if !used || !m.DeletionTimestamp.IsZero() {
			continue
		}
		current := &sandboxv1alpha1.SandboxSnapshot{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(snapshot), current); err != nil {
			return err
		}
		if current.UID != snapshot.UID || current.Generation != snapshot.Generation || current.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(current, sandboxSnapshotFinalizer) {
			return errors.New("snapshot deletion identity changed before warm cascade")
		}
		if controllerutil.AddFinalizer(m, snapshotuse.WarmConsumerFinalizer) {
			if err := r.Client.Update(ctx, m); err != nil {
				return err
			}
		}
		uid, rv := m.UID, m.ResourceVersion
		if uid == "" || rv == "" {
			return errors.New("warm cascade requires an authoritative consumer identity")
		}
		if err := r.Client.Delete(ctx, m, client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
