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
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	content "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	containertypes "github.com/containerd/containerd/api/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// ContainerdWarmRuntime only imports content and owns a unique image/lease.
// Callers must hold the mapping operation lock, persist the WarmRecord before
// effects and fence Kubernetes ownership. A receipt alone grants no authority.
// No task, container, snapshotter or forced-content deletion API is exposed.
type ContainerdWarmRuntime struct {
	Importer *ContainerdOCIImporter
	Images   images.ImagesClient
	Leases   leases.LeasesClient
	Content  content.ContentClient
}

type warmRuntimeClients struct {
	images  images.ImagesClient
	leases  leases.LeasesClient
	content content.ContentClient
}
type warmRuntimeState struct {
	image      *images.Image
	completion *images.Image
	lease      *leases.Lease
	resources  map[string]bool
}

func warmRuntimeLabels(owner WarmOwner) map[string]string {
	return map[string]string{
		"sandbox.opensandbox.io/warm-uid":            owner.Identity.CRUID,
		"sandbox.opensandbox.io/warm-generation":     strconv.FormatInt(owner.Identity.Generation, 10),
		"sandbox.opensandbox.io/warm-operation":      owner.Identity.OperationID,
		"sandbox.opensandbox.io/warm-namespace":      owner.Namespace,
		"sandbox.opensandbox.io/warm-name":           owner.MappingName,
		"sandbox.opensandbox.io/warm-node":           owner.NodeName,
		"sandbox.opensandbox.io/snapshot-uid":        owner.Binding.SnapshotUID,
		"sandbox.opensandbox.io/snapshot-generation": strconv.FormatInt(owner.Binding.SnapshotGeneration, 10),
		"sandbox.opensandbox.io/manifest-digest":     owner.Binding.ManifestDigest,
		"sandbox.opensandbox.io/artifact-digest":     owner.Binding.ArtifactDigest,
	}
}

// The CRI image service may add this exact label after Create. It carries no
// OpenSandbox ownership authority. All owned labels and unknown extras remain
// strict; leases do not participate in CRI image metadata maintenance.
func warmImageLabelsMatch(actual, expected map[string]string) bool {
	count := len(expected)
	if value, ok := actual["io.cri-containerd.image"]; ok {
		if value != "managed" {
			return false
		}
		count++
	}
	if len(actual) != count {
		return false
	}
	for key, value := range expected {
		if got, ok := actual[key]; !ok || got != value {
			return false
		}
	}
	return true
}

func warmImageDescriptor(owner WarmOwner) *containertypes.Descriptor {
	return &containertypes.Descriptor{Digest: owner.Binding.ArtifactDigest, Size: owner.Binding.ArtifactSizeBytes, MediaType: MediaTypeOCIIndex}
}

func (x *ContainerdWarmRuntime) clients(ctx context.Context, owner WarmOwner) (warmRuntimeClients, func(), error) {
	if x == nil {
		return warmRuntimeClients{}, nil, errors.New("warm runtime adapter is required")
	}
	if x.Images != nil && x.Leases != nil && x.Content != nil {
		return warmRuntimeClients{x.Images, x.Leases, x.Content}, func() {}, nil
	}
	if x.Images != nil || x.Leases != nil || x.Content != nil {
		return warmRuntimeClients{}, nil, errors.New("warm runtime clients must share one complete runtime context")
	}
	conn, err := grpc.DialContext(ctx, "unix://"+owner.Runtime.Address, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", owner.Runtime.Address)
	}))
	if err != nil {
		return warmRuntimeClients{}, nil, err
	}
	return warmRuntimeClients{images.NewImagesClient(conn), leases.NewLeasesClient(conn), content.NewContentClient(conn)}, func() { _ = conn.Close() }, nil
}

// Prepare reuses verified content where present; only missing content invokes
// the no-unpack importer. Partial failures preserve ownership for the executor
// to account for. They never imply that an interrupted external call stopped.
func (x *ContainerdWarmRuntime) Prepare(ctx context.Context, record WarmRecord, layout string) error {
	if err := validateWarmRecord(record); err != nil {
		return err
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	if !record.MutationsStarted || record.CleanupStarted || record.CleanupComplete {
		return errors.New("warm import requires started, non-cleanup operation intent")
	}
	if record.MutationsFinished {
		return x.Verify(ctx, record)
	}
	if !time.Now().Before(record.Owner.Deadline) {
		return fmt.Errorf("warm import absolute deadline expired: %w", context.DeadlineExceeded)
	}
	ctx, cancel := context.WithDeadline(ctx, record.Owner.Deadline)
	defer cancel()
	if x == nil || x.Importer == nil {
		return errors.New("warm OCI importer is required")
	}
	address := strings.TrimPrefix(strings.TrimSpace(x.Importer.Address), "unix://")
	if address == "" {
		address = DefaultContainerdSocket
	}
	if address != record.Owner.Runtime.Address || x.Importer.Namespace != record.Owner.Runtime.Namespace {
		return errors.New("warm importer runtime differs from sealed ownership")
	}
	rpc, closeClient, err := x.clients(ctx, record.Owner)
	if err != nil {
		return err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", record.Owner.Runtime.Namespace)
	state, err := rpc.inspect(ctx, record)
	if err != nil {
		return err
	}
	if state.completion != nil {
		finish := beginWarmStage(ctx, record.Owner, "runtime_transport")
		err = verifyWarmRuntimeTransport(ctx, record, layout)
		finish(err)
		if err != nil {
			return err
		}
		finish = beginWarmStage(ctx, record.Owner, "runtime_completion")
		err = rpc.verifyCompletion(ctx, record)
		finish(err)
		return err
	}
	var missing bool
	err = runWarmPublicationChecks(ctx,
		func(checkCtx context.Context) error {
			finish := beginWarmStage(checkCtx, record.Owner, "runtime_transport")
			err := verifyWarmRuntimeTransport(checkCtx, record, layout)
			finish(err)
			return err
		},
		func(checkCtx context.Context) error {
			finish := beginWarmStage(checkCtx, record.Owner, "runtime_content_existing")
			var err error
			missing, err = rpc.verifyContent(checkCtx, record.Content)
			finish(err)
			return err
		})
	if err != nil {
		return err
	}
	// Readers have joined. Their group context is canceled even on success;
	// use the parent and reject identity drift before the first mutation.
	state, err = rpc.inspect(ctx, record)
	if err != nil {
		return err
	}
	if state.completion != nil {
		finish := beginWarmStage(ctx, record.Owner, "runtime_completion")
		err = rpc.verifyCompletion(ctx, record)
		finish(err)
		return err
	}
	// Preflight both identities before creating either object. Never repair a
	// foreign lease/image by replacing labels or rebinding its target.
	if state.lease == nil {
		if _, err := rpc.leases.Create(ctx, &leases.CreateRequest{ID: record.Owner.LeaseID, Labels: warmRuntimeLabels(record.Owner)}); err != nil && status.Code(err) != codes.AlreadyExists {
			return err
		}
	}
	if _, err := rpc.inspect(ctx, record); err != nil {
		return err
	}
	if state.image == nil {
		if _, err := rpc.images.Create(ctx, &images.CreateImageRequest{Image: &images.Image{Name: record.Owner.ImageRef, Target: warmImageDescriptor(record.Owner), Labels: warmRuntimeLabels(record.Owner)}}); err != nil && status.Code(err) != codes.AlreadyExists {
			return err
		}
	}
	if _, err := rpc.inspect(ctx, record); err != nil {
		return err
	}
	var finish func(error)
	if missing {
		importer := *x.Importer
		importer.StagingDir = filepath.Join(record.Owner.WorkRoot, ".warm-imports", record.Owner.Identity.CRUID, strconv.FormatInt(record.Owner.Identity.Generation, 10), record.Owner.Identity.OperationID)
		finish = beginWarmStage(ctx, record.Owner, "runtime_import")
		err = importer.Import(ctx, layout, record.Owner.ImageRef)
		finish(err)
		if err != nil {
			return err
		}
		finish = beginWarmStage(ctx, record.Owner, "runtime_content_imported")
		missing, err = rpc.verifyContent(ctx, record.Content)
		finish(err)
		if err != nil {
			return err
		}
		if missing {
			return errors.New("warm import did not publish every content descriptor")
		}
	}
	for _, d := range record.Content {
		if _, err := rpc.leases.AddResource(ctx, &leases.AddResourceRequest{ID: record.Owner.LeaseID, Resource: &leases.Resource{Type: "content", ID: d.Digest}}); err != nil {
			return err
		}
	}
	finish = beginWarmStage(ctx, record.Owner, "runtime_metadata")
	err = rpc.verifyMetadata(ctx, record)
	finish(err)
	if err != nil {
		return err
	}
	if record.CompletionFenceVersion == 1 {
		labels, err := warmCompletionLabels(record)
		if err != nil {
			return err
		}
		// Final mutation: no content/image/lease writes follow this Create.
		_, err = rpc.images.Create(ctx, &images.CreateImageRequest{Image: &images.Image{Name: warmCompletionRef(record), Target: warmImageDescriptor(record.Owner), Labels: labels}})
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return err
		}
	}
	finish = beginWarmStage(ctx, record.Owner, "runtime_completion")
	err = rpc.verifyCompletion(ctx, record)
	finish(err)
	return err
}

// Verify is also used for periodic Ready checks, so the original import's
// deadline does not expire a valid retained mapping. Caller timeouts still apply.
func (x *ContainerdWarmRuntime) Verify(ctx context.Context, record WarmRecord) error {
	if err := validateWarmRecord(record); err != nil {
		return err
	}
	if record.PreparationOnly {
		return errors.New("warm verification requires sealed runtime content")
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	rpc, closeClient, err := x.clients(ctx, record.Owner)
	if err != nil {
		return err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", record.Owner.Runtime.Namespace)
	return rpc.verifyCompletion(ctx, record)
}

func (rpc warmRuntimeClients) inspect(ctx context.Context, r WarmRecord) (warmRuntimeState, error) {
	state := warmRuntimeState{resources: map[string]bool{}}
	marker, err := rpc.inspectCompletion(ctx, r)
	if err != nil {
		return state, err
	}
	state.completion = marker
	response, err := rpc.images.Get(ctx, &images.GetImageRequest{Name: r.Owner.ImageRef})
	if err != nil && status.Code(err) != codes.NotFound {
		return state, err
	}
	if err == nil {
		state.image = response.GetImage()
		target := state.image.GetTarget()
		expected := warmImageDescriptor(r.Owner)
		if state.image.GetName() != r.Owner.ImageRef || target == nil || target.Digest != expected.Digest || target.Size != expected.Size || target.MediaType != expected.MediaType || !warmImageLabelsMatch(state.image.GetLabels(), warmRuntimeLabels(r.Owner)) {
			return state, errors.New("warm image ownership or target differs")
		}
	}
	list, err := rpc.leases.List(ctx, &leases.ListRequest{})
	if err != nil {
		return state, err
	}
	for _, l := range list.GetLeases() {
		if l.GetID() != r.Owner.LeaseID {
			continue
		}
		if state.lease != nil || !reflect.DeepEqual(l.GetLabels(), warmRuntimeLabels(r.Owner)) {
			return state, errors.New("warm content lease ownership or lifetime differs")
		}
		state.lease = l
	}
	if state.lease == nil {
		return state, nil
	}
	resources, err := rpc.leases.ListResources(ctx, &leases.ListResourcesRequest{ID: r.Owner.LeaseID})
	if err != nil {
		return state, err
	}
	expected := map[string]bool{}
	for _, d := range r.Content {
		expected[d.Digest] = true
	}
	for _, item := range resources.GetResources() {
		if item.GetType() != "content" || !expected[item.GetID()] || state.resources[item.GetID()] {
			return state, errors.New("warm lease contains an unaccounted or repeated resource")
		}
		state.resources[item.GetID()] = true
	}
	return state, nil
}

func (rpc warmRuntimeClients) verify(ctx context.Context, r WarmRecord) error {
	return rpc.verifyWithContent(ctx, r, true)
}

// verifyMetadata rechecks immutable digest-addressed content after a full
// hash and lease protection. It detects GC/size/digest drift without rereading
// a multi-GiB object. Recovery and retained verification still use verify.
func (rpc warmRuntimeClients) verifyMetadata(ctx context.Context, r WarmRecord) error {
	return rpc.verifyWithContent(ctx, r, false)
}

func (rpc warmRuntimeClients) verifyWithContent(ctx context.Context, r WarmRecord, hashContent bool) error {
	state, err := rpc.inspect(ctx, r)
	if err != nil {
		return err
	}
	if state.image == nil || state.lease == nil || len(state.resources) != len(r.Content) {
		return errors.New("warm image, lease or protected content is missing")
	}
	missing, err := rpc.verifyContentMode(ctx, r.Content, hashContent)
	if err != nil {
		return err
	}
	if missing {
		return errors.New("warm runtime content is missing")
	}
	// Hashing may overlap GC or an external ownership change. Re-read the
	// metadata before the executor's own fresh Kubernetes/Ready CAS fence.
	state, err = rpc.inspect(ctx, r)
	if err != nil {
		return err
	}
	if state.image == nil || state.lease == nil || len(state.resources) != len(r.Content) {
		return errors.New("warm protection changed while verifying content")
	}
	return contextError(ctx)
}

// verifyContent reads all present objects, including when another is missing.
// A corrupt existing object is an error, not permission to overwrite it.
func (rpc warmRuntimeClients) verifyContent(ctx context.Context, descriptors []WarmContent) (bool, error) {
	return rpc.verifyContentMode(ctx, descriptors, true)
}

func (rpc warmRuntimeClients) verifyContentMode(ctx context.Context, descriptors []WarmContent, hashBytes bool) (bool, error) {
	missing := false
	for _, d := range descriptors {
		info, err := rpc.content.Info(ctx, &content.InfoRequest{Digest: d.Digest})
		if status.Code(err) == codes.NotFound {
			missing = true
			continue
		}
		if err != nil {
			return false, err
		}
		if info.GetInfo().GetDigest() != d.Digest || info.GetInfo().GetSize() != d.SizeBytes {
			return false, errors.New("warm content metadata differs from its descriptor")
		}
		if !hashBytes {
			continue
		}
		stream, err := rpc.content.Read(ctx, &content.ReadContentRequest{Digest: d.Digest})
		if status.Code(err) == codes.NotFound {
			missing = true
			continue
		}
		if err != nil {
			return false, err
		}
		hash := sha256.New()
		var offset int64
		objectMissing := false
		for {
			part, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if status.Code(err) == codes.NotFound && offset == 0 {
				missing = true
				objectMissing = true
				break
			}
			if err != nil {
				return false, err
			}
			if part.GetOffset() != offset || int64(len(part.GetData())) > d.SizeBytes-offset || len(part.GetData()) == 0 {
				return false, errors.New("warm content read has an invalid offset or length")
			}
			_, _ = hash.Write(part.GetData())
			offset += int64(len(part.GetData()))
		}
		if objectMissing {
			continue
		}
		if offset != d.SizeBytes || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != d.Digest {
			return false, errors.New("warm content bytes differ from their sealed descriptor")
		}
	}
	return missing, contextError(ctx)
}

// Cleanup only accepts positive mutation-completion evidence. The executor
// must retain uncertain interrupted operations until adoption proves completion.
func (x *ContainerdWarmRuntime) Cleanup(ctx context.Context, r WarmRecord) error {
	if err := validateWarmRecord(r); err != nil {
		return err
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	if !r.MutationsFinished || !r.CleanupStarted {
		return errors.New("warm cleanup requires completed runtime mutations and persisted cleanup intent")
	}
	rpc, closeClient, err := x.clients(ctx, r.Owner)
	if err != nil {
		return err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", r.Owner.Runtime.Namespace)
	state, err := rpc.inspect(ctx, r)
	if err != nil {
		return err
	}
	if r.CleanupComplete && (state.image != nil || state.lease != nil || state.completion != nil) {
		return errors.New("warm effects reappeared after cleanup completion")
	}
	if state.image != nil {
		_, err = rpc.images.Delete(ctx, &images.DeleteImageRequest{Name: r.Owner.ImageRef, Target: warmImageDescriptor(r.Owner), Sync: true})
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		_, err = rpc.images.Get(ctx, &images.GetImageRequest{Name: r.Owner.ImageRef})
		if status.Code(err) != codes.NotFound {
			if err != nil {
				return err
			}
			return errors.New("warm image still exists or changed during conditional cleanup")
		}
	}
	state, err = rpc.inspect(ctx, r)
	if err != nil {
		return err
	}
	if state.image != nil {
		return errors.New("warm image reappeared during cleanup")
	}
	if state.lease != nil {
		_, err = rpc.leases.Delete(ctx, &leases.DeleteRequest{ID: r.Owner.LeaseID, Sync: true})
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
	}
	if state.completion != nil {
		_, err = rpc.images.Delete(ctx, &images.DeleteImageRequest{Name: warmCompletionRef(r), Target: warmImageDescriptor(r.Owner), Sync: true})
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
	}
	state, err = rpc.inspect(ctx, r)
	if err != nil {
		return err
	}
	if state.image != nil || state.lease != nil || state.completion != nil {
		return errors.New("warm runtime cleanup is incomplete")
	}
	return contextError(ctx)
}
