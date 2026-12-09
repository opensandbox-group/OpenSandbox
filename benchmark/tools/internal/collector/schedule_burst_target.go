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
	"path"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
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

type serviceBackend struct {
	pod     *corev1.Pod
	address string
	port    int32
}

// Read the pinned startup file and verify that PID 1 serves the EndpointSlice's socket.
const readScheduleBurstTarget = `
import ipaddress
import json
import os
import struct
import sys
from opensandbox_server.config import load_config

path, address, port = sys.argv[1:]

def unavailable(reason):
    print(json.dumps({"error": reason}))
    sys.exit(0)

with open("/proc/1/cmdline", "rb") as proc:
    args = proc.read().rstrip(b"\0").split(b"\0")
if len(args) < 3 or os.path.basename(args[-3]) != b"opensandbox-server" or args[-2:] != [b"--config", os.fsencode(path)]:
    unavailable("cannot confirm the running OpenSandbox startup command")

cfg = load_config(path)
if cfg.server.port != int(port):
    unavailable("EndpointSlice port differs from the OpenSandbox server port")

pod_ip = ipaddress.ip_address(address)
sockets = set()
with open("/proc/net/tcp6" if pod_ip.version == 6 else "/proc/net/tcp") as table:
    next(table)
    for row in table:
        fields = row.split()
        host_hex, port_hex = fields[1].split(":")
        if fields[3] != "0A" or int(port_hex, 16) != int(port):
            continue
        # The kernel prints each address word in native byte order.
        raw = b"".join(struct.pack("=I", int(host_hex[i:i+8], 16)) for i in range(0, len(host_hex), 8))
        host = ipaddress.ip_address(raw)
        if host == pod_ip or host.is_unspecified:
            sockets.add("socket:[" + fields[9] + "]")

owned = set()
for fd in os.scandir("/proc/1/fd"):
    try:
        owned.add(os.readlink(fd.path))
    except FileNotFoundError:
        continue
if not sockets or not sockets.issubset(owned):
    unavailable("EndpointSlice address and port do not lead to a confirmed OpenSandbox listener")

k8s = cfg.kubernetes
if cfg.runtime.type != "kubernetes" or k8s is None or k8s.kubeconfig_path or getattr(cfg, "tenants", None) is not None:
    unavailable("server does not use in-cluster, single-tenant FastPath settings")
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
	backends, err := s.serviceBackends(discoveryCtx, service)
	if err != nil {
		return scheduleBurstTarget{}, fmt.Errorf("resolve server backends: %w", err)
	}
	var target scheduleBurstTarget
	for _, backend := range backends {
		current, err := s.readServerTarget(discoveryCtx, backend)
		if err != nil {
			return scheduleBurstTarget{}, err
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

func (s *PrometheusScraper) readServerTarget(ctx context.Context, backend serviceBackend) (scheduleBurstTarget, error) {
	pod := backend.pod
	if !hasDirectContainer(pod) {
		return scheduleBurstTarget{}, fmt.Errorf("cannot confirm direct routing to server pod %s/%s", pod.Namespace, pod.Name)
	}
	container := pod.Spec.Containers[0]
	if len(container.Args) != 2 || container.Args[0] != "--config" || !path.IsAbs(container.Args[1]) {
		return scheduleBurstTarget{}, fmt.Errorf("cannot identify the server startup config in pod %s/%s", pod.Namespace, pod.Name)
	}
	configPath := container.Args[1]
	if !hasPinnedConfigMapFile(pod, container, configPath) {
		return scheduleBurstTarget{}, fmt.Errorf("server pod %s/%s startup config is not a read-only ConfigMap subPath mount", pod.Namespace, pod.Name)
	}
	cmd := []string{"python", "-c", readScheduleBurstTarget, configPath, backend.address, strconv.Itoa(int(backend.port))}
	stdout, _, err := execCommand(ctx, s.clients.Execer, pod.Namespace, pod.Name, container.Name, cmd, 0)
	if err != nil {
		return scheduleBurstTarget{}, fmt.Errorf("verify startup config and listener in server pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	var response struct {
		scheduleBurstTarget
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &response); err != nil {
		return scheduleBurstTarget{}, fmt.Errorf("invalid placement probe result from server pod %s/%s", pod.Namespace, pod.Name)
	}
	if response.Error != "" {
		return scheduleBurstTarget{}, fmt.Errorf("server pod %s/%s: %s", pod.Namespace, pod.Name, response.Error)
	}
	target := response.scheduleBurstTarget
	if target.FastPathEndpoint == "" || target.Namespace == "" || strings.TrimSpace(target.Pool) == "" {
		return scheduleBurstTarget{}, fmt.Errorf("incomplete FastPath settings in server pod %s/%s", pod.Namespace, pod.Name)
	}
	return target, nil
}

func hasDirectContainer(pod *corev1.Pod) bool {
	return !pod.Spec.HostNetwork && len(pod.Spec.Containers) == 1 && !slices.ContainsFunc(pod.Spec.InitContainers, func(container corev1.Container) bool {
		return container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways
	})
}

func (s *PrometheusScraper) resolveFastPathController(ctx context.Context, service servicePortRef) (*corev1.Pod, error) {
	discoveryCtx, cancel := context.WithTimeout(ctx, s.cfg.ScrapeTimeout)
	defer cancel()
	backends, err := s.serviceBackends(discoveryCtx, service)
	if err != nil {
		return nil, fmt.Errorf("resolve FastPath controller: %w", err)
	}
	pod := backends[0].pod
	if !hasDirectContainer(pod) || !slices.Equal(pod.Spec.Containers[0].Command, []string{"./controller"}) {
		return nil, fmt.Errorf("cannot confirm direct routing to FastPath controller pod %s/%s", pod.Namespace, pod.Name)
	}
	host, port, err := net.SplitHostPort(controllerBindAddress(pod, "--fastpath-bind-address="))
	if err != nil {
		return nil, fmt.Errorf("cannot confirm FastPath listener in controller pod %s/%s", pod.Namespace, pod.Name)
	}
	var dialer net.Dialer
	for _, backend := range backends {
		if backend.pod.UID != pod.UID {
			return nil, fmt.Errorf("FastPath Service routes to more than one controller pod")
		}
		if port != strconv.Itoa(int(backend.port)) || (host != "" && host != backend.address && !net.ParseIP(host).IsUnspecified()) {
			return nil, fmt.Errorf("EndpointSlice address and port differ from the FastPath listener in pod %s/%s", pod.Namespace, pod.Name)
		}
		conn, err := dialer.DialContext(discoveryCtx, "tcp", net.JoinHostPort(backend.address, port))
		if err != nil {
			return nil, fmt.Errorf("reach FastPath listener in pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		conn.Close()
	}
	return pod, nil
}

func controllerBindAddress(pod *corev1.Pod, flag string) string {
	var address string
	for _, arg := range pod.Spec.Containers[0].Args {
		if value, ok := strings.CutPrefix(arg, flag); ok {
			address = value
		}
	}
	return address
}

func hasPinnedConfigMapFile(pod *corev1.Pod, container corev1.Container, configPath string) bool {
	for _, mount := range container.VolumeMounts {
		if mount.MountPath != configPath || mount.SubPath == "" {
			continue
		}
		return slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool {
			return volume.Name == mount.Name && volume.ConfigMap != nil
		})
	}
	return false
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

func (s *PrometheusScraper) serviceBackends(ctx context.Context, service servicePortRef) ([]serviceBackend, error) {
	namespace, name := service.namespace, service.name
	core := s.clients.Clientset.CoreV1()
	list, err := s.clients.Clientset.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{discoveryv1.LabelServiceName: name}.AsSelector().String(),
	})
	if err != nil {
		return nil, fmt.Errorf("list EndpointSlices for Service %s/%s: %w", namespace, name, err)
	}
	var backends []serviceBackend
	pods := make(map[string]*corev1.Pod)
	for _, slice := range list.Items {
		if slice.AddressType != discoveryv1.AddressTypeIPv4 && slice.AddressType != discoveryv1.AddressTypeIPv6 {
			continue
		}
		port, err := endpointSlicePort(slice, service.portName)
		if err != nil {
			return nil, err
		}
		if port == 0 {
			continue
		}
		if !slices.ContainsFunc(slice.OwnerReferences, func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == "v1" && owner.Kind == "Service" && owner.Name == name && owner.UID == service.uid
		}) {
			return nil, fmt.Errorf("EndpointSlice %s/%s does not belong to Service %s", namespace, slice.Name, name)
		}
		for _, endpoint := range slice.Endpoints {
			conditions := endpoint.Conditions
			terminating := conditions.Terminating != nil && *conditions.Terminating
			// kube-proxy can route to serving terminating endpoints during a drain.
			if terminating && (conditions.Serving == nil || *conditions.Serving) {
				return nil, fmt.Errorf("Service %s/%s has a serving, terminating endpoint", namespace, name)
			}
			if conditions.Ready != nil && !*conditions.Ready {
				continue
			}
			ref := endpoint.TargetRef
			if ref == nil || ref.Kind != "Pod" || ref.Namespace != namespace {
				return nil, fmt.Errorf("Service %s/%s has an endpoint without a local Pod reference", namespace, name)
			}
			pod := pods[ref.Name]
			if pod == nil {
				pod, err = core.Pods(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
				if err != nil {
					return nil, fmt.Errorf("get endpoint pod %s/%s: %w", namespace, ref.Name, err)
				}
				pods[ref.Name] = pod
			}
			if pod.UID != ref.UID || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil || !isPodReady(pod) {
				return nil, fmt.Errorf("Service %s/%s endpoint %s is not a matching Ready pod", namespace, name, ref.Name)
			}
			for _, address := range endpoint.Addresses {
				if !slices.Contains(pod.Status.PodIPs, corev1.PodIP{IP: address}) {
					return nil, fmt.Errorf("EndpointSlice address does not match Pod %s/%s", namespace, ref.Name)
				}
				backend := serviceBackend{pod: pod, address: address, port: port}
				if !slices.Contains(backends, backend) {
					backends = append(backends, backend)
				}
			}
		}
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("Service %s/%s has no Ready pod endpoints for the configured port", namespace, name)
	}
	return backends, nil
}

func endpointSlicePort(slice discoveryv1.EndpointSlice, name string) (int32, error) {
	var port int32
	for _, p := range slice.Ports {
		portName := ""
		if p.Name != nil {
			portName = *p.Name
		}
		if portName != name || (p.Protocol != nil && *p.Protocol != corev1.ProtocolTCP) {
			continue
		}
		if port != 0 || p.Port == nil || *p.Port < 1 || *p.Port > 65535 {
			return 0, fmt.Errorf("EndpointSlice %s/%s does not specify a single TCP port for Service port %q", slice.Namespace, slice.Name, name)
		}
		port = *p.Port
	}
	return port, nil
}
