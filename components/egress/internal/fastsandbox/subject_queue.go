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

package fastsandbox

import (
	"container/list"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
)

// One queued installation per subject. Lifecycle commands keep their FIFO
// positions even when a queued installation is replaced or retired.
type subjectIntentQueue struct {
	fifo     list.List
	installs map[subject.Subject]*list.Element
}

func (q *subjectIntentQueue) push(intent fastSandboxSubjectIntent) {
	entry := q.fifo.PushBack(&intent)
	if intent.snapshot != nil {
		if q.installs == nil {
			q.installs = make(map[subject.Subject]*list.Element)
		}
		q.installs[intent.subj] = entry
	}
}

func (q *subjectIntentQueue) remove(entry *list.Element) fastSandboxSubjectIntent {
	intent := q.fifo.Remove(entry).(*fastSandboxSubjectIntent)
	if intent.snapshot != nil {
		delete(q.installs, intent.subj)
	}
	return *intent
}
