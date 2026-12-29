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
	"strconv"
	"strings"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// verifyUnclaimedWarmJournals permits only positively accounted-for audit
// records. It runs under the mapping UID lock and does not remove any files.
// The finalizer update's resource-version CAS fences a late status claimant.
func (w *WarmAgent) verifyUnclaimedWarmJournals(ctx context.Context, m *sandboxv1alpha1.WarmMapping) error {
	journal := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
	root := filepath.Join(journal.RootDir, string(m.UID))
	if err := validateRealDirectoryAncestors(root); err != nil {
		return err
	}
	generations, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(generations) == 0 {
		return errors.New("unclaimed warm journal directory has no complete evidence")
	}
	for _, generation := range generations {
		if err := contextError(ctx); err != nil {
			return err
		}
		value, err := strconv.ParseInt(generation.Name(), 10, 64)
		if err != nil || !generation.IsDir() || value <= 0 || value > m.Generation || strconv.FormatInt(value, 10) != generation.Name() {
			return errors.New("unclaimed warm journal has an unknown generation entry")
		}
		files, err := os.ReadDir(filepath.Join(root, generation.Name()))
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return errors.New("unclaimed warm generation has no complete journal")
		}
		for _, file := range files {
			if err := contextError(ctx); err != nil {
				return err
			}
			if !file.Type().IsRegular() || !strings.HasSuffix(file.Name(), ".json") {
				return errors.New("unclaimed warm journal contains an unknown file")
			}
			record, err := journal.Load(ctx, OperationIdentity{CRUID: string(m.UID), Generation: value, Operation: OperationWarm, OperationID: strings.TrimSuffix(file.Name(), ".json")})
			if err != nil {
				return err
			}
			owner := record.Owner
			if owner.Namespace != m.Namespace || owner.MappingName != m.Name || owner.NodeName != w.Checkpoint.NodeName || owner.WorkRoot != w.Checkpoint.scratchDir() ||
				m.CreationTimestamp.IsZero() || owner.StartedAt.Before(m.CreationTimestamp.Time) || !owner.Deadline.Equal(m.CreationTimestamp.Add(warmTimeout)) ||
				!record.PreparationOnly && !record.CleanupComplete {
				return errors.New("unclaimed warm journal has foreign ownership or unaccounted runtime effects")
			}
		}
	}
	return contextError(ctx)
}
