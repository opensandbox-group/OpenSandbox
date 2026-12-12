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

package watch

import "sync"

// Budget bounds the directories watched across all watchers, so watches
// leave the workload most of the kernel's inotify budget.
type Budget struct {
	mu    sync.Mutex
	used  int
	limit int
}

// NewBudget returns a budget of limit directories.
func NewBudget(limit int) *Budget {
	return &Budget{limit: limit}
}

// Reserve takes n directories from the budget, or nothing if fewer are left.
func (b *Budget) Reserve(n int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+n > b.limit {
		return false
	}
	b.used += n
	return true
}

// Release returns n directories to the budget.
func (b *Budget) Release(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
}
