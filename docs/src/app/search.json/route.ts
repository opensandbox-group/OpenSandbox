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

import { createSearchAPI } from "fumadocs-core/search/server";
import { getAllDocs } from "@/lib/docs";
import { SECTION_LABELS } from "@/lib/page-tree";

export const dynamic = "force-static";

const searchAPI = createSearchAPI("simple", {
  indexes: () =>
    getAllDocs().map((doc) => ({
      title: doc.title,
      description: doc.description,
      url: doc.url,
      breadcrumbs: [SECTION_LABELS[doc.section] || doc.section],
      content: doc.plainText,
    })),
});

export const GET = searchAPI.staticGET;
