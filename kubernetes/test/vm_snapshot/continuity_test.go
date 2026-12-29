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

package vm_snapshot

import "testing"

func TestContinuityRequiresMemoryOnlyNonce(t *testing.T) {
	for _, mutate := range []func(*Continuity){
		func(e *Continuity) { e.MemoryOnlyNonce = false },
		func(e *Continuity) { e.Before.Nonce = "" },
		func(e *Continuity) { e.Restored[0].Nonce = "cold-boot-nonce" },
		func(e *Continuity) { e.Restored[0].Counter = 0 },
		func(e *Continuity) {
			e.Restored[0].Counter = e.Before.Counter
			e.Restored[0].JournalCounter = e.Before.Counter
		},
		func(e *Continuity) { e.SourceAfter.Counter = e.Before.Counter },
		func(e *Continuity) { e.SourceAfter.Nonce = "restarted-source" },
		func(e *Continuity) { e.Restored[0].JournalCounter = 999 },
	} {
		e := completeEvidence().Continuity
		mutate(&e)
		if err := ValidateContinuity(e); err == nil {
			t.Fatal("cold start, disk nonce or inconsistent journal was accepted")
		}
	}
}

func TestContinuityRequiresIndependentHealthyPodsAndArchiveOnlyRestore(t *testing.T) {
	for _, mutate := range []func(*Continuity){
		func(e *Continuity) { e.Restored = e.Restored[:1] },
		func(e *Continuity) { e.Restored[0].Identity = e.Before.Identity },
		func(e *Continuity) { e.Restored[1].Identity.IP = e.Restored[0].Identity.IP },
		func(e *Continuity) { e.Restored[0].Identity.PodUID = "" },
		func(e *Continuity) { e.Restored[0].ExecdHealthy = false },
		func(e *Continuity) { e.Restored[1].AfterSourceDeletion = false },
		func(e *Continuity) { e.SourceAfter.Identity.PodUID = "replaced-source" },
	} {
		e := completeEvidence().Continuity
		mutate(&e)
		if err := ValidateContinuity(e); err == nil {
			t.Fatal("invalid restored Pod identity or missing archive-only proof was accepted")
		}
	}
}
