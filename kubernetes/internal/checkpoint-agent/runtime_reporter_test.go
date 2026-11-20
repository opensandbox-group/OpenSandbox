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
