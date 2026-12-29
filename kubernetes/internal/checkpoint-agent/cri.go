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
	"context"
	"fmt"
	"net"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// CRISandboxResolver obtains the runtime/v2 shim socket identity for a Pod.
// Kata exposes one shim per Pod sandbox. The workload container status ID is
// used separately as the checkpoint request ID on that shared shim.
type CRISandboxResolver interface {
	SandboxTaskID(context.Context, string, string, string) (string, error)
}

type criSandboxResolver struct {
	client criapi.RuntimeServiceClient
	close  func() error
}

func DialCRISandboxResolver(ctx context.Context, socket string) (CRISandboxResolver, error) {
	return dialCRISandboxResolver(ctx, socket)
}

func dialCRISandboxResolver(ctx context.Context, socket string) (*criSandboxResolver, error) {
	socket = strings.TrimPrefix(socket, "unix://")
	conn, err := grpc.DialContext(ctx, "unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", strings.TrimPrefix(address, "unix://"))
	}))
	if err != nil {
		return nil, fmt.Errorf("dial CRI runtime service: %w", err)
	}
	return &criSandboxResolver{client: criapi.NewRuntimeServiceClient(conn), close: conn.Close}, nil
}

func (r *criSandboxResolver) SandboxTaskID(ctx context.Context, namespace, name, uid string) (string, error) {
	response, err := r.client.ListPodSandbox(ctx, &criapi.ListPodSandboxRequest{Filter: &criapi.PodSandboxFilter{LabelSelector: map[string]string{
		"io.kubernetes.pod.namespace": namespace,
		"io.kubernetes.pod.name":      name,
		"io.kubernetes.pod.uid":       uid,
	}}})
	if err != nil {
		return "", err
	}
	for _, item := range response.GetItems() {
		if item.GetState() == criapi.PodSandboxState_SANDBOX_READY && item.GetId() != "" {
			return item.GetId(), nil
		}
	}
	return "", fmt.Errorf("no ready CRI sandbox found for Pod %s/%s", namespace, name)
}

func (r *criSandboxResolver) Close() error {
	if r == nil || r.close == nil {
		return nil
	}
	return r.close()
}
