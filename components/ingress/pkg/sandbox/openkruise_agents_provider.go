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

package sandbox

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

const kruiseSandboxID = "opensandbox.io/id"

var (
	kruiseSandboxResource = schema.GroupVersionResource{Group: "agents.kruise.io", Version: "v1alpha1", Resource: "sandboxes"}
	podResource           = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

type openKruiseAgentsProvider struct {
	factory   dynamicinformer.DynamicSharedInformerFactory
	sandboxes cache.SharedIndexInformer
	pods      cache.SharedIndexInformer
}

func newOpenKruiseAgentsProvider(config *rest.Config, resync time.Duration) (Provider, error) {
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return newOpenKruiseAgentsProviderWithClient(client, resync)
}

func newOpenKruiseAgentsProviderWithClient(client dynamic.Interface, resync time.Duration) (*openKruiseAgentsProvider, error) {
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, resync, metav1.NamespaceAll, func(opts *metav1.ListOptions) {
		opts.LabelSelector = kruiseSandboxID
	})
	sandboxes := factory.ForResource(kruiseSandboxResource).Informer()
	if err := sandboxes.AddIndexers(cache.Indexers{kruiseSandboxID: func(obj any) ([]string, error) {
		return []string{obj.(*unstructured.Unstructured).GetLabels()[kruiseSandboxID]}, nil
	}}); err != nil {
		return nil, err
	}
	return &openKruiseAgentsProvider{factory, sandboxes, factory.ForResource(podResource).Informer()}, nil
}

func (p *openKruiseAgentsProvider) Start(ctx context.Context) error {
	p.factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), p.sandboxes.HasSynced, p.pods.HasSynced) {
		return fmt.Errorf("failed to sync Kruise Sandbox and Pod caches")
	}
	return nil
}

func (p *openKruiseAgentsProvider) ResolveEndpoint(_ context.Context, target EndpointTarget) (*EndpointInfo, error) {
	items, err := p.sandboxes.GetIndexer().ByIndex(kruiseSandboxID, target.SandboxID)
	if err != nil {
		return nil, err
	}
	var sandbox *unstructured.Unstructured
	for _, item := range items {
		candidate := item.(*unstructured.Unstructured)
		if target.Namespace != "" && candidate.GetNamespace() != target.Namespace {
			continue
		}
		if sandbox != nil {
			return nil, fmt.Errorf("ambiguous Kruise sandbox ID %q", target.SandboxID)
		}
		sandbox = candidate
	}
	if sandbox == nil {
		return nil, ErrSandboxNotFound
	}
	annotations := sandbox.GetAnnotations()
	phase, _, _ := unstructured.NestedString(sandbox.Object, "status", "phase")
	paused, _, _ := unstructured.NestedBool(sandbox.Object, "spec", "paused")
	generation, _, _ := unstructured.NestedInt64(sandbox.Object, "status", "observedGeneration")
	shutdown, _, _ := unstructured.NestedString(sandbox.Object, "spec", "shutdownTime")
	if phase != "Running" || paused ||
		sandbox.GetDeletionTimestamp() != nil || generation < sandbox.GetGeneration() || !kruiseReady(sandbox) {
		return nil, ErrSandboxNotReady
	}
	if shutdown != "" {
		expires, err := time.Parse(time.RFC3339, shutdown)
		if err != nil || !time.Now().Before(expires) {
			return nil, ErrSandboxNotReady
		}
	}
	podName, _, _ := unstructured.NestedString(sandbox.Object, "status", "podInfo", "name")
	if podName == "" {
		podName = sandbox.GetName()
	}
	item, exists, err := p.pods.GetStore().GetByKey(sandbox.GetNamespace() + "/" + podName)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrSandboxNotReady
	}
	pod := item.(*unstructured.Unstructured)
	uid, _, _ := unstructured.NestedString(sandbox.Object, "status", "podInfo", "podUID")
	ip, _, _ := unstructured.NestedString(sandbox.Object, "status", "podInfo", "podIP")
	podIP, _, _ := unstructured.NestedString(pod.Object, "status", "podIP")
	token := strings.TrimSpace(annotations[AnnotationAccessToken])
	if uid == "" || uid != string(pod.GetUID()) || !metav1.IsControlledBy(pod, sandbox) ||
		ip != podIP || net.ParseIP(ip) == nil || pod.GetDeletionTimestamp() != nil || !kruiseReady(pod) {
		return nil, ErrSandboxNotReady
	}
	return &EndpointInfo{Endpoint: ip, SecureAccessToken: token}, nil
}

func kruiseReady(object *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, item := range conditions {
		condition, ok := item.(map[string]any)
		if ok && condition["type"] == "Ready" && condition["status"] == "True" {
			return true
		}
	}
	return false
}
