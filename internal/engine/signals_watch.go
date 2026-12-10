package engine

import (
	"bufio"
	"context"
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
	machineIDMetaKey        = "machine_id"
	pendingUsageSignalsKey  = "pending_usage_signals"
	signalFileRotateBytes   = 256 * 1024 // rotate into next slot up to MaxSignalFilesPerMachine
	maxEventFilesPerMachine = 8
	watchCursorV2Prefix     = "v2:"
)

// eventFileRotateBytes and eventRetentionDuration are vars so package-internal
// tests can exercise shard rotation and retention pruning deterministically.
var (
	eventFileRotateBytes   int64 = 512 * 1024
	eventRetentionDuration       = 7 * 24 * time.Hour
	maxSummaryEntries            = 500
)

// machineID returns a stable, non-PII machine identifier persisted in local
// SQLite sidera_meta so each machine writes its own signal/event shard files.
func (e *CoreEngine) machineID(ctx context.Context) string {
	if e.handles != nil && e.handles.RO != nil {
		var id string
		if err := e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, machineIDMetaKey).Scan(&id); err == nil && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	id := "m_" + strings.ToLower(e.newID("host"))
	if len(id) > 20 {
		id = id[:20]
	}
	if e.handles != nil && e.handles.RW != nil {
		_, _ = e.handles.RW.ExecContext(ctx, `INSERT OR IGNORE INTO sidera_meta (key, value) VALUES (?, ?)`, machineIDMetaKey, id)
		var stored string
		if err := e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, machineIDMetaKey).Scan(&stored); err == nil && strings.TrimSpace(stored) != "" {
			return strings.TrimSpace(stored)
		}
	}
	return id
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
	unlock, err := fsutil.AcquireDirLock(ctx, lockDir, machID, 20*time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()

	if err := fsutil.EnsureDir(dir, 0o755); err != nil {
		return err
	}
	prefix := sanitizeFilePart(machID) + "--"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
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

// acquireSignalBufferLock serializes reads/writes/flushes of local SQLite's
// pending_usage_signals across goroutines and processes on the same machine (#223).
func (e *CoreEngine) acquireSignalBufferLock(ctx context.Context) (func() error, error) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		return fsutil.AcquireFileLock(ctx, e.handles.Path+".sigflush.lock")
	}
	e.sigFlushMu.Lock()
	return func() error {
		e.sigFlushMu.Unlock()
		return nil
	}, nil
}

// emitUsageSignalBestEffort durably records sig into local SQLite FIRST (never
// reusing an expired store timeout), then attempts a strictly bounded fast flush
// (<= 200ms) to <proposal_store>/signals/ + watch events (#223). If the store is
// offline, slow, or locked, the signal stays durably buffered locally and is
// flushed exactly once on the next discover --sync-proposals.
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

	// Step 1: Durably buffer locally first using a fresh local context (independent
	// of any store latency or caller cancellation).
	localCtx, localCancel := context.WithTimeout(context.Background(), 2*time.Second)
	buffered := e.bufferPendingUsageSignal(localCtx, sig)
	localCancel()

	// Step 2: Best-effort fast flush strictly bounded to signalImmediateFlushTimeout.
	// If the local buffer failed (e.g. read-only handle), still try a direct bounded write.
	flushCtx, flushCancel := context.WithTimeout(context.Background(), signalImmediateFlushTimeout)
	defer flushCancel()
	if buffered {
		_ = e.flushPendingUsageSignalsBounded(flushCtx)
		return
	}
	if err := e.writeUsageSignalsToStore(flushCtx, []memory.UsageSignal{sig}); err == nil {
		e.emitWatchEventsForSignals(flushCtx, []memory.UsageSignal{sig})
	}
}

func (e *CoreEngine) emitWatchEventsForSignals(ctx context.Context, sigs []memory.UsageSignal) {
	var events []memory.WatchEvent
	for _, sig := range sigs {
		switch {
		case sig.Kind == "target_feedback" && sig.Signal == "misleading":
			events = append(events, memory.WatchEvent{
				Kind:      "signal_misleading",
				TargetRef: sig.TargetKey,
				Actor:     sig.Actor,
				Summary:   sig.Note,
				CreatedAt: sig.CreatedAt,
			})
		case sig.Kind == "zero_hit_query":
			events = append(events, memory.WatchEvent{
				Kind:      "signal_zero_hit",
				Actor:     sig.Actor,
				Summary:   sig.Query,
				CreatedAt: sig.CreatedAt,
			})
		}
	}
	if len(events) > 0 {
		e.emitWatchEventsBatchBestEffort(ctx, events)
	}
}

func (e *CoreEngine) writeUsageSignalsToStore(ctx context.Context, sigs []memory.UsageSignal) error {
	if len(sigs) == 0 {
		return nil
	}
	base, propDir, sigDir, maxFiles, enabled, err := e.resolveSignalsDir()
	if err != nil || !enabled {
		return err
	}
	if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
		return err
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
// shared store during sync_proposals, serialized across processes so each
// buffered signal is written once and wakes any watcher (#223 pts 4–5).
func (e *CoreEngine) flushPendingUsageSignals(ctx context.Context) (flushed int) {
	return e.flushPendingUsageSignalsBounded(ctx)
}

func (e *CoreEngine) flushPendingUsageSignalsBounded(ctx context.Context) (flushed int) {
	if e.handles == nil || e.handles.RW == nil {
		return 0
	}
	unlock, err := e.acquireSignalBufferLock(ctx)
	if err != nil {
		return 0
	}
	defer func() { _ = unlock() }()

	pending := e.listPendingUsageSignals(ctx)
	if len(pending) == 0 {
		return 0
	}
	if err := e.writeUsageSignalsToStore(ctx, pending); err != nil {
		return 0
	}

	// Clear flushed IDs using a fresh local context so a store timeout right at
	// the boundary never leaves already-written signals stuck in the local buffer.
	flushedIDs := make(map[string]bool, len(pending))
	for _, s := range pending {
		flushedIDs[s.SignalID] = true
	}
	clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer clearCancel()
	if tx, terr := e.handles.RW.BeginTx(clearCtx, nil); terr == nil {
		defer func() { _ = tx.Rollback() }()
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
		_ = tx.Commit()
	}

	// Wake any blocked maintenance watcher for flushed actionable signals (#223 pt 5).
	e.emitWatchEventsForSignals(ctx, pending)
	return len(pending)
}

type signalsSummaryDisk struct {
	UpdatedAt string                     `json:"updated_at"`
	Queries   []memory.FoldedQueryCount  `json:"queries,omitempty"`
	Targets   []memory.FoldedTargetCount `json:"targets,omitempty"`
	SeenIDs   []string                   `json:"seen_ids,omitempty"`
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

	// Deduplicate by SignalID and track latest clear_misleading timestamp per target_key.
	seen := make(map[string]bool)
	clearedAtByTarget := make(map[string]string)
	var dedup []memory.UsageSignal
	for _, s := range allRaw {
		if s.SignalID != "" {
			if seen[s.SignalID] {
				continue
			}
			seen[s.SignalID] = true
		}
		if s.Kind == "target_feedback" && s.Signal == "clear_misleading" && s.TargetKey != "" {
			if s.CreatedAt > clearedAtByTarget[s.TargetKey] {
				clearedAtByTarget[s.TargetKey] = s.CreatedAt
			}
		}
		dedup = append(dedup, s)
	}

	for _, s := range dedup {
		if scopePrefix != "" && s.Scope != "" && !scopePrefixMatch(s.Scope, scopePrefix) {
			continue
		}
		if hasSince {
			if st, serr := time.Parse(time.RFC3339Nano, s.CreatedAt); serr == nil && st.UTC().Before(sinceTime) {
				continue
			}
		}
		switch s.Kind {
		case "zero_hit_query":
			rep.ZeroHitQueries = append(rep.ZeroHitQueries, s)
		case "target_feedback":
			if s.Signal == "misleading" {
				if cl := clearedAtByTarget[s.TargetKey]; cl != "" && cl >= s.CreatedAt {
					continue
				}
				rep.MisleadingFeedback = append(rep.MisleadingFeedback, s)
			}
		}
	}

	sortSignals := func(list []memory.UsageSignal) {
		sort.Slice(list, func(i, j int) bool {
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

	entries, rerr := os.ReadDir(sigDir)
	if rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			return memory.ReflectResponse{
				Mode:   "compact_signals",
				Status: "ok",
				Meta:   e.attachConfigMeta(map[string]any{"folded_files": 0, "folded_signals": 0}),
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
		sum.UpdatedAt = e.nowRFC3339()
		sum.Queries = outQ
		sum.Targets = outT
		sum.SeenIDs = seenOrder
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

	// #225 pt 2: Prune expired event shards older than eventRetentionDuration
	// so ephemeral/rebuilt producer DBs never accumulate unbounded event files.
	prunedEventFiles := e.pruneExpiredEventShards(ctx)

	return memory.ReflectResponse{
		Mode:   "compact_signals",
		Status: "ok",
		Meta: e.attachConfigMeta(map[string]any{
			"folded_files":       foldedFiles,
			"folded_signals":     foldedSignals,
			"pruned_event_files": prunedEventFiles,
		}),
	}, nil
}

func (e *CoreEngine) pruneExpiredEventShards(ctx context.Context) int {
	if eventRetentionDuration <= 0 {
		return 0
	}
	_, _, evDir, enabled, err := e.resolveEventsDir()
	if err != nil || !enabled {
		return 0
	}
	entries, err := os.ReadDir(evDir)
	if err != nil {
		return 0
	}
	cutoff := e.now().Add(-eventRetentionDuration)
	pruned := 0
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".jsonl") {
			continue
		}
		fi, ierr := ent.Info()
		if ierr != nil {
			continue
		}
		if fi.ModTime().Before(cutoff) {
			if os.Remove(filepath.Join(evDir, ent.Name())) == nil {
				pruned++
			}
		}
	}
	return pruned
}

// ---------------------------------------------------------------------------
// Blocking Event-Driven Watcher (sidera watch / sidera_watch)
// ---------------------------------------------------------------------------

// emitWatchEventBestEffort appends a lightweight WatchEvent with a monotonic
// ULID EventID to <proposal_store>/events/<machine_id>--<slot>.jsonl so any
// blocked maintenance session wakes up within one poll interval.
func (e *CoreEngine) emitWatchEventBestEffort(ctx context.Context, ev memory.WatchEvent) {
	e.emitWatchEventsBatchBestEffort(ctx, []memory.WatchEvent{ev})
}

// emitWatchEventsBatchBestEffort appends one or more watch events in a single
// shard write, honoring the caller's deadline when present (or defaulting to 2s).
func (e *CoreEngine) emitWatchEventsBatchBestEffort(ctx context.Context, events []memory.WatchEvent) {
	if len(events) == 0 {
		return
	}
	base, propDir, evDir, enabled, err := e.resolveEventsDir()
	if err != nil || !enabled {
		return
	}
	wctx := ctx
	var cancel context.CancelFunc
	if wctx == nil {
		wctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	} else if _, hasDeadline := wctx.Deadline(); !hasDeadline {
		wctx, cancel = context.WithTimeout(wctx, 2*time.Second)
	}
	if cancel != nil {
		defer cancel()
	}
	if e.checkProposalStoreAvailable(wctx, propDir) != nil {
		return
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
		return
	}
	machID := e.machineID(wctx)
	lockDir := filepath.Join(base, ".locks", "ev-"+sanitizeFilePart(machID)+".lockdir")
	_ = appendJSONLToMachineShard(wctx, lockDir, evDir, machID, maxEventFilesPerMachine, eventFileRotateBytes, true, lines)
}

// producerCursor tracks a durable per-producer publication position within
// <proposal_store>/events/<producer>--<slot>.jsonl (Arch P2 #2, #225). Because
// each producer serializes its own shard appends, tracking (slot, byte_offset)
// per producer makes Watch immune to cross-machine clock skew and delayed flush.
type producerCursor struct {
	Slot   int   `json:"s"`
	Offset int64 `json:"o"`
}

type watchVectorCursor struct {
	V         int                       `json:"v"`
	StoreID   string                    `json:"sid,omitempty"`
	Producers map[string]producerCursor `json:"p"`
}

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
			Slot:   last.slot,
			Offset: completeLinesEndOffset(last.path, last.size),
		}
	}
	return cur
}

type watchRecord struct {
	producer string
	slot     int
	offset   int64
	event    memory.WatchEvent
	matched  bool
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
	// #225 pt 3: Prune producers whose event shards are completely gone from disk
	// so the cursor never grows without bound across ephemeral DBs.
	for prod := range nextCur.Producers {
		if !activeSet[prod] {
			delete(nextCur.Producers, prod)
		}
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
				// #225 pt 3: Idle poll fast path — when no new slot appeared and
				// the current slot's byte size matches prev.Offset, skip opening
				// the file completely (1 ReadDir total across all idle producers).
				last := shards[len(shards)-1]
				if last.slot == prev.Slot && last.size == prev.Offset {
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
			if endOff > startOff || (gap && sh.slot == shards[0].slot) || (!known && endOff == 0) {
				lastPos = producerCursor{Slot: sh.slot, Offset: endOff}
				hasLastPos = true
			}
			for _, rec := range recs {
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
		events = append(events, rec.event)
		nextCur.Producers[rec.producer] = producerCursor{
			Slot:   rec.slot,
			Offset: rec.offset,
		}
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
