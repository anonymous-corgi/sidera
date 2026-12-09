package fsutil

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var dirProcessLocks sync.Map // cleanLockDir -> *sync.Mutex

func getDirProcessMutex(path string) *sync.Mutex {
	v, _ := dirProcessLocks.LoadOrStore(path, &sync.Mutex{})
	return v.(*sync.Mutex)
}

type dirLockOwner struct {
	Token      string `json:"token"`
	Host       string `json:"host,omitempty"`
	PID        int    `json:"pid"`
	Actor      string `json:"actor,omitempty"`
	AcquiredAt string `json:"acquired_at"`
	ExpiresAt  string `json:"expires_at"`
}

func randomLockToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// AcquireDirLock acquires a cross-machine exclusive lock using POSIX atomic
// os.Mkdir on lockDir (safe across local disks, NFS, SMB, and FUSE mounts where
// flock is unreliable), paired with an in-process mutex and stale-lease recovery.
func AcquireDirLock(ctx context.Context, lockDir, actor string, leaseTTL time.Duration) (func() error, error) {
	if leaseTTL <= 0 {
		leaseTTL = 45 * time.Second
	}
	clean := filepath.Clean(lockDir)
	parent := filepath.Dir(clean)
	if err := EnsureDir(parent, 0o755); err != nil {
		return nil, fmt.Errorf("create lock parent dir %q: %w", parent, err)
	}

	mu := getDirProcessMutex(clean)
	for !mu.TryLock() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("acquire lock %q: %w", clean, ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}

	token := randomLockToken()
	host, _ := os.Hostname()
	ownerPath := filepath.Join(clean, "owner.json")

	acquired := false
	for !acquired {
		err := os.Mkdir(clean, 0o700)
		if err == nil {
			now := time.Now().UTC()
			meta := dirLockOwner{
				Token:      token,
				Host:       host,
				PID:        os.Getpid(),
				Actor:      actor,
				AcquiredAt: now.Format(time.RFC3339Nano),
				ExpiresAt:  now.Add(leaseTTL).Format(time.RFC3339Nano),
			}
			if data, merr := json.Marshal(meta); merr == nil {
				_ = os.WriteFile(ownerPath, data, 0o600)
			}
			acquired = true
			break
		}
		if !errors.Is(err, os.ErrExist) {
			mu.Unlock()
			return nil, fmt.Errorf("mkdir lock %q: %w", clean, err)
		}

		// Lock directory exists: check whether its lease has expired (e.g. crashed holder).
		reclaimable := false
		if raw, rerr := os.ReadFile(ownerPath); rerr == nil {
			var existing dirLockOwner
			if json.Unmarshal(raw, &existing) == nil && existing.ExpiresAt != "" {
				if exp, perr := time.Parse(time.RFC3339Nano, existing.ExpiresAt); perr == nil && time.Now().UTC().After(exp) {
					reclaimable = true
				}
			}
		} else if errors.Is(rerr, os.ErrNotExist) {
			// Tolerate brief window right after Mkdir before owner.json is written.
			if st, serr := os.Stat(clean); serr == nil && time.Since(st.ModTime()) > leaseTTL {
				reclaimable = true
			}
		}

		if reclaimable {
			staleDest := clean + ".stale-" + randomLockToken()
			if rerr := os.Rename(clean, staleDest); rerr == nil {
				_ = os.RemoveAll(staleDest)
				continue
			}
		}

		select {
		case <-ctx.Done():
			mu.Unlock()
			return nil, fmt.Errorf("acquire cross-machine lock %q: %w", clean, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}

	var once sync.Once
	unlock := func() error {
		var uerr error
		once.Do(func() {
			defer mu.Unlock()
			// Only remove the lock directory if we still own the token.
			if raw, rerr := os.ReadFile(ownerPath); rerr == nil {
				var cur dirLockOwner
				if json.Unmarshal(raw, &cur) == nil && cur.Token != "" && cur.Token != token {
					return
				}
			}
			_ = os.Remove(ownerPath)
			if rerr := os.Remove(clean); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				uerr = rerr
			}
		})
		return uerr
	}
	return unlock, nil
}
