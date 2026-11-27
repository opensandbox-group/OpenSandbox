//go:build linux

package checkpointagent

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Writing dense OCI blobs defeats GNU tar's sparse detection and doubles the
// physical disk traffic. Preserve zeros as holes without changing OCI bytes.
func TestCheckpointPayloadBlobPreservesZeroExtentsAsSparse(t *testing.T) {
	root := t.TempDir()
	source, blobs := filepath.Join(root, "checkpoint"), filepath.Join(root, "blobs")
	for _, dir := range []string{source, blobs} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	want := make([]byte, 8<<20)
	copy(want, "first extent")
	copy(want[len(want)-4096:], "last extent")
	if err := os.WriteFile(filepath.Join(source, "disk"), want, 0o600); err != nil {
		t.Fatal(err)
	}
	blob, err := writeCheckpointPayloadBlob(context.Background(), source, blobs)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blobs, blob.digest.Encoded())
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Blocks*512 >= info.Size()/2 {
		t.Errorf("payload allocated %d bytes for %d logical bytes", stat.Blocks*512, info.Size())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("sha256:%x", sha256.Sum256(raw)); got != blob.digest.String() {
		t.Fatalf("blob digest=%s, bytes hash=%s", blob.digest, got)
	}
	if blob.size != int64(len(raw)) {
		t.Fatalf("blob size=%d, actual=%d", blob.size, len(raw))
	}
	tr := tar.NewReader(bytes.NewReader(raw))
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "disk" {
		t.Fatalf("disk header=%v, err=%v", hdr, err)
	}
	got, err := io.ReadAll(tr)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("payload bytes changed: err=%v", err)
	}
}
