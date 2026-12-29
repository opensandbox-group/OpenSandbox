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

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// Checkpoint publication logs are observations only, not Ready or cleanup evidence.
func checkpointPublishTimer(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) func(string) func(error) {
	deadlineText := snapshot.Annotations[ClaimDeadlineAnnotation]
	deadline, _ := time.Parse(time.RFC3339Nano, deadlineText)
	logger := log.FromContext(ctx).WithValues(
		"namespace", snapshot.Namespace, "snapshot", snapshot.Name,
		"snapshotUID", string(snapshot.UID), "generation", snapshot.Generation,
		"operationID", snapshot.Annotations[ClaimOperationAnnotation],
		"node", snapshot.Annotations[ClaimNodeAnnotation], "claimDeadlineUTC", deadlineText,
	)
	return func(stage string) func(error) {
		started := time.Now()
		span := logger.WithValues("stage", stage, "startedAtUTC", started.UTC().Format(time.RFC3339Nano))
		span.Info("checkpoint publication stage started", "claimDeadlineRemainingSeconds", deadline.Sub(started).Seconds())
		return func(err error) {
			outcome := "succeeded"
			if err != nil {
				switch {
				case errors.Is(err, context.DeadlineExceeded), status.Code(err) == codes.DeadlineExceeded:
					outcome = "deadline_exceeded"
				case errors.Is(err, context.Canceled), status.Code(err) == codes.Canceled:
					outcome = "canceled"
				case errors.Is(ctx.Err(), context.DeadlineExceeded):
					outcome = "deadline_exceeded"
				case errors.Is(ctx.Err(), context.Canceled):
					outcome = "canceled"
				default:
					outcome = "failed"
				}
			}
			// Never log raw errors, artifact paths, inputs, or runtime tokens here.
			span.Info("checkpoint publication stage finished", "elapsedSeconds", time.Since(started).Seconds(),
				"claimDeadlineRemainingSeconds", time.Until(deadline).Seconds(), "outcome", outcome)
		}
	}
}
