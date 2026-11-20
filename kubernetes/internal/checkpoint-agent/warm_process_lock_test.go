package checkpointagent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// An operation-scoped key would let a new generation race an old importer.
func TestWarmMappingLockSerializesGenerations(t *testing.T) {
	root := t.TempDir()
	_, release, err := acquireWarmMappingLock(context.Background(), root, "mapping-a")
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, _, err = acquireWarmMappingLock(ctx, root, "mapping-a")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, other, err := acquireWarmMappingLock(context.Background(), root, "mapping-b")
	require.NoError(t, err)
	other()
	release()
	_, next, err := acquireWarmMappingLock(context.Background(), root, "mapping-a")
	require.NoError(t, err)
	next()
}

func TestWarmMappingLockRejectsInvalidUID(t *testing.T) {
	for _, uid := range []string{"", ".", "..", "../foreign", "a/b"} {
		_, release, err := acquireWarmMappingLock(context.Background(), t.TempDir(), uid)
		if err == nil {
			release()
		}
		require.Error(t, err, "accepted invalid UID %q", uid)
	}
}
