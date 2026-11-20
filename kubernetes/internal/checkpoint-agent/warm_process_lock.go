package checkpointagent

import (
	"context"
	"errors"
	"time"
)

type warmMappingLockKey struct{}

// The key covers the mapping UID across all generations and agents. Keep it
// separate from receipt locks, which are acquired inside this outer lock.
func acquireWarmMappingLock(ctx context.Context, root, uid string) (context.Context, func(), error) {
	if !artifactKeyPattern.MatchString(uid) || uid == "." || uid == ".." {
		return nil, nil, errors.New("warm mapping lock requires a valid UID")
	}
	lockCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	f, err := acquireCleanupLockFile(lockCtx, root, "warm-map-"+uid)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, warmMappingLockKey{}, f), func() { _ = f.Close() }, nil
}
