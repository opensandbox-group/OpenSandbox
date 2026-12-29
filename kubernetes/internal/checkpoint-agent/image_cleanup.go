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
	"net"
	"strings"

	images "github.com/containerd/containerd/api/services/images/v1"
	containertypes "github.com/containerd/containerd/api/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// ContainerdImageCleaner removes an exact imported image reference. It never
// deletes tasks, containers, or content objects; unreferenced content is left
// to containerd GC. Target-conditional deletion fences concurrent replacement.
type ContainerdImageCleaner struct {
	Address   string
	Namespace string
	Client    images.ImagesClient
}

func (c ContainerdImageCleaner) Delete(ctx context.Context, name string, artifact ArtifactRef) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if !imageReferencePattern.MatchString(name) || strings.TrimSpace(c.Namespace) == "" || ValidateArtifact(artifact) != nil || artifact.MediaType != MediaTypeOCIIndex {
		return errors.New("image cleanup requires a reference, namespace, and exact OCI index descriptor")
	}
	rpc, closeClient, err := c.client(ctx)
	if err != nil {
		return err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", c.Namespace)
	current, err := rpc.Get(ctx, &images.GetImageRequest{Name: name})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect cleanup image: %w", err)
	}
	target := current.GetImage().GetTarget()
	if current.GetImage().GetName() != name || target == nil || target.Digest != artifact.Digest || target.Size != artifact.SizeBytes || target.MediaType != artifact.MediaType {
		return errors.New("image cleanup target does not match publication")
	}
	_, err = rpc.Delete(ctx, &images.DeleteImageRequest{Name: name, Sync: true, Target: &containertypes.Descriptor{Digest: artifact.Digest, Size: artifact.SizeBytes, MediaType: artifact.MediaType}})
	if status.Code(err) == codes.NotFound {
		// Containerd also reports NotFound when the image still exists under
		// another target. Only a fresh absence proves an idempotent deletion.
		_, checkErr := rpc.Get(ctx, &images.GetImageRequest{Name: name})
		if status.Code(checkErr) == codes.NotFound {
			return nil
		}
		if checkErr != nil {
			return fmt.Errorf("recheck cleanup image: %w", checkErr)
		}
		return errors.New("image cleanup target changed during deletion")
	}
	if err != nil {
		return fmt.Errorf("delete cleanup image: %w", err)
	}
	return nil
}

func (c ContainerdImageCleaner) client(ctx context.Context) (images.ImagesClient, func(), error) {
	if c.Client != nil {
		return c.Client, func() {}, nil
	}
	address := strings.TrimSpace(c.Address)
	if address == "" {
		address = DefaultContainerdSocket
	}
	conn, err := grpc.DialContext(ctx, "unix://"+strings.TrimPrefix(address, "unix://"), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", strings.TrimPrefix(address, "unix://"))
	}))
	if err != nil {
		return nil, nil, fmt.Errorf("dial containerd images: %w", err)
	}
	return images.NewImagesClient(conn), func() { _ = conn.Close() }, nil
}
