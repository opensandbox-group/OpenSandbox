//go:build linux

package checkpointagent

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestArchiveDirectoryRejectsFIFO(t *testing.T) {
	source := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(source, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "archive.tar.gz")
	if _, err := ArchiveDirectory(source, destination); err == nil {
		t.Fatal("FIFO was exported into an unrestorable archive")
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed archive was published: %v", err)
	}
}

func TestArchiveDirectoryNormalizesOwnership(t *testing.T) {
	source := t.TempDir()
	state := filepath.Join(source, "state")
	if err := os.WriteFile(state, []byte("memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(state, 12345, 23456); err != nil {
		t.Skipf("changing file ownership unavailable: %v", err)
	}
	destination := filepath.Join(t.TempDir(), "archive.tar.gz")
	if _, err := ArchiveDirectory(source, destination); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	header, err := tar.NewReader(gz).Next()
	if err != nil {
		t.Fatal(err)
	}
	if header.Uid != 0 || header.Gid != 0 {
		t.Fatalf("tar ownership depends on source node: uid=%d gid=%d", header.Uid, header.Gid)
	}
}
