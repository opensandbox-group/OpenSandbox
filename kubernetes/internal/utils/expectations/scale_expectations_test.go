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

package expectations

import (
	"testing"
	"time"
)

func TestScale(t *testing.T) {
	e := NewScaleExpectations()
	controllerKey01 := "default/cs01"
	controllerKey02 := "default/cs02"
	pod01 := "pod01"
	pod02 := "pod02"

	e.ExpectScale(controllerKey01, Create, pod01)
	e.ExpectScale(controllerKey01, Create, pod02)
	e.ExpectScale(controllerKey01, Delete, pod01)
	if ok, _, _ := e.SatisfiedExpectations(controllerKey01); ok {
		t.Fatalf("expected not satisfied")
	}

	e.ObserveScale(controllerKey01, Create, pod02)
	e.ObserveScale(controllerKey01, Create, pod01)
	if ok, _, _ := e.SatisfiedExpectations(controllerKey01); ok {
		t.Fatalf("expected not satisfied")
	}

	e.ObserveScale(controllerKey02, Delete, pod01)
	if ok, _, _ := e.SatisfiedExpectations(controllerKey01); ok {
		t.Fatalf("expected not satisfied")
	}

	e.ObserveScale(controllerKey01, Delete, pod01)
	if ok, _, _ := e.SatisfiedExpectations(controllerKey01); !ok {
		t.Fatalf("expected satisfied")
	}
}

func TestScaleActionTimeoutDoesNotExpireNewCreates(t *testing.T) {
	e := NewScaleExpectations().(*realScaleExpectations)
	key := "default/pool"
	e.ExpectScale(key, Delete, "terminating")
	e.SatisfiedExpectationsForAction(key, Delete)
	e.controllerCache[key].actionUnsatisfiedTimestamps[Delete] = time.Now().Add(-ExpectationTimeout)
	e.ExpectScale(key, Create, "new")
	if ok, age, names := e.SatisfiedExpectationsForAction(key, Create); ok || age >= ExpectationTimeout || len(names) != 1 {
		t.Fatalf("new create inherited old delete timeout: %v %v %v", ok, age, names)
	}
	if ok, age, _ := e.SatisfiedExpectationsForAction(key, Delete); ok || age < ExpectationTimeout {
		t.Fatal("delete should retain its own timeout")
	}
	e.ObserveScale(key, Delete, "terminating")
	if ok, _, _ := e.SatisfiedExpectationsForAction(key, Create); ok {
		t.Fatal("observing deletion must not clear creation")
	}
	e.ObserveScale(key, Create, "new")
	e.ExpectScale(key, Create, "next")
	if ok, age, _ := e.SatisfiedExpectationsForAction(key, Create); ok || age >= ExpectationTimeout {
		t.Fatal("new create batch must start a new timeout")
	}
}
