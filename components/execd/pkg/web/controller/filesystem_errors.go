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
	"io/fs"
	"net/http"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// fileErrorStatus is the status and code of a failed file system operation
// other than a missing path: 403 when access to the path was denied (EACCES,
// EPERM; ERROR_ACCESS_DENIED on Windows), otherwise 500.
func fileErrorStatus(err error) (int, model.ErrorCode) {
	if errors.Is(err, fs.ErrPermission) {
		return http.StatusForbidden, model.ErrorCodePermissionDenied
	}
	return http.StatusInternalServerError, model.ErrorCodeRuntimeError
}
