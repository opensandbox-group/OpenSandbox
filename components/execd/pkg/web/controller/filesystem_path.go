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

package controller

import (
	"errors"
	"path/filepath"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
)

// requestPath is the path a file route works on: the request's path as written
// with --literal-file-paths, otherwise with $NAME, ${NAME} and a leading ~
// expanded.
func requestPath(path string) (string, error) {
	if flag.LiteralFilePaths {
		return path, nil
	}
	return pathutil.ExpandPath(path)
}

// absRequestPath is requestPath made absolute.
func absRequestPath(path string) (string, error) {
	resolved, err := requestPath(path)
	if err != nil {
		return "", err
	}
	// filepath.Abs("") is the working directory, which no caller asked for.
	if resolved == "" {
		return "", errors.New("path is empty")
	}
	return filepath.Abs(resolved)
}
