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

package suite

import (
	"testing"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/require"
)

func TestPickBestSucceededTemplate_PrioritizesGoldenAndImageMatch(t *testing.T) {
	items := []opensandbox.TemplateInfo{
		{
			TemplateID: "tpl-native",
			Image:      "python:3.12-bookworm",
			Format:     opensandbox.TemplateFormatNative,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseSucceeded},
		},
		{
			TemplateID: "tpl-other-image",
			Image:      "alpine:3.20",
			Format:     opensandbox.TemplateFormatOverlayBD,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseSucceeded},
		},
		{
			TemplateID: "tpl-untagged-match",
			Image:      "python:3.12-bookworm",
			Format:     opensandbox.TemplateFormatOverlayBD,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseSucceeded},
		},
		{
			TemplateID: "tpl-failed-golden",
			Image:      "python:3.12-bookworm",
			Format:     opensandbox.TemplateFormatOverlayBD,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseFailed},
			Metadata: map[string]string{
				TemplateManagedByKey: TemplateManagedByValue,
				TemplateRoleKey:      TemplateRoleGolden,
			},
		},
		{
			TemplateID: "tpl-golden-mirror",
			Image:      "registry.example.com/opensandbox/python:3.12-bookworm",
			Format:     opensandbox.TemplateFormatOverlayBD,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseSucceeded},
			Metadata: map[string]string{
				TemplateManagedByKey: TemplateManagedByValue,
				TemplateRoleKey:      TemplateRoleGolden,
			},
		},
	}

	require.Equal(t, "tpl-golden-mirror", PickBestSucceededTemplate(items, "python:3.12-bookworm"))
	// When no image matches directly, still prefers golden OverlayBD over other OverlayBD / native.
	require.Equal(t, "tpl-golden-mirror", PickBestSucceededTemplate(items, "ubuntu:24.04"))
}

func TestPickPendingOverlayBDTemplate(t *testing.T) {
	items := []opensandbox.TemplateInfo{
		{
			TemplateID: "tpl-native-building",
			Image:      "python:3.12-bookworm",
			Format:     opensandbox.TemplateFormatNative,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseBuilding},
		},
		{
			TemplateID: "tpl-other-pending",
			Image:      "alpine:3.20",
			Format:     opensandbox.TemplateFormatOverlayBD,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhasePending},
		},
		{
			TemplateID: "tpl-golden-building",
			Image:      "python:3.12-bookworm",
			Format:     opensandbox.TemplateFormatOverlayBD,
			Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseBuilding},
			Metadata: map[string]string{
				TemplateManagedByKey: TemplateManagedByValue,
				TemplateRoleKey:      TemplateRoleGolden,
			},
		},
	}

	require.Equal(t, "tpl-golden-building", PickPendingOverlayBDTemplate(items, "python:3.12-bookworm"))
	// Unrelated non-golden pending template should not be picked for a different image.
	require.Equal(t, "", PickPendingOverlayBDTemplate(items[:2], "python:3.12-bookworm"))
}
