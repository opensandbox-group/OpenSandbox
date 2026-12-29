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
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Stage logs are diagnostic evidence only. They never grant completion,
// cleanup or replay authority, and do not alter contexts, results or deadlines.
func beginWarmStage(ctx context.Context, owner WarmOwner, stage string) func(error) {
	return beginWarmStageDetails(ctx, owner, stage, nil)
}

func beginWarmStageDetails(ctx context.Context, owner WarmOwner, stage string, details func() []any) func(error) {
	started := time.Now()
	logger := log.FromContext(ctx).WithValues(
		"namespace", owner.Namespace, "mapping", owner.MappingName,
		"mappingUID", owner.Identity.CRUID, "generation", owner.Identity.Generation,
		"operationID", owner.Identity.OperationID, "sourceSnapshotUID", owner.Binding.SnapshotUID,
		"node", owner.NodeName, "stage", stage,
		"startedAtUTC", started.UTC().Format(time.RFC3339Nano),
	)
	logger.Info("warm stage started", "originalDeadlineRemainingSeconds", time.Until(owner.Deadline).Seconds())
	return func(err error) {
		outcome := "succeeded"
		if err != nil {
			outcome = "failed"
			if errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
				outcome = "deadline_exceeded"
			} else if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
				outcome = "canceled"
			} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				outcome = "deadline_exceeded"
			} else if errors.Is(ctx.Err(), context.Canceled) {
				outcome = "canceled"
			}
		}
		// Raw errors can contain sensitive runtime paths or caller data.
		values := []any{"elapsedSeconds", time.Since(started).Seconds(),
			"originalDeadlineRemainingSeconds", time.Until(owner.Deadline).Seconds(), "outcome", outcome}
		if details != nil {
			values = append(values, details()...)
		}
		logger.Info("warm stage finished", values...)
	}
}
