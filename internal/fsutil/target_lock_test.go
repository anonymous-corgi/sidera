package fsutil

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestHelperDirLockWorker is invoked as a subprocess by TestDirLockMultiProcessExclusion
// so real cross-process exclusion (mkdir lock, not just in-process mutex — #220, #229)
// is verified.
func TestHelperDirLockWorker(t *testing.T) {
	lockDir := os.Getenv("SIDERA_TEST_LOCK_DIR")
	if lockDir == "" {
		return
	}
	counterFile := os.Getenv("SIDERA_TEST_COUNTER_FILE")
	holdMs, _ := strconv.Atoi(os.Getenv("SIDERA_TEST_HOLD_MS"))
	if holdMs <= 0 {
		holdMs = 25
	}
	workerID := os.Getenv("SIDERA_TEST_WORKER_ID")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dl, err := AcquireDirLockHandle(ctx, lockDir, workerID, 30*time.Second)
	if err != nil {
		t.Fatalf("worker %s failed to acquire lock: %v", workerID, err)
	}
	defer func() { _ = dl.Unlock() }()

	// Read-modify-write non-atomically with a sleep inside the critical section.
	// Any overlapping holder will cause a lost increment or VerifyOwnership failure.
	raw, _ := os.ReadFile(counterFile)
	val, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	time.Sleep(time.Duration(holdMs) * time.Millisecond)
	if err := dl.VerifyOwnership(); err != nil {
		t.Fatalf("worker %s lost ownership while holding lock: %v", workerID, err)
	}
	if err := os.WriteFile(counterFile, []byte(strconv.Itoa(val+1)), 0o644); err != nil {
		t.Fatalf("worker %s write counter: %v", workerID, err)
	}
}

func TestDirLockMultiProcessExclusionAndStaleTakeover(t *testing.T) {
	for _, withStale := range []bool{false, true} {
		name := "fresh"
		if withStale {
			name = "after_stale_lock"
		}
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			lockDir := filepath.Join(tmp, "target.lockdir")
			counterFile := filepath.Join(tmp, "counter.txt")
			if err := os.WriteFile(counterFile, []byte("0"), 0o644); err != nil {
				t.Fatal(err)
			}
			if withStale {
				// Seed an expired stale lock directory that 8 processes race to take over (#220 pt 1).
				if err := os.MkdirAll(lockDir, 0o755); err != nil {
					t.Fatal(err)
				}
				staleMeta := dirLockOwner{
					Actor:      "dead-proc",
					Token:      "dead-tok",
					PID:        999999,
					AcquiredAt: time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339Nano),
					ExpiresAt:  time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339Nano),
					LeaseMs:    1000,
				}
				b, _ := json.Marshal(staleMeta)
				ownerPath := filepath.Join(lockDir, "owner.json")
				if err := os.WriteFile(ownerPath, b, 0o644); err != nil {
					t.Fatal(err)
				}
				old := time.Now().Add(-2 * time.Minute)
				_ = os.Chtimes(ownerPath, old, old)
				_ = os.Chtimes(lockDir, old, old)
			}

			const workers = 8
			var wg sync.WaitGroup
			errs := make(chan error, workers)
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDirLockWorker$")
					cmd.Env = append(os.Environ(),
						"SIDERA_TEST_LOCK_DIR="+lockDir,
						"SIDERA_TEST_COUNTER_FILE="+counterFile,
						"SIDERA_TEST_HOLD_MS=20",
						"SIDERA_TEST_WORKER_ID=proc-"+strconv.Itoa(idx),
					)
					out, err := cmd.CombinedOutput()
					if err != nil {
						errs <- errors.New(string(out) + ": " + err.Error())
					}
				}(i)
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatalf("subprocess failed: %v", err)
			}

			gotRaw, err := os.ReadFile(counterFile)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := strconv.Atoi(strings.TrimSpace(string(gotRaw)))
			if got != workers {
				t.Fatalf("#220/#229: concurrent processes overlapped critical section! counter=%d want=%d", got, workers)
			}
		})
	}
}

func TestDirLockCorruptOwnerTimeoutOwnershipAndRenewal(t *testing.T) {
	ctx := context.Background()

	// 1. Corrupt/empty owner.json expires by directory mtime (#220 pt 2).
	t.Run("corrupt_empty_owner_takeover", func(t *testing.T) {
		tmp := t.TempDir()
		lockDir := filepath.Join(tmp, "corrupt.lockdir")
		if err := os.MkdirAll(lockDir, 0o755); err != nil {
			t.Fatal(err)
		}
		ownerPath := filepath.Join(lockDir, "owner.json")
		if err := os.WriteFile(ownerPath, []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-30 * time.Second)
		_ = os.Chtimes(ownerPath, old, old)
		_ = os.Chtimes(lockDir, old, old)

		dl, err := AcquireDirLockHandle(ctx, lockDir, "rescuer", 10*time.Second)
		if err != nil {
			t.Fatalf("#220 pt 2: failed to take over empty owner.json stale lock: %v", err)
		}
		if err := dl.VerifyOwnership(); err != nil {
			t.Fatalf("expected valid ownership after takeover: %v", err)
		}
		_ = dl.Unlock()
	})

	// 2. Bounded wait fails cleanly naming lock path & owner info (#220 pt 3).
	t.Run("bounded_timeout_reports_owner", func(t *testing.T) {
		tmp := t.TempDir()
		lockDir := filepath.Join(tmp, "busy.lockdir")
		holder, err := AcquireDirLockHandle(ctx, lockDir, "holder-bot", 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Unlock() }()

		wctx, cancel := context.WithTimeout(ctx, 180*time.Millisecond)
		defer cancel()
		_, err = AcquireDirLockHandle(wctx, lockDir, "waiter-bot", 30*time.Second)
		if err == nil {
			t.Fatalf("expected timeout waiting on held lock")
		}
		if !strings.Contains(err.Error(), lockDir) || !strings.Contains(err.Error(), "holder-bot") {
			t.Fatalf("#220 pt 3: timeout error must name lock path and owner, got: %v", err)
		}
	})

	// 3. Lost lock detected by VerifyOwnership & Unlock never deletes successor's lock (#220 pt 4).
	t.Run("verify_ownership_and_safe_unlock", func(t *testing.T) {
		tmp := t.TempDir()
		lockDir := filepath.Join(tmp, "stolen.lockdir")
		first, err := AcquireDirLockHandle(ctx, lockDir, "first-holder", 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate another machine/process reclaiming the stale lockDir with a new owner token.
		_ = os.RemoveAll(lockDir)
		if err := os.MkdirAll(lockDir, 0o755); err != nil {
			t.Fatal(err)
		}
		secondMeta := dirLockOwner{
			Actor:      "second-holder",
			Token:      "second-proc-token",
			PID:        54321,
			AcquiredAt: time.Now().UTC().Format(time.RFC3339Nano),
			ExpiresAt:  time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339Nano),
			LeaseMs:    30000,
		}
		b, _ := json.Marshal(secondMeta)
		secondOwnerPath := filepath.Join(lockDir, "owner.json")
		if err := os.WriteFile(secondOwnerPath, b, 0o644); err != nil {
			t.Fatal(err)
		}

		if err := first.VerifyOwnership(); !errors.Is(err, ErrLockLost) {
			t.Fatalf("#220 pt 4: expected ErrLockLost for superseded holder, got %v", err)
		}
		_ = first.Unlock()
		if raw, rerr := os.ReadFile(secondOwnerPath); rerr != nil || !strings.Contains(string(raw), "second-proc-token") {
			t.Fatalf("#220 pt 4: first.Unlock removed or altered second holder's lock! err=%v raw=%q", rerr, string(raw))
		}
	})

	// 4. Filesystem-clock lease check ignores skewed wall-clock ExpiresAt (#220 pt 4/5).
	t.Run("clock_skew_immune", func(t *testing.T) {
		tmp := t.TempDir()
		lockDir := filepath.Join(tmp, "skew.lockdir")
		if err := os.MkdirAll(lockDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Fresh owner.json (just written -> filesystem mtime is NOW), but its JSON
		// ExpiresAt claims 10 minutes in the past (simulating 10-minute clock skew).
		skewMeta := dirLockOwner{
			Actor:      "skewed-host",
			Token:      "skew-tok",
			PID:        12345,
			AcquiredAt: time.Now().UTC().Add(-11 * time.Minute).Format(time.RFC3339Nano),
			ExpiresAt:  time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano),
			LeaseMs:    30000,
		}
		b, _ := json.Marshal(skewMeta)
		if err := os.WriteFile(filepath.Join(lockDir, "owner.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
		wctx, cancel := context.WithTimeout(ctx, 180*time.Millisecond)
		defer cancel()
		if _, err := AcquireDirLockHandle(wctx, lockDir, "other-host", 30*time.Second); err == nil {
			t.Fatalf("#220: fresh lock with skewed ExpiresAt was prematurely stolen!")
		}
	})
}

// TestRound17_247_253_LockLeaseWaitStrayFileUnlockAndTakeoverGuards verifies #247 & #253 lock invariants:
//  1. DefaultDirLockLease < DefaultDirLockWait.
//  2. Unlock with a stray file inside lockDir never leaves an ownerless lockDir.
//  3. tryReclaimStaleDirLock respects .reclaim guard and fingerprint re-check.
//  4. Background lease renewal keeps a short-lease lock alive beyond leaseTTL.
//  5. DefaultDirLockWait bounds context.Background() callers.
func TestRound17_247_253_LockLeaseWaitStrayFileUnlockAndTakeoverGuards(t *testing.T) {
	if DefaultDirLockLease >= DefaultDirLockWait {
		t.Fatalf("#247 pt 1: DefaultDirLockLease (%v) must be strictly less than DefaultDirLockWait (%v)", DefaultDirLockLease, DefaultDirLockWait)
	}

	ctx := context.Background()
	tmp := t.TempDir()

	// 1. #247 pt 4: Stray file inside lockDir must NOT prevent clean Unlock().
	lock1 := filepath.Join(tmp, "stray.lockdir")
	h1, err := AcquireDirLockHandle(ctx, lock1, "worker-1", 5*time.Second)
	if err != nil {
		t.Fatalf("acquire lock1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lock1, "stray-temp-file.txt"), []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h1.Unlock(); err != nil {
		t.Fatalf("#247 pt 4: unlock with stray file failed: %v", err)
	}
	if _, err := os.Stat(lock1); !os.IsNotExist(err) {
		t.Fatalf("#247 pt 4: lockDir still exists after Unlock with stray file: err=%v", err)
	}
	start := time.Now()
	h2, err := AcquireDirLockHandle(ctx, lock1, "worker-2", 5*time.Second)
	if err != nil {
		t.Fatalf("#247 pt 4: immediate re-acquire failed: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("#247 pt 4: re-acquire stalled for %v after unlock", time.Since(start))
	}
	_ = h2.Unlock()

	// 2. #253: Takeover .reclaim guard blocks concurrent reclaim; wrong fingerprint refuses reclaim.
	lock2 := filepath.Join(tmp, "guard.lockdir")
	if err := os.MkdirAll(lock2, 0o700); err != nil {
		t.Fatal(err)
	}
	owner2 := filepath.Join(lock2, "owner.json")
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.WriteFile(owner2, []byte(`{"token":"deadtok","pid":999,"lease_ms":100}`), 0o600)
	_ = os.Chtimes(owner2, oldTime, oldTime)
	_ = os.Chtimes(lock2, oldTime, oldTime)

	reclaimGuard := lock2 + ".reclaim"
	if err := os.Mkdir(reclaimGuard, 0o700); err != nil {
		t.Fatal(err)
	}
	if tryReclaimStaleDirLock(lock2, owner2, 100*time.Millisecond, "tok:deadtok") {
		t.Fatalf("#253: expected reclaim to fail while active .reclaim guard exists")
	}
	if _, err := os.Stat(lock2); err != nil {
		t.Fatalf("#253: lock2 should remain intact while guarded: %v", err)
	}
	_ = os.RemoveAll(reclaimGuard)

	if tryReclaimStaleDirLock(lock2, owner2, 100*time.Millisecond, "tok:DIFFERENT") {
		t.Fatalf("#253: expected reclaim to fail on fingerprint mismatch")
	}
	if _, err := os.Stat(lock2); err != nil {
		t.Fatalf("#253: lock2 should remain intact on fingerprint mismatch: %v", err)
	}
	if !tryReclaimStaleDirLock(lock2, owner2, 100*time.Millisecond, "tok:deadtok") {
		t.Fatalf("#253: expected reclaim to succeed with matching fingerprint")
	}

	// 3. #253: Background lease renewal keeps a short-lease lock alive past leaseTTL.
	lockRenew := filepath.Join(tmp, "renew.lockdir")
	hr, err := AcquireDirLockHandle(ctx, lockRenew, "renew-holder", 240*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire renew lock: %v", err)
	}
	time.Sleep(450 * time.Millisecond)
	if err := hr.VerifyOwnership(); err != nil {
		t.Fatalf("#253: expected active renewed lock to stay owned past leaseTTL: %v", err)
	}
	insp := inspectDirLock(lockRenew, filepath.Join(lockRenew, "owner.json"), 240*time.Millisecond, probeFilesystemNow(tmp))
	if insp.stale {
		t.Fatalf("#253: expected renewed lock NOT to be stale after 450ms")
	}
	_ = hr.Unlock()

	// 4. #253: DefaultDirLockWait bounds context.Background() callers.
	origWait := DefaultDirLockWait
	DefaultDirLockWait = 300 * time.Millisecond
	t.Cleanup(func() { DefaultDirLockWait = origWait })
	lock3 := filepath.Join(tmp, "bound.lockdir")
	_ = os.MkdirAll(lock3, 0o700)
	_ = os.WriteFile(filepath.Join(lock3, "owner.json"), []byte(`{"token":"live","pid":1,"lease_ms":60000}`), 0o600)
	t0 := time.Now()
	if _, err := AcquireDirLockHandle(context.Background(), lock3, "waiter", 5*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("#253: expected DefaultDirLockWait DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(t0); elapsed > 2*time.Second {
		t.Fatalf("#253: wait exceeded bound: %v", elapsed)
	}
}
