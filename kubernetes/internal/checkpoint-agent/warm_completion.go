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
	"encoding/json"
	"errors"
	"fmt"

	images "github.com/containerd/containerd/api/services/images/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const warmCompletionLabel = "sandbox.opensandbox.io/warm-completion"

// A completion image is created only after every earlier runtime write has
// returned and the image, content and lease have been verified. Create is the
// last mutation in Prepare. After it commits, no caller can submit more writes
// for this attempt; a replacement also holds the inherited mapping UID lock.
func warmCompletionRef(r WarmRecord) string {
	return "osb-warm-completed/" + warmOperationKey(r.Owner.Identity)
}

func warmCompletionLabels(r WarmRecord) (map[string]string, error) {
	owner := r.Owner
	owner.StartedAt, owner.Deadline = owner.StartedAt.UTC(), owner.Deadline.UTC()
	raw, err := json.Marshal(struct {
		Protocol int
		Owner    WarmOwner
		Content  []WarmContent
	}{r.CompletionFenceVersion, owner, r.Content})
	if err != nil {
		return nil, err
	}
	labels := warmRuntimeLabels(owner)
	labels[warmCompletionLabel] = fmt.Sprintf("v1:%x", sha256.Sum256(raw))
	return labels, nil
}

func (rpc warmRuntimeClients) inspectCompletion(ctx context.Context, r WarmRecord) (*images.Image, error) {
	if r.CompletionFenceVersion == 0 {
		return nil, nil
	}
	response, err := rpc.images.Get(ctx, &images.GetImageRequest{Name: warmCompletionRef(r)})
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	image := response.GetImage()
	target, want := image.GetTarget(), warmImageDescriptor(r.Owner)
	labels, err := warmCompletionLabels(r)
	if err != nil {
		return nil, err
	}
	if image.GetName() != warmCompletionRef(r) || target == nil || target.Digest != want.Digest ||
		target.Size != want.Size || target.MediaType != want.MediaType || !warmImageLabelsMatch(image.GetLabels(), labels) {
		return nil, errors.New("warm completion image ownership, content receipt or target differs")
	}
	return image, nil
}

func (rpc warmRuntimeClients) verifyCompletion(ctx context.Context, r WarmRecord) error {
	if r.CompletionFenceVersion != 0 {
		marker, err := rpc.inspectCompletion(ctx, r)
		if err != nil {
			return err
		}
		if marker == nil {
			return errors.New("warm final runtime completion image is missing")
		}
	}
	if err := rpc.verify(ctx, r); err != nil {
		return err
	}
	if r.CompletionFenceVersion == 0 {
		return nil
	}
	marker, err := rpc.inspectCompletion(ctx, r)
	if err != nil {
		return err
	}
	if marker == nil {
		return errors.New("warm final runtime completion image is missing")
	}
	return contextError(ctx)
}

// RecoverCompletion is read-only. A fully populated legacy image/lease is not
// enough: only a journal that opted into the last-write protocol before effects
// can use the exact completion image as a runtime commit receipt. The executor
// must hold the UID lock and recheck its persisted consumer before saving.
func (x *ContainerdWarmRuntime) RecoverCompletion(ctx context.Context, r WarmRecord) error {
	if err := validateWarmRecord(r); err != nil {
		return err
	}
	if r.CompletionFenceVersion != 1 || !r.MutationsStarted || r.MutationsFinished || r.CleanupStarted {
		return errors.New("warm attempt lacks a recoverable final-write protocol")
	}
	return x.Verify(ctx, r)
}
