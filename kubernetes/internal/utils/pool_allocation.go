// Copyright 2025 The OpenSandbox Authors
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

package utils

import (
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

const AnnotationAllocationStatus = "sandbox.opensandbox.io/alloc-status"

type SandboxAllocation struct {
	Pods       []string `json:"pods"`
	PoolRef    string   `json:"poolRef"`
	Generation int64    `json:"generation"`
}

func ParseSandboxAllocation(obj metav1.Object) (SandboxAllocation, error) {
	var allocation SandboxAllocation
	if raw := obj.GetAnnotations()[AnnotationAllocationStatus]; raw != "" {
		err := json.Unmarshal([]byte(raw), &allocation)
		return allocation, err
	}
	return allocation, nil
}

// EffectivePoolRef keeps a committed allocation with its source pool. A
// cleared spec still detaches the sandbox during pause or resume. Legacy
// allocations use the spec until the controller has verified and backfilled
// their source.
func (allocation SandboxAllocation) EffectivePoolRef(requested string) string {
	if requested != "" && len(allocation.Pods) > 0 && allocation.PoolRef != "" && allocation.PoolRef != "*" {
		return allocation.PoolRef
	}
	return requested
}

func EffectivePoolRef(sandbox *sandboxv1alpha1.BatchSandbox) string {
	if sandbox.Spec.PoolRef == "" {
		return ""
	}
	allocation, err := ParseSandboxAllocation(sandbox)
	if err != nil {
		return sandbox.Spec.PoolRef
	}
	return allocation.EffectivePoolRef(sandbox.Spec.PoolRef)
}
