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

package snapshotuse

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const WarmConsumerFinalizer = "sandbox.opensandbox.io/warm-consumer"

var warmSHA256Pattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ValidateWarmSnapshotBinding rejects partial ownership records. Binding is
// written atomically before side effects and retained until cleanup; silently
// treating an invalid record as unused would authorize premature collection.
func ValidateWarmSnapshotBinding(binding *sandboxv1alpha1.WarmSnapshotBinding) error {
	if binding == nil {
		return errors.New("warm snapshot binding is required")
	}
	for _, value := range []string{binding.SnapshotName, binding.SnapshotUID, binding.SourceNodeName, binding.RuntimeClassName} {
		if value == "" || strings.TrimSpace(value) != value {
			return errors.New("warm snapshot binding has an incomplete identity")
		}
	}
	if binding.SnapshotGeneration < 1 || binding.ArtifactSizeBytes < 1 || !warmSHA256Pattern.MatchString(binding.ManifestDigest) || !warmSHA256Pattern.MatchString(binding.ArtifactDigest) {
		return errors.New("warm snapshot binding has an invalid generation or artifact descriptor")
	}
	return nil
}

// WarmMappingUsesSnapshot includes previous operation ownership even after a
// mutable spec selects another source. A new generation also protects the
// requested source before the agent has bound it. Phase/finalizer absence does
// not prove that node effects have stopped, so neither relaxes this check.
func WarmMappingUsesSnapshot(mapping *sandboxv1alpha1.WarmMapping, snapshot *sandboxv1alpha1.SandboxSnapshot) (bool, error) {
	if mapping == nil || snapshot == nil || snapshot.UID == "" || snapshot.Namespace == "" || snapshot.Name == "" {
		return false, errors.New("warm consumer check requires mapping and snapshot identity")
	}
	if mapping.Namespace != snapshot.Namespace {
		return false, nil
	}
	binding := mapping.Status.Binding
	if binding == nil {
		status := mapping.Status
		if status.OperationGeneration != 0 || status.OperationID != "" || status.AgentPodUID != "" || status.NodeName != "" || status.ImageRef != "" || status.LeaseID != "" || status.SizeBytes != 0 || status.Phase == sandboxv1alpha1.WarmMappingPhaseReady || status.CleanupPending {
			return false, errors.New("warm operation evidence has no snapshot binding")
		}
	}
	if binding != nil {
		if err := ValidateWarmSnapshotBinding(binding); err != nil {
			return false, err
		}
		if binding.SnapshotUID == string(snapshot.UID) {
			return true, nil
		}
	}
	if mapping.Spec.SnapshotName != snapshot.Name {
		return false, nil
	}
	return binding == nil || binding.SnapshotName != mapping.Spec.SnapshotName || mapping.Status.OperationGeneration != mapping.Generation, nil
}

func hasWarmConsumers(ctx context.Context, reader client.Reader, snapshot *sandboxv1alpha1.SandboxSnapshot) (bool, error) {
	mappings := &sandboxv1alpha1.WarmMappingList{}
	if err := reader.List(ctx, mappings, client.InNamespace(snapshot.Namespace)); err != nil {
		return false, err
	}
	for i := range mappings.Items {
		used, err := WarmMappingUsesSnapshot(&mappings.Items[i], snapshot)
		if err != nil || used {
			return used, err
		}
	}
	return false, ctx.Err()
}

const WarmSnapshotUIDAnnotation = "sandbox.opensandbox.io/warm-snapshot-uid"
const WarmSnapshotGenerationAnnotation = "sandbox.opensandbox.io/warm-snapshot-generation"

// ValidateWarmRequestSource honors public admission identity across delayed claims.
// Internal CR callers without pins retain their existing name-based contract.
func ValidateWarmRequestSource(mapping *sandboxv1alpha1.WarmMapping, source *sandboxv1alpha1.SandboxSnapshot) error {
	uid, hasUID := mapping.Annotations[WarmSnapshotUIDAnnotation]
	generation, hasGeneration := mapping.Annotations[WarmSnapshotGenerationAnnotation]
	if !hasUID && !hasGeneration {
		return nil
	}
	if !hasUID || !hasGeneration || uid == "" || uid != string(source.UID) || generation != strconv.FormatInt(source.Generation, 10) {
		return errors.New("warm request source UID or generation changed after admission")
	}
	return nil
}
