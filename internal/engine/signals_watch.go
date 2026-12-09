package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	signalFileRotateBytes     = 256 * 1024 // rotate into next slot up to MaxSignalFilesPerMachine
	eventFileRotateBytes      = 512 * 1024
	maxEventFilesPerMachine   = 8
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
// keeping the total number of files for machineID <= maxFiles (appending to
// the highest slot once the cap is reached so nothing is ever dropped).
func appendJSONLToCappedMachineShard(ctx context.Context, lockDir, dir, machID string, maxFiles int, rotateBytes int64, lines [][]byte) error {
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
	if len(slots) == 0 {
		targetPath = filepath.Join(dir, fmt.Sprintf("%s%04d.jsonl", prefix, 1))
	} else {
		last := slots[len(slots)-1]
		if last.size >= rotateBytes && len(slots) < maxFiles {
			targetPath = filepath.Join(dir, fmt.Sprintf("%s%04d.jsonl", prefix, last.slot+1))
		} else {
			// Either still under size threshold, or already at configured file cap:
			// append to the latest slot and drop nothing (#212 pt 3).
			targetPath = last.path
		}
	}

	f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := f.Write(append(line, '\n')); err != nil {
			return err
		}
	}
	return f.Sync()
}

// ---------------------------------------------------------------------------
// #212: Cross-Machine Usage Signals (Zero-Hit Queries & Target Feedback)
// ---------------------------------------------------------------------------

// emitUsageSignalBestEffort publishes sig to <proposal_store>/signals/ (and
// emits a watch event for misleading/zero_hit signals). If the store is
// unavailable or write fails, buffers sig in local SQLite sidera_meta to be
// flushed automatically on the next sync_proposals — NEVER fails the caller!
func (e *CoreEngine) emitUsageSignalBestEffort(ctx context.Context, sig memory.UsageSignal) {
	if sig.SignalID == "" {
		sig.SignalID = e.newID("sig")
	}
	if sig.MachineID == "" {
		sig.MachineID = e.machineID(ctx)
	}
	if sig.CreatedAt == "" {
		sig.CreatedAt = e.nowRFC3339()
	}

	wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := e.writeUsageSignalsToStore(wctx, []memory.UsageSignal{sig}); err != nil {
		e.bufferPendingUsageSignal(wctx, sig)
		return
	}
	// Wake any blocked maintenance watcher on actionable signals.
	switch {
	case sig.Kind == "target_feedback" && sig.Signal == "misleading":
		e.emitWatchEventBestEffort(wctx, memory.WatchEvent{
			Kind:      "signal_misleading",
			TargetRef: sig.TargetKey,
			Actor:     sig.Actor,
			Summary:   sig.Note,
			CreatedAt: sig.CreatedAt,
		})
	case sig.Kind == "zero_hit_query":
		e.emitWatchEventBestEffort(wctx, memory.WatchEvent{
			Kind:      "signal_zero_hit",
			Actor:     sig.Actor,
			Summary:   sig.Query,
			CreatedAt: sig.CreatedAt,
		})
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

func (e *CoreEngine) bufferPendingUsageSignal(ctx context.Context, sig memory.UsageSignal) {
	if e.handles == nil || e.handles.RW == nil {
		return
	}
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	var buf []memory.UsageSignal
	var raw string
	if tx.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingUsageSignalsKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &buf)
	}
	buf = append(buf, sig)
	if data, merr := json.Marshal(buf); merr == nil {
		_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingUsageSignalsKey, string(data))
		_ = tx.Commit()
	}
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
// shared store during sync_proposals and atomically removes only flushed IDs.
func (e *CoreEngine) flushPendingUsageSignals(ctx context.Context) (flushed int) {
	if e.handles == nil || e.handles.RW == nil {
		return 0
	}
	pending := e.listPendingUsageSignals(ctx)
	if len(pending) == 0 {
		return 0
	}
	if err := e.writeUsageSignalsToStore(ctx, pending); err != nil {
		return 0
	}
	flushedIDs := make(map[string]bool, len(pending))
	for _, s := range pending {
		flushedIDs[s.SignalID] = true
	}
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return 0
	}
	defer func() { _ = tx.Rollback() }()
	var cur []memory.UsageSignal
	var raw string
	if tx.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingUsageSignalsKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cur)
	}
	var rem []memory.UsageSignal
	for _, s := range cur {
		if !flushedIDs[s.SignalID] {
			rem = append(rem, s)
		}
	}
	if len(rem) == 0 {
		_, _ = tx.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, pendingUsageSignalsKey)
	} else if data, merr := json.Marshal(rem); merr == nil {
		_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingUsageSignalsKey, string(data))
	}
	if err := tx.Commit(); err != nil {
		return 0
	}
	return len(pending)
}

type signalsSummaryDisk struct {
	UpdatedAt string                     `json:"updated_at"`
	Queries   []memory.FoldedQueryCount  `json:"queries,omitempty"`
	Targets   []memory.FoldedTargetCount `json:"targets,omitempty"`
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

	_, _, sigDir, _, enabled, err := e.resolveSignalsDir()
	if err == nil && enabled {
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

	var filesToRemove []string
	foldedSignals := 0
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".jsonl") {
			continue
		}
		full := filepath.Join(sigDir, ent.Name())
		sigs := readJSONLSignals(full)
		for _, s := range sigs {
			foldedSignals++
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
		filesToRemove = append(filesToRemove, full)
	}

	if len(filesToRemove) > 0 {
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

		sum.UpdatedAt = e.nowRFC3339()
		sum.Queries = outQ
		sum.Targets = outT
		data, merr := json.MarshalIndent(sum, "", "  ")
		if merr != nil {
			return memory.ReflectResponse{}, merr
		}
		if err := atomicWriteFile(sumPath, data, 0o644); err != nil {
			return memory.ReflectResponse{}, err
		}
		for _, f := range filesToRemove {
			_ = os.Remove(f)
		}
	}

	return memory.ReflectResponse{
		Mode:   "compact_signals",
		Status: "ok",
		Meta: e.attachConfigMeta(map[string]any{
			"folded_files":   len(filesToRemove),
			"folded_signals": foldedSignals,
		}),
	}, nil
}

// ---------------------------------------------------------------------------
// Blocking Event-Driven Watcher (sidera watch / sidera_watch)
// ---------------------------------------------------------------------------

// emitWatchEventBestEffort appends a lightweight WatchEvent with a monotonic
// ULID EventID to <proposal_store>/events/<machine_id>--<slot>.jsonl so any
// blocked maintenance session wakes up within one poll interval.
func (e *CoreEngine) emitWatchEventBestEffort(ctx context.Context, ev memory.WatchEvent) {
	if ev.EventID == "" {
		ev.EventID = e.newID("ev")
	}
	if ev.CreatedAt == "" {
		ev.CreatedAt = e.nowRFC3339()
	}
	base, propDir, evDir, enabled, err := e.resolveEventsDir()
	if err != nil || !enabled {
		return
	}
	wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if e.checkProposalStoreAvailable(wctx, propDir) != nil {
		return
	}
	b, merr := json.Marshal(ev)
	if merr != nil {
		return
	}
	machID := e.machineID(wctx)
	lockDir := filepath.Join(base, ".locks", "ev-"+sanitizeFilePart(machID)+".lockdir")
	_ = appendJSONLToCappedMachineShard(wctx, lockDir, evDir, machID, maxEventFilesPerMachine, eventFileRotateBytes, [][]byte{b})
}

func readJSONLWatchEvents(path, afterCursor string) []memory.WatchEvent {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []memory.WatchEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev memory.WatchEvent
		if json.Unmarshal([]byte(line), &ev) == nil && ev.EventID != "" {
			if afterCursor == "" || afterCursor == "0" || ev.EventID > afterCursor {
				out = append(out, ev)
			}
		}
	}
	return out
}

func (e *CoreEngine) scanWatchEvents(evDir, afterCursor string, kindFilter map[string]bool) (events []memory.WatchEvent, maxEventID string) {
	entries, err := os.ReadDir(evDir)
	if err != nil {
		return nil, afterCursor
	}
	maxEventID = afterCursor
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".jsonl") {
			continue
		}
		list := readJSONLWatchEvents(filepath.Join(evDir, ent.Name()), afterCursor)
		for _, ev := range list {
			if ev.EventID > maxEventID {
				maxEventID = ev.EventID
			}
			if len(kindFilter) > 0 && !kindFilter[ev.Kind] {
				continue
			}
			events = append(events, ev)
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i].EventID < events[j].EventID })
	return events, maxEventID
}

// Watch implements memory.Engine.Watch: blocks until new store events arrive
// after req.Cursor (or until req.TimeoutSeconds elapses or ctx is cancelled).
// Uses lightweight stat-and-read polling under the hood so it works identically
// across local disks and NFS/SMB/FUSE network mounts where inotify fails.
func (e *CoreEngine) Watch(ctx context.Context, req memory.WatchRequest) (memory.WatchResponse, error) {
	_, _, evDir, enabled, err := e.resolveEventsDir()
	if err != nil {
		return memory.WatchResponse{}, err
	}
	if !enabled {
		return memory.WatchResponse{}, fmt.Errorf("%w: watch requires proposal_store.dir to be configured in memory.yaml", memory.ErrInvalidInput)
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

	cursor := strings.TrimSpace(req.Cursor)
	if cursor == "" {
		// First call without cursor: advance watermark to latest existing event
		// so we block waiting for genuinely new changes after now!
		_, maxID := e.scanWatchEvents(evDir, "0", nil)
		if maxID != "" && maxID != "0" {
			cursor = maxID
		} else {
			cursor = e.newID("ev")
		}
	}

	var deadline time.Time
	hasTimeout := req.TimeoutSeconds > 0
	if hasTimeout {
		deadline = time.Now().Add(time.Duration(req.TimeoutSeconds) * time.Second)
	}

	for {
		events, maxID := e.scanWatchEvents(evDir, cursor, kindFilter)
		if len(events) > 0 {
			if len(events) > limit {
				events = events[:limit]
				maxID = events[len(events)-1].EventID
			}
			nextCur := maxID
			if nextCur == "" {
				nextCur = cursor
			}
			return memory.WatchResponse{
				Status:     "events",
				Events:     events,
				NextCursor: nextCur,
				Meta:       e.attachConfigMeta(map[string]any{"event_count": len(events)}),
			}, nil
		}
		if maxID != "" && maxID > cursor {
			cursor = maxID
		}

		if hasTimeout && !time.Now().Before(deadline) {
			return memory.WatchResponse{
				Status:     "timed_out",
				NextCursor: cursor,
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
				NextCursor: cursor,
				TimedOut:   true,
			}, ctx.Err()
		case <-timer.C:
		}
	}
}
