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

package algorithm

import "slices"

// PackedSchedule allocates pods to each sandbox in order, fully satisfying one before moving to the next.
// This is the default algorithm and provides the simplest packing strategy.
type PackedSchedule struct{}

func (p *PackedSchedule) Schedule(availablePods []string, allRequest []*SandboxRequest) *AllocAction {
	action := &AllocAction{
		ToAllocate:    make(map[string][]string),
		ToRelease:     make(map[string][]string),
		PodSupplement: int32(0),
	}

	for _, req := range allRequest {
		if len(req.ToRelease) > 0 {
			action.ToRelease[req.SandboxName] = req.ToRelease
		}

		need := req.PodSupplement
		if need <= 0 {
			continue
		}
		n := min(int(need), len(availablePods))
		chosen, rest := availablePods[:n:n], availablePods[n:]
		if len(req.CurReleased) > 0 {
			// The sandbox ignores a Pod it has handed back, so leave that one to the others.
			chosen, rest = nil, nil
			for _, pod := range availablePods {
				if int32(len(chosen)) < need && !slices.Contains(req.CurReleased, pod) {
					chosen = append(chosen, pod)
				} else {
					rest = append(rest, pod)
				}
			}
		}
		availablePods = rest
		if len(chosen) > 0 {
			action.ToAllocate[req.SandboxName] = chosen
		}
		action.PodSupplement += need - int32(len(chosen))
	}

	return action
}
