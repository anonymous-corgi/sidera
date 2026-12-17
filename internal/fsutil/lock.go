package fsutil

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"
)

var processLocks sync.Map // cleanPath -> *sync.Mutex

func acquireProcessMutex(ctx context.Context, clean string) (*sync.Mutex, error) {
	if err := EnsureDir(filepath.Dir(clean), 0o755); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	v, _ := processLocks.LoadOrStore(clean, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	for !mu.TryLock() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("acquire lock %q: %w", clean, ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
	return mu, nil
}
