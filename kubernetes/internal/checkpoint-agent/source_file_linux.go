package checkpointagent

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

func validateSourceFileTime(info os.FileInfo, created time.Time) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (!info.Mode().IsRegular() && !info.IsDir()) {
		return fmt.Errorf("source evidence requires a Linux regular file or directory")
	}
	// Filesystem timestamps can use a coarse kernel clock. Leave a full second
	// between a deployment write and source creation rather than accepting an
	// after-creation write whose ctime was rounded just before CreatedAt.
	latest := created.Add(-time.Second)
	if info.ModTime().After(latest) || time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec).After(latest) {
		return fmt.Errorf("source evidence file changed after sandbox creation")
	}
	return nil
}
