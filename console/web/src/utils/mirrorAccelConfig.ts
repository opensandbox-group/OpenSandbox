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

export type MirrorAccelUrls = {
  pip: string;
  npm: string;
};

/** Optional cluster mirror URLs; omitted from the sidebar when unset. */
export function mirrorAccelUrls(): MirrorAccelUrls | null {
  const pip = import.meta.env.VITE_MIRROR_PIP_URL?.trim() ?? '';
  const npm = import.meta.env.VITE_MIRROR_NPM_URL?.trim() ?? '';
  if (!pip && !npm) {
    return null;
  }
  return { pip, npm };
}

export function mirrorAccelEnabled(): boolean {
  return mirrorAccelUrls() !== null;
}