package checkpointagent

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestArchiveDirectoryProducesVerifiableDeterministicArtifact(t *testing.T) {
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "state"), []byte("counter=7\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "checkpoint.tar.gz")
	artifact, err := ArchiveDirectory(source, destination)
	if err != nil {
		t.Fatalf("ArchiveDirectory returned error: %v", err)
	}
	if err := ValidateArtifact(artifact); err != nil {
		t.Fatalf("archive artifact is invalid: %v", err)
	}
	if artifact.SizeBytes <= 0 || artifact.Digest == "" || artifact.URI == "" {
		t.Fatalf("incomplete artifact: %+v", artifact)
	}
	if err := VerifyArtifact(artifact); err != nil {
		t.Fatalf("VerifyArtifact returned error: %v", err)
	}

	// The archive is deterministic, so a second export has the same digest.
	second, err := ArchiveDirectory(source, filepath.Join(t.TempDir(), "checkpoint.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if second.Digest != artifact.Digest || second.SizeBytes != artifact.SizeBytes {
		t.Fatalf("archive is not deterministic: first=%+v second=%+v", artifact, second)
	}
}

func TestArchiveDirectoryRejectsSymlinkAndMissingSource(t *testing.T) {
	if _, err := ArchiveDirectory(filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "out.tar.gz")); err == nil {
		t.Fatal("missing source was accepted")
	}
	source := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(source, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ArchiveDirectory(source, filepath.Join(t.TempDir(), "out.tar.gz")); err == nil {
		t.Fatal("symlink was accepted")
	}
}

func TestArchiveDirectoryRejectsUnrestorableEntries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix socket and Unix filename semantics")
	}
	for _, scenario := range []string{"socket", "backslash"} {
		t.Run(scenario, func(t *testing.T) {
			source := t.TempDir()
			if scenario == "socket" {
				listener, err := net.Listen("unix", filepath.Join(source, "socket"))
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
			} else if err := os.WriteFile(filepath.Join(source, `state\memory`), []byte("memory"), 0o600); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "archive.tar.gz")
			if _, err := ArchiveDirectory(source, destination); err == nil {
				t.Fatal("unrestorable source entry was archived")
			}
			if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Fatalf("failed archive was published: %v", err)
			}
		})
	}
}

func TestArchiveDigestMatchesBytesOnDisk(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "state"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "archive.tar.gz")
	artifact, err := ArchiveDirectory(source, destination)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(b)
	if artifact.Digest != "sha256:"+hex.EncodeToString(digest[:]) {
		t.Fatalf("digest mismatch: %s", artifact.Digest)
	}
	if int64(len(b)) != artifact.SizeBytes {
		t.Fatalf("size mismatch: %d != %d", len(b), artifact.SizeBytes)
	}

	f, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	if _, err := io.ReadAll(tr); err != nil {
		t.Fatal(err)
	}
}
