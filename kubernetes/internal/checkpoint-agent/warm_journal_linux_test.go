//go:build linux

package checkpointagent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// This child writes through the real journal while another process holds its
// node lock. Removing the lock must allow a save instead of the required timeout.
func TestWarmJournalProcessLock(t *testing.T) {
	const recordEnv = "OSB_TEST_WARM_LOCK_RECORD"
	if raw := os.Getenv(recordEnv); raw != "" {
		var record WarmRecord
		require.NoError(t, json.Unmarshal([]byte(raw), &record))
		journal := WarmJournal{RootDir: filepath.Join(record.Owner.WorkRoot, ".warm-journals")}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		record.MutationsStarted = true
		require.ErrorIs(t, journal.Save(ctx, record), context.DeadlineExceeded)
		return
	}
	j, record, _ := warmJournalFixture(t)
	require.NoError(t, j.Save(context.Background(), record))
	unlock, err := acquireCleanupLock(context.Background(), record.Owner.WorkRoot, record.Owner.LeaseID)
	require.NoError(t, err)
	defer unlock()
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestWarmJournalProcessLock$", "-test.v", "-test.timeout=5s")
	cmd.Env = append(os.Environ(), recordEnv+"="+string(raw))
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	got, err := j.Load(context.Background(), record.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, record, got, "timed-out child changed the durable intent")
	unlock()
	record.MutationsStarted = true
	require.NoError(t, j.Save(context.Background(), record))
}
