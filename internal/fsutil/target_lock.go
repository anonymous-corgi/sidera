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

// ErrLockLost indicates the holder no longer owns the cross-machine directory
// lock (e.g., its lease expired and another process reclaimed the lock).
var ErrLockLost = errors.New("cross-machine lock ownership lost")

// DefaultDirLockWait bounds how long AcquireDirLockHandle waits when the caller
// passes a context with no deadline, preventing CLI calls from hanging forever
// behind a stalled holder or damaged lock directory (#220, #247).
var DefaultDirLockWait = 30 * time.Second

// DefaultDirLockLease is the default lease TTL for cross-machine directory locks
// (#247 pt 1: strictly shorter than DefaultDirLockWait so a waiter arriving
// immediately after a killed holder always succeeds within one wait).
var DefaultDirLockLease = 20 * time.Second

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
	LeaseMs    int64  `json:"lease_ms,omitempty"`
}

func randomLockToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// DirLock represents an acquired cross-machine exclusive directory lock with
// background lease renewal and strict token-verified ownership checks.
type DirLock struct {
	clean     string
	ownerPath string
	token     string
	host      string
	actor     string
	leaseTTL  time.Duration
	mu        *sync.Mutex

	stopCh chan struct{}
	doneCh chan struct{}
	once   sync.Once
}

// Path returns the cleaned lock directory path.
func (l *DirLock) Path() string {
	if l == nil {
		return ""
	}
	return l.clean
}

// VerifyOwnership confirms that this DirLock still owns the on-disk lock
// directory by verifying owner.json matches our unique token (#220).
func (l *DirLock) VerifyOwnership() error {
	if l == nil {
		return nil
	}
	raw, err := os.ReadFile(l.ownerPath)
	if err != nil {
		return fmt.Errorf("%w (%s): %v", ErrLockLost, l.clean, err)
	}
	var cur dirLockOwner
	if err := json.Unmarshal(raw, &cur); err != nil || cur.Token == "" {
		return fmt.Errorf("%w (%s): unreadable owner metadata", ErrLockLost, l.clean)
	}
	if cur.Token != l.token {
		return fmt.Errorf("%w (%s): lock now owned by actor=%q host=%q pid=%d", ErrLockLost, l.clean, cur.Actor, cur.Host, cur.PID)
	}
	return nil
}

// Unlock stops background lease renewal and removes the lock directory ONLY if
// owner.json still proves this holder owns it, preventing a slow holder from
// ever deleting a successor's newly acquired lock (#220).
func (l *DirLock) Unlock() error {
	if l == nil {
		return nil
	}
	var uerr error
	l.once.Do(func() {
		if l.stopCh != nil {
			close(l.stopCh)
			<-l.doneCh
		}
		defer l.mu.Unlock()

		// Strict ownership check: if owner.json is missing (e.g. a successor
		// just called Mkdir) or carries a different token, do NOT remove clean!
		if err := l.VerifyOwnership(); err != nil {
			return
		}
		// #247 pt 4: Atomically rename clean -> releasingDir BEFORE removing
		// contents so stray files inside clean can NEVER leave clean behind
		// without owner.json (which would stall the next waiter for a full lease).
		releasingDir := l.clean + ".releasing-" + l.token
		if rerr := os.Rename(l.clean, releasingDir); rerr == nil {
			_ = os.RemoveAll(releasingDir)
			return
		} else if errors.Is(rerr, os.ErrNotExist) {
			return
		}
		// Fallback for filesystems that reject directory rename: re-verify
		// ownership and remove contents atomically via RemoveAll.
		if err := l.VerifyOwnership(); err != nil {
			return
		}
		if rerr := os.RemoveAll(l.clean); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			uerr = rerr
		}
	})
	return uerr
}

func writeOwnerAtomically(lockDir, ownerPath string, meta dirLockOwner) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmpPath := filepath.Join(lockDir, ".owner-"+meta.Token+"-"+randomLockToken()+".tmp")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, werr := f.Write(data); werr != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return werr
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(tmpPath)
		return cerr
	}
	if rerr := os.Rename(tmpPath, ownerPath); rerr != nil {
		_ = os.Remove(tmpPath)
		return rerr
	}
	return nil
}

type cachedFSClock struct {
	mu       sync.Mutex
	offset   time.Duration // fsNow - localNow
	measured time.Time
}

var fsClockOffsets sync.Map // cleanParentDir -> *cachedFSClock

// fsClockCacheTTL bounds probeFilesystemNowCached to at most 1 probe file per
// second per lock parent directory while tracking filesystem clock skew (#247 pt 3).
const fsClockCacheTTL = time.Second

func probeFilesystemNowCached(parentDir string) time.Time {
	cleanParent := filepath.Clean(parentDir)
	v, _ := fsClockOffsets.LoadOrStore(cleanParent, &cachedFSClock{})
	entry := v.(*cachedFSClock)
	nowLocal := time.Now()

	entry.mu.Lock()
	if !entry.measured.IsZero() && nowLocal.Sub(entry.measured) < fsClockCacheTTL {
		off := entry.offset
		entry.mu.Unlock()
		return nowLocal.Add(off)
	}
	entry.mu.Unlock()

	fsNow := probeFilesystemNow(cleanParent)
	measuredLocal := time.Now()
	entry.mu.Lock()
	entry.offset = fsNow.Sub(measuredLocal)
	entry.measured = measuredLocal
	entry.mu.Unlock()
	return fsNow
}

// probeFilesystemNow measures the current time according to the filesystem
// hosting parentDir by creating and stat'ing a tiny temporary probe file.
// Comparing lock mtimes against probeFilesystemNow makes lease expiry immune
// to cross-machine client clock skew on shared NFS/SMB/FUSE mounts (#220).
func probeFilesystemNow(parentDir string) time.Time {
	probePath := filepath.Join(parentDir, ".clock-"+randomLockToken()+".tmp")
	f, err := os.OpenFile(probePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return time.Now()
	}
	st, serr := f.Stat()
	_ = f.Close()
	_ = os.Remove(probePath)
	if serr != nil {
		return time.Now()
	}
	return st.ModTime()
}

type lockInspection struct {
	exists      bool
	stale       bool
	fingerprint string
	summary     string
}

func inspectDirLock(lockDir, ownerPath string, defaultLease time.Duration, fsNow time.Time) lockInspection {
	dirSt, derr := os.Stat(lockDir)
	if derr != nil {
		if errors.Is(derr, os.ErrNotExist) {
			return lockInspection{exists: false}
		}
		return lockInspection{exists: true, summary: fmt.Sprintf("stat lock dir: %v", derr)}
	}
	if !dirSt.IsDir() {
		return lockInspection{exists: true, summary: "lock path is not a directory"}
	}

	raw, rerr := os.ReadFile(ownerPath)
	if rerr == nil {
		var existing dirLockOwner
		if json.Unmarshal(raw, &existing) == nil && existing.Token != "" {
			effLease := defaultLease
			if existing.LeaseMs > 0 {
				effLease = time.Duration(existing.LeaseMs) * time.Millisecond
			}
			ownerSt, oerr := os.Stat(ownerPath)
			age := fsNow.Sub(dirSt.ModTime())
			if oerr == nil {
				age = fsNow.Sub(ownerSt.ModTime())
			}
			summary := fmt.Sprintf("actor=%q host=%q pid=%d acquired_at=%q expires_at=%q",
				existing.Actor, existing.Host, existing.PID, existing.AcquiredAt, existing.ExpiresAt)
			return lockInspection{
				exists:      true,
				stale:       age > effLease,
				fingerprint: "tok:" + existing.Token,
				summary:     summary,
			}
		}
		// Empty, truncated, or malformed owner.json (#220 pt 2): expire by
		// directory mtime just like a lock without an owner file so callers
		// never wait forever behind a crashed writer.
		age := fsNow.Sub(dirSt.ModTime())
		return lockInspection{
			exists:      true,
			stale:       age > defaultLease,
			fingerprint: fmt.Sprintf("corrupt:%d", dirSt.ModTime().UnixNano()),
			summary:     fmt.Sprintf("corrupt/unreadable owner.json (%d bytes)", len(raw)),
		}
	}
	if errors.Is(rerr, os.ErrNotExist) {
		age := fsNow.Sub(dirSt.ModTime())
		return lockInspection{
			exists:      true,
			stale:       age > defaultLease,
			fingerprint: fmt.Sprintf("missing:%d", dirSt.ModTime().UnixNano()),
			summary:     "missing owner.json",
		}
	}
	age := fsNow.Sub(dirSt.ModTime())
	return lockInspection{
		exists:      true,
		stale:       age > defaultLease,
		fingerprint: fmt.Sprintf("err:%d", dirSt.ModTime().UnixNano()),
		summary:     fmt.Sprintf("read owner.json: %v", rerr),
	}
}

// tryReclaimStaleDirLock serializes stale lock cleanup through a separate
// atomic mkdir guard (<lockDir>.reclaim) and re-verifies that the lock is still
// stale with the exact same fingerprint before removing it, so concurrent
// waiters never delete a lock newly acquired by another winner (#220 pt 1).
func tryReclaimStaleDirLock(lockDir, ownerPath string, leaseTTL time.Duration, expectedFingerprint string) bool {
	parent := filepath.Dir(lockDir)
	reclaimDir := lockDir + ".reclaim"
	if err := os.Mkdir(reclaimDir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			if st, serr := os.Stat(reclaimDir); serr == nil {
				reclaimTTL := max(leaseTTL, 10*time.Second)
				if probeFilesystemNow(parent).Sub(st.ModTime()) > reclaimTTL {
					_ = os.RemoveAll(reclaimDir)
				}
			}
		}
		return false
	}
	defer func() { _ = os.RemoveAll(reclaimDir) }()

	fsNow := probeFilesystemNow(parent)
	recheck := inspectDirLock(lockDir, ownerPath, leaseTTL, fsNow)
	if !recheck.exists || !recheck.stale || recheck.fingerprint != expectedFingerprint {
		return false
	}
	return os.RemoveAll(lockDir) == nil
}

// AcquireDirLockHandle acquires a cross-machine exclusive lock using POSIX
// atomic os.Mkdir on lockDir (safe across local disks, NFS, SMB, and FUSE
// mounts where flock is unreliable), paired with atomic owner.json writes,
// filesystem-clock stale recovery, serialized reclaim, bounded wait, and
// automatic background lease renewal (#220).
func AcquireDirLockHandle(ctx context.Context, lockDir, actor string, leaseTTL time.Duration) (*DirLock, error) {
	if leaseTTL <= 0 {
		leaseTTL = DefaultDirLockLease
	}
	waitCtx := ctx
	var cancelWait context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && DefaultDirLockWait > 0 {
		waitCtx, cancelWait = context.WithTimeout(ctx, DefaultDirLockWait)
		defer cancelWait()
	}

	clean := filepath.Clean(lockDir)
	parent := filepath.Dir(clean)

	ownerPath := filepath.Join(clean, "owner.json")
	formatWaitErr := func(cause error) error {
		fsNow := probeFilesystemNowCached(parent)
		insp := inspectDirLock(clean, ownerPath, leaseTTL, fsNow)
		if insp.exists && insp.summary != "" {
			return fmt.Errorf("acquire cross-machine lock %q (held by %s): %w", clean, insp.summary, cause)
		}
		return fmt.Errorf("acquire cross-machine lock %q: %w", clean, cause)
	}

	mu := getDirProcessMutex(clean)
	for !mu.TryLock() {
		select {
		case <-waitCtx.Done():
			return nil, formatWaitErr(waitCtx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}

	token := randomLockToken()
	host, _ := os.Hostname()
	ensuredParent := false
	pollWait := 100 * time.Millisecond

	for {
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
				LeaseMs:    leaseTTL.Milliseconds(),
			}
			if werr := writeOwnerAtomically(clean, ownerPath, meta); werr != nil {
				_ = os.RemoveAll(clean)
				mu.Unlock()
				return nil, fmt.Errorf("write lock owner %q: %w", ownerPath, werr)
			}
			break
		}
		if errors.Is(err, os.ErrNotExist) && !ensuredParent {
			ensuredParent = true
			if derr := EnsureDir(parent, 0o755); derr != nil {
				mu.Unlock()
				return nil, fmt.Errorf("create lock parent dir %q: %w", parent, derr)
			}
			continue
		}
		if !errors.Is(err, os.ErrExist) {
			mu.Unlock()
			return nil, fmt.Errorf("mkdir lock %q: %w", clean, err)
		}

		fsNow := probeFilesystemNowCached(parent)
		insp := inspectDirLock(clean, ownerPath, leaseTTL, fsNow)
		if insp.exists && insp.stale {
			if tryReclaimStaleDirLock(clean, ownerPath, leaseTTL, insp.fingerprint) {
				continue
			}
		}

		select {
		case <-waitCtx.Done():
			mu.Unlock()
			return nil, formatWaitErr(waitCtx.Err())
		case <-time.After(pollWait):
			if pollWait < 250*time.Millisecond {
				pollWait += 50 * time.Millisecond
			}
		}
	}

	handle := &DirLock{
		clean:     clean,
		ownerPath: ownerPath,
		token:     token,
		host:      host,
		actor:     actor,
		leaseTTL:  leaseTTL,
		mu:        mu,
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}

	// Renew lease periodically while held so long operations never lose
	// ownership mid-flight (#220 pt 3).
	renewInterval := leaseTTL / 3
	if renewInterval < 50*time.Millisecond {
		renewInterval = 50 * time.Millisecond
	}
	go func() {
		defer close(handle.doneCh)
		ticker := time.NewTicker(renewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-handle.stopCh:
				return
			case <-ticker.C:
				if handle.VerifyOwnership() != nil {
					return
				}
				now := time.Now().UTC()
				meta := dirLockOwner{
					Token:      handle.token,
					Host:       handle.host,
					PID:        os.Getpid(),
					Actor:      handle.actor,
					AcquiredAt: now.Format(time.RFC3339Nano),
					ExpiresAt:  now.Add(handle.leaseTTL).Format(time.RFC3339Nano),
					LeaseMs:    handle.leaseTTL.Milliseconds(),
				}
				_ = writeOwnerAtomically(handle.clean, handle.ownerPath, meta)
			}
		}
	}()

	return handle, nil
}

// AcquireDirLock is a convenience wrapper around AcquireDirLockHandle returning
// only an unlock callback.
func AcquireDirLock(ctx context.Context, lockDir, actor string, leaseTTL time.Duration) (func() error, error) {
	h, err := AcquireDirLockHandle(ctx, lockDir, actor, leaseTTL)
	if err != nil {
		return nil, err
	}
	return h.Unlock, nil
}
