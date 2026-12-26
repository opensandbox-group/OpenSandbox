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

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestStoreFiltersAndRetainsIdentity(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	view, err := s.ForSource("test")
	if err != nil {
		t.Fatal(err)
	}
	s.upsert(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team-a", UID: types.UID("u1"), Labels: map[string]string{sandboxIDLabel: "sb-1"}}, Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: containerName}}}})
	s.upsert(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "team-a", UID: types.UID("u2"), Labels: map[string]string{sandboxIDLabel: "sb-2", poolNameLabel: "pool-a"}}, Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: containerName}}}})
	got := view.List()
	if len(got) != 1 || got[0].SandboxID != "sb-1" {
		t.Fatalf("resources=%+v", got)
	}
	s.deleted(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("u1")}})
	resource, ok := view.GetByUID("u1")
	if !ok || !resource.Terminated {
		t.Fatalf("deleted identity was not retained: %+v", resource)
	}
}

func TestStoreExposesSandboxContainerRuntimeIdentity(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	view, err := s.ForSource("syscalls")
	if err != nil {
		t.Fatal(err)
	}
	s.upsert(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team-a", UID: types.UID("u1"), Labels: map[string]string{sandboxIDLabel: "sb-1"}},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: containerName}},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:         containerName,
			ContainerID:  "containerd://0123456789abcdef",
			RestartCount: 3,
		}}},
	})

	resource, found := view.GetByUID("u1")
	if !found {
		t.Fatal("sandbox resource was not stored")
	}
	if resource.ContainerRuntime != "containerd" || resource.ContainerID != "0123456789abcdef" || resource.ContainerRestartCount != 3 {
		t.Fatalf("runtime identity=%+v", resource)
	}
}

func TestStoreStaleOnlyAfterThresholdAndClearsOnRelist(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	s.markWatchFailed()
	if s.Stale(time.Now(), time.Hour) {
		t.Fatal("watch became stale before threshold")
	}
	if !s.Stale(time.Now().Add(2*time.Hour), time.Hour) {
		t.Fatal("watch did not become stale after threshold")
	}
	s.markWatchSuccessful()
	if s.Stale(time.Now().Add(2*time.Hour), time.Hour) {
		t.Fatal("successful relist did not clear stale state")
	}
}

func TestStoreForgetsOnlyTerminatedIdentity(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	view, err := s.ForSource("container-logs")
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team-a", UID: types.UID("u1"), Labels: map[string]string{sandboxIDLabel: "sb-1"}}, Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: containerName}}}}
	s.upsert(pod)
	view.Forget("u1")
	if _, found := view.GetByUID("u1"); !found {
		t.Fatal("active identity was forgotten")
	}
	s.deleted(pod)
	view.Forget("u1")
	if storeContains(s, "u1") {
		t.Fatal("terminated identity was retained")
	}
}

func runningPod(uid, rv string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team-a", UID: types.UID(uid), ResourceVersion: rv, Labels: map[string]string{sandboxIDLabel: "sb-1"}},
		Spec:       corev1.PodSpec{NodeName: "node-1", RestartPolicy: corev1.RestartPolicyAlways, Containers: []corev1.Container{{Name: containerName}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        containerName,
				ContainerID: "containerd://cid-" + uid,
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
}

func waitForPod(t *testing.T, s *Store, uid string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !storeContains(s, uid) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for Pod %s", uid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStoreRetainsDeletedPodUntilFirstSourceSubscribes(t *testing.T) {
	pod := runningPod("u1", "1")
	client := fake.NewSimpleClientset(pod)
	w := watch.NewRaceFreeFake()
	client.PrependWatchReactor("pods", ktesting.DefaultWatchReactor(w, nil))
	s := New(client, "node-1", "prod-a")
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.Delete(pod)
	next := runningPod("u2", "2")
	next.Name = "next"
	w.Add(next)
	waitForPod(t, s, "u2") // The same handler has processed the preceding delete.
	view, err := s.ForSource("container-logs")
	if err != nil {
		t.Fatal(err)
	}
	if got, found := view.GetByUID("u1"); !found || !got.Terminated || got.ContainerID != "cid-u1" {
		t.Fatalf("deleted Pod at subscription: %+v found=%t", got, found)
	}
	view.Forget("u1")
	if storeContains(s, "u1") {
		t.Fatal("released Pod was not evicted")
	}
}

func TestStoreEvictsReplacedPodOnRelist(t *testing.T) {
	for _, timing := range []string{"before", "after"} {
		t.Run(timing, func(t *testing.T) {
			old := runningPod("u1", "1")
			old.Status.Phase = corev1.PodSucceeded
			old.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
			client := fake.NewSimpleClientset(old)
			w := watch.NewRaceFreeFake()
			client.PrependWatchReactor("pods", func(ktesting.Action) (bool, watch.Interface, error) {
				return !w.IsStopped(), w, nil
			})
			s := New(client, "node-1", "prod-a")
			view, err := s.ForSource("syscalls")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got, found := view.GetByUID("u1"); !found || !got.Terminated {
				t.Fatalf("initial Pod: %+v found=%t", got, found)
			}
			if timing == "before" {
				view.Forget("u1")
			}
			// The detached watch misses both events. Relisting the same key delivers Update(old, new).
			pods := client.CoreV1().Pods(old.Namespace)
			if err := pods.Delete(t.Context(), old.Name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := pods.Create(t.Context(), runningPod("u2", "2"), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			w.Error(&metav1.Status{Status: metav1.StatusFailure, Code: 410, Reason: metav1.StatusReasonExpired})
			waitForPod(t, s, "u2")
			if timing == "after" {
				if got, found := view.GetByUID("u1"); !found || !got.Terminated {
					t.Fatalf("replaced Pod before release: %+v found=%t", got, found)
				}
				view.Forget("u1")
			}
			if got, found := view.GetByUID("u2"); !found || got.Terminated || len(view.List()) != 1 {
				t.Fatalf("replacement Pod: %+v found=%t", got, found)
			}
			s.mu.RLock()
			defer s.mu.RUnlock()
			_, stored := s.resources["u1"]
			_, released := s.released["u1"]
			if stored || released {
				t.Fatalf("replaced Pod leaked: stored=%t released=%t", stored, released)
			}
		})
	}
}

func TestStoreBroadcastsChangesAndWaitsForEverySourceRelease(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	first, err := s.ForSource("first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.ForSource("second")
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team-a", UID: types.UID("u1"), Labels: map[string]string{sandboxIDLabel: "sb-1"}},
		Spec:       corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: containerName}}},
	}
	s.upsert(pod)
	for name, changes := range map[string]<-chan struct{}{"first": first.Changes(), "second": second.Changes()} {
		select {
		case <-changes:
		default:
			t.Fatalf("%s Source did not receive the Pod change", name)
		}
	}

	s.deleted(pod)
	first.Forget("u1")
	first.Forget("u1")
	if _, found := first.GetByUID("u1"); found || len(first.List()) != 0 {
		t.Fatal("Source still observed an identity it had released")
	}
	if _, found := second.GetByUID("u1"); !found || len(second.List()) != 1 {
		t.Fatal("one Source hid another Source's retained identity")
	}
	if !storeContains(s, "u1") {
		t.Fatal("one Source released another Source's retained identity")
	}
	second.Forget("u1")
	if storeContains(s, "u1") {
		t.Fatal("terminated identity remained after every Source released it")
	}
}

func storeContains(s *Store, uid string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, found := s.resources[uid]
	return found
}

func TestStoreRejectsInvalidSourceViews(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	if _, err := s.ForSource(""); err == nil {
		t.Fatal("ForSource() accepted an empty Source name")
	}
	if _, err := s.ForSource("source"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ForSource("source"); err == nil {
		t.Fatal("ForSource() accepted a duplicate Source")
	}
}

func TestStoreStartWaitsForEventHandlerRegistrationSync(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "live-sandbox",
			Namespace: "team-a",
			UID:       types.UID("u-sync"),
			Labels:    map[string]string{sandboxIDLabel: "sb-sync"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: containerName}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        containerName,
				ContainerID: "containerd://cid-sync",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	client := fake.NewSimpleClientset(pod)
	s := New(client, "node-1", "prod-a")
	view, err := s.ForSource("syscalls")
	if err != nil {
		t.Fatal(err)
	}

	if err := s.informer.RemoveEventHandler(s.registration); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	enteredUpsert := make(chan struct{})
	releaseUpsert := make(chan struct{})
	s.registration, err = s.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			close(enteredUpsert)
			select {
			case <-releaseUpsert:
				s.upsert(obj)
			case <-ctx.Done():
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() {
		startDone <- s.Start(ctx)
	}()

	select {
	case <-enteredUpsert:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial Pod AddFunc")
	}

	deadline := time.Now().Add(2 * time.Second)
	for !s.informer.HasSynced() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !s.informer.HasSynced() {
		t.Fatal("informer cache did not become synced while event handler was blocked")
	}
	if s.registration.HasSynced() {
		t.Fatal("event handler registration reported synced before upsert completed")
	}

	select {
	case err := <-startDone:
		t.Fatalf("Start() returned early (%v) before event handler populated resources", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(releaseUpsert)
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start() failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Start() after releasing upsert")
	}

	got, found := view.GetByUID("u-sync")
	if !found || got.SandboxID != "sb-sync" || got.Terminated || got.ContainerID != "cid-sync" {
		t.Fatalf("resource after Start()=%+v found=%t", got, found)
	}
}

func TestStoreStartReportsRegistrationAndContextErrors(t *testing.T) {
	t.Run("registration error", func(t *testing.T) {
		s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
		s.registrationErr = errors.New("boom")
		if err := s.Start(context.Background()); err == nil {
			t.Fatal("expected registration error from Start()")
		}
	})
	t.Run("nil registration", func(t *testing.T) {
		s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
		s.registration = nil
		if err := s.Start(context.Background()); err == nil {
			t.Fatal("expected nil registration error from Start()")
		}
	})
	t.Run("canceled context", func(t *testing.T) {
		s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.Start(ctx); err == nil {
			t.Fatal("expected Start() to fail when context is canceled")
		}
	})
}

func TestStoreDoesNotReviveReleasedStreamDuringDeletion(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	view, err := s.ForSource("syscalls")
	if err != nil {
		t.Fatal(err)
	}
	logs, err := s.ForSource("container-logs")
	if err != nil {
		t.Fatal(err)
	}
	pod := runningPod("u1", "1")
	s.upsert(pod)
	if got, found := view.GetByUID("u1"); !found || got.Terminated {
		t.Fatalf("initial running container: %+v found=%t", got, found)
	}
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	status := &pod.Status.ContainerStatuses[0]
	status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	s.upsert(pod)
	if got, found := view.GetByUID("u1"); !found || !got.Terminated || got.ContainerID != "cid-u1" {
		t.Fatalf("deleting Pod in CrashLoopBackOff was not marked terminated: %+v found=%t", got, found)
	}
	view.Forget("u1")
	assertReleased := func() {
		t.Helper()
		if _, found := view.GetByUID("u1"); found || len(view.List()) != 0 {
			t.Error("released stream became visible to syscalls")
		}
		if got, found := logs.GetByUID("u1"); !found || !got.Terminated {
			t.Errorf("container-logs lost terminal state: %+v found=%t", got, found)
		}
	}
	assertReleased()
	status.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	status.ContainerID = "containerd://cid-new"
	status.RestartCount++
	s.upsert(pod)
	assertReleased()
	status.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	s.upsert(pod)
	assertReleased()
	s.deleted(pod)
	status.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	s.upsert(pod)
	assertReleased()
	logs.Forget("u1")
	if storeContains(s, "u1") {
		t.Fatal("late update prevented eviction after release")
	}
}

func TestStoreDeletionTimestampGracePeriodAndContainerStates(t *testing.T) {
	now := metav1.Now()
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	view, err := s.ForSource("syscalls")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Deleting Pod whose sandbox container is still actively running preStop / grace period.
	runningDeleting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "graceful",
			Namespace:         "team-a",
			UID:               types.UID("u-grace"),
			DeletionTimestamp: &now,
			Labels:            map[string]string{sandboxIDLabel: "sb-grace"},
		},
		Spec: corev1.PodSpec{
			NodeName:      "node-1",
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: containerName}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        containerName,
				ContainerID: "containerd://cid-grace",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	s.upsert(runningDeleting)
	got, found := view.GetByUID("u-grace")
	if !found || got.Terminated || got.ContainerID != "cid-grace" {
		t.Fatalf("deleting Pod with running container marked terminated early: %+v found=%t", got, found)
	}

	// 2. Sandbox container finishes shutdown (State.Terminated != nil) while sidecar keeps PodRunning.
	terminatedDeleting := runningDeleting.DeepCopy()
	terminatedDeleting.Status.ContainerStatuses[0].State = corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
	}
	s.upsert(terminatedDeleting)
	got, found = view.GetByUID("u-grace")
	if !found || !got.Terminated || got.ContainerID != "cid-grace" {
		t.Fatalf("deleting Pod with terminated container was not marked terminated: %+v found=%t", got, found)
	}

	// 3. Deleting Pod whose sandbox container never started (no ContainerID, not running).
	unstartedDeleting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "unstarted",
			Namespace:         "team-a",
			UID:               types.UID("u-unstarted"),
			DeletionTimestamp: &now,
			Labels:            map[string]string{sandboxIDLabel: "sb-unstarted"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: containerName}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  containerName,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
			}},
		},
	}
	s.upsert(unstartedDeleting)
	got, found = view.GetByUID("u-unstarted")
	if !found || !got.Terminated || got.ContainerID != "" {
		t.Fatalf("deleting Pod with unstarted container was not marked terminated: %+v found=%t", got, found)
	}

	// 4. Non-deleting Pod with RestartPolicyAlways and transient State.Terminated stays active for restart.
	restarting := runningPod("u-restart", "1")
	status := &restarting.Status.ContainerStatuses[0]
	status.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
	s.upsert(restarting)
	got, found = view.GetByUID("u-restart")
	if !found || got.Terminated {
		t.Fatalf("restarting container marked terminated prematurely: %+v found=%t", got, found)
	}
	status.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	status.ContainerID = "containerd://cid-new"
	status.RestartCount++
	s.upsert(restarting)
	if got, found = view.GetByUID("u-restart"); !found || got.Terminated || got.ContainerID != "cid-new" || got.ContainerRestartCount != 1 {
		t.Fatalf("restarted container was not visible: %+v found=%t", got, found)
	}

	// 5. Per-container RestartPolicy and RestartPolicyRules override Pod RestartPolicyNever.
	containerAlways := corev1.ContainerRestartPolicyAlways
	overrideAlways := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "override-always",
			Namespace: "team-a",
			UID:       types.UID("u-override-always"),
			Labels:    map[string]string{sandboxIDLabel: "sb-override-always"},
		},
		Spec: corev1.PodSpec{
			NodeName:      "node-1",
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:          containerName,
				RestartPolicy: &containerAlways,
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        containerName,
				ContainerID: "containerd://cid-ov0",
				State:       corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}},
		},
	}
	s.upsert(overrideAlways)
	if got, found = view.GetByUID("u-override-always"); !found || got.Terminated {
		t.Fatalf("container-level RestartPolicy=Always marked terminated prematurely: %+v found=%t", got, found)
	}

	containerNever := corev1.ContainerRestartPolicyNever
	ruleRestart42 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rule-restart",
			Namespace: "team-a",
			UID:       types.UID("u-rule-42"),
			Labels:    map[string]string{sandboxIDLabel: "sb-rule-42"},
		},
		Spec: corev1.PodSpec{
			NodeName:      "node-1",
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:          containerName,
				RestartPolicy: &containerNever,
				RestartPolicyRules: []corev1.ContainerRestartRule{{
					Action: corev1.ContainerRestartRuleActionRestart,
					ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
						Operator: corev1.ContainerRestartRuleOnExitCodesOpIn,
						Values:   []int32{42},
					},
				}},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        containerName,
				ContainerID: "containerd://cid-rule0",
				State:       corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 42}},
			}},
		},
	}
	s.upsert(ruleRestart42)
	if got, found = view.GetByUID("u-rule-42"); !found || got.Terminated {
		t.Fatalf("matching RestartPolicyRule exitCode=42 marked terminated prematurely: %+v found=%t", got, found)
	}
	// ExitCode 1 does not match the rule and falls through to containerNever -> terminated.
	ruleExit1 := ruleRestart42.DeepCopy()
	ruleExit1.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1
	s.upsert(ruleExit1)
	if got, found = view.GetByUID("u-rule-42"); !found || !got.Terminated {
		t.Fatalf("non-matching RestartPolicyRule exitCode=1 did not terminate: %+v found=%t", got, found)
	}
}

func TestSandboxContainerRestartExitCodes(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyOnFailure}}
	container := corev1.Container{Name: containerName}
	if willSandboxContainerRestart(pod, container, 0) || !willSandboxContainerRestart(pod, container, 1) {
		t.Fatal("OnFailure should restart only for a nonzero exit code")
	}

	never := corev1.ContainerRestartPolicyNever
	container.RestartPolicy = &never
	container.RestartPolicyRules = []corev1.ContainerRestartRule{{
		Action: corev1.ContainerRestartRuleActionRestart,
		ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
			Operator: corev1.ContainerRestartRuleOnExitCodesOpNotIn,
			Values:   []int32{42},
		},
	}}
	if !willSandboxContainerRestart(pod, container, 0) {
		t.Fatal("NotIn rule did not restart for exit code 0")
	}
	if willSandboxContainerRestart(pod, container, 42) {
		t.Fatal("excluded exit code 42 did not fall back to the container's Never policy")
	}
}

func TestStoreDoesNotResurrectForgottenPodOnRelistOrTombstone(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "node-1", "prod-a")
	view, err := s.ForSource("syscalls")
	if err != nil {
		t.Fatal(err)
	}
	succeededPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "done",
			Namespace: "team-a",
			UID:       types.UID("u-done"),
			Labels:    map[string]string{sandboxIDLabel: "sb-done"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: containerName}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        containerName,
				ContainerID: "containerd://cid-done",
				State:       corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}},
		},
	}
	s.upsert(succeededPod)
	view.Forget("u-done")
	if _, found := view.GetByUID("u-done"); found {
		t.Fatal("forgotten succeeded Pod remained visible")
	}
	// Simulate informer relist while Succeeded Pod still exists in API server.
	s.upsert(succeededPod)
	if _, found := view.GetByUID("u-done"); found || len(view.List()) != 0 {
		t.Fatal("informer relist resurrected already-forgotten Succeeded Pod")
	}
	// Once deleted via tombstone, internal state is evicted completely.
	s.deleted(cache.DeletedFinalStateUnknown{Key: "team-a/done", Obj: succeededPod})
	if storeContains(s, "u-done") {
		t.Fatal("tombstone delete did not evict fully-released Pod")
	}
}
