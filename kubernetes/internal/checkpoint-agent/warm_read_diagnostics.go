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
	"io"
	"sync/atomic"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

type warmPublicationScopeKey struct{}
type warmPublicationCounterKey struct{}

type warmPublicationScope struct {
	owner WarmOwner
}

func withWarmPublicationDiagnostics(ctx context.Context, owner WarmOwner, pass string) context.Context {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("publicationPass", pass))
	return context.WithValue(ctx, warmPublicationScopeKey{}, warmPublicationScope{owner: owner})
}

type warmPublicationCountingReader struct {
	reader io.Reader
	bytes  *atomic.Uint64
}

func (r *warmPublicationCountingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.bytes.Add(uint64(n))
	}
	return n, err
}

// Only the innermost, branch-local scope counts reads. Without it, retain the
// original reader. This is returned reader bytes, not physical disk I/O.
func warmPublicationReader(ctx context.Context, reader io.Reader) io.Reader {
	counter, ok := ctx.Value(warmPublicationCounterKey{}).(*atomic.Uint64)
	if !ok {
		return reader
	}
	return &warmPublicationCountingReader{reader: reader, bytes: counter}
}

func runWarmPublicationInventoryChecks(ctx context.Context, resolver, archive, oci func(context.Context) error) error {
	checks := []func(context.Context) error{resolver, archive, oci}
	scope, ok := ctx.Value(warmPublicationScopeKey{}).(warmPublicationScope)
	if !ok {
		return runWarmPublicationChecks(ctx, checks...)
	}
	names := []string{"publication_resolver_inventory", "publication_archive_inventory", "publication_oci_inventory"}
	submitted := time.Now()
	started := make([]bool, len(checks))
	for i, check := range checks {
		checks[i] = func(ctx context.Context) error {
			// The existing scheduler checks cancellation before invoking us.
			started[i] = true
			var counter atomic.Uint64
			ctx = context.WithValue(ctx, warmPublicationCounterKey{}, &counter)
			ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("admissionDelaySeconds", time.Since(submitted).Seconds()))
			finish := beginWarmStageDetails(ctx, scope.owner, names[i], func() []any {
				return []any{"instrumentedReadBytes", counter.Load()}
			})
			err := check(ctx)
			finish(err)
			return err
		}
	}
	err := runWarmPublicationChecks(ctx, checks...)
	// All writes to started and counters have joined, including on error.
	admitted, unstarted := []string{}, []string{}
	for i, name := range names {
		if started[i] {
			admitted = append(admitted, name)
		} else {
			unstarted = append(unstarted, name)
		}
	}
	owner := scope.owner
	log.FromContext(ctx).Info("warm publication branches joined",
		"namespace", owner.Namespace, "mapping", owner.MappingName,
		"mappingUID", owner.Identity.CRUID, "generation", owner.Identity.Generation,
		"operationID", owner.Identity.OperationID, "sourceSnapshotUID", owner.Binding.SnapshotUID,
		"node", owner.NodeName, "startedBranches", admitted, "unstartedBranches", unstarted)
	return err
}
