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
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestNodeRuntimeReporterRequiresOwnerIdentity(t *testing.T) {
	for _, mode := range []string{"valid", "namespace", "pod-name", "pod-uid", "node", "classes", "reader"} {
		t.Run(mode, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
			a := &Agent{Client: c, APIReader: c, NodeName: "node-221", AgentPodUID: "pod-uid", RuntimeClassAllowList: []string{"kata-canary"}}
			namespace, podName := "runtime-system", "agent"
			switch mode {
			case "namespace":
				namespace = ""
			case "pod-name":
				podName = ""
			case "pod-uid":
				a.AgentPodUID = ""
			case "node":
				a.NodeName = ""
			case "classes":
				a.RuntimeClassAllowList = nil
			case "reader":
				a.APIReader = nil
			}
			r, err := (&WarmAgent{Checkpoint: a}).NewRuntimeReporter(namespace, podName)
			if mode != "valid" {
				require.Error(t, err)
				require.Nil(t, r)
				return
			}
			require.NoError(t, err)
			require.Equal(t, namespace, r.Namespace)
			require.Equal(t, podName, r.PodName)
			require.Equal(t, a.AgentPodUID, r.PodUID)
			require.NotNil(t, r.Measure)
			a.RuntimeClassAllowList[0] = "changed"
			require.Equal(t, []string{"kata-canary"}, r.RuntimeClasses)
		})
	}
}
