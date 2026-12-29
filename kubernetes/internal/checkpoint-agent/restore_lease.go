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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"time"

	leases "github.com/containerd/containerd/api/services/leases/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// SnapshotLeaseID returns the deterministic lease identity reserved for one
// source snapshot key. A separate lease per key keeps ownership auditable and
// avoids treating a lease that protects only one disk as a lease for both.
func snapshotLeaseID(snapshotUID, snapshotKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(snapshotUID) + "\x00" + strings.TrimSpace(snapshotKey)))
	return "osb-snap-" + hex.EncodeToString(sum[:])[:48]
}

// SnapshotLeaseResource is the read-only part of a containerd lease resource.
type SnapshotLeaseResource struct {
	Type string
	ID   string
}

// ContainerdSnapshotLeaseReader verifies that a lease still protects the exact
// source snapshot key. A lease ID without this resource reference is not
// ownership evidence.
type ContainerdSnapshotLeaseReader struct {
	Address     string
	Namespace   string
	Snapshotter string
	Client      leases.LeasesClient
}

// ContainerdSnapshotLeaseBinder creates the deterministic lease used to retain
// one source snapshot key. It is deliberately separate from the reader so a
// caller must explicitly opt in to the metadata mutation.
type ContainerdSnapshotLeaseBinder struct {
	ContainerdSnapshotLeaseReader
}

func (b ContainerdSnapshotLeaseBinder) Ensure(ctx context.Context, snapshotUID, snapshotKey string) (string, error) {
	if err := contextError(ctx); err != nil {
		return "", err
	}
	snapshotUID = strings.TrimSpace(snapshotUID)
	snapshotKey = strings.TrimSpace(snapshotKey)
	if snapshotUID == "" || !restoreIDRE.MatchString(snapshotUID) {
		return "", fmt.Errorf("invalid snapshot UID")
	}
	if snapshotKey == "" || !restoreIDRE.MatchString(snapshotKey) {
		return "", fmt.Errorf("invalid snapshot key")
	}
	if strings.TrimSpace(b.Snapshotter) == "" {
		return "", fmt.Errorf("snapshotter is required")
	}
	client, closeClient, err := b.client(ctx)
	if err != nil {
		return "", err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", b.namespace())
	leaseID := snapshotLeaseID(snapshotUID, snapshotKey)
	if err := b.verifyWithClient(ctx, client, leaseID, snapshotKey); err == nil {
		return leaseID, nil
	} else if !strings.Contains(err.Error(), "not found") {
		return "", err
	}
	if _, err := client.Create(ctx, &leases.CreateRequest{ID: leaseID, Labels: map[string]string{
		"sandbox.opensandbox.io/snapshot-uid": snapshotUID,
		"sandbox.opensandbox.io/snapshot-key": snapshotKey,
	}}); err != nil {
		// A concurrent caller may have created it; verify that it is the exact
		// lease before treating the operation as idempotent.
		if verifyErr := b.verifyWithClient(ctx, client, leaseID, snapshotKey); verifyErr == nil {
			return leaseID, nil
		}
		return "", fmt.Errorf("create snapshot lease: %w", err)
	}
	if _, err := client.AddResource(ctx, &leases.AddResourceRequest{ID: leaseID, Resource: &leases.Resource{Type: "snapshots/" + b.Snapshotter, ID: snapshotKey}}); err != nil {
		_, _ = client.Delete(ctx, &leases.DeleteRequest{ID: leaseID, Sync: true})
		return "", fmt.Errorf("bind snapshot lease: %w", err)
	}
	if err := b.verifyWithClient(ctx, client, leaseID, snapshotKey); err != nil {
		_, _ = client.Delete(ctx, &leases.DeleteRequest{ID: leaseID, Sync: true})
		return "", fmt.Errorf("verify snapshot lease: %w", err)
	}
	return leaseID, nil
}

func (b ContainerdSnapshotLeaseBinder) verifyWithClient(ctx context.Context, client leases.LeasesClient, leaseID, snapshotKey string) error {
	list, err := client.List(ctx, &leases.ListRequest{})
	if err != nil {
		return fmt.Errorf("list leases: %w", err)
	}
	found := false
	for _, item := range list.Leases {
		if item.GetID() == leaseID {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("lease %q not found", leaseID)
	}
	resources, err := client.ListResources(ctx, &leases.ListResourcesRequest{ID: leaseID})
	if err != nil {
		return fmt.Errorf("list lease resources: %w", err)
	}
	wantType := "snapshots/" + b.Snapshotter
	for _, resource := range resources.Resources {
		if resource.GetType() == wantType && resource.GetID() == snapshotKey {
			return nil
		}
	}
	return fmt.Errorf("lease %q does not reference snapshot %q as %s", leaseID, snapshotKey, wantType)
}

func (r ContainerdSnapshotLeaseReader) Verify(ctx context.Context, leaseID, snapshotKey string) error {
	return r.verify(ctx, leaseID, snapshotKey, "")
}

// VerifyOwned verifies the deterministic lease identity and its ownership
// labels in addition to the resource binding and lifetime checks.
func (r ContainerdSnapshotLeaseReader) VerifyOwned(ctx context.Context, snapshotUID, snapshotKey string) error {
	if !restoreIDRE.MatchString(snapshotUID) {
		return fmt.Errorf("invalid snapshot UID")
	}
	return r.verify(ctx, snapshotLeaseID(snapshotUID, snapshotKey), snapshotKey, snapshotUID)
}

func (r ContainerdSnapshotLeaseReader) verify(ctx context.Context, leaseID, snapshotKey, snapshotUID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	leaseID = strings.TrimSpace(leaseID)
	snapshotKey = strings.TrimSpace(snapshotKey)
	if leaseID == "" || !restoreIDRE.MatchString(leaseID) {
		return fmt.Errorf("invalid lease ID")
	}
	if snapshotKey == "" || !restoreIDRE.MatchString(snapshotKey) {
		return fmt.Errorf("invalid snapshot key")
	}
	if strings.TrimSpace(r.Snapshotter) == "" {
		return fmt.Errorf("snapshotter is required")
	}
	client, closeClient, err := r.client(ctx)
	if err != nil {
		return err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", r.namespace())
	list, err := client.List(ctx, &leases.ListRequest{})
	if err != nil {
		return fmt.Errorf("list leases: %w", err)
	}
	var found *leases.Lease
	for _, item := range list.Leases {
		if item.GetID() == leaseID {
			found = item
			break
		}
	}
	if found == nil {
		return fmt.Errorf("lease %q not found", leaseID)
	}
	if snapshotUID != "" && (found.GetLabels()["sandbox.opensandbox.io/snapshot-uid"] != snapshotUID || found.GetLabels()["sandbox.opensandbox.io/snapshot-key"] != snapshotKey) {
		return fmt.Errorf("lease %q ownership labels do not match snapshot UID/key", leaseID)
	}
	if raw := strings.TrimSpace(found.GetLabels()["containerd.io/gc.expire"]); raw != "" {
		expires, parseErr := time.Parse(time.RFC3339Nano, raw)
		if parseErr != nil {
			return fmt.Errorf("lease %q expiry is invalid: %w", leaseID, parseErr)
		}
		if !expires.After(time.Now()) {
			return fmt.Errorf("lease %q expires at %s", leaseID, expires.UTC().Format(time.RFC3339Nano))
		}
	}
	resources, err := client.ListResources(ctx, &leases.ListResourcesRequest{ID: leaseID})
	if err != nil {
		return fmt.Errorf("list lease resources: %w", err)
	}
	if snapshotUID != "" && len(resources.Resources) != 1 {
		return fmt.Errorf("owned lease %q must reference exactly one source snapshot", leaseID)
	}
	wantType := "snapshots/" + strings.TrimSpace(r.Snapshotter)
	for _, resource := range resources.Resources {
		if resource.GetType() == wantType && resource.GetID() == snapshotKey {
			return nil
		}
	}
	return fmt.Errorf("lease %q does not reference snapshot %q as %s", leaseID, snapshotKey, wantType)
}

func (r ContainerdSnapshotLeaseReader) namespace() string {
	if value := strings.TrimSpace(r.Namespace); value != "" {
		return value
	}
	return "k8s.io"
}

func (r ContainerdSnapshotLeaseReader) client(ctx context.Context) (leases.LeasesClient, func(), error) {
	if r.Client != nil {
		return r.Client, func() {}, nil
	}
	address := strings.TrimSpace(r.Address)
	if address == "" {
		address = DefaultContainerdSocket
	}
	conn, err := grpc.DialContext(ctx, "unix://"+strings.TrimPrefix(address, "unix://"), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", strings.TrimPrefix(address, "unix://"))
	}))
	if err != nil {
		return nil, nil, fmt.Errorf("dial containerd leases: %w", err)
	}
	return leases.NewLeasesClient(conn), func() { _ = conn.Close() }, nil
}
