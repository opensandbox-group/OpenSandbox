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

package nftnetlink

import (
	"context"
	"errors"

	"github.com/mdlayher/netlink"
)

type Runner func(ctx context.Context, script string) ([]byte, error)

// CompiledRunner executes a pre-compiled netlink batch directly, falling back
// to script via cliFallback on unsupported platforms or oversized payloads.
type CompiledRunner func(ctx context.Context, script string, batch CompiledBatch) ([]byte, error)

type batchExecFn func(ctx context.Context, inner []netlink.Message, tables []string) error

// NewRunner runs hot-path scripts over NETLINK_NETFILTER and falls back to
// cliFallback for unsupported statements or non-Linux hosts.
func NewRunner(cliFallback Runner) Runner {
	return newRunnerWithExec(cliFallback, execBatch)
}

// NewCompiledRunner executes pre-compiled netlink batches without re-parsing
// script text, falling back to cliFallback on non-Linux hosts.
func NewCompiledRunner(cliFallback Runner) CompiledRunner {
	return newCompiledRunnerWithExec(cliFallback, execBatch)
}

func newCompiledRunnerWithExec(cliFallback Runner, execFn batchExecFn) CompiledRunner {
	return func(ctx context.Context, script string, batch CompiledBatch) ([]byte, error) {
		if len(batch.Messages) == 0 || batchWireBytes(batch.Messages) > maxBatchWireBytes {
			return cliFallback(ctx, script)
		}
		if err := execFn(ctx, batch.Messages, batch.Tables); err != nil {
			if errors.Is(err, errUnsupportedPlatform) {
				return cliFallback(ctx, script)
			}
			return nil, err
		}
		return nil, nil
	}
}

func newRunnerWithExec(cliFallback Runner, execFn batchExecFn) Runner {
	compiledRun := newCompiledRunnerWithExec(cliFallback, execFn)
	return func(ctx context.Context, script string) ([]byte, error) {
		batch, ok, err := CompileScript(script)
		if err != nil || !ok {
			return cliFallback(ctx, script)
		}
		return compiledRun(ctx, script, batch)
	}
}
