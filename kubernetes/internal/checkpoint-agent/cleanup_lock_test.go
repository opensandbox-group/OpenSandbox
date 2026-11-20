package checkpointagent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCleanupLockSerializesWorkersAndHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	unlock, err := acquireCleanupLock(context.Background(), root, "snapshot-a")
	require.NoError(t, err)
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = acquireCleanupLock(ctx, root, "snapshot-a")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	other, err := acquireCleanupLock(context.Background(), root, "snapshot-b")
	require.NoError(t, err)
	other()
	unlock()
	again, err := acquireCleanupLock(context.Background(), root, "snapshot-a")
	require.NoError(t, err)
	again()
}
