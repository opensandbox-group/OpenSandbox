package checkpointagent

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCheckpointProcessArgsReadsSpecDump(t *testing.T) {
	dir := t.TempDir()
	spec := `{"ociVersion":"1.0.2","process":{"args":["/opt/opensandbox/bootstrap.sh","/opt/opensandbox/continuity-canary"]}}`
	if err := os.WriteFile(filepath.Join(dir, "spec.dump"), []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"/opt/opensandbox/bootstrap.sh", "/opt/opensandbox/continuity-canary"}
	if got := checkpointProcessArgs(dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("checkpointProcessArgs() = %#v, want %#v", got, want)
	}
}

func TestCheckpointProcessArgsReadsNestedCheckpointDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "checkpoint"), 0o700); err != nil {
		t.Fatal(err)
	}
	spec := `{"process":{"args":["/bin/sh","-c","sleep 3600"]}}`
	if err := os.WriteFile(filepath.Join(dir, "checkpoint", "spec.dump"), []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"/bin/sh", "-c", "sleep 3600"}
	if got := checkpointProcessArgs(dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("checkpointProcessArgs() = %#v, want %#v", got, want)
	}
}

func TestCheckpointProcessArgsToleratesMissingOrEmptySpec(t *testing.T) {
	for name, spec := range map[string]string{
		"missing":      "",
		"empty object": `{}`,
		"no args":      `{"process":{"args":[]}}`,
		"blank first":  `{"process":{"args":["  ","later"]}}`,
		"invalid json": `{`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if spec != "" {
				if err := os.WriteFile(filepath.Join(dir, "spec.dump"), []byte(spec), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := checkpointProcessArgs(dir); got != nil {
				t.Fatalf("checkpointProcessArgs() = %#v, want nil", got)
			}
		})
	}
}

func TestCheckpointProcessArgsReturnsDefensiveCopy(t *testing.T) {
	dir := t.TempDir()
	spec := `{"process":{"args":["/bin/sh"]}}`
	if err := os.WriteFile(filepath.Join(dir, "spec.dump"), []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	first := checkpointProcessArgs(dir)
	first[0] = "/changed"
	if second := checkpointProcessArgs(dir); second[0] != "/bin/sh" {
		t.Fatalf("checkpointProcessArgs() returned shared state: %#v", second)
	}
}
