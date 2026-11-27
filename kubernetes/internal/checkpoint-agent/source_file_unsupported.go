//go:build !linux

package checkpointagent

import (
	"fmt"
	"os"
	"time"
)

func validateSourceFileTime(os.FileInfo, time.Time) error {
	return fmt.Errorf("source runtime file evidence requires Linux")
}
