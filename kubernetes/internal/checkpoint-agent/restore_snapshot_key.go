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
	"encoding/json"
	"fmt"
	"strings"
)

// ContainerdSnapshotKeyReader reads node-owned container metadata through the
// same socket and namespace used for checkpoint/import. It performs no writes.
type ContainerdSnapshotKeyReader struct {
	Address, Namespace, Snapshotter string
	Runner                          CommandRunner
}

func (r ContainerdSnapshotKeyReader) Read(ctx context.Context, containerID string) (string, error) {
	if err := contextError(ctx); err != nil {
		return "", err
	}
	if !restoreIDRE.MatchString(containerID) || strings.HasPrefix(containerID, "-") {
		return "", fmt.Errorf("invalid source container ID")
	}
	address, namespace := strings.TrimSpace(r.Address), strings.TrimSpace(r.Namespace)
	if address == "" {
		address = DefaultContainerdSocket
	}
	if namespace == "" {
		namespace = "k8s.io"
	}
	if strings.TrimSpace(r.Snapshotter) == "" {
		return "", fmt.Errorf("expected snapshotter is required")
	}
	runner := r.Runner
	if runner == nil {
		runner = execCommand
	}
	raw, err := runner(ctx, "ctr", "--address", address, "-n", namespace, "containers", "info", containerID)
	if err != nil {
		return "", fmt.Errorf("read source container metadata: %w", err)
	}
	var container struct {
		ID          string
		SnapshotKey string
		Snapshotter string
	}
	if err := json.Unmarshal(raw, &container); err != nil {
		return "", fmt.Errorf("decode source container metadata: %w", err)
	}
	if container.ID != containerID || container.Snapshotter != r.Snapshotter || !restoreIDRE.MatchString(container.SnapshotKey) {
		return "", fmt.Errorf("source container identity, snapshotter or snapshot key does not match")
	}
	return container.SnapshotKey, nil
}
