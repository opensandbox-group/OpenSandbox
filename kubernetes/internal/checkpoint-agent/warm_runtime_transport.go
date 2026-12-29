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
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// Recheck the exact journaled bytes at the adapter boundary. No source archive
// or resolver can be substituted here: their verified descriptors were sealed
// by the executor before it persisted operation intent.
func verifyWarmRuntimeTransport(ctx context.Context, r WarmRecord, layout string) error {
	if !filepath.IsAbs(layout) || filepath.Clean(layout) != layout {
		return errors.New("warm OCI transport requires an absolute canonical path")
	}
	if err := validateRealDirectoryAncestors(filepath.Join(layout, "blobs", "sha256")); err != nil {
		return err
	}
	artifact := ArtifactRef{URI: fileURI(filepath.Join(layout, "index.json")), Digest: r.Owner.Binding.ArtifactDigest, SizeBytes: r.Owner.Binding.ArtifactSizeBytes, MediaType: MediaTypeOCIIndex}
	verified, err := inspectWarmOCITransport(ctx, artifact)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(verified.Content, r.Content) {
		return errors.New("warm OCI transport descriptors differ from durable intent")
	}
	for _, d := range r.Content {
		path := filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(d.Digest, "sha256:"))
		if d.MediaType == MediaTypeOCIIndex {
			path = filepath.Join(layout, "index.json")
		}
		if err := regularFile(path); err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if info.Size() != d.SizeBytes {
			return errors.New("warm OCI transport content size changed")
		}
		digest, err := fileDigest(ctx, path)
		if err != nil {
			return err
		}
		if digest != d.Digest {
			return errors.New("warm OCI transport content digest changed")
		}
	}
	return contextError(ctx)
}
