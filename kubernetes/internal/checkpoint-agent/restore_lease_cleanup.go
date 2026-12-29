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
	"errors"
	"fmt"
	"strings"

	leases "github.com/containerd/containerd/api/services/leases/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// DeleteSnapshot releases only retention leases that are provably owned by
// this snapshot. It does not remove any snapshotter resource, task, or device;
// containerd remains responsible for collecting unreferenced resources.
func (b ContainerdSnapshotLeaseBinder) DeleteSnapshot(ctx context.Context, uid string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if !restoreIDRE.MatchString(uid) || strings.TrimSpace(b.Snapshotter) == "" {
		return errors.New("snapshot UID and snapshotter are required for lease cleanup")
	}
	client, closeClient, err := b.client(ctx)
	if err != nil {
		return err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", b.namespace())
	list, err := client.List(ctx, &leases.ListRequest{})
	if err != nil {
		return fmt.Errorf("list snapshot cleanup leases: %w", err)
	}
	var owned []string
	for _, lease := range list.Leases {
		if lease.GetLabels()["sandbox.opensandbox.io/snapshot-uid"] != uid {
			continue
		}
		key := lease.GetLabels()["sandbox.opensandbox.io/snapshot-key"]
		if !restoreIDRE.MatchString(key) || lease.GetID() != snapshotLeaseID(uid, key) {
			return errors.New("snapshot cleanup lease ownership does not match")
		}
		resources, err := client.ListResources(ctx, &leases.ListResourcesRequest{ID: lease.GetID()})
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return fmt.Errorf("list snapshot cleanup lease resources: %w", err)
		}
		// An empty lease is a valid interrupted Create/AddResource operation.
		// Any extra resource would make this a shared or conflicting lease.
		if len(resources.Resources) > 1 {
			return errors.New("snapshot cleanup lease has additional resources")
		}
		for _, resource := range resources.Resources {
			if resource.GetType() != "snapshots/"+b.Snapshotter || resource.GetID() != key {
				return errors.New("snapshot cleanup lease resource does not match")
			}
		}
		owned = append(owned, lease.GetID())
	}
	// Validate all ownership/resource evidence before releasing any lease.
	for _, id := range owned {
		if _, err := client.Delete(ctx, &leases.DeleteRequest{ID: id, Sync: true}); err != nil && status.Code(err) != codes.NotFound {
			return fmt.Errorf("release snapshot cleanup lease: %w", err)
		}
	}
	return nil
}
