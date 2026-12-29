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
	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/noderuntime"
	"slices"
)

// NewRuntimeReporter uses the same loaded-runtime, CPU and file measurement
// as preparation. It does not import, publish or start a runtime artifact.
func (w *WarmAgent) NewRuntimeReporter(namespace, podName string) (*noderuntime.Reporter, error) {
	if w == nil || w.Checkpoint == nil {
		return nil, errors.New("runtime heartbeat requires checkpoint agent configuration")
	}
	a := w.Checkpoint
	if namespace == "" || podName == "" || a.NodeName == "" || a.AgentPodUID == "" || a.Client == nil || a.APIReader == nil || len(a.RuntimeClassAllowList) == 0 {
		return nil, errors.New("runtime heartbeat requires deployment namespace, Pod name/UID, node, API reader and RuntimeClasses")
	}
	classes := slices.Clone(a.RuntimeClassAllowList)
	return &noderuntime.Reporter{Client: a.Client, APIReader: a.APIReader, Namespace: namespace, PodName: podName, PodUID: a.AgentPodUID, NodeName: a.NodeName, RuntimeClasses: classes, Measure: func(ctx context.Context, class string) (*sandboxv1alpha1.RuntimeFingerprint, error) {
		if !slices.Contains(classes, class) {
			return nil, errors.New("runtime heartbeat class is not allowlisted")
		}
		measured, err := w.measureRuntime(ctx, class)
		if err != nil {
			return nil, err
		}
		return measured.Fingerprint, nil
	}}, nil
}
