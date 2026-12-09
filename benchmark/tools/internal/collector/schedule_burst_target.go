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
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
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
}

type scheduleBurstRoute struct {
	target           scheduleBurstTarget
	controller       *corev1.Pod
	revisions        []string
	connections      map[serverFastPathConnection]struct{}
	serverHTTPPeers  map[netip.AddrPort]struct{}
	serverServiceIPs []netip.AddrPort
}

type fastPathConnection struct {
	Local  netip.AddrPort `json:"local"`
	Remote netip.AddrPort `json:"remote"`
	Inode  string         `json:"inode"`
}

type serverFastPathConnection struct {
	podUID types.UID
	fastPathConnection
}

type serverTargetProbe struct {
	scheduleBurstTarget
	Addresses   []netip.Addr         `json:"addresses"`
	Connections []fastPathConnection `json:"connections"`
	HTTPPeers   []netip.AddrPort     `json:"http_peers"`
	Error       string               `json:"error"`
}

type servicePortRef struct {
	namespace  string
	name       string
	portName   string
	uid        types.UID
	clusterIPs []string
	revision   string
}

type serviceBackend struct {
	pod     *corev1.Pod
	address string
	port    int32
}

// Read the pinned startup file and report sockets held by the OpenSandbox process.
const readScheduleBurstTarget = `
import ipaddress
import json
import os
import socket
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
port = int(port)
if cfg.server.port != port:
    unavailable("EndpointSlice port differs from the OpenSandbox server port")

k8s = cfg.kubernetes
if cfg.runtime.type != "kubernetes" or k8s is None or k8s.kubeconfig_path or getattr(cfg, "tenants", None) is not None:
    unavailable("server does not use in-cluster, single-tenant FastPath settings")

if any(os.environ.get(key) for key in ("grpc_proxy", "https_proxy", "http_proxy")):
    unavailable("cannot verify FastPath connections with a gRPC proxy configured")
try:
    host, fastpath_port = k8s.fastpath_endpoint.rsplit(":", 1)
    fastpath_port = int(fastpath_port)
    answers = socket.getaddrinfo(host.strip("[]"), fastpath_port, type=socket.SOCK_STREAM)
except (OSError, ValueError):
    unavailable("cannot resolve the configured FastPath endpoint from the server pod")

def canonical(address):
    return getattr(address, "ipv4_mapped", None) or address

def parse_endpoint(value):
    host_hex, port_hex = value.split(":")
    # The kernel prints each address word in native byte order.
    raw = b"".join(struct.pack("=I", int(host_hex[i:i+8], 16)) for i in range(0, len(host_hex), 8))
    return canonical(ipaddress.ip_address(raw)), int(port_hex, 16)

def socket_address(ip, port):
    return f"[{ip}]:{port}" if ip.version == 6 else f"{ip}:{port}"

owned = set()
for fd in os.scandir("/proc/1/fd"):
    try:
        owned.add(os.readlink(fd.path))
    except FileNotFoundError:
        continue

pod_ip = ipaddress.ip_address(address)
listening = False
connections = []
http_peers = []
tables = [("/proc/1/net/tcp", 4)]
if os.path.exists("/proc/1/net/tcp6"):
    tables.append(("/proc/1/net/tcp6", 6))
for table_path, family in tables:
    with open(table_path) as table:
        next(table)
        for row in table:
            fields = row.split()
            state, inode = fields[3], fields[9]
            owner_matches = "socket:[" + inode + "]" in owned
            if state == "0A" and family == pod_ip.version:
                local_ip, local_port = parse_endpoint(fields[1])
                if local_port == port and (local_ip == pod_ip or local_ip.is_unspecified):
                    if not owner_matches:
                        unavailable("EndpointSlice address and port do not lead to a confirmed OpenSandbox listener")
                    listening = True
            if owner_matches and state in ("01", "02", "08"):
                local_ip, local_port = parse_endpoint(fields[1])
                remote_ip, remote_port = parse_endpoint(fields[2])
                if local_port == port:
                    if local_ip == pod_ip and state in ("01", "08"):
                        http_peers.append(socket_address(remote_ip, remote_port))
                    continue
                if remote_port != fastpath_port or state == "08":
                    continue
                if state != "01":
                    unavailable("server has a FastPath connection still being established")
                connections.append({
                    "local": socket_address(local_ip, local_port),
                    "remote": socket_address(remote_ip, remote_port),
                    "inode": inode,
                })

if not listening:
    unavailable("EndpointSlice address and port do not lead to a confirmed OpenSandbox listener")
if not connections:
    unavailable("server has no established FastPath connection")

print(json.dumps({
    "fastpath_endpoint": k8s.fastpath_endpoint,
    "namespace": k8s.namespace or "default",
    "pool": k8s.fastpath_resource_pool,
    "addresses": sorted({str(canonical(ipaddress.ip_address(answer[4][0]))) for answer in answers}),
    "connections": connections,
    "http_peers": http_peers,
}))
`

func (s *PrometheusScraper) resolveScheduleBurstTarget(ctx context.Context, serverURL string) (scheduleBurstRoute, error) {
	discoveryCtx, cancel := context.WithTimeout(ctx, s.cfg.ScrapeTimeout)
	defer cancel()
	server, err := url.Parse(serverURL)
	if err != nil || server.User != nil || (server.Scheme != "http" && server.Scheme != "https") ||
		server.Path != "" || server.RawQuery != "" || server.Fragment != "" {
		return scheduleBurstRoute{}, fmt.Errorf("server address is not a direct Kubernetes Service URL")
	}
	if proxy, err := http.ProxyFromEnvironment(&http.Request{URL: server}); err != nil || proxy != nil {
		return scheduleBurstRoute{}, fmt.Errorf("cannot confirm server routing through an HTTP proxy")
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
		return scheduleBurstRoute{}, fmt.Errorf("resolve server Service: %w", err)
	}
	var serverIPs []netip.AddrPort
	for _, ip := range service.clusterIPs {
		address, err := netip.ParseAddrPort(net.JoinHostPort(ip, port))
		if err != nil {
			return scheduleBurstRoute{}, fmt.Errorf("invalid server Service address: %w", err)
		}
		serverIPs = append(serverIPs, address)
	}
	backends, serverRevisions, err := s.serviceBackends(discoveryCtx, service)
	if err != nil {
		return scheduleBurstRoute{}, fmt.Errorf("resolve server backends: %w", err)
	}
	var target scheduleBurstTarget
	var fastPathService servicePortRef
	connections := make(map[serverFastPathConnection]struct{})
	serverHTTPPeers := make(map[netip.AddrPort]struct{})
	for _, backend := range backends {
		current, err := s.readServerTarget(discoveryCtx, backend)
		if err != nil {
			return scheduleBurstRoute{}, err
		}
		if target == (scheduleBurstTarget{}) {
			target = current.scheduleBurstTarget
			host, port, err := net.SplitHostPort(target.FastPathEndpoint)
			if err != nil {
				return scheduleBurstRoute{}, fmt.Errorf("configured FastPath endpoint is not a Kubernetes Service host:port")
			}
			fastPathService, err = s.resolveServicePort(discoveryCtx, host, port)
			if err != nil {
				return scheduleBurstRoute{}, fmt.Errorf("resolve configured FastPath Service: %w", err)
			}
		} else if target != current.scheduleBurstTarget {
			return scheduleBurstRoute{}, fmt.Errorf("Ready server backends disagree on FastPath settings")
		}
		for _, address := range current.Addresses {
			if !slices.Contains(fastPathService.clusterIPs, address.String()) {
				return scheduleBurstRoute{}, fmt.Errorf("FastPath DNS in server pod %s/%s does not match its Service ClusterIPs", backend.pod.Namespace, backend.pod.Name)
			}
		}
		for _, conn := range current.Connections {
			if !slices.Contains(current.Addresses, conn.Remote.Addr()) ||
				!slices.Contains(backend.pod.Status.PodIPs, corev1.PodIP{IP: conn.Local.Addr().String()}) {
				return scheduleBurstRoute{}, fmt.Errorf("FastPath socket in server pod %s/%s does not match its Pod IP and Service DNS", backend.pod.Namespace, backend.pod.Name)
			}
			connections[serverFastPathConnection{podUID: backend.pod.UID, fastPathConnection: conn}] = struct{}{}
		}
		for _, peer := range current.HTTPPeers {
			serverHTTPPeers[peer] = struct{}{}
		}
	}
	controller, revisions, err := s.verifyFastPathController(discoveryCtx, fastPathService, connections)
	if err != nil {
		return scheduleBurstRoute{}, err
	}
	return scheduleBurstRoute{
		target: target, controller: controller, revisions: append(serverRevisions, revisions...),
		connections: connections, serverHTTPPeers: serverHTTPPeers, serverServiceIPs: serverIPs,
	}, nil
}

func (s *PrometheusScraper) readServerTarget(ctx context.Context, backend serviceBackend) (serverTargetProbe, error) {
	pod := backend.pod
	if !hasDirectContainer(pod) {
		return serverTargetProbe{}, fmt.Errorf("cannot confirm direct routing to server pod %s/%s", pod.Namespace, pod.Name)
	}
	container := pod.Spec.Containers[0]
	if len(container.Args) != 2 || container.Args[0] != "--config" || !path.IsAbs(container.Args[1]) {
		return serverTargetProbe{}, fmt.Errorf("cannot identify the server startup config in pod %s/%s", pod.Namespace, pod.Name)
	}
	configPath := container.Args[1]
	if !hasPinnedConfigMapFile(pod, container, configPath) {
		return serverTargetProbe{}, fmt.Errorf("server pod %s/%s startup config is not a read-only ConfigMap subPath mount", pod.Namespace, pod.Name)
	}
	cmd := []string{"python", "-c", readScheduleBurstTarget, configPath, backend.address, strconv.Itoa(int(backend.port))}
	stdout, _, err := execCommand(ctx, s.clients.Execer, pod.Namespace, pod.Name, container.Name, cmd, 0)
	if err != nil {
		return serverTargetProbe{}, fmt.Errorf("verify startup config and sockets in server pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	var response serverTargetProbe
	if err := json.Unmarshal([]byte(stdout), &response); err != nil {
		return serverTargetProbe{}, fmt.Errorf("invalid placement probe result from server pod %s/%s", pod.Namespace, pod.Name)
	}
	if response.Error != "" {
		return serverTargetProbe{}, fmt.Errorf("server pod %s/%s: %s", pod.Namespace, pod.Name, response.Error)
	}
	if response.FastPathEndpoint == "" || response.Namespace == "" || strings.TrimSpace(response.Pool) == "" ||
		len(response.Addresses) == 0 || len(response.Connections) == 0 {
		return serverTargetProbe{}, fmt.Errorf("incomplete FastPath attributes from server pod %s/%s", pod.Namespace, pod.Name)
	}
	return response, nil
}

func hasDirectContainer(pod *corev1.Pod) bool {
	return !pod.Spec.HostNetwork && len(pod.Spec.Containers) == 1 && !slices.ContainsFunc(pod.Spec.InitContainers, func(container corev1.Container) bool {
		return container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways
	})
}

func (s *PrometheusScraper) verifyFastPathController(ctx context.Context, service servicePortRef, connections map[serverFastPathConnection]struct{}) (*corev1.Pod, []string, error) {
	backends, revisions, err := s.serviceBackends(ctx, service)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve FastPath controller: %w", err)
	}
	pod := backends[0].pod
	if !hasDirectContainer(pod) || !slices.Equal(pod.Spec.Containers[0].Command, []string{"./controller"}) {
		return nil, nil, fmt.Errorf("cannot confirm direct routing to FastPath controller pod %s/%s", pod.Namespace, pod.Name)
	}
	host, port, err := net.SplitHostPort(controllerBindAddress(pod, "--fastpath-bind-address="))
	if err != nil {
		return nil, nil, fmt.Errorf("cannot confirm FastPath listener in controller pod %s/%s", pod.Namespace, pod.Name)
	}
	var listeners []netip.AddrPort
	for _, backend := range backends {
		if backend.pod.UID != pod.UID {
			return nil, nil, fmt.Errorf("FastPath Service routes to more than one controller pod")
		}
		if port != strconv.Itoa(int(backend.port)) || (host != "" && host != backend.address && !net.ParseIP(host).IsUnspecified()) {
			return nil, nil, fmt.Errorf("EndpointSlice address and port differ from the FastPath listener in pod %s/%s", pod.Namespace, pod.Name)
		}
		ip, err := netip.ParseAddr(backend.address)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid FastPath EndpointSlice address for pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		listeners = append(listeners, netip.AddrPortFrom(ip.Unmap(), uint16(backend.port)))
	}
	peers, err := s.readFastPathControllerConnections(ctx, pod, listeners)
	if err != nil {
		return nil, nil, err
	}
	// The server's peer address can still be a Service VIP after a backend switch.
	// Match the incoming controller socket by the server's source IP and port.
	for conn := range connections {
		if _, ok := peers[conn.Local]; !ok {
			return nil, nil, fmt.Errorf("cannot match OpenSandbox FastPath socket from %s to the selected controller pod %s/%s", conn.Local, pod.Namespace, pod.Name)
		}
	}
	return pod, revisions, nil
}

func (s *PrometheusScraper) readFastPathControllerConnections(ctx context.Context, pod *corev1.Pod, listeners []netip.AddrPort) (map[netip.AddrPort]struct{}, error) {
	cmd := []string{"/bin/sh", "-ec", `cat /proc/1/net/tcp; if [ -e /proc/1/net/tcp6 ]; then cat /proc/1/net/tcp6; fi`}
	stdout, _, err := execCommand(ctx, s.clients.Execer, pod.Namespace, pod.Name, pod.Spec.Containers[0].Name, cmd, 0)
	if err != nil {
		return nil, fmt.Errorf("read FastPath sockets in controller pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	peers := make(map[netip.AddrPort]struct{})
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || fields[3] != "01" {
			continue
		}
		local, err := parseProcTCPEndpoint(fields[1])
		if err != nil {
			return nil, err
		}
		if !slices.Contains(listeners, local) {
			continue
		}
		peer, err := parseProcTCPEndpoint(fields[2])
		if err != nil {
			return nil, err
		}
		peers[peer] = struct{}{}
	}
	return peers, scanner.Err()
}

func parseProcTCPEndpoint(value string) (netip.AddrPort, error) {
	host, port, _ := strings.Cut(value, ":")
	raw, err := hex.DecodeString(host)
	if err != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return netip.AddrPort{}, fmt.Errorf("invalid address in controller TCP table")
	}
	for i := 0; i < len(raw); i += 4 {
		binary.BigEndian.PutUint32(raw[i:i+4], binary.NativeEndian.Uint32(raw[i:i+4]))
	}
	ip, _ := netip.AddrFromSlice(raw)
	portNumber, err := strconv.ParseUint(port, 16, 16)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("invalid port in controller TCP table")
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(portNumber)), nil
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
	clusterIPs := service.Spec.ClusterIPs
	if len(clusterIPs) == 0 {
		clusterIPs = []string{service.Spec.ClusterIP}
	}
	return servicePortRef{namespace: namespace, name: name, portName: servicePort.Name, uid: service.UID, clusterIPs: clusterIPs, revision: service.ResourceVersion}, nil
}

func (s *PrometheusScraper) serviceBackends(ctx context.Context, service servicePortRef) ([]serviceBackend, []string, error) {
	namespace, name := service.namespace, service.name
	core := s.clients.Clientset.CoreV1()
	list, err := s.clients.Clientset.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{discoveryv1.LabelServiceName: name}.AsSelector().String(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list EndpointSlices for Service %s/%s: %w", namespace, name, err)
	}
	var backends []serviceBackend
	revisions := []string{string(service.uid) + ":" + service.revision}
	pods := make(map[string]*corev1.Pod)
	for _, slice := range list.Items {
		if slice.AddressType != discoveryv1.AddressTypeIPv4 && slice.AddressType != discoveryv1.AddressTypeIPv6 {
			continue
		}
		port, err := endpointSlicePort(slice, service.portName)
		if err != nil {
			return nil, nil, err
		}
		if port == 0 {
			continue
		}
		revisions = append(revisions, string(slice.UID)+":"+slice.ResourceVersion)
		if !slices.ContainsFunc(slice.OwnerReferences, func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == "v1" && owner.Kind == "Service" && owner.Name == name && owner.UID == service.uid
		}) {
			return nil, nil, fmt.Errorf("EndpointSlice %s/%s does not belong to Service %s", namespace, slice.Name, name)
		}
		for _, endpoint := range slice.Endpoints {
			conditions := endpoint.Conditions
			terminating := conditions.Terminating != nil && *conditions.Terminating
			// kube-proxy can route to serving terminating endpoints during a drain.
			if terminating && (conditions.Serving == nil || *conditions.Serving) {
				return nil, nil, fmt.Errorf("Service %s/%s has a serving, terminating endpoint", namespace, name)
			}
			if conditions.Ready != nil && !*conditions.Ready {
				continue
			}
			ref := endpoint.TargetRef
			if ref == nil || ref.Kind != "Pod" || ref.Namespace != namespace {
				return nil, nil, fmt.Errorf("Service %s/%s has an endpoint without a local Pod reference", namespace, name)
			}
			pod := pods[ref.Name]
			if pod == nil {
				pod, err = core.Pods(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
				if err != nil {
					return nil, nil, fmt.Errorf("get endpoint pod %s/%s: %w", namespace, ref.Name, err)
				}
				pods[ref.Name] = pod
			}
			if pod.UID != ref.UID || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil || !isPodReady(pod) {
				return nil, nil, fmt.Errorf("Service %s/%s endpoint %s is not a matching Ready pod", namespace, name, ref.Name)
			}
			for _, address := range endpoint.Addresses {
				if !slices.Contains(pod.Status.PodIPs, corev1.PodIP{IP: address}) {
					return nil, nil, fmt.Errorf("EndpointSlice address does not match Pod %s/%s", namespace, ref.Name)
				}
				backend := serviceBackend{pod: pod, address: address, port: port}
				if !slices.Contains(backends, backend) {
					backends = append(backends, backend)
				}
			}
		}
	}
	if len(backends) == 0 {
		return nil, nil, fmt.Errorf("Service %s/%s has no Ready pod endpoints for the configured port", namespace, name)
	}
	slices.Sort(revisions)
	return backends, revisions, nil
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
