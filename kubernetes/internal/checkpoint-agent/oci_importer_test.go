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
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestContainerdOCIImporterUsesNoUnpackAndFixedArguments(t *testing.T) {
	layout := t.TempDir()
	if err := os.WriteFile(filepath.Join(layout, "index.json"), []byte(`{"schemaVersion":2}`), 0o640); err != nil {
		t.Fatal(err)
	}
	var gotName string
	var gotArgs []string
	var tarPresentDuringRun bool
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName = name
		gotArgs = append([]string(nil), args...)
		for i := 0; i < len(args); i++ {
			if args[i] == "--index-name" && i+1 < len(args) {
				if args[i+1] != "registry.invalid/osep0015:sha256" {
					t.Fatalf("unexpected image ref %q", args[i+1])
				}
			}
		}
		if len(args) > 0 {
			_, statErr := os.Stat(args[len(args)-1])
			tarPresentDuringRun = statErr == nil
		}
		return nil, nil
	}
	importer := &ContainerdOCIImporter{Binary: "ctr", Namespace: "k8s.io", Runner: runner}
	if err := importer.Import(context.Background(), layout, "registry.invalid/osep0015:sha256"); err != nil {
		t.Fatalf("Import() error = %v", err)
	}
	if gotName != "ctr" {
		t.Fatalf("command = %q, want ctr", gotName)
	}
	want := []string{"-n", "k8s.io", "images", "import", "--no-unpack", "--index-name", "registry.invalid/osep0015:sha256"}
	if len(gotArgs) < len(want) || !reflect.DeepEqual(gotArgs[:len(want)], want) {
		t.Fatalf("args prefix = %#v, want %#v", gotArgs, want)
	}
	if !tarPresentDuringRun {
		t.Fatalf("import tar path was not present while command ran")
	}
}

func TestContainerdOCIImporterRejectsUnsafeInputs(t *testing.T) {
	importer := &ContainerdOCIImporter{Binary: "ctr", Namespace: "k8s.io", Runner: func(context.Context, string, ...string) ([]byte, error) { t.Fatal("runner called"); return nil, nil }}
	if err := importer.Import(context.Background(), filepath.Join(t.TempDir(), "missing"), ""); err == nil {
		t.Fatal("empty image reference was accepted")
	}
}

func TestContainerdOCIImporterWorksWhenProcessTempDirIsUnavailable(t *testing.T) {
	layout := t.TempDir()
	if err := os.WriteFile(filepath.Join(layout, "index.json"), []byte(`{"schemaVersion":2}`), 0o640); err != nil {
		t.Fatal(err)
	}
	// The checkpoint-agent image is intentionally minimal and may not contain
	// the conventional /tmp directory. Import must stage its tar beside the
	// already-existing OCI layout instead of relying on process-global /tmp.
	missingTemp := filepath.Join(t.TempDir(), "missing-tmp")
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, missingTemp)
	}
	called := false
	var tarPath string
	runner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		called = true
		if len(args) == 0 {
			t.Fatal("missing ctr arguments")
		}
		tarPath = args[len(args)-1]
		if _, err := os.Stat(tarPath); err != nil {
			t.Fatalf("import tar was not staged: %v", err)
		}
		return nil, nil
	}
	importer := &ContainerdOCIImporter{Binary: "ctr", Namespace: "k8s.io", Runner: runner}
	if err := importer.Import(context.Background(), layout, "registry.invalid/osep0015:tmpdir"); err != nil {
		t.Fatalf("Import() error = %v", err)
	}
	if !called {
		t.Fatal("containerd importer was not invoked")
	}
	if _, err := os.Stat(tarPath); !os.IsNotExist(err) {
		t.Fatalf("import tar was not removed after import: %v", err)
	}
}

func TestContainerdOCIImporterUsesInjectedTransportTarRunner(t *testing.T) {
	layout := t.TempDir()
	index := []byte(`{"schemaVersion":2}`)
	if err := os.WriteFile(filepath.Join(layout, "index.json"), index, 0o640); err != nil {
		t.Fatal(err)
	}
	called := false
	var tarPath string
	tarRunner := func(_ context.Context, gotLayout, gotTarPath string) error {
		called = true
		if gotLayout != layout {
			t.Fatalf("layout = %q, want %q", gotLayout, layout)
		}
		tarPath = gotTarPath
		return os.WriteFile(gotTarPath, []byte("tar"), 0o600)
	}
	runner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if _, err := os.Stat(args[len(args)-1]); err != nil {
			t.Fatal(err)
		}
		return nil, nil
	}
	importer := &ContainerdOCIImporter{Namespace: "k8s.io", Runner: runner, TarRunner: tarRunner}
	if err := importer.Import(context.Background(), layout, "registry.invalid/osep0015:compressed"); err != nil {
		t.Fatal(err)
	}
	if !called || tarPath == "" {
		t.Fatal("injected transport tar runner was not called")
	}
}
