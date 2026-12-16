package engine

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

const (
	machineIDMetaKey          = "machine_id"
	pendingUsageSignalsKey    = "pending_usage_signals"
	pendingWatchEventsKey     = "pending_watch_events"
	signalFileRotateBytes     = 256 * 1024 // rotate into next slot up to MaxSignalFilesPerMachine
	maxEventFilesPerMachine   = 8
	watchCursorV2Prefix       = "v2:"
	syncSignalFlushTimeout    = 2 * time.Second
	syncWatchEventFlushWindow = 2 * time.Second
	watchEventImmediateWindow = 200 * time.Millisecond
)

// eventFileRotateBytes and eventRetentionDuration are vars so package-internal
// tests can exercise shard rotation and retention pruning deterministically.
var (
	eventFileRotateBytes  int64 = 512 * 1024
	eventRetentionDuration      = 7 * 24 * time.Hour
	maxSummaryEntries           = 500
	maxPendingWatchEvents       = 2000
)

// machineID returns a stable, non-PII machine identifier persisted in local
// SQLite sidera_meta so each machine writes its own signal/event shard files.
// Cached in memory and retried across transient SQLite busy errors so a loaded
// machine never mints an unpersisted fallback ID (#256 pt 4).
func (e *CoreEngine) machineID(ctx context.Context) string {
	e.machIDMu.Lock()
	defer e.machIDMu.Unlock()
	if e.cachedMachID != "" {
		return e.cachedMachID
	}

	readStored := func(qctx context.Context) (string, error) {
		if e.handles == nil || e.handles.RO == nil {
			return "", sql.ErrNoRows
		}
		var id string
		err := e.handles.RO.QueryRowContext(qctx, `SELECT value FROM sidera_meta WHERE key = ?`, machineIDMetaKey).Scan(&id)
		return strings.TrimSpace(id), err
	}

	qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Retry reads across transient SQLITE_BUSY under 50-way load before creating a new ID.
	for attempt := 0; attempt < 10; attempt++ {
		id, err := readStored(qctx)
		if err == nil && id != "" {
			e.cachedMachID = id
			return id
		}
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
	}

	candidate := "m_" + strings.ToLower(e.newID("host"))
	if len(candidate) > 20 {
		candidate = candidate[:20]
	}
	if e.handles != nil && e.handles.RW != nil {
		for attempt := 0; attempt < 10; attempt++ {
			_, ierr := e.handles.RW.ExecContext(qctx, `INSERT OR IGNORE INTO sidera_meta (key, value) VALUES (?, ?)`, machineIDMetaKey, candidate)
			if ierr == nil {
				if stored, rerr := readStored(qctx); rerr == nil && stored != "" {
					e.cachedMachID = stored
					return stored
				}
			}
			time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
		}
	}
	e.cachedMachID = candidate
	return candidate
}

func (e *CoreEngine) resolveSignalsDir() (base, propDir, sigDir string, maxFiles int, enabled bool, err error) {
	base, propDir, _, enabled, err = e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", "", "", 0, false, err
	}
	sub := e.cfg.ProposalStore.SignalsSubdir
	if strings.TrimSpace(sub) == "" {
		sub = "signals"
	}
	maxFiles = e.cfg.ProposalStore.MaxSignalFilesPerMachine
	if maxFiles <= 0 {
		maxFiles = 16
	}
	return base, propDir, filepath.Join(base, sub), maxFiles, true, nil
}

func (e *CoreEngine) resolveEventsDir() (base, propDir, evDir string, enabled bool, err error) {
	base, propDir, _, enabled, err = e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", "", "", false, err
	}
	sub := e.cfg.ProposalStore.EventsSubdir
	if strings.TrimSpace(sub) == "" {
		sub = "events"
	}
	return base, propDir, filepath.Join(base, sub), true, nil
}

// appendJSONLToCappedMachineShard appends one or more JSONL lines to
// <dir>/<machineID>--<slot>.jsonl under a per-machine atomic mkdir lock,
// repairing any torn partial trailing line left by a crashed prior writer (#225 pt 5).
// When pruneOldestOnRotate is false (signals), reaching maxFiles appends to the
// latest slot without dropping data until compaction. When pruneOldestOnRotate
// is true (events), rotating past maxFiles creates slot+1 and prunes the oldest
// slot so event storage stays strictly bounded (#225 pt 2).
func appendJSONLToCappedMachineShard(ctx context.Context, lockDir, dir, machID string, maxFiles int, rotateBytes int64, lines [][]byte) error {
	return appendJSONLToMachineShard(ctx, lockDir, dir, machID, maxFiles, rotateBytes, false, lines)
}

func appendJSONLToMachineShard(ctx context.Context, lockDir, dir, machID string, maxFiles int, rotateBytes int64, pruneOldestOnRotate bool, lines [][]byte) error {
	if len(lines) == 0 {
		return nil
	}
	if maxFiles <= 0 {
		maxFiles = 16
	}
	unlock, err := fsutil.AcquireDirLock(ctx, lockDir, machID, fsutil.DefaultDirLockLease)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()

	prefix := sanitizeFilePart(machID) + "--"
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if derr := fsutil.EnsureDir(dir, 0o755); derr != nil {
				return derr
			}
			entries = nil
		} else {
			return err
		}
	}
	type slotInfo struct {
		slot int
		path string
		size int64
	}
	var slots []slotInfo
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		numStr := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".jsonl")
		n, perr := strconv.Atoi(numStr)
		if perr != nil || n <= 0 {
			continue
		}
		fi, ierr := ent.Info()
		if ierr != nil {
			continue
		}
		slots = append(slots, slotInfo{slot: n, path: filepath.Join(dir, name), size: fi.Size()})
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].slot < slots[j].slot })

	var targetPath string
	var toPrune []string
	if len(slots) == 0 {
		targetPath = filepath.Join(dir, fmt.Sprintf("%s%04d.jsonl", prefix, 1))
	} else {
		last := slots[len(slots)-1]
		if last.size >= rotateBytes {
			if len(slots) < maxFiles {
				targetPath = filepath.Join(dir, fmt.Sprintf("%s%04d.jsonl", prefix, last.slot+1))
			} else if pruneOldestOnRotate {
				targetPath = filepath.Join(dir, fmt.Sprintf("%s%04d.jsonl", prefix, last.slot+1))
				excess := len(slots) - maxFiles + 1
				for i := 0; i < excess && i < len(slots); i++ {
					toPrune = append(toPrune, slots[i].path)
				}
			} else {
				// Signal files never drop uncompacted lines (#212 pt 3).
				targetPath = last.path
			}
		} else {
			targetPath = last.path
		}
	}

	// #225 pt 5: Open O_RDWR so we can check whether a crashed prior writer left
	// a torn line without a trailing '\n'; if so, prepend '\n' so the next JSON
	// line is always parsed cleanly!
	f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	needLeadingNL := false
	if fi, serr := f.Stat(); serr == nil && fi.Size() > 0 {
		var lastByte [1]byte
		if _, rerr := f.ReadAt(lastByte[:], fi.Size()-1); rerr == nil && lastByte[0] != '\n' {
			needLeadingNL = true
		}
	}
	if _, serr := f.Seek(0, io.SeekEnd); serr != nil {
		return serr
	}
	if needLeadingNL {
		if _, werr := f.Write([]byte{'\n'}); werr != nil {
			return werr
		}
	}
	for _, line := range lines {
		if _, err := f.Write(append(line, '\n')); err != nil {
			return err
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	for _, oldPath := range toPrune {
		_ = os.Remove(oldPath)
	}
	return nil
}

// ---------------------------------------------------------------------------
// #212: Cross-Machine Usage Signals (Zero-Hit Queries & Target Feedback)
// ---------------------------------------------------------------------------

// signalImmediateFlushTimeout bounds how long recall/feedback wait on a slow or
// locked shared store before returning with the signal durably buffered in local
// SQLite (flushed automatically on the next sync_proposals — #223).
const signalImmediateFlushTimeout = 200 * time.Millisecond

const maxSummarySeenIDs = 5000

// acquireSignalBufferLock serializes ONLY local SQLite reads/writes of
// pending_usage_signals (zero store I/O!) so 50 concurrent sessions never block
// behind a slow or stuck store flush (#242 pt 1).
func (e *CoreEngine) acquireSignalBufferLock(ctx context.Context) (func() error, error) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		return fsutil.AcquireFileLock(ctx, e.handles.Path+".sigbuf.lock")
	}
	e.sigBufMu.Lock()
	return func() error {
		e.sigBufMu.Unlock()
		return nil
	}, nil
}

// tryAcquireSignalFlushLock acquires the per-DB signal store-flush lock
// without blocking so concurrent callers that already buffered locally return
// immediately instead of queuing behind a slow/stuck store (#242 pts 1-2).
func (e *CoreEngine) tryAcquireSignalFlushLock() (func() error, bool) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		u, ok, err := fsutil.TryAcquireFileLock(e.handles.Path + ".sigflush.lock")
		if err != nil || !ok {
			return nil, false
		}
		return u, true
	}
	if !e.sigFlushMu.TryLock() {
		return nil, false
	}
	return func() error {
		e.sigFlushMu.Unlock()
		return nil
	}, true
}

func (e *CoreEngine) acquireWatchEventBufferLock(ctx context.Context) (func() error, error) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		return fsutil.AcquireFileLock(ctx, e.handles.Path+".evbuf.lock")
	}
	e.evBufMu.Lock()
	return func() error {
		e.evBufMu.Unlock()
		return nil
	}, nil
}

func (e *CoreEngine) tryAcquireWatchEventFlushLock() (func() error, bool) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		u, ok, err := fsutil.TryAcquireFileLock(e.handles.Path + ".evflush.lock")
		if err != nil || !ok {
			return nil, false
		}
		return u, true
	}
	if !e.evFlushMu.TryLock() {
		return nil, false
	}
	return func() error {
		e.evFlushMu.Unlock()
		return nil
	}, true
}

// emitUsageSignalBestEffort durably records sig into local SQLite ONLY under a
// fast local-only lock (0 store calls, 0 store fsyncs — #256 pt 1). Buffered
// signals are flushed to <proposal_store>/signals/ on the next sync_proposals
// (and included locally by diagnose shared_signals in the meantime).
func (e *CoreEngine) emitUsageSignalBestEffort(ctx context.Context, sig memory.UsageSignal) {
	_, _, _, _, enabled, err := e.resolveSignalsDir()
	if err != nil || !enabled {
		return
	}
	if sig.SignalID == "" {
		sig.SignalID = e.newID("sig")
	}
	if sig.MachineID == "" {
		sig.MachineID = e.machineID(ctx)
	}
	if sig.CreatedAt == "" {
		sig.CreatedAt = e.nowRFC3339Nano()
	}

	localCtx, localCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = e.bufferPendingUsageSignal(localCtx, sig)
	localCancel()
}

func (e *CoreEngine) watchEventsForSignals(sigs []memory.UsageSignal) []memory.WatchEvent {
	var events []memory.WatchEvent
	for _, sig := range sigs {
		switch {
		case sig.Kind == "target_feedback" && sig.Signal == "misleading":
			events = append(events, memory.WatchEvent{
				EventID:   e.newID("ev"),
				Kind:      "signal_misleading",
				TargetRef: sig.TargetKey,
				Actor:     sig.Actor,
				Summary:   sig.Note,
				CreatedAt: sig.CreatedAt,
			})
		case sig.Kind == "zero_hit_query":
			events = append(events, memory.WatchEvent{
				EventID:   e.newID("ev"),
				Kind:      "signal_zero_hit",
				Actor:     sig.Actor,
				Summary:   sig.Query,
				CreatedAt: sig.CreatedAt,
			})
		}
	}
	return events
}

func (e *CoreEngine) writeUsageSignalsToStore(ctx context.Context, sigs []memory.UsageSignal, skipStoreCheck bool) error {
	if len(sigs) == 0 {
		return nil
	}
	base, propDir, sigDir, maxFiles, enabled, err := e.resolveSignalsDir()
	if err != nil || !enabled {
		return err
	}
	if !skipStoreCheck {
		if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
			return err
		}
	}
	if _, merr := e.ensureProposalStoreMarker(ctx, base); merr != nil {
		return merr
	}
	machID := e.machineID(ctx)
	lines := make([][]byte, 0, len(sigs))
	for _, s := range sigs {
		b, merr := json.Marshal(s)
		if merr != nil {
			continue
		}
		lines = append(lines, b)
	}
	lockDir := filepath.Join(base, ".locks", "sig-"+sanitizeFilePart(machID)+".lockdir")
	return appendJSONLToCappedMachineShard(ctx, lockDir, sigDir, machID, maxFiles, signalFileRotateBytes, lines)
}

func (e *CoreEngine) bufferPendingUsageSignal(ctx context.Context, sig memory.UsageSignal) bool {
	if e.handles == nil || e.handles.RW == nil {
		return false
	}
	unlock, err := e.acquireSignalBufferLock(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = unlock() }()

	// Retry briefly on transient SQLite SQLITE_BUSY so a momentarily busy local
	// DB never drops a usage signal (#223 pt 2).
	for attempt := 0; attempt < 5; attempt++ {
		if ctx.Err() != nil {
			return false
		}
		if e.appendPendingUsageSignalOnce(ctx, sig) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Duration(10*(attempt+1)) * time.Millisecond):
		}
	}
	return false
}

func (e *CoreEngine) appendPendingUsageSignalOnce(ctx context.Context, sig memory.UsageSignal) bool {
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer func() { _ = tx.Rollback() }()
	var buf []memory.UsageSignal
	var raw string
	if tx.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingUsageSignalsKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &buf)
	}
	for _, existing := range buf {
		if sig.SignalID != "" && existing.SignalID == sig.SignalID {
			return true
		}
	}
	buf = append(buf, sig)
	data, merr := json.Marshal(buf)
	if merr != nil {
		return false
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingUsageSignalsKey, string(data)); err != nil {
		return false
	}
	return tx.Commit() == nil
}

func (e *CoreEngine) listPendingUsageSignals(ctx context.Context) []memory.UsageSignal {
	if e.handles == nil || e.handles.RO == nil {
		return nil
	}
	var raw string
	if e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingUsageSignalsKey).Scan(&raw) != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []memory.UsageSignal
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// flushPendingUsageSignals sends any locally-buffered offline signals to the
// shared store during sync_proposals within syncSignalFlushTimeout (#223, #242 pt 4).
func (e *CoreEngine) flushPendingUsageSignals(ctx context.Context) (flushed int) {
	fctx, cancel := context.WithTimeout(ctx, syncSignalFlushTimeout)
	defer cancel()
	return e.flushPendingUsageSignalsBounded(fctx)
}

func (e *CoreEngine) flushPendingUsageSignalsBounded(ctx context.Context) (flushed int) {
	if e.handles == nil || e.handles.RW == nil {
		return 0
	}
	_, propDir, _, _, enabled, err := e.resolveSignalsDir()
	if err != nil || !enabled {
		return 0
	}
	flushUnlock, ok := e.tryAcquireSignalFlushLock()
	if !ok {
		return 0
	}
	defer func() { _ = flushUnlock() }()

	storeChecked := false
	totalFlushed := 0
	// Single-flight drain loop: while this session holds .sigflush.lock, drain
	// signals buffered concurrently by sibling sessions in batched writes until
	// the buffer is empty or ctx runs out (#242 pt 1).
	for pass := 0; pass < 4; pass++ {
		if ctx.Err() != nil {
			break
		}
		readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
		var pending []memory.UsageSignal
		if bufUnlock, berr := e.acquireSignalBufferLock(readCtx); berr == nil {
			pending = e.listPendingUsageSignals(readCtx)
			_ = bufUnlock()
		}
		readCancel()
		if len(pending) == 0 {
			break
		}
		if !storeChecked {
			if serr := e.checkProposalStoreAvailable(ctx, propDir); serr != nil {
				break
			}
			storeChecked = true
		}
		if err := e.writeUsageSignalsToStore(ctx, pending, true); err != nil {
			break
		}

		// Atomically remove flushed signals from pending_usage_signals AND enqueue
		// their watch events into pending_watch_events in the SAME SQLite tx (#242 pt 3)
		// so a stuck event lock never drops watch events for signals already in the store.
		flushedIDs := make(map[string]bool, len(pending))
		for _, s := range pending {
			flushedIDs[s.SignalID] = true
		}
		evs := e.watchEventsForSignals(pending)
		clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
		if bufUnlock, berr := e.acquireSignalBufferLock(clearCtx); berr == nil {
			var evUnlock func() error
			var everr error
			if len(evs) > 0 {
				evUnlock, everr = e.acquireWatchEventBufferLock(clearCtx)
			}
			if tx, terr := e.handles.RW.BeginTx(clearCtx, nil); terr == nil {
				var cur []memory.UsageSignal
				var raw string
				if tx.QueryRowContext(clearCtx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingUsageSignalsKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
					_ = json.Unmarshal([]byte(raw), &cur)
				}
				var rem []memory.UsageSignal
				for _, s := range cur {
					if !flushedIDs[s.SignalID] {
						rem = append(rem, s)
					}
				}
				if len(rem) == 0 {
					_, _ = tx.ExecContext(clearCtx, `DELETE FROM sidera_meta WHERE key = ?`, pendingUsageSignalsKey)
				} else if data, merr := json.Marshal(rem); merr == nil {
					_, _ = tx.ExecContext(clearCtx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingUsageSignalsKey, string(data))
				}
				if len(evs) > 0 && everr == nil {
					_ = e.enqueueWatchEventsTx(clearCtx, tx, evs)
				}
				_ = tx.Commit()
			}
			if evUnlock != nil {
				_ = evUnlock()
			}
			_ = bufUnlock()
		}
		clearCancel()
		totalFlushed += len(pending)
	}

	if totalFlushed > 0 && ctx.Err() == nil {
		_ = e.flushPendingWatchEventsBounded(ctx, storeChecked)
	}
	return totalFlushed
}

type signalsSummaryDisk struct {
	UpdatedAt        string                     `json:"updated_at"`
	Queries          []memory.FoldedQueryCount  `json:"queries,omitempty"`
	Targets          []memory.FoldedTargetCount `json:"targets,omitempty"`
	SeenIDs          []string                   `json:"seen_ids,omitempty"`
	ClearedSignalIDs []string                   `json:"cleared_signal_ids,omitempty"`
	LegacyClearedAt  map[string]string          `json:"legacy_cleared_at,omitempty"`
}

func parseRFC3339Time(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func readJSONLSignals(path string) []memory.UsageSignal {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []memory.UsageSignal
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var sig memory.UsageSignal
		if json.Unmarshal([]byte(line), &sig) == nil && sig.Kind != "" {
			out = append(out, sig)
		}
	}
	return out
}

// buildSharedSignalsReport reads all cross-machine signal files and any folded
// summary.json strictly read-only (#212).
func (e *CoreEngine) buildSharedSignalsReport(ctx context.Context, scopePrefix, since string) (*memory.SharedSignalsReport, error) {
	var sinceTime time.Time
	hasSince := false
	if s := strings.TrimSpace(since); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t2, err2 := time.Parse(time.RFC3339, s)
			if err2 != nil {
				return nil, fmt.Errorf("%w: invalid since RFC3339 timestamp %q", memory.ErrInvalidInput, since)
			}
			t = t2
		}
		sinceTime = t.UTC()
		hasSince = true
	}

	rep := &memory.SharedSignalsReport{}
	var allRaw []memory.UsageSignal
	causallyClearedIDs := make(map[string]bool)
	legacyClearedAtByTarget := make(map[string]time.Time)

	_, propDir, sigDir, _, enabled, err := e.resolveSignalsDir()
	if err != nil {
		return nil, err
	}
	if enabled {
		// #228: Refuse with store-availability/marker error when the shared store
		// is away or malformed instead of silently returning empty signals.
		if serr := e.checkProposalStoreAvailable(ctx, propDir); serr != nil {
			return nil, serr
		}
		if entries, rerr := os.ReadDir(sigDir); rerr == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				name := ent.Name()
				full := filepath.Join(sigDir, name)
				if name == "summary.json" {
					if data, ferr := os.ReadFile(full); ferr == nil {
						var sum signalsSummaryDisk
						if json.Unmarshal(data, &sum) == nil {
							rep.FoldedQueries = sum.Queries
							rep.FoldedTargets = sum.Targets
							// #256 pt 5: Keep cleared signal IDs & legacy clear times
							// across compactions so a re-flushed signal stays cleared.
							for _, cid := range sum.ClearedSignalIDs {
								if strings.TrimSpace(cid) != "" {
									causallyClearedIDs[strings.TrimSpace(cid)] = true
								}
							}
							for tk, ts := range sum.LegacyClearedAt {
								if parsed, ok := parseRFC3339Time(ts); ok {
									if prev, exists := legacyClearedAtByTarget[tk]; !exists || parsed.After(prev) {
										legacyClearedAtByTarget[tk] = parsed
									}
								}
							}
						}
					}
					continue
				}
				if strings.HasSuffix(strings.ToLower(name), ".jsonl") {
					rep.SignalFileCount++
					allRaw = append(allRaw, readJSONLSignals(full)...)
				}
			}
		}
	}
	// Include any local unsent signals so offline observations are visible locally too.
	allRaw = append(allRaw, e.listPendingUsageSignals(ctx)...)

	// Deduplicate by SignalID and track both causal clears (#242 pt 5: exact
	// signal IDs cleared, immune to same-second and cross-machine clock skew)
	// and legacy wall-clock clears from pre-0.5.0 binaries compared as time.Time (#256 pt 5).
	seen := make(map[string]bool)
	var dedup []memory.UsageSignal
	for _, s := range allRaw {
		if s.SignalID != "" {
			if seen[s.SignalID] {
				continue
			}
			seen[s.SignalID] = true
		}
		if s.Kind == "target_feedback" && s.Signal == "clear_misleading" && s.TargetKey != "" {
			if s.CausalClear || len(s.ClearsSignalIDs) > 0 {
				for _, cid := range s.ClearsSignalIDs {
					if strings.TrimSpace(cid) != "" {
						causallyClearedIDs[strings.TrimSpace(cid)] = true
					}
				}
			} else if parsed, ok := parseRFC3339Time(s.CreatedAt); ok {
				if prev, exists := legacyClearedAtByTarget[s.TargetKey]; !exists || parsed.After(prev) {
					legacyClearedAtByTarget[s.TargetKey] = parsed
				}
			}
		}
		dedup = append(dedup, s)
	}

	for _, s := range dedup {
		if scopePrefix != "" && s.Scope != "" && !scopePrefixMatch(s.Scope, scopePrefix) {
			continue
		}
		if hasSince {
			if st, ok := parseRFC3339Time(s.CreatedAt); ok && st.Before(sinceTime) {
				continue
			}
		}
		switch s.Kind {
		case "zero_hit_query":
			rep.ZeroHitQueries = append(rep.ZeroHitQueries, s)
		case "target_feedback":
			if s.Signal == "misleading" {
				if s.SignalID != "" && causallyClearedIDs[s.SignalID] {
					continue
				}
				if clTime, hasCl := legacyClearedAtByTarget[s.TargetKey]; hasCl {
					if st, ok := parseRFC3339Time(s.CreatedAt); ok && !st.After(clTime) {
						continue
					}
				}
				rep.MisleadingFeedback = append(rep.MisleadingFeedback, s)
			}
		}
	}

	sortSignals := func(list []memory.UsageSignal) {
		sort.Slice(list, func(i, j int) bool {
			ti, oki := parseRFC3339Time(list[i].CreatedAt)
			tj, okj := parseRFC3339Time(list[j].CreatedAt)
			if oki && okj && !ti.Equal(tj) {
				return ti.After(tj)
			}
			if list[i].CreatedAt != list[j].CreatedAt {
				return list[i].CreatedAt > list[j].CreatedAt
			}
			return list[i].SignalID > list[j].SignalID
		})
	}
	sortSignals(rep.ZeroHitQueries)
	sortSignals(rep.MisleadingFeedback)
	return rep, nil
}

// compactSharedSignals folds per-machine signal JSONL files into summary.json
// (counts per query and per target+signal) and removes the folded files (#212).
// Maintenance-only command (requires curation/guardian/human privilege).
func (e *CoreEngine) compactSharedSignals(ctx context.Context, actor string) (memory.ReflectResponse, error) {
	if !e.isCurationAuthorized(actor) {
		return memory.ReflectResponse{}, fmt.Errorf("%w: compact_signals requires a guardian/maintenance or configured human actor", memory.ErrForbidden)
	}
	base, propDir, sigDir, _, enabled, err := e.resolveSignalsDir()
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	if !enabled {
		return memory.ReflectResponse{
			Mode:   "compact_signals",
			Status: "ok",
			Meta:   e.attachConfigMeta(map[string]any{"folded_files": 0, "folded_signals": 0}),
		}, nil
	}
	if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
		return memory.ReflectResponse{}, err
	}

	unlock, err := fsutil.AcquireDirLock(ctx, filepath.Join(base, ".locks", "signals-compact.lockdir"), actor, 30*time.Second)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	defer func() { _ = unlock() }()

	sumPath := filepath.Join(sigDir, "summary.json")
	var sum signalsSummaryDisk
	if data, rerr := os.ReadFile(sumPath); rerr == nil {
		_ = json.Unmarshal(data, &sum)
	}

	qMap := make(map[string]*memory.FoldedQueryCount)
	for i := range sum.Queries {
		q := sum.Queries[i]
		k := strings.ToLower(strings.TrimSpace(q.Query))
		qMap[k] = &q
	}
	tMap := make(map[string]*memory.FoldedTargetCount)
	for i := range sum.Targets {
		tc := sum.Targets[i]
		k := tc.TargetKey + "\x00" + tc.Signal
		tMap[k] = &tc
	}

	seenIDs := make(map[string]bool, len(sum.SeenIDs))
	seenOrder := make([]string, 0, len(sum.SeenIDs))
	for _, id := range sum.SeenIDs {
		if id != "" && !seenIDs[id] {
			seenIDs[id] = true
			seenOrder = append(seenOrder, id)
		}
	}
	clearedIDs := make(map[string]bool, len(sum.ClearedSignalIDs))
	clearedOrder := make([]string, 0, len(sum.ClearedSignalIDs))
	for _, cid := range sum.ClearedSignalIDs {
		cid = strings.TrimSpace(cid)
		if cid != "" && !clearedIDs[cid] {
			clearedIDs[cid] = true
			clearedOrder = append(clearedOrder, cid)
		}
	}
	legacyCleared := make(map[string]string, len(sum.LegacyClearedAt))
	for tk, ts := range sum.LegacyClearedAt {
		if tk != "" && ts != "" {
			legacyCleared[tk] = ts
		}
	}

	extraSweepDirs := e.extraLockSweepDirs()
	entries, rerr := os.ReadDir(sigDir)
	if rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			// #243 pt 2, #255 pt 6, #263: Still prune expired event shards and
			// stale lock/marker/releasing/reclaim leftovers even when signals/
			// has never been created!
			prunedEventFiles := e.pruneExpiredEventShards(ctx, actor)
			cleanedTempFiles := cleanupStaleStoreTempFiles(base, extraSweepDirs, e.now())
			meta := map[string]any{
				"folded_files":       0,
				"folded_signals":     0,
				"pruned_event_files": prunedEventFiles,
			}
			if cleanedTempFiles > 0 {
				meta["cleaned_temp_files"] = cleanedTempFiles
			}
			return memory.ReflectResponse{
				Mode:   "compact_signals",
				Status: "ok",
				Meta:   e.attachConfigMeta(meta),
			}, nil
		}
		return memory.ReflectResponse{}, rerr
	}

	// #223 pt 1: Group signal files by producer prefix and acquire each producer's
	// per-machine signal lock (sig-<producer>.lockdir) while reading, updating
	// summary.json, and removing that producer's files so concurrent appenders
	// NEVER lose a line between read and unlink!
	producerSet := make(map[string]bool)
	var ungroupedFiles []string
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".jsonl") {
			continue
		}
		if prod, _, ok := parseWatchShardName(ent.Name()); ok {
			producerSet[prod] = true
		} else {
			ungroupedFiles = append(ungroupedFiles, filepath.Join(sigDir, ent.Name()))
		}
	}
	producers := make([]string, 0, len(producerSet))
	for p := range producerSet {
		producers = append(producers, p)
	}
	sort.Strings(producers)

	foldSignals := func(sigs []memory.UsageSignal) int {
		added := 0
		for _, s := range sigs {
			if s.SignalID != "" {
				if seenIDs[s.SignalID] {
					continue
				}
				seenIDs[s.SignalID] = true
				seenOrder = append(seenOrder, s.SignalID)
			}
			added++
			switch s.Kind {
			case "zero_hit_query":
				k := strings.ToLower(strings.TrimSpace(s.Query))
				if k == "" {
					continue
				}
				cur, ok := qMap[k]
				if !ok {
					cur = &memory.FoldedQueryCount{Query: s.Query}
					qMap[k] = cur
				}
				cur.Count++
				if s.CreatedAt >= cur.LastSeenAt {
					cur.LastSeenAt = s.CreatedAt
					cur.LastActor = s.Actor
				}
			case "target_feedback":
				if s.TargetKey == "" || s.Signal == "" {
					continue
				}
				k := s.TargetKey + "\x00" + s.Signal
				cur, ok := tMap[k]
				if !ok {
					cur = &memory.FoldedTargetCount{TargetKey: s.TargetKey, Signal: s.Signal}
					tMap[k] = cur
				}
				cur.Count++
				if s.CreatedAt >= cur.LastSeenAt {
					cur.LastSeenAt = s.CreatedAt
					cur.LastActor = s.Actor
					if s.Note != "" {
						cur.LastNote = s.Note
					}
				}
				// #256 pt 5: Persist causal clear IDs & legacy clear timestamps in
				// summary.json so cleared misleading signals stay cleared after compaction.
				if s.Signal == "clear_misleading" {
					if s.CausalClear || len(s.ClearsSignalIDs) > 0 {
						for _, cid := range s.ClearsSignalIDs {
							cid = strings.TrimSpace(cid)
							if cid != "" && !clearedIDs[cid] {
								clearedIDs[cid] = true
								clearedOrder = append(clearedOrder, cid)
							}
						}
					} else if parsed, ok := parseRFC3339Time(s.CreatedAt); ok {
						prev, prevOK := parseRFC3339Time(legacyCleared[s.TargetKey])
						if !prevOK || parsed.After(prev) {
							legacyCleared[s.TargetKey] = parsed.Format(time.RFC3339Nano)
						}
					}
				}
			}
		}
		return added
	}

	writeSummary := func() error {
		outQ := make([]memory.FoldedQueryCount, 0, len(qMap))
		for _, v := range qMap {
			outQ = append(outQ, *v)
		}
		sort.Slice(outQ, func(i, j int) bool {
			if outQ[i].Count != outQ[j].Count {
				return outQ[i].Count > outQ[j].Count
			}
			return outQ[i].Query < outQ[j].Query
		})
		if maxSummaryEntries > 0 && len(outQ) > maxSummaryEntries {
			outQ = outQ[:maxSummaryEntries]
		}
		outT := make([]memory.FoldedTargetCount, 0, len(tMap))
		for _, v := range tMap {
			outT = append(outT, *v)
		}
		sort.Slice(outT, func(i, j int) bool {
			if outT[i].Count != outT[j].Count {
				return outT[i].Count > outT[j].Count
			}
			return outT[i].TargetKey < outT[j].TargetKey
		})
		if maxSummaryEntries > 0 && len(outT) > maxSummaryEntries {
			outT = outT[:maxSummaryEntries]
		}
		if len(seenOrder) > maxSummarySeenIDs {
			seenOrder = seenOrder[len(seenOrder)-maxSummarySeenIDs:]
		}
		if len(clearedOrder) > maxSummarySeenIDs {
			clearedOrder = clearedOrder[len(clearedOrder)-maxSummarySeenIDs:]
		}
		sum.UpdatedAt = e.nowRFC3339()
		sum.Queries = outQ
		sum.Targets = outT
		sum.SeenIDs = seenOrder
		sum.ClearedSignalIDs = clearedOrder
		if len(legacyCleared) > 0 {
			sum.LegacyClearedAt = legacyCleared
		} else {
			sum.LegacyClearedAt = nil
		}
		data, merr := json.MarshalIndent(sum, "", "  ")
		if merr != nil {
			return merr
		}
		return atomicWriteFile(sumPath, data, 0o644)
	}

	foldedFiles := 0
	foldedSignals := 0
	for _, prod := range producers {
		prodLockDir := filepath.Join(base, ".locks", "sig-"+prod+".lockdir")
		pUnlock, lerr := fsutil.AcquireDirLock(ctx, prodLockDir, actor, 30*time.Second)
		if lerr != nil {
			return memory.ReflectResponse{}, lerr
		}
		// Re-list while holding the producer's signal lock so rotated slots are included.
		curEntries, derr := os.ReadDir(sigDir)
		if derr != nil {
			_ = pUnlock()
			return memory.ReflectResponse{}, derr
		}
		var prodFiles []string
		for _, ent := range curEntries {
			if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".jsonl") {
				continue
			}
			if p, _, ok := parseWatchShardName(ent.Name()); ok && p == prod {
				prodFiles = append(prodFiles, filepath.Join(sigDir, ent.Name()))
			}
		}
		sort.Strings(prodFiles)
		if len(prodFiles) > 0 {
			for _, f := range prodFiles {
				foldedSignals += foldSignals(readJSONLSignals(f))
			}
			if werr := writeSummary(); werr != nil {
				_ = pUnlock()
				return memory.ReflectResponse{}, werr
			}
			for _, f := range prodFiles {
				_ = os.Remove(f)
			}
			foldedFiles += len(prodFiles)
		}
		_ = pUnlock()
	}

	if len(ungroupedFiles) > 0 {
		for _, f := range ungroupedFiles {
			foldedSignals += foldSignals(readJSONLSignals(f))
		}
		if werr := writeSummary(); werr != nil {
			return memory.ReflectResponse{}, werr
		}
		for _, f := range ungroupedFiles {
			_ = os.Remove(f)
		}
		foldedFiles += len(ungroupedFiles)
	}

	// #225 pt 2, #243 pt 2, #255 pt 6, #263: Prune expired event shards older than
	// eventRetentionDuration (acquiring each producer's ev-<prod>.lockdir) and
	// sweep stale lock probe / marker / releasing / reclaim leftovers.
	prunedEventFiles := e.pruneExpiredEventShards(ctx, actor)
	cleanedTempFiles := cleanupStaleStoreTempFiles(base, extraSweepDirs, e.now())

	respMeta := map[string]any{
		"folded_files":       foldedFiles,
		"folded_signals":     foldedSignals,
		"pruned_event_files": prunedEventFiles,
	}
	if cleanedTempFiles > 0 {
		respMeta["cleaned_temp_files"] = cleanedTempFiles
	}
	return memory.ReflectResponse{
		Mode:   "compact_signals",
		Status: "ok",
		Meta:   e.attachConfigMeta(respMeta),
	}, nil
}

func (e *CoreEngine) pruneExpiredEventShards(ctx context.Context, actor string) int {
	if eventRetentionDuration <= 0 {
		return 0
	}
	base, _, evDir, enabled, err := e.resolveEventsDir()
	if err != nil || !enabled {
		return 0
	}
	entries, err := os.ReadDir(evDir)
	if err != nil {
		return 0
	}
	cutoff := e.now().Add(-eventRetentionDuration)
	byProd := make(map[string][]string)
	var ungrouped []string
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".jsonl") {
			continue
		}
		fi, ierr := ent.Info()
		if ierr != nil || !fi.ModTime().Before(cutoff) {
			continue
		}
		full := filepath.Join(evDir, ent.Name())
		if prod, _, ok := parseWatchShardName(ent.Name()); ok {
			byProd[prod] = append(byProd[prod], full)
		} else {
			ungrouped = append(ungrouped, full)
		}
	}

	pruned := 0
	prods := make([]string, 0, len(byProd))
	for p := range byProd {
		prods = append(prods, p)
	}
	sort.Strings(prods)
	for _, prod := range prods {
		// #243 pt 2: Acquire each producer's event lock before removing any of its
		// expired shards, and re-stat under the lock so an active append is never unlinked.
		lockDir := filepath.Join(base, ".locks", "ev-"+sanitizeFilePart(prod)+".lockdir")
		pUnlock, lerr := fsutil.AcquireDirLock(ctx, lockDir, defaultActor(actor), fsutil.DefaultDirLockLease)
		if lerr != nil {
			continue
		}
		for _, full := range byProd[prod] {
			if fi, serr := os.Stat(full); serr == nil && fi.ModTime().Before(cutoff) {
				if os.Remove(full) == nil {
					pruned++
				}
			}
		}
		_ = pUnlock()
	}
	for _, full := range ungrouped {
		if fi, serr := os.Stat(full); serr == nil && fi.ModTime().Before(cutoff) {
			if os.Remove(full) == nil {
				pruned++
			}
		}
	}
	return pruned
}

func (e *CoreEngine) extraLockSweepDirs() []string {
	curPath := e.CurationFilePath()
	if strings.TrimSpace(curPath) == "" {
		return nil
	}
	return []string{filepath.Dir(curPath)}
}

// cleanupStaleStoreTempFiles removes leftover .clock-*.tmp probes,
// .sidera-tmp-marker-*.json temp files, and abandoned *.releasing-* / *.reclaim
// lock directories left by crashed processes in both .locks/ and alongside
// curation.yaml (#247 pt 3, #255 pt 6, #263).
func cleanupStaleStoreTempFiles(baseDir string, extraLockDirs []string, now time.Time) int {
	if strings.TrimSpace(baseDir) == "" {
		return 0
	}
	cutoff := now.Add(-5 * time.Minute)
	cleaned := 0
	sweepFiles := func(dir, prefix, suffix string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasPrefix(name, prefix) || (suffix != "" && !strings.HasSuffix(name, suffix)) {
				continue
			}
			if fi, ierr := ent.Info(); ierr == nil && fi.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(dir, name)) == nil {
					cleaned++
				}
			}
		}
	}
	sweepLockDirs := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			name := ent.Name()
			isReleasing := strings.Contains(name, ".lockdir.releasing-")
			isReclaim := strings.HasSuffix(name, ".lockdir.reclaim")
			if !isReleasing && !isReclaim {
				continue
			}
			if fi, ierr := ent.Info(); ierr == nil && fi.ModTime().Before(cutoff) {
				if os.RemoveAll(filepath.Join(dir, name)) == nil {
					cleaned++
				}
			}
		}
	}
	seenDirs := make(map[string]bool)
	lockDirs := []string{filepath.Join(baseDir, ".locks")}
	lockDirs = append(lockDirs, extraLockDirs...)
	for _, d := range lockDirs {
		cd := filepath.Clean(d)
		if cd == "" || cd == "." || seenDirs[cd] {
			continue
		}
		seenDirs[cd] = true
		sweepFiles(cd, ".clock-", ".tmp")
		sweepLockDirs(cd)
	}
	sweepFiles(baseDir, ".sidera-tmp-marker-", ".json")
	return cleaned
}

// ---------------------------------------------------------------------------
// Blocking Event-Driven Watcher (sidera watch / sidera_watch)
// ---------------------------------------------------------------------------

// enqueueWatchEventsTx appends events into sidera_meta[pending_watch_events]
// inside an existing SQLite write transaction so a crash between SQLite commit
// and event shard append (or a stuck event lock) never drops an event (#243 pt 3-4).
func (e *CoreEngine) enqueueWatchEventsTx(ctx context.Context, tx queryExecer, events []memory.WatchEvent) error {
	if len(events) == 0 || tx == nil {
		return nil
	}
	var cur []memory.WatchEvent
	var raw string
	if tx.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingWatchEventsKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cur)
	}
	seen := make(map[string]bool, len(cur))
	for _, existing := range cur {
		if existing.EventID != "" {
			seen[existing.EventID] = true
		}
	}
	for _, ev := range events {
		if ev.EventID == "" {
			ev.EventID = e.newID("ev")
		}
		if ev.CreatedAt == "" {
			ev.CreatedAt = e.nowRFC3339Nano()
		}
		if seen[ev.EventID] {
			continue
		}
		seen[ev.EventID] = true
		cur = append(cur, ev)
	}
	if maxPendingWatchEvents > 0 && len(cur) > maxPendingWatchEvents {
		// #257 pt 3: When the local watch event queue overflows, emit a leading
		// retention_gap sentinel so downstream Watch readers are alerted that
		// oldest events were dropped rather than silently losing them.
		dropped := len(cur) - maxPendingWatchEvents
		keepCount := maxPendingWatchEvents - 1
		if keepCount < 0 {
			keepCount = 0
		}
		kept := cur[len(cur)-keepCount:]
		gapEv := memory.WatchEvent{
			EventID:   e.newID("ev"),
			Kind:      "retention_gap",
			Summary:   fmt.Sprintf("local watch event queue overflow: dropped %d oldest event(s)", dropped),
			CreatedAt: e.nowRFC3339Nano(),
		}
		cur = append([]memory.WatchEvent{gapEv}, kept...)
	}
	data, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingWatchEventsKey, string(data))
	return err
}

type queryExecer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (e *CoreEngine) bufferPendingWatchEvents(ctx context.Context, events []memory.WatchEvent) bool {
	if e.handles == nil || e.handles.RW == nil || len(events) == 0 {
		return false
	}
	unlock, err := e.acquireWatchEventBufferLock(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = unlock() }()

	for attempt := 0; attempt < 5; attempt++ {
		if ctx.Err() != nil {
			return false
		}
		tx, err := e.handles.RW.BeginTx(ctx, nil)
		if err == nil {
			if eerr := e.enqueueWatchEventsTx(ctx, tx, events); eerr == nil && tx.Commit() == nil {
				return true
			}
			_ = tx.Rollback()
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Duration(10*(attempt+1)) * time.Millisecond):
		}
	}
	return false
}

func (e *CoreEngine) listPendingWatchEvents(ctx context.Context) []memory.WatchEvent {
	if e.handles == nil || e.handles.RO == nil {
		return nil
	}
	var raw string
	if e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingWatchEventsKey).Scan(&raw) != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []memory.WatchEvent
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func (e *CoreEngine) writeWatchEventsToStore(ctx context.Context, events []memory.WatchEvent, skipStoreCheck bool) error {
	if len(events) == 0 {
		return nil
	}
	base, propDir, evDir, enabled, err := e.resolveEventsDir()
	if err != nil || !enabled {
		return err
	}
	if !skipStoreCheck {
		if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
			return err
		}
	}
	if _, merr := e.ensureProposalStoreMarker(ctx, base); merr != nil {
		return merr
	}
	lines := make([][]byte, 0, len(events))
	for _, ev := range events {
		if ev.EventID == "" {
			ev.EventID = e.newID("ev")
		}
		if ev.CreatedAt == "" {
			ev.CreatedAt = e.nowRFC3339Nano()
		}
		if b, merr := json.Marshal(ev); merr == nil {
			lines = append(lines, b)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	machID := e.machineID(ctx)
	lockDir := filepath.Join(base, ".locks", "ev-"+sanitizeFilePart(machID)+".lockdir")
	return appendJSONLToMachineShard(ctx, lockDir, evDir, machID, maxEventFilesPerMachine, eventFileRotateBytes, true, lines)
}

// flushPendingWatchEvents flushes any locally buffered watch events during
// sync_proposals within syncWatchEventFlushWindow (#243 pt 3-4).
func (e *CoreEngine) flushPendingWatchEvents(ctx context.Context) int {
	fctx, cancel := context.WithTimeout(ctx, syncWatchEventFlushWindow)
	defer cancel()
	return e.flushPendingWatchEventsBounded(fctx, false)
}

func (e *CoreEngine) flushPendingWatchEventsBounded(ctx context.Context, storeAlreadyChecked bool) int {
	if e.handles == nil || e.handles.RW == nil {
		return 0
	}
	_, propDir, _, enabled, err := e.resolveEventsDir()
	if err != nil || !enabled {
		return 0
	}
	flushUnlock, ok := e.tryAcquireWatchEventFlushLock()
	if !ok {
		return 0
	}
	defer func() { _ = flushUnlock() }()

	storeChecked := storeAlreadyChecked
	totalFlushed := 0
	for pass := 0; pass < 4; pass++ {
		if ctx.Err() != nil {
			break
		}
		readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
		var pending []memory.WatchEvent
		if bufUnlock, berr := e.acquireWatchEventBufferLock(readCtx); berr == nil {
			pending = e.listPendingWatchEvents(readCtx)
			_ = bufUnlock()
		}
		readCancel()
		if len(pending) == 0 {
			break
		}
		if !storeChecked {
			if serr := e.checkProposalStoreAvailable(ctx, propDir); serr != nil {
				break
			}
			storeChecked = true
		}
		if err := e.writeWatchEventsToStore(ctx, pending, true); err != nil {
			break
		}
		flushedIDs := make(map[string]bool, len(pending))
		for _, ev := range pending {
			flushedIDs[ev.EventID] = true
		}
		clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
		if bufUnlock, berr := e.acquireWatchEventBufferLock(clearCtx); berr == nil {
			if tx, terr := e.handles.RW.BeginTx(clearCtx, nil); terr == nil {
				var cur []memory.WatchEvent
				var raw string
				if tx.QueryRowContext(clearCtx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingWatchEventsKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
					_ = json.Unmarshal([]byte(raw), &cur)
				}
				var rem []memory.WatchEvent
				for _, ev := range cur {
					if !flushedIDs[ev.EventID] {
						rem = append(rem, ev)
					}
				}
				if len(rem) == 0 {
					_, _ = tx.ExecContext(clearCtx, `DELETE FROM sidera_meta WHERE key = ?`, pendingWatchEventsKey)
				} else if data, merr := json.Marshal(rem); merr == nil {
					_, _ = tx.ExecContext(clearCtx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingWatchEventsKey, string(data))
				}
				_ = tx.Commit()
			}
			_ = bufUnlock()
		}
		clearCancel()
		totalFlushed += len(pending)
	}
	return totalFlushed
}

// emitWatchEventBestEffort durably buffers a WatchEvent locally and attempts a
// bounded immediate flush (<= 200ms) so neither stuck event locks nor crashes
// drop events (#243 pt 3).
func (e *CoreEngine) emitWatchEventBestEffort(ctx context.Context, ev memory.WatchEvent) {
	e.emitWatchEventsBatchBestEffort(ctx, []memory.WatchEvent{ev})
}

func (e *CoreEngine) emitWatchEventsBatchBestEffort(ctx context.Context, events []memory.WatchEvent) {
	if len(events) == 0 {
		return
	}
	_, _, _, enabled, err := e.resolveEventsDir()
	if err != nil || !enabled {
		return
	}
	prepared := make([]memory.WatchEvent, len(events))
	for i, ev := range events {
		if ev.EventID == "" {
			ev.EventID = e.newID("ev")
		}
		if ev.CreatedAt == "" {
			ev.CreatedAt = e.nowRFC3339Nano()
		}
		prepared[i] = ev
	}
	localCtx, localCancel := context.WithTimeout(context.Background(), 2*time.Second)
	buffered := e.bufferPendingWatchEvents(localCtx, prepared)
	localCancel()

	flushCtx, flushCancel := context.WithTimeout(context.Background(), watchEventImmediateWindow)
	defer flushCancel()
	if buffered {
		_ = e.flushPendingWatchEventsBounded(flushCtx, false)
		return
	}
	_ = e.writeWatchEventsToStore(flushCtx, prepared, false)
}

// producerCursor tracks a durable per-producer publication position within
// <proposal_store>/events/<producer>--<slot>.jsonl (Arch P2 #2, #225). Because
// each producer serializes its own shard appends, tracking (slot, byte_offset)
// per producer makes Watch immune to cross-machine clock skew and delayed flush.
type producerCursor struct {
	Slot         int    `json:"s"`
	Offset       int64  `json:"o"`
	Inode        uint64 `json:"i,omitempty"`
	Mtime        int64  `json:"m,omitempty"`
	FirstEventID string `json:"f,omitempty"`
}

type watchVectorCursor struct {
	V         int                       `json:"v"`
	StoreID   string                    `json:"sid,omitempty"`
	Producers map[string]producerCursor `json:"p"`
	RecentIDs []string                  `json:"r,omitempty"`
}

const maxWatchCursorRecentIDs = 128

func newWatchVectorCursor(storeID string) watchVectorCursor {
	return watchVectorCursor{
		V:         2,
		StoreID:   strings.TrimSpace(storeID),
		Producers: make(map[string]producerCursor),
	}
}

func cloneWatchVectorCursor(c watchVectorCursor) watchVectorCursor {
	out := newWatchVectorCursor(c.StoreID)
	for k, v := range c.Producers {
		out.Producers[k] = v
	}
	if len(c.RecentIDs) > 0 {
		out.RecentIDs = append([]string(nil), c.RecentIDs...)
	}
	return out
}

func encodeWatchCursor(c watchVectorCursor) string {
	if c.V == 0 {
		c.V = 2
	}
	if c.Producers == nil {
		c.Producers = make(map[string]producerCursor)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return watchCursorV2Prefix
	}
	return watchCursorV2Prefix + base64.RawURLEncoding.EncodeToString(b)
}

func decodeWatchCursor(raw string) (watchVectorCursor, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return newWatchVectorCursor(""), nil
	}
	if !strings.HasPrefix(s, watchCursorV2Prefix) {
		return watchVectorCursor{}, fmt.Errorf("%w: invalid watch cursor %q (expected empty, \"0\", or %q token from a prior watch call)", memory.ErrInvalidInput, raw, watchCursorV2Prefix)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, watchCursorV2Prefix))
	if err != nil {
		return watchVectorCursor{}, fmt.Errorf("%w: malformed watch cursor: %v", memory.ErrInvalidInput, err)
	}
	var c watchVectorCursor
	if err := json.Unmarshal(payload, &c); err != nil || c.V != 2 {
		return watchVectorCursor{}, fmt.Errorf("%w: unsupported watch cursor payload", memory.ErrInvalidInput)
	}
	if c.Producers == nil {
		c.Producers = make(map[string]producerCursor)
	}
	return c, nil
}

type watchShardFile struct {
	producer string
	slot     int
	path     string
	size     int64
	inode    uint64
	mtime    int64
}

func readFirstEventID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 16*1024)
	for i := 0; i < 16; i++ {
		rawLine, rerr := r.ReadBytes('\n')
		if len(rawLine) == 0 {
			if rerr != nil {
				break
			}
			continue
		}
		if rawLine[len(rawLine)-1] != '\n' {
			break
		}
		trimmed := strings.TrimSpace(string(rawLine))
		if trimmed == "" {
			if rerr != nil {
				break
			}
			continue
		}
		var ev memory.WatchEvent
		if json.Unmarshal([]byte(trimmed), &ev) == nil && ev.EventID != "" {
			return ev.EventID
		}
		if rerr != nil {
			break
		}
	}
	return ""
}

func parseWatchShardName(name string) (producer string, slot int, ok bool) {
	lower := strings.ToLower(name)
	if !strings.HasSuffix(lower, ".jsonl") {
		return "", 0, false
	}
	stem := name[:len(name)-len(".jsonl")]
	if stem == "" {
		return "", 0, false
	}
	if idx := strings.LastIndex(stem, "--"); idx > 0 {
		if n, err := strconv.Atoi(stem[idx+2:]); err == nil && n > 0 {
			return stem[:idx], n, true
		}
	}
	return stem, 1, true
}

func listWatchShardsByProducer(evDir string) (map[string][]watchShardFile, []string) {
	entries, err := os.ReadDir(evDir)
	if err != nil {
		return nil, nil
	}
	byProd := make(map[string][]watchShardFile)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		prod, slot, ok := parseWatchShardName(ent.Name())
		if !ok {
			continue
		}
		fi, ierr := ent.Info()
		if ierr != nil {
			continue
		}
		byProd[prod] = append(byProd[prod], watchShardFile{
			producer: prod,
			slot:     slot,
			path:     filepath.Join(evDir, ent.Name()),
			size:     fi.Size(),
			inode:    fsutil.FileInode(fi),
			mtime:    fi.ModTime().UnixNano(),
		})
	}
	producers := make([]string, 0, len(byProd))
	for prod, shards := range byProd {
		sort.Slice(shards, func(i, j int) bool { return shards[i].slot < shards[j].slot })
		byProd[prod] = shards
		producers = append(producers, prod)
	}
	sort.Strings(producers)
	return byProd, producers
}

// completeLinesEndOffset returns the byte offset immediately after the last
// complete '\n'-terminated line in path in O(1) I/O by inspecting the tail of
// the file rather than scanning from byte 0 (#225 pt 3).
func completeLinesEndOffset(path string, knownSize int64) int64 {
	if knownSize <= 0 {
		return 0
	}
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	// Fast path: 1-byte check at EOF. Complete JSONL files almost always end in '\n'.
	var last [1]byte
	if _, rerr := f.ReadAt(last[:], knownSize-1); rerr == nil && last[0] == '\n' {
		return knownSize
	}

	// Trailing line is mid-write (no '\n' yet): scan backwards in chunks to find
	// the last '\n' without reading the entire file from offset 0.
	const chunkSize int64 = 4096
	pos := knownSize
	buf := make([]byte, chunkSize)
	for pos > 0 {
		readStart := pos - chunkSize
		if readStart < 0 {
			readStart = 0
		}
		n, rerr := f.ReadAt(buf[:pos-readStart], readStart)
		if n > 0 {
			for i := n - 1; i >= 0; i-- {
				if buf[i] == '\n' {
					return readStart + int64(i) + 1
				}
			}
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			break
		}
		pos = readStart
	}
	return 0
}

func snapshotCurrentWatchCursor(evDir, storeID string) watchVectorCursor {
	cur := newWatchVectorCursor(storeID)
	byProd, producers := listWatchShardsByProducer(evDir)
	for _, prod := range producers {
		shards := byProd[prod]
		if len(shards) == 0 {
			continue
		}
		last := shards[len(shards)-1]
		cur.Producers[prod] = producerCursor{
			Slot:         last.slot,
			Offset:       completeLinesEndOffset(last.path, last.size),
			Inode:        last.inode,
			Mtime:        last.mtime,
			FirstEventID: readFirstEventID(last.path),
		}
	}
	return cur
}

type watchRecord struct {
	producer     string
	slot         int
	offset       int64
	inode        uint64
	mtime        int64
	firstEventID string
	event        memory.WatchEvent
	matched      bool
}

func readWatchShardFromOffset(shard watchShardFile, startOffset int64, kindFilter map[string]bool) (records []watchRecord, endOffset int64) {
	f, err := os.Open(shard.path)
	if err != nil {
		return nil, startOffset
	}
	defer f.Close()
	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return nil, startOffset
		}
	}
	r := bufio.NewReaderSize(f, 64*1024)
	off := startOffset
	for {
		rawLine, rerr := r.ReadBytes('\n')
		if len(rawLine) == 0 {
			if rerr != nil {
				break
			}
			continue
		}
		// Never advance past a partial line lacking its trailing '\n'.
		if rawLine[len(rawLine)-1] != '\n' {
			break
		}
		off += int64(len(rawLine))
		trimmed := strings.TrimSpace(string(rawLine))
		if trimmed == "" {
			if rerr != nil {
				break
			}
			continue
		}
		var ev memory.WatchEvent
		if json.Unmarshal([]byte(trimmed), &ev) == nil && ev.EventID != "" {
			matched := len(kindFilter) == 0 || kindFilter[ev.Kind]
			records = append(records, watchRecord{
				producer: shard.producer,
				slot:     shard.slot,
				offset:   off,
				event:    ev,
				matched:  matched,
			})
		}
		if rerr != nil {
			break
		}
	}
	return records, off
}

// detectProducerGap checks every cursor-vs-shard inconsistency (#225 pt 1):
//   - oldest surviving slot > cursor slot (rotated past retention window)
//   - cursor slot > newest slot on disk (events cleared & restarted at slot 1)
//   - missing middle slot between cursor slot and newest slot
//   - cursor slot file shrunk below cursor offset (truncated / replaced)
func detectProducerGap(shards []watchShardFile, prev producerCursor) bool {
	if len(shards) == 0 {
		return false
	}
	firstSlot := shards[0].slot
	lastSlot := shards[len(shards)-1].slot
	if firstSlot > prev.Slot || prev.Slot > lastSlot {
		return true
	}
	expectedSlot := prev.Slot
	foundPrev := false
	for _, sh := range shards {
		if sh.slot < prev.Slot {
			continue
		}
		if sh.slot != expectedSlot {
			// Missing middle slot (or missing prev.Slot itself)!
			return true
		}
		if sh.slot == prev.Slot {
			foundPrev = true
			if sh.size < prev.Offset {
				return true
			}
			// #257 pt 1: Detect a replaced shard at the same slot number (e.g.,
			// after retention deleted all files and the producer recreated slot 1)
			// via inode change or changed first_event_id — even if the new file is
			// at least as large as prev.Offset!
			if prev.Inode != 0 && sh.inode != 0 && sh.inode != prev.Inode {
				return true
			}
			if prev.FirstEventID != "" && (sh.size != prev.Offset || sh.mtime != prev.Mtime || (prev.Inode != 0 && sh.inode != prev.Inode)) {
				curFirst := readFirstEventID(sh.path)
				if curFirst != "" && curFirst != prev.FirstEventID {
					return true
				}
			}
		}
		expectedSlot++
	}
	return !foundPrev
}

// scanWatchEventsVector scans all per-producer event shards starting strictly
// after cur, preserving per-producer publication order via a k-way merge up to
// limit, detecting all retention/store gaps, keeping idle polls at 1 ReadDir
// (zero file opens for unchanged producers), and dropping gone producers from
// the returned cursor (#225).
func (e *CoreEngine) scanWatchEventsVector(
	evDir, currentStoreID string,
	cur watchVectorCursor,
	kindFilter map[string]bool,
	limit int,
) (events []memory.WatchEvent, nextCur watchVectorCursor, retentionGaps []string) {
	storeMismatch := cur.StoreID != "" && currentStoreID != "" && cur.StoreID != currentStoreID
	if storeMismatch {
		retentionGaps = append(retentionGaps, "store_mismatch")
		cur = newWatchVectorCursor(currentStoreID)
	}
	nextCur = cloneWatchVectorCursor(cur)
	if currentStoreID != "" {
		nextCur.StoreID = currentStoreID
	}

	byProd, producers := listWatchShardsByProducer(evDir)
	activeSet := make(map[string]bool, len(producers))
	for _, p := range producers {
		activeSet[p] = true
	}
	// #225 pt 3 & #243 pt 1: When a producer previously tracked in the cursor has
	// zero shards left on disk (e.g., pruned by 7-day retention or cleared),
	// report retention_gap ONCE for that producer and remove it from nextCur so
	// the cursor never grows unbounded and the caller knows to do one full pass.
	var goneProds []string
	for prod := range nextCur.Producers {
		if !activeSet[prod] {
			goneProds = append(goneProds, prod)
		}
	}
	sort.Strings(goneProds)
	for _, prod := range goneProds {
		delete(nextCur.Producers, prod)
		retentionGaps = append(retentionGaps, prod)
	}
	if len(producers) == 0 {
		return nil, nextCur, retentionGaps
	}

	type producerStream struct {
		producer string
		matches  []watchRecord
		idx      int
		tailPos  producerCursor
		hasTail  bool
	}
	streams := make([]*producerStream, 0, len(producers))

	for _, prod := range producers {
		shards := byProd[prod]
		if len(shards) == 0 {
			continue
		}
		prev, known := cur.Producers[prod]
		gap := false
		if known {
			gap = detectProducerGap(shards, prev)
			if gap {
				retentionGaps = append(retentionGaps, prod)
			} else {
				// #225 pt 3 & #257 pt 1: Idle poll fast path — when no new slot
				// appeared and the current slot's size, inode, and mtime match prev,
				// skip opening the file completely (1 ReadDir total across all idle producers).
				last := shards[len(shards)-1]
				if last.slot == prev.Slot && last.size == prev.Offset &&
					(prev.Inode == 0 || last.inode == prev.Inode) &&
					(prev.Mtime == 0 || last.mtime == prev.Mtime) {
					continue
				}
			}
		}

		ps := &producerStream{producer: prod}
		var lastPos producerCursor
		hasLastPos := false
		for _, sh := range shards {
			if known && !gap && sh.slot < prev.Slot {
				continue
			}
			startOff := int64(0)
			if known && !gap && sh.slot == prev.Slot {
				startOff = prev.Offset
			}
			recs, endOff := readWatchShardFromOffset(sh, startOff, kindFilter)
			shFirst := readFirstEventID(sh.path)
			if endOff > startOff || (gap && sh.slot == shards[0].slot) || (!known && endOff == 0) {
				lastPos = producerCursor{
					Slot:         sh.slot,
					Offset:       endOff,
					Inode:        sh.inode,
					Mtime:        sh.mtime,
					FirstEventID: shFirst,
				}
				hasLastPos = true
			}
			for _, rec := range recs {
				rec.inode = sh.inode
				rec.mtime = sh.mtime
				rec.firstEventID = shFirst
				// #257 pt 3: Queue-overflow retention_gap sentinels ALWAYS surface
				// a retention_gap regardless of kindFilter.
				if rec.event.Kind == "retention_gap" {
					retentionGaps = append(retentionGaps, prod+":queue_overflow")
				}
				if rec.matched {
					ps.matches = append(ps.matches, rec)
				}
			}
		}
		if hasLastPos {
			ps.tailPos = lastPos
			ps.hasTail = true
		}
		if len(ps.matches) == 0 {
			if ps.hasTail {
				nextCur.Producers[prod] = ps.tailPos
			}
			continue
		}
		streams = append(streams, ps)
	}

	// #257 pt 2: Deduplicate repeated event_ids (e.g. after a flusher crash
	// between appending to the event shard and clearing its local queue) within
	// the batch and across consecutive polls via RecentIDs in the cursor.
	seenDelivered := make(map[string]bool, len(nextCur.RecentIDs)+limit)
	for _, id := range nextCur.RecentIDs {
		if id != "" {
			seenDelivered[id] = true
		}
	}

	// K-way merge across producers: always emit the head with smallest EventID
	// (breaking ties by producer) while preserving strict (slot, offset) order
	// within every individual producer so stopping at limit never skips or
	// duplicates an event.
	for len(events) < limit {
		best := -1
		for i, ps := range streams {
			if ps.idx >= len(ps.matches) {
				continue
			}
			if best == -1 {
				best = i
				continue
			}
			a := ps.matches[ps.idx].event.EventID
			b := streams[best].matches[streams[best].idx].event.EventID
			if a < b || (a == b && ps.producer < streams[best].producer) {
				best = i
			}
		}
		if best == -1 {
			break
		}
		rec := streams[best].matches[streams[best].idx]
		streams[best].idx++
		nextCur.Producers[rec.producer] = producerCursor{
			Slot:         rec.slot,
			Offset:       rec.offset,
			Inode:        rec.inode,
			Mtime:        rec.mtime,
			FirstEventID: rec.firstEventID,
		}
		if rec.event.EventID != "" && seenDelivered[rec.event.EventID] {
			continue
		}
		if rec.event.EventID != "" {
			seenDelivered[rec.event.EventID] = true
			nextCur.RecentIDs = append(nextCur.RecentIDs, rec.event.EventID)
			if len(nextCur.RecentIDs) > maxWatchCursorRecentIDs {
				nextCur.RecentIDs = nextCur.RecentIDs[len(nextCur.RecentIDs)-maxWatchCursorRecentIDs:]
			}
		}
		events = append(events, rec.event)
	}

	// For any producer whose matching records were completely drained in this
	// batch, advance its cursor to tailPos so trailing non-matching lines are
	// not re-scanned on the next poll.
	for _, ps := range streams {
		if ps.idx >= len(ps.matches) && ps.hasTail {
			nextCur.Producers[ps.producer] = ps.tailPos
		}
	}

	return events, nextCur, retentionGaps
}

// Watch implements memory.Engine.Watch: blocks until new store events arrive
// after req.Cursor (or until req.TimeoutSeconds elapses or ctx is cancelled).
// Uses per-producer (slot, byte_offset) vector cursors bound to store_id and
// 1-ReadDir idle polling so it is immune to cross-machine clock skew / delayed
// flush and works identically across local disks and NFS/SMB/FUSE network mounts.
func (e *CoreEngine) Watch(ctx context.Context, req memory.WatchRequest) (memory.WatchResponse, error) {
	base, propDir, evDir, enabled, err := e.resolveEventsDir()
	if err != nil {
		return memory.WatchResponse{}, err
	}
	if !enabled {
		return memory.WatchResponse{}, fmt.Errorf("%w: watch requires proposal_store.dir to be configured in memory.yaml", memory.ErrInvalidInput)
	}
	if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
		return memory.WatchResponse{}, err
	}

	currentStoreID := ""
	if m, ok, merr := readProposalStoreMarker(base); merr != nil {
		return memory.WatchResponse{}, fmt.Errorf("%w: proposal_store unavailable: %v", memory.ErrConflict, merr)
	} else if ok {
		currentStoreID = m.StoreID
	}

	kindFilter := make(map[string]bool, len(req.Kinds))
	for _, k := range req.Kinds {
		if norm := strings.ToLower(strings.TrimSpace(k)); norm != "" {
			kindFilter[norm] = true
		}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	pollMs := req.PollIntervalMs
	if pollMs <= 0 {
		pollMs = 1000
	}
	if pollMs < 50 {
		pollMs = 50
	}

	var cur watchVectorCursor
	rawCur := strings.TrimSpace(req.Cursor)
	if rawCur == "" {
		// First call without cursor: snapshot current end offsets of every
		// existing producer shard so we block waiting for genuinely new events
		// from both existing and brand-new producers.
		cur = snapshotCurrentWatchCursor(evDir, currentStoreID)
	} else {
		var derr error
		cur, derr = decodeWatchCursor(rawCur)
		if derr != nil {
			return memory.WatchResponse{}, derr
		}
		if rawCur == "0" && currentStoreID != "" {
			cur.StoreID = currentStoreID
		}
	}

	var deadline time.Time
	hasTimeout := req.TimeoutSeconds > 0
	if hasTimeout {
		deadline = time.Now().Add(time.Duration(req.TimeoutSeconds) * time.Second)
	}

	for {
		if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
			return memory.WatchResponse{}, err
		}
		if m, ok, merr := readProposalStoreMarker(base); merr != nil {
			return memory.WatchResponse{}, fmt.Errorf("%w: proposal_store unavailable: %v", memory.ErrConflict, merr)
		} else if ok {
			currentStoreID = m.StoreID
		}

		events, nextCur, retentionGaps := e.scanWatchEventsVector(evDir, currentStoreID, cur, kindFilter, limit)
		if len(events) > 0 || len(retentionGaps) > 0 {
			status := "events"
			if len(events) == 0 {
				status = "retention_gap"
			}
			meta := map[string]any{"event_count": len(events)}
			if len(retentionGaps) > 0 {
				meta["retention_gaps"] = retentionGaps
			}
			return memory.WatchResponse{
				Status:       status,
				Events:       events,
				NextCursor:   encodeWatchCursor(nextCur),
				RetentionGap: len(retentionGaps) > 0,
				Meta:         e.attachConfigMeta(meta),
			}, nil
		}
		cur = nextCur

		if hasTimeout && !time.Now().Before(deadline) {
			return memory.WatchResponse{
				Status:     "timed_out",
				NextCursor: encodeWatchCursor(cur),
				TimedOut:   true,
				Meta:       e.attachConfigMeta(nil),
			}, nil
		}

		waitDur := time.Duration(pollMs) * time.Millisecond
		if hasTimeout {
			if rem := time.Until(deadline); rem < waitDur {
				waitDur = max(rem, time.Millisecond)
			}
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return memory.WatchResponse{
				Status:     "timed_out",
				NextCursor: encodeWatchCursor(cur),
				TimedOut:   true,
			}, ctx.Err()
		case <-timer.C:
		}
	}
}
