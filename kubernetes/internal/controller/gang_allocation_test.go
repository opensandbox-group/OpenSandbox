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

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
)

func TestGangAllocationDeferredDemandScalesPool(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	now := time.Now()
	pods := []*corev1.Pod{
		stabilityTestPod("idle-1", true, now),
		stabilityTestPod("idle-2", true, now),
	}
	r := stabilityTestReconciler(t, pods[0], pods[1])
	pool := finishedTestPool(t, intstr.FromString("100%"))

	const replicas int32 = 4
	const minAvailable int32 = 4
	action := (&algorithm.PackedSchedule{}).Schedule([]string{"idle-1", "idle-2"}, []*algorithm.SandboxRequest{{
		SandboxName:   "gang",
		PodSupplement: replicas,
		MinAvailable:  minAvailable,
	}})
	require.Empty(t, action.ToAllocate["gang"])
	require.Equal(t, replicas, action.PodSupplement)

	if _, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods:         pods,
		totalPodCnt:  int32(len(pods)),
		allocatedCnt: 0,
		supplyCnt:    action.PodSupplement,
		idlePods:     []string{"idle-1", "idle-2"},
	}); err != nil {
		t.Fatal(err)
	}

	var podList corev1.PodList
	require.NoError(t, r.List(context.Background(), &podList))
	require.Len(t, podList.Items, 4, "deferred gang demand should scale the pool to four pods")
}

func TestGangAllocationStartsOncePoolReachesMinAvailable(t *testing.T) {
	available := []string{"pod-1", "pod-2", "pod-3", "pod-4"}
	action := (&algorithm.PackedSchedule{}).Schedule(available, []*algorithm.SandboxRequest{{
		SandboxName:   "gang",
		PodSupplement: 4,
		MinAvailable:  4,
	}})
	require.ElementsMatch(t, available, action.ToAllocate["gang"])
	require.Zero(t, action.PodSupplement)
}
