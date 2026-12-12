// Copyright 2025 The OpenSandbox Authors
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

package assign

import (
	"context"
	"fmt"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

type defaultAssigner struct {
	profile *Profile
}

func NewDefaultAssigner(profile *Profile) assigner {
	return &defaultAssigner{profile: profile}
}

func (a *defaultAssigner) AssignPool(ctx context.Context, sbx *sandboxv1alpha1.BatchSandbox, pools []*sandboxv1alpha1.Pool) (string, error) {
	result, err := a.evaluate(ctx, sbx, pools, nil)
	if err != nil {
		return "", err
	}
	if len(result.Rejections) == len(pools) {
		return "", &NoEligiblePoolError{
			SandboxName: sbx.Name,
			TotalPools:  len(pools),
			Rejections:  result.Rejections,
		}
	}
	return result.PoolName, nil
}

// EvaluatePoolAssignment evaluates a profile against local snapshots. A result
// with no eligible pools is valid. An error means plugin construction failed.
func EvaluatePoolAssignment(ctx context.Context, profile *Profile, sbx *sandboxv1alpha1.BatchSandbox, pools []*sandboxv1alpha1.Pool) (Evaluation, error) {
	a := defaultAssigner{profile: profile}
	return a.evaluate(ctx, sbx, pools, make(map[string]float64))
}

func (a *defaultAssigner) evaluate(ctx context.Context, sbx *sandboxv1alpha1.BatchSandbox, pools []*sandboxv1alpha1.Pool, scores map[string]float64) (Evaluation, error) {
	predicates, err := newPredicates(a.profile)
	if err != nil {
		return Evaluation{}, fmt.Errorf("failed to create predicates: %w", err)
	}
	scorers, err := newScorers(a.profile)
	if err != nil {
		return Evaluation{}, fmt.Errorf("failed to create scorers: %w", err)
	}

	result := Evaluation{Scores: scores}
	var candidates []*sandboxv1alpha1.Pool
	for _, pool := range pools {
		if rejection := a.collectRejections(ctx, sbx, pool, predicates); len(rejection.Reasons) > 0 {
			rejection.PoolName = pool.Name
			result.Rejections = append(result.Rejections, rejection)
		} else {
			candidates = append(candidates, pool)
		}
	}

	var best *sandboxv1alpha1.Pool
	var bestScore float64
	for _, pool := range candidates {
		score := a.weightedScore(ctx, sbx, pool, scorers)
		if scores != nil {
			scores[pool.Name] = score
		}
		if best == nil || score > bestScore || (score == bestScore && pool.Name < best.Name) {
			best = pool
			bestScore = score
		}
	}
	if best != nil {
		result.PoolName = best.Name
	}
	return result, nil
}

func (a *defaultAssigner) collectRejections(ctx context.Context, sbx *sandboxv1alpha1.BatchSandbox, pool *sandboxv1alpha1.Pool, predicates []Predicate) poolRejection {
	var rejection poolRejection
	for _, p := range predicates {
		if !p.Predicate(ctx, sbx, pool) {
			reason := "predicate failed"
			if pr, ok := p.(predicateWithReason); ok {
				if detail := pr.Reason(ctx, sbx, pool); detail != "" {
					reason = detail
				}
			}
			rejection.Reasons = append(rejection.Reasons, reason)
			failureCode := ""
			if coded, ok := p.(predicateWithFailureCode); ok {
				failureCode = coded.FailureCode()
			}
			rejection.FailureCodes = append(rejection.FailureCodes, failureCode)
		}
	}
	return rejection
}

func (a *defaultAssigner) weightedScore(ctx context.Context, sbx *sandboxv1alpha1.BatchSandbox, pool *sandboxv1alpha1.Pool, scorers []weightedScorer) float64 {
	var total float64
	for _, s := range scorers {
		total += s.Score(ctx, sbx, pool) * float64(s.weight)
	}
	return total
}
