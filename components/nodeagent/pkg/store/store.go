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

// Package store provides the node-local Kubernetes identity and lifecycle view.
package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// Label and container-name selectors for OpenSandbox sandbox Pods. The
// Store tracks only Pods labeled with the sandbox ID, not assigned to a Pool,
// and carrying the sandbox container.
const (
	sandboxIDLabel = "opensandbox.io/id"
	poolNameLabel  = "sandbox.opensandbox.io/pool-name"
	containerName  = "sandbox"
)

// View is one Source's isolated window onto the node-local sandbox Pod cache:
// a stable snapshot list, lookups, change notifications, and per-Source
// release of terminated identities.
type View interface {
	List() []Resource
	GetByUID(string) (Resource, bool)
	Forget(string)
	Changes() <-chan struct{}
}

// Resource combines the stable identity exposed to the pipeline with the
// Kubernetes lifecycle state used only by the Store and Sources.
type Resource struct {
	api.Resource
	Terminated            bool
	Deleted               bool
	ContainerID           string
	ContainerRuntime      string
	ContainerRestartCount int32
}

// Store watches the node's OpenSandbox sandbox Pods through a shared
// informer and fans out per-Source views. A terminated Pod's identity is
// retained until every Source view has released it.
type Store struct {
	nodeName        string
	clusterID       string
	informer        cache.SharedIndexInformer
	registration    cache.ResourceEventHandlerRegistration
	registrationErr error
	beforeUpsert    func()

	mu               sync.RWMutex
	resources        map[string]Resource
	subscribers      map[string]*sourceView
	released         map[string]map[string]struct{}
	evictable        map[string]struct{}
	forcedTerminated map[string]struct{}
	watchFailedAt    time.Time
}

type sourceView struct {
	store   *Store
	source  string
	changes chan struct{}
}

// New builds the Pod Store for one node. Start must be called before views
// reflect cluster state.
func New(client kubernetes.Interface, nodeName, clusterID string) *Store {
	s := &Store{
		nodeName:         nodeName,
		clusterID:        clusterID,
		resources:        make(map[string]Resource),
		subscribers:      make(map[string]*sourceView),
		released:         make(map[string]map[string]struct{}),
		evictable:        make(map[string]struct{}),
		forcedTerminated: make(map[string]struct{}),
	}
	selector := fields.OneTermEqualSelector("spec.nodeName", nodeName).String()
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			options.FieldSelector = selector
			pods, err := client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, options)
			if err == nil {
				s.markWatchSuccessful()
			} else {
				s.markWatchFailed()
			}
			return pods, err
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			options.FieldSelector = selector
			watcher, err := client.CoreV1().Pods(metav1.NamespaceAll).Watch(ctx, options)
			if err != nil {
				s.markWatchFailed()
			} else {
				s.markWatchSuccessful()
			}
			return watcher, err
		},
	}
	s.informer = cache.NewSharedIndexInformer(lw, &corev1.Pod{}, 0, cache.Indexers{})
	registration, regErr := s.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { s.upsert(obj) },
		UpdateFunc: func(_, current any) { s.upsert(current) },
		DeleteFunc: s.deleted,
	})
	watchErr := s.informer.SetWatchErrorHandler(func(_ *cache.Reflector, _ error) { s.markWatchFailed() })
	s.registration = registration
	s.registrationErr = errors.Join(regErr, watchErr)
	return s
}

// Start launches the informer and waits for both the shared cache and the
// Store's own event handler registration to finish their initial sync.
func (s *Store) Start(ctx context.Context) error {
	if s.registrationErr != nil {
		return fmt.Errorf("register pod informer handlers: %w", s.registrationErr)
	}
	if s.registration == nil {
		return errors.New("pod event handler registration is nil")
	}
	go s.informer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), s.informer.HasSynced, s.registration.HasSynced) {
		return fmt.Errorf("pod informer did not sync")
	}
	return nil
}

// ForSource returns an isolated view of the shared Pod cache. Each Source gets
// its own change notification channel and must release terminated identities
// independently; one Source therefore cannot discard state still needed by
// another Source.
func (s *Store) ForSource(source string) (View, error) {
	if source == "" {
		return nil, errors.New("source name is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.subscribers[source]; exists {
		return nil, fmt.Errorf("source %q already has a Store view", source)
	}
	view := &sourceView{store: s, source: source, changes: make(chan struct{}, 1)}
	s.subscribers[source] = view
	return view, nil
}

// Stale reports whether the Pod watch has been failing for at least
// threshold, meaning the cache may lag reality.
func (s *Store) Stale(now time.Time, threshold time.Duration) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.watchFailedAt.IsZero() && now.Sub(s.watchFailedAt) >= threshold
}

func (s *Store) markWatchFailed() {
	s.mu.Lock()
	if s.watchFailedAt.IsZero() {
		s.watchFailedAt = time.Now()
	}
	s.mu.Unlock()
}

func (s *Store) markWatchSuccessful() {
	s.mu.Lock()
	s.watchFailedAt = time.Time{}
	s.mu.Unlock()
}

func (s *Store) forget(source, uid string) {
	s.mu.Lock()
	resource, ok := s.resources[uid]
	if ok && resource.Terminated {
		released := s.released[uid]
		if released == nil {
			released = make(map[string]struct{})
			s.released[uid] = released
		}
		released[source] = struct{}{}
		if _, canEvict := s.evictable[uid]; canEvict && s.allSubscribersReleasedLocked(uid) {
			s.evictLocked(uid)
		}
	}
	s.mu.Unlock()
}

func (s *Store) allSubscribersReleasedLocked(uid string) bool {
	if len(s.subscribers) == 0 {
		return false
	}
	released := s.released[uid]
	if len(released) < len(s.subscribers) {
		return false
	}
	for name := range s.subscribers {
		if _, ok := released[name]; !ok {
			return false
		}
	}
	return true
}

func (s *Store) evictLocked(uid string) {
	delete(s.resources, uid)
	delete(s.released, uid)
	delete(s.evictable, uid)
	delete(s.forcedTerminated, uid)
}

func (v *sourceView) List() []Resource {
	v.store.mu.RLock()
	defer v.store.mu.RUnlock()
	out := make([]Resource, 0, len(v.store.resources))
	for uid, resource := range v.store.resources {
		if _, released := v.store.released[uid][v.source]; released {
			continue
		}
		out = append(out, resource)
	}
	return out
}

func (v *sourceView) GetByUID(uid string) (Resource, bool) {
	v.store.mu.RLock()
	defer v.store.mu.RUnlock()
	if _, released := v.store.released[uid][v.source]; released {
		return Resource{}, false
	}
	resource, ok := v.store.resources[uid]
	return resource, ok
}

func (v *sourceView) Forget(uid string) { v.store.forget(v.source, uid) }

func (v *sourceView) Changes() <-chan struct{} { return v.changes }

func (s *Store) upsert(obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod.Spec.NodeName != s.nodeName {
		return
	}
	if s.beforeUpsert != nil {
		s.beforeUpsert()
	}
	sandboxID := pod.Labels[sandboxIDLabel]
	_, pooled := pod.Labels[poolNameLabel]
	containerSpec, hasSpec := findContainer(pod, containerName)
	if sandboxID == "" || pooled || !hasSpec {
		s.markTerminated(string(pod.UID), false)
		return
	}
	status, hasStatus := findContainerStatus(pod, containerName)
	runtimeName, containerID, restartCount := parseContainerStatus(status)
	terminated := isSandboxTerminated(pod, containerSpec, status, hasStatus, containerID)
	resource := Resource{
		Resource: api.Resource{
			SandboxID:   sandboxID,
			ClusterName: s.clusterID,
			Namespace:   pod.Namespace,
			PodName:     pod.Name,
			PodUID:      string(pod.UID),
			NodeName:    pod.Spec.NodeName,
			Container:   containerName,
		},
		Terminated:            terminated,
		Deleted:               false,
		ContainerRuntime:      runtimeName,
		ContainerID:           containerID,
		ContainerRestartCount: restartCount,
	}
	s.mu.Lock()
	delete(s.evictable, resource.PodUID)
	if previous, exists := s.resources[resource.PodUID]; exists && previous.SandboxID != resource.SandboxID {
		previous.Terminated = true
		previous.Deleted = false
		s.resources[resource.PodUID] = previous
		s.forcedTerminated[resource.PodUID] = struct{}{}
	} else {
		if _, forced := s.forcedTerminated[resource.PodUID]; forced || (exists && previous.Terminated) {
			resource.Terminated = true
		}
		if exists && resource.Terminated && resource.ContainerID == "" && previous.ContainerID != "" {
			resource.ContainerRuntime = previous.ContainerRuntime
			resource.ContainerID = previous.ContainerID
			resource.ContainerRestartCount = previous.ContainerRestartCount
		}
		s.resources[resource.PodUID] = resource
		if !resource.Terminated {
			delete(s.released, resource.PodUID)
		}
	}
	s.mu.Unlock()
	s.notify()
}

func (s *Store) deleted(obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		if tombstone, tombstoneOK := obj.(cache.DeletedFinalStateUnknown); tombstoneOK {
			pod, ok = tombstone.Obj.(*corev1.Pod)
		}
	}
	if ok {
		s.markTerminated(string(pod.UID), true)
	}
}

func (s *Store) markTerminated(uid string, fromDelete bool) {
	s.mu.Lock()
	resource, ok := s.resources[uid]
	notify := false
	if ok {
		resource.Terminated = true
		if fromDelete {
			resource.Deleted = true
			s.evictable[uid] = struct{}{}
		}
		s.forcedTerminated[uid] = struct{}{}
		s.resources[uid] = resource
		if _, canEvict := s.evictable[uid]; canEvict && s.allSubscribersReleasedLocked(uid) {
			s.evictLocked(uid)
		} else {
			notify = true
		}
	}
	s.mu.Unlock()
	if notify {
		s.notify()
	}
}

func (s *Store) notify() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, subscriber := range s.subscribers {
		select {
		case subscriber.changes <- struct{}{}:
		default:
		}
	}
}

func findContainer(pod *corev1.Pod, name string) (corev1.Container, bool) {
	for _, container := range pod.Spec.Containers {
		if container.Name == name {
			return container, true
		}
	}
	return corev1.Container{}, false
}

func findContainerStatus(pod *corev1.Pod, name string) (corev1.ContainerStatus, bool) {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == name {
			return status, true
		}
	}
	return corev1.ContainerStatus{}, false
}

func parseContainerStatus(status corev1.ContainerStatus) (runtimeName, containerID string, restartCount int32) {
	runtimeName, containerID, _ = strings.Cut(status.ContainerID, "://")
	if containerID == "" {
		runtimeName = ""
	}
	return runtimeName, containerID, status.RestartCount
}

func isSandboxTerminated(pod *corev1.Pod, container corev1.Container, status corev1.ContainerStatus, hasStatus bool, containerID string) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}
	if hasStatus && status.State.Terminated != nil {
		if pod.DeletionTimestamp == nil && willSandboxContainerRestart(pod, container, status.State.Terminated.ExitCode) {
			return false
		}
		return true
	}
	if pod.DeletionTimestamp != nil {
		if hasStatus && status.State.Waiting != nil {
			return true
		}
		if status.State.Running == nil && containerID == "" {
			return true
		}
	}
	return false
}

func willSandboxContainerRestart(pod *corev1.Pod, container corev1.Container, exitCode int32) bool {
	for _, rule := range container.RestartPolicyRules {
		if matchesExitCodeRule(rule.ExitCodes, exitCode) {
			return rule.Action == corev1.ContainerRestartRuleActionRestart
		}
	}
	policy := pod.Spec.RestartPolicy
	if container.RestartPolicy != nil && *container.RestartPolicy != "" {
		policy = corev1.RestartPolicy(*container.RestartPolicy)
	}
	switch policy {
	case corev1.RestartPolicyAlways:
		return true
	case corev1.RestartPolicyOnFailure:
		return exitCode != 0
	default:
		return false
	}
}

func matchesExitCodeRule(cond *corev1.ContainerRestartRuleOnExitCodes, exitCode int32) bool {
	if cond == nil {
		return false
	}
	switch cond.Operator {
	case corev1.ContainerRestartRuleOnExitCodesOpIn:
		return slices.Contains(cond.Values, exitCode)
	case corev1.ContainerRestartRuleOnExitCodesOpNotIn:
		return !slices.Contains(cond.Values, exitCode)
	default:
		return false
	}
}
