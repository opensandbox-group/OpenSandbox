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
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

const RestoreConsumerBindingAnnotation = "sandbox.opensandbox.io/restore-consumer-binding"

type RestoreConsumerBinding struct {
	SnapshotName       string `json:"snapshotName"`
	SnapshotUID        string `json:"snapshotUID"`
	SnapshotGeneration int64  `json:"snapshotGeneration"`
}

func ReadRestoreConsumerBinding(request *sandboxv1alpha1.BatchSandbox) (*RestoreConsumerBinding, error) {
	if request == nil {
		return nil, errors.New("restore consumer request is required")
	}
	raw := request.Annotations[RestoreConsumerBindingAnnotation]
	if raw == "" {
		return nil, nil
	}
	if len(raw) > 4096 {
		return nil, errors.New("restore consumer binding exceeds size limit")
	}
	var binding RestoreConsumerBinding
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&binding) != nil || decoder.Decode(new(interface{})) != io.EOF || binding.SnapshotName == "" || binding.SnapshotUID == "" || binding.SnapshotGeneration <= 0 {
		return nil, errors.New("restore consumer binding is invalid")
	}
	return &binding, nil
}

// SealRestoreConsumerBinding retains the original source even if mutable spec
// or accepted-identity annotations are later changed. It cannot retarget an
// existing consumer to another snapshot or generation.
func SealRestoreConsumerBinding(request *sandboxv1alpha1.BatchSandbox) (bool, error) {
	old, err := ReadRestoreConsumerBinding(request)
	if err != nil {
		return false, err
	}
	generation, parseErr := strconv.ParseInt(request.Annotations["sandbox.opensandbox.io/restore-snapshot-generation"], 10, 64)
	want := RestoreConsumerBinding{SnapshotName: request.Spec.RestoreFromSnapshot, SnapshotUID: request.Annotations[RestoreSnapshotUIDAnnotation], SnapshotGeneration: generation}
	if old != nil {
		if parseErr != nil || *old != want {
			return false, errors.New("restore consumer binding cannot be retargeted")
		}
		return false, nil
	}
	// Invalid accepted identities are rejected by the existing snapshot gate,
	// before runtime effects. Their unbound requests still block by name.
	if parseErr != nil || generation <= 0 || want.SnapshotUID == "" || want.SnapshotName == "" {
		return false, nil
	}
	raw, err := json.Marshal(want)
	if err != nil {
		return false, err
	}
	if request.Annotations == nil {
		request.Annotations = map[string]string{}
	}
	request.Annotations[RestoreConsumerBindingAnnotation] = string(raw)
	return true, nil
}
