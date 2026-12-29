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

package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func TestOCIImportTargetsCheckpointContainerd(t *testing.T) {
	for _, address := range []string{"", "/run/containerd/containerd.sock", "/run/isolated/containerd.sock"} {
		t.Run(address, func(t *testing.T) {
			layout := t.TempDir()
			if err := os.WriteFile(filepath.Join(layout, "index.json"), []byte(`{"schemaVersion":2}`), 0o600); err != nil {
				t.Fatal(err)
			}
			importer := ociImporter("k8s.io", address)
			// The production importer uses GNU tar's sparse mode. This test only
			// verifies containerd argument construction, so keep it portable and
			// avoid depending on the host's tar implementation.
			importer.TarRunner = func(_ context.Context, _, output string) error {
				return os.WriteFile(output, []byte("test tar"), 0o600)
			}
			var got []string
			importer.Runner = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				got = append([]string(nil), args...)
				return nil, nil
			}
			if err := importer.Import(context.Background(), layout, "osb-vm-snap/test"); err != nil {
				t.Fatal(err)
			}
			want := []string{"--address", "/run/containerd/containerd.sock", "-n", "k8s.io", "images", "import", "--no-unpack", "--index-name", "osb-vm-snap/test"}
			if address == "/run/isolated/containerd.sock" {
				want[1] = "/run/isolated/containerd.sock"
			}
			if len(got) != len(want)+1 || !reflect.DeepEqual(got[:len(want)], want) {
				t.Fatalf("import arguments = %q, want prefix %q", got, want)
			}
		})
	}
}

func TestWatchRequiresExplicitRuntimeClassAllowList(t *testing.T) {
	for _, input := range []string{"", " ", "kata-fc,", ",kata-fc"} {
		if _, err := parseRuntimeClassAllowList(input); err == nil {
			t.Fatalf("watch admitted empty runtime class in %q", input)
		}
	}
	classes, err := parseRuntimeClassAllowList("kata-fc-restore-canary")
	if err != nil || len(classes) != 1 || classes[0] != "kata-fc-restore-canary" {
		t.Fatalf("classes=%v error=%v", classes, err)
	}
}

func TestShimIdentityDefaultsToTaskID(t *testing.T) {
	if got := shimIdentityFor("", "workload"); got != "workload" {
		t.Fatalf("got %q, want workload", got)
	}
}

func TestShimIdentityUsesSandboxIDWhenProvided(t *testing.T) {
	if got := shimIdentityFor("pod-sandbox", "workload"); got != "pod-sandbox" {
		t.Fatalf("got %q, want pod-sandbox", got)
	}
}

func TestOnceSnapshotRequiresMatchingExplicitScope(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	snapshot.Namespace = "vm-canary"
	snapshot.Spec.RuntimeClassName = "kata-fc-restore-canary"
	if err := validateOnceSnapshot(snapshot, "vm-canary", []string{"kata-fc-restore-canary"}); err != nil {
		t.Fatal(err)
	}
	if err := validateOnceSnapshot(snapshot, "other", []string{"kata-fc-restore-canary"}); err == nil {
		t.Fatal("cross-namespace one-shot was accepted")
	}
	if err := validateOnceSnapshot(snapshot, "vm-canary", []string{"kata-fc"}); err == nil {
		t.Fatal("unallowlisted runtime class was accepted")
	}
}
