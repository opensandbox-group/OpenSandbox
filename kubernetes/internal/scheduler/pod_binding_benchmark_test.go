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

package scheduler

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func BenchmarkPodBindingValidation(b *testing.B) {
	for _, scenario := range []struct {
		name         string
		podCount     int
		bindingCount int
	}{
		{name: "10", podCount: 10, bindingCount: 10},
		{name: "100", podCount: 100, bindingCount: 100},
		{name: "1000", podCount: 1000, bindingCount: 1000},
		{name: "1000pods-10bindings", podCount: 1000, bindingCount: 10},
	} {
		b.Run(scenario.name, func(b *testing.B) {
			pods := make([]*corev1.Pod, scenario.podCount)
			for i := range pods {
				pods[i] = &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("pod-%04d", i),
						UID:  types.UID(fmt.Sprintf("uid-%04d", i)),
					},
					Status: corev1.PodStatus{PodIP: fmt.Sprintf("10.0.%d.%d", i/254, i%254+1)},
				}
			}

			nodes := make([]*taskNode, scenario.bindingCount)
			stride := len(pods) / len(nodes)
			for i := range nodes {
				// Use each group's midpoint so sparse bindings span the snapshot.
				pod := pods[i*stride+stride/2]
				nodes[i] = &taskNode{PodName: pod.Name, PodUID: pod.UID, IP: pod.Status.PodIP}
			}

			// Each round validates all bindings during both collection and dispatch.
			b.Run("scan", func(b *testing.B) {
				for b.Loop() {
					for range 2 {
						for _, node := range nodes {
							if !scanPodBinding(pods, node) {
								b.Fatalf("missing binding for %q", node.PodName)
							}
						}
					}
				}
			})
			b.Run("index", func(b *testing.B) {
				for b.Loop() {
					bindings := indexPodBindings(pods)
					for range 2 {
						for _, node := range nodes {
							if !bindings.contains(node) {
								b.Fatalf("missing binding for %q", node.PodName)
							}
						}
					}
				}
			})
		})
	}
}

func scanPodBinding(pods []*corev1.Pod, node *taskNode) bool {
	for _, pod := range pods {
		if pod.Name == node.PodName && pod.UID == node.PodUID && pod.Status.PodIP == node.IP && hasTaskEndpoint(pod) {
			return true
		}
	}
	return false
}
