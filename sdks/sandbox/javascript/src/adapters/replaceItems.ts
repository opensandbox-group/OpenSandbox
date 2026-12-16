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

import { InvalidArgumentException } from "../core/exceptions.js";
import type { ContentReplaceEntry, ReplaceFileContentItem } from "../models/filesystem.js";

/**
 * Keys replace entries by path, as the execd API expects. The request body
 * holds one item per path, so a second entry for the same path would silently
 * overwrite the first and that edit would never be applied.
 */
export function replaceItemsByPath(
  entries: ContentReplaceEntry[],
): Record<string, ReplaceFileContentItem> {
  const req: Record<string, ReplaceFileContentItem> = {};
  for (const e of entries) {
    if (Object.prototype.hasOwnProperty.call(req, e.path)) {
      throw new InvalidArgumentException({
        message: `Duplicate replace entry for path ${JSON.stringify(e.path)}: only one replacement per file is supported in a single request`,
      });
    }
    req[e.path] = { old: e.oldContent, new: e.newContent };
  }
  return req;
}
