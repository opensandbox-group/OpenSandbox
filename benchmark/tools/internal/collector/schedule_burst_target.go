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

package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type scheduleBurstTarget struct {
	FastPathEndpoint string `json:"fastpath_endpoint"`
	Namespace        string `json:"namespace"`
	Pool             string `json:"pool"`
	serverServiceUID types.UID
	fastPathService  servicePortRef
}

type servicePortRef struct {
	namespace string
	name      string
	portName  string
	uid       types.UID
}

// Read the config mounted in the running server pod. Reading the current ConfigMap
// can give a different value from the subPath mount used by an existing server pod.
const readScheduleBurstTarget = `
import json
import sys
from opensandbox_server.config import load_config

cfg = load_config(sys.argv[1])
k8s = cfg.kubernetes
if cfg.runtime.type != "kubernetes" or k8s is None or k8s.kubeconfig_path or getattr(cfg, "tenants", None) is not None:
    sys.exit(1)
print(json.dumps({
    "fastpath_endpoint": k8s.fastpath_endpoint,
    "namespace": k8s.namespace or "default",
    "pool": k8s.fastpath_resource_pool,
}))
`

func (s *PrometheusScraper) resolveScheduleBurstTarget(ctx context.Context, serverURL string) (scheduleBurstTarget, error) {
	discoveryCtx, cancel := context.WithTimeout(ctx, s.cfg.ScrapeTimeout)
	defer cancel()
	server, err := url.Parse(serverURL)
	if err != nil || server.User != nil || (server.Scheme != "http" && server.Scheme != "https") ||
		server.Path != "" || server.RawQuery != "" || server.Fragment != "" {
		return scheduleBurstTarget{}, fmt.Errorf("server address is not a direct Kubernetes Service URL")
	}
	if proxy, err := http.ProxyFromEnvironment(&http.Request{URL: server}); err != nil || proxy != nil {
		return scheduleBurstTarget{}, fmt.Errorf("cannot confirm server routing through an HTTP proxy")
	}
	port := server.Port()
	if port == "" {
		port = "80"
		if server.Scheme == "https" {
			port = "443"
		}
	}
	service, err := s.resolveServicePort(discoveryCtx, server.Hostname(), port)
	if err != nil {
		return scheduleBurstTarget{}, fmt.Errorf("resolve server Service: %w", err)
	}
	pods, err := s.serviceBackendPods(discoveryCtx, service)
	if err != nil {
		return scheduleBurstTarget{}, fmt.Errorf("resolve server backends: %w", err)
	}
	var target scheduleBurstTarget
	for _, pod := range pods {
		var configPath string
		for _, container := range pod.Spec.Containers {
			if container.Name == "main" && len(container.Command) == 0 && len(container.Args) == 2 && container.Args[0] == "--config" {
				configPath = container.Args[1]
				break
			}
		}
		if configPath == "" {
			return scheduleBurstTarget{}, fmt.Errorf("cannot identify the server config in pod %s/%s", pod.Namespace, pod.Name)
		}
		stdout, _, err := execCommand(discoveryCtx, s.clients.Execer, pod.Namespace, pod.Name, "main", []string{"python", "-c", readScheduleBurstTarget, configPath}, 0)
		if err != nil {
			return scheduleBurstTarget{}, fmt.Errorf("cannot read in-cluster, single-tenant FastPath settings from server pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		var current scheduleBurstTarget
		if err := json.Unmarshal([]byte(stdout), &current); err != nil || current.FastPathEndpoint == "" || current.Namespace == "" || strings.TrimSpace(current.Pool) == "" {
			return scheduleBurstTarget{}, fmt.Errorf("incomplete FastPath settings in server pod %s/%s", pod.Namespace, pod.Name)
		}
		if target != (scheduleBurstTarget{}) && target != current {
			return scheduleBurstTarget{}, fmt.Errorf("Ready server backends disagree on FastPath settings")
		}
		target = current
	}
	target.serverServiceUID = service.uid
	host, port, err := net.SplitHostPort(target.FastPathEndpoint)
	if err != nil {
		return scheduleBurstTarget{}, fmt.Errorf("configured FastPath endpoint is not a Kubernetes Service host:port")
	}
	target.fastPathService, err = s.resolveServicePort(discoveryCtx, host, port)
	if err != nil {
		return scheduleBurstTarget{}, fmt.Errorf("resolve configured FastPath Service: %w", err)
	}
	return target, nil
}

func (s *PrometheusScraper) resolveServicePort(ctx context.Context, host, port string) (servicePortRef, error) {
	parts := strings.Split(strings.TrimSuffix(strings.ToLower(host), "."), ".")
	if len(parts) < 2 || (len(parts) > 2 && parts[2] != "svc") {
		return servicePortRef{}, fmt.Errorf("address does not identify a Kubernetes Service by name and namespace")
	}
	name, namespace := parts[0], parts[1]
	core := s.clients.Clientset.CoreV1()
	service, err := core.Services(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return servicePortRef{}, fmt.Errorf("get Service %s/%s: %w", namespace, name, err)
	}
	var servicePort *corev1.ServicePort
	for _, p := range service.Spec.Ports {
		if p.Protocol == corev1.ProtocolTCP && strconv.Itoa(int(p.Port)) == port {
			servicePort = &p
			break
		}
	}
	if servicePort == nil || service.Spec.ClusterIP == "" || service.Spec.ClusterIP == corev1.ClusterIPNone {
		return servicePortRef{}, fmt.Errorf("Service %s/%s has no ClusterIP for TCP port %s", namespace, name, port)
	}
	addresses, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return servicePortRef{}, fmt.Errorf("resolve Service %s/%s DNS: %w", namespace, name, err)
	}
	for _, address := range addresses {
		if address != service.Spec.ClusterIP && !slices.Contains(service.Spec.ClusterIPs, address) {
			return servicePortRef{}, fmt.Errorf("Service %s/%s DNS does not match its ClusterIPs", namespace, name)
		}
	}
	return servicePortRef{namespace: namespace, name: name, portName: servicePort.Name, uid: service.UID}, nil
}

func (s *PrometheusScraper) serviceBackendPods(ctx context.Context, service servicePortRef) ([]*corev1.Pod, error) {
	namespace, name := service.namespace, service.name
	core := s.clients.Clientset.CoreV1()
	endpoints, err := core.Endpoints(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get Service %s/%s endpoints: %w", namespace, name, err)
	}
	if endpoints.Annotations["endpoints.kubernetes.io/over-capacity"] == "truncated" {
		return nil, fmt.Errorf("Service %s/%s has a truncated endpoint list", namespace, name)
	}
	var pods []*corev1.Pod
	seen := make(map[string]bool)
	for _, subset := range endpoints.Subsets {
		if !slices.ContainsFunc(subset.Ports, func(p corev1.EndpointPort) bool {
			return p.Name == service.portName && p.Protocol == corev1.ProtocolTCP
		}) {
			continue
		}
		for _, address := range subset.Addresses {
			ref := address.TargetRef
			if ref == nil || ref.Kind != "Pod" || ref.Namespace != namespace {
				return nil, fmt.Errorf("Service %s/%s has an endpoint without a local Pod reference", namespace, name)
			}
			if seen[ref.Name] {
				continue
			}
			pod, err := core.Pods(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
			if err != nil {
				return nil, fmt.Errorf("get endpoint pod %s/%s: %w", namespace, ref.Name, err)
			}
			if pod.UID != ref.UID || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil || !isPodReady(pod) ||
				!slices.Contains(pod.Status.PodIPs, corev1.PodIP{IP: address.IP}) {
				return nil, fmt.Errorf("Service %s/%s endpoint %s is not a matching Ready pod", namespace, name, ref.Name)
			}
			pods = append(pods, pod)
			seen[ref.Name] = true
		}
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("Service %s/%s has no Ready pod endpoints for the configured port", namespace, name)
	}
	return pods, nil
}
