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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	content "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type warmPreflightReadClient struct {
	content.ContentClient
	before func(context.Context) error
}

func (c warmPreflightReadClient) Read(ctx context.Context, r *content.ReadContentRequest, opts ...grpc.CallOption) (content.Content_ReadClient, error) {
	if err := c.before(ctx); err != nil {
		return nil, err
	}
	return c.ContentClient.Read(ctx, r, opts...)
}

func seedWarmPrepareContent(t *testing.T, r WarmRecord, layout string, s *warmRuntimeStore) {
	t.Helper()
	for _, d := range r.Content {
		path := filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(d.Digest, "sha256:"))
		if d.MediaType == MediaTypeOCIIndex {
			path = filepath.Join(layout, "index.json")
		}
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		s.blobs[d.Digest] = raw
	}
}

type warmPreflightLeaseClient struct {
	leases.LeasesClient
	before func()
}

func (c warmPreflightLeaseClient) Create(ctx context.Context, r *leases.CreateRequest, opts ...grpc.CallOption) (*leases.CreateResponse, error) {
	c.before()
	return c.LeasesClient.Create(ctx, r, opts...)
}

// The old serial transport check cannot reach content Read while its start
// gate is held. Both real Prepare read gates must exit before the first write.
func TestWarmPrepareInputsOverlapBeforeMutation(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	seedWarmPrepareContent(t, r, layout, s)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	contentStarted := make(chan struct{})
	var once sync.Once
	var transportFinished, contentFinished atomic.Bool
	logger := funcr.NewJSON(func(line string) {
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) != nil {
			return
		}
		if event["stage"] == "runtime_transport" && event["msg"] == "warm stage started" {
			select {
			case <-contentStarted:
			case <-ctx.Done():
			}
		}
		if event["msg"] == "warm stage finished" && event["outcome"] == "succeeded" {
			if event["stage"] == "runtime_transport" {
				transportFinished.Store(true)
			}
			if event["stage"] == "runtime_content_existing" {
				contentFinished.Store(true)
			}
		}
	}, funcr.Options{})
	ctx = log.IntoContext(ctx, logger)
	x.Content = warmPreflightReadClient{ContentClient: x.Content, before: func(context.Context) error { once.Do(func() { close(contentStarted) }); return nil }}
	var earlyWrite atomic.Bool
	x.Leases = warmPreflightLeaseClient{LeasesClient: x.Leases, before: func() {
		if !transportFinished.Load() || !contentFinished.Load() {
			earlyWrite.Store(true)
		}
	}}
	require.NoError(t, x.Prepare(ctx, r, layout))
	require.True(t, transportFinished.Load())
	require.True(t, contentFinished.Load())
	require.False(t, earlyWrite.Load(), "runtime mutation began before both read gates completed")
	require.NotNil(t, s.images[r.Owner.ImageRef])
	require.NotNil(t, s.leases[r.Owner.LeaseID])
	require.Equal(t, 2*len(r.Content), s.contentReadCount, "existing bytes and completion both require full reads")
}

// A failed transport must cancel and join a content call that is still
// unwinding. No runtime metadata is created while the peer is blocked.
func TestWarmPrepareInputsTransportFailureJoinsContent(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	seedWarmPrepareContent(t, r, layout, s)
	path := filepath.Join(layout, "index.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	raw[0] ^= 1
	require.NoError(t, os.WriteFile(path, raw, 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	x.Content = warmPreflightReadClient{ContentClient: x.Content, before: func(ctx context.Context) error {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	}}
	logger := funcr.NewJSON(func(line string) {
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) == nil && event["stage"] == "runtime_transport" && event["msg"] == "warm stage started" {
			select {
			case <-entered:
			case <-ctx.Done():
			}
		}
	}, funcr.Options{})
	result := make(chan error, 1)
	go func() { result <- x.Prepare(log.IntoContext(ctx, logger), r, layout) }()
	select {
	case <-canceled:
	case <-ctx.Done():
		close(release)
		t.Fatal("transport did not cancel an admitted content reader")
	}
	select {
	case err := <-result:
		close(release)
		t.Fatalf("Prepare returned before content exit: %v", err)
	default:
	}
	s.mu.Lock()
	require.NotContains(t, s.images, r.Owner.ImageRef)
	require.NotContains(t, s.leases, r.Owner.LeaseID)
	s.mu.Unlock()
	close(release)
	require.ErrorContains(t, <-result, "publication object digest or size mismatch")
}

func TestWarmPrepareInputsParentStopJoinsContent(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			x, r, layout, s := warmRuntimeFixture(t)
			seedWarmPrepareContent(t, r, layout, s)
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "deadline" {
				var deadlineCancel context.CancelFunc
				parent, deadlineCancel = context.WithTimeout(parent, time.Second)
				defer deadlineCancel()
			}
			entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			x.Content = warmPreflightReadClient{ContentClient: x.Content, before: func(ctx context.Context) error {
				once.Do(func() { close(entered) })
				<-ctx.Done()
				close(canceled)
				<-release
				return ctx.Err()
			}}
			result := make(chan error, 1)
			go func() { result <- x.Prepare(parent, r, layout) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("content not entered")
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("content not canceled")
			}
			select {
			case err := <-result:
				close(release)
				t.Fatalf("Prepare returned before peer exit: %v", err)
			default:
			}
			s.mu.Lock()
			image, lease := s.images[r.Owner.ImageRef], s.leases[r.Owner.LeaseID]
			s.mu.Unlock()
			close(release)
			require.ErrorIs(t, <-result, parent.Err())
			require.Nil(t, image)
			require.Nil(t, lease)
		})
	}
}

func TestWarmPrepareInputsMissingDoesNotHideCorruption(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	seedWarmPrepareContent(t, r, layout, s)
	delete(s.blobs, r.Content[0].Digest)
	s.blobs[r.Content[1].Digest][0] ^= 1
	var imported atomic.Bool
	x.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
		imported.Store(true)
		return nil, fmt.Errorf("unexpected import")
	}
	require.ErrorContains(t, x.Prepare(context.Background(), r, layout), "bytes differ")
	require.False(t, imported.Load())
	require.NotContains(t, s.images, r.Owner.ImageRef)
	require.NotContains(t, s.leases, r.Owner.LeaseID)
}

func TestWarmPrepareInputsContentFailureJoinsTransport(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	seedWarmPrepareContent(t, r, layout, s)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	x.Content = warmPreflightReadClient{ContentClient: x.Content, before: func(context.Context) error {
		select {
		case <-entered:
		case <-ctx.Done():
			return ctx.Err()
		}
		return status.Error(codes.Unavailable, "content input unavailable")
	}}
	logger := funcr.NewJSON(func(line string) {
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) == nil && event["stage"] == "runtime_transport" && event["msg"] == "warm stage started" {
			close(entered)
			// The transport logger carries the branch context only indirectly;
			// hold its actual read gate until the content branch has failed.
			<-release
		}
		if event["stage"] == "runtime_content_existing" && event["msg"] == "warm stage finished" && event["outcome"] != "succeeded" {
			close(canceled)
		}
	}, funcr.Options{})
	result := make(chan error, 1)
	go func() { result <- x.Prepare(log.IntoContext(ctx, logger), r, layout) }()
	select {
	case <-canceled:
	case <-ctx.Done():
		close(release)
		t.Fatal("content failure not observed")
	}
	select {
	case err := <-result:
		close(release)
		t.Fatalf("Prepare returned before transport exit: %v", err)
	default:
	}
	close(release)
	require.Equal(t, codes.Unavailable, status.Code(<-result))
	require.NotContains(t, s.images, r.Owner.ImageRef)
	require.NotContains(t, s.leases, r.Owner.LeaseID)
}

// Removing the post-join inspection must allow an unwanted mutation here.
// Changes are injected after the real full content hash, before join returns.
func TestWarmPrepareInputsReinspectBeforeMutation(t *testing.T) {
	for _, mode := range []string{"foreign-image", "wrong-target", "foreign-lease", "extra-resource", "foreign-completion", "valid-completion", "gc", "corruption"} {
		t.Run(mode, func(t *testing.T) {
			x, r, layout, s := warmRuntimeFixture(t)
			r.CompletionFenceVersion = 1
			seedWarmPrepareContent(t, r, layout, s)
			var writes atomic.Int32
			s.beforeImageCreate = func(context.Context, *images.CreateImageRequest) error { writes.Add(1); return nil }
			x.Leases = warmPreflightLeaseClient{LeasesClient: x.Leases, before: func() { writes.Add(1) }}
			logger := funcr.NewJSON(func(line string) {
				var event map[string]any
				if json.Unmarshal([]byte(line), &event) != nil || event["stage"] != "runtime_content_existing" || event["msg"] != "warm stage finished" || event["outcome"] != "succeeded" {
					return
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				switch mode {
				case "foreign-image", "wrong-target":
					item := &images.Image{Name: r.Owner.ImageRef, Target: warmImageDescriptor(r.Owner), Labels: warmRuntimeLabels(r.Owner)}
					if mode == "foreign-image" {
						item.Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
					} else {
						item.Target.Size++
					}
					s.images[item.Name] = item
				case "foreign-lease", "extra-resource":
					item := &leases.Lease{ID: r.Owner.LeaseID, Labels: warmRuntimeLabels(r.Owner)}
					if mode == "foreign-lease" {
						item.Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
					} else {
						s.resources[item.ID] = []*leases.Resource{{Type: "content", ID: "foreign"}}
					}
					s.leases[item.ID] = item
				case "foreign-completion", "valid-completion":
					labels, err := warmCompletionLabels(r)
					if err != nil {
						panic(err)
					}
					if mode == "foreign-completion" {
						labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
					}
					s.images[warmCompletionRef(r)] = &images.Image{Name: warmCompletionRef(r), Target: warmImageDescriptor(r.Owner), Labels: labels}
					s.images[r.Owner.ImageRef] = &images.Image{Name: r.Owner.ImageRef, Target: warmImageDescriptor(r.Owner), Labels: warmRuntimeLabels(r.Owner)}
					s.leases[r.Owner.LeaseID] = &leases.Lease{ID: r.Owner.LeaseID, Labels: warmRuntimeLabels(r.Owner)}
					for _, d := range r.Content {
						s.resources[r.Owner.LeaseID] = append(s.resources[r.Owner.LeaseID], &leases.Resource{Type: "content", ID: d.Digest})
					}
				case "gc":
					delete(s.blobs, r.Content[0].Digest)
				case "corruption":
					s.blobs[r.Content[0].Digest][0] ^= 1
				}
			}, funcr.Options{})
			err := x.Prepare(log.IntoContext(context.Background(), logger), r, layout)
			if mode == "valid-completion" {
				require.NoError(t, err)
				require.Equal(t, 2*len(r.Content), s.contentReadCount)
			} else {
				require.Error(t, err)
			}
			if mode != "gc" && mode != "corruption" {
				require.Zero(t, writes.Load(), "post-read ownership change must not authorize new metadata")
			}
			if mode == "gc" {
				require.NotContains(t, s.images, warmCompletionRef(r))
			}
			if mode == "corruption" {
				require.ErrorContains(t, err, "bytes differ")
			}
		})
	}
}

func TestWarmPrepareInputsPartialMissingRetainsFullReads(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	seedWarmPrepareContent(t, r, layout, s)
	delete(s.blobs, r.Content[0].Digest)
	require.NoError(t, x.Prepare(context.Background(), r, layout))
	require.Equal(t, 3*len(r.Content)-1, s.contentReadCount, "existing, all imported and final completion hashes remain")
}

func TestWarmPrepareInputsExistingCompletionRetainsFullReads(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	r.CompletionFenceVersion = 1
	require.NoError(t, x.Prepare(context.Background(), r, layout))
	before := s.contentReadCount
	s.beforeImageCreate = func(context.Context, *images.CreateImageRequest) error { return fmt.Errorf("unexpected image write") }
	x.Leases = warmPreflightLeaseClient{LeasesClient: x.Leases, before: func() { t.Error("unexpected lease write") }}
	require.NoError(t, x.Prepare(context.Background(), r, layout))
	require.Equal(t, len(r.Content), s.contentReadCount-before)
}
