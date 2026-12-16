package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

const (
	curationHistorySubdir          = "curation-history"
	pendingCurationHistoryKey      = "pending_curation_history"
	maxCurationHistoryFiles        = 16
	curationHistoryRotateBytes     = 256 * 1024
	curationHistoryImmediateWindow = 500 * time.Millisecond
	curationHistorySyncFlushWindow = 2 * time.Second
)

func curationEntryToState(ce CurationEntry) *memory.TargetCurationState {
	if isEmptyCurationEntry(ce) {
		return nil
	}
	var aw *float64
	if ce.AuthorityWeight != nil {
		v := *ce.AuthorityWeight
		aw = &v
	}
	var tags, aliases []string
	if len(ce.Tags) > 0 {
		tags = append([]string(nil), ce.Tags...)
	}
	if len(ce.Aliases) > 0 {
		aliases = append([]string(nil), ce.Aliases...)
	}
	return &memory.TargetCurationState{
		Role:            ce.Role,
		Scope:           ce.Scope,
		Title:           ce.Title,
		Summary:         ce.Summary,
		Tags:            tags,
		Aliases:         aliases,
		EnrichedSummary: ce.EnrichedSummary,
		KnowledgeKind:   ce.KnowledgeKind,
		Volatility:      ce.Volatility,
		CanonicalStatus: ce.CanonicalStatus,
		SupersededBy:    ce.SupersededBy,
		AuthorityWeight: aw,
		VerifiedAt:      ce.VerifiedAt,
		EnrichedHash:    ce.EnrichedHash,
		UpdatedAt:       ce.UpdatedAt,
		UpdatedBy:       ce.UpdatedBy,
	}
}

func stateToCurationEntry(st *memory.TargetCurationState) CurationEntry {
	if st == nil {
		return CurationEntry{}
	}
	var aw *float64
	if st.AuthorityWeight != nil {
		v := *st.AuthorityWeight
		aw = &v
	}
	var tags, aliases []string
	if len(st.Tags) > 0 {
		tags = append([]string(nil), st.Tags...)
	}
	if len(st.Aliases) > 0 {
		aliases = append([]string(nil), st.Aliases...)
	}
	return CurationEntry{
		Role:            st.Role,
		Scope:           st.Scope,
		Title:           st.Title,
		Summary:         st.Summary,
		Tags:            tags,
		Aliases:         aliases,
		EnrichedSummary: st.EnrichedSummary,
		KnowledgeKind:   st.KnowledgeKind,
		Volatility:      st.Volatility,
		CanonicalStatus: st.CanonicalStatus,
		SupersededBy:    st.SupersededBy,
		AuthorityWeight: aw,
		VerifiedAt:      st.VerifiedAt,
		EnrichedHash:    st.EnrichedHash,
		UpdatedAt:       st.UpdatedAt,
		UpdatedBy:       st.UpdatedBy,
	}
}

func cloneCurationEntry(ce CurationEntry) CurationEntry {
	out := ce
	if ce.AuthorityWeight != nil {
		v := *ce.AuthorityWeight
		out.AuthorityWeight = &v
	}
	if len(ce.Tags) > 0 {
		out.Tags = append([]string(nil), ce.Tags...)
	}
	if len(ce.Aliases) > 0 {
		out.Aliases = append([]string(nil), ce.Aliases...)
	}
	return out
}

// acquireCurationOverlayLock serializes read-modify-write updates to
// curation.yaml across ALL local DBs and remote machines sharing the same
// curation file (#240 pt 1). It uses an atomic mkdir lock directory placed
// alongside curation.yaml (checking store availability first when curation.yaml
// resides inside proposal_store.dir so an outage never recreates the store dir).
func (e *CoreEngine) acquireCurationOverlayLock(ctx context.Context, actor string) (unlock func() error, verify func() error, err error) {
	curPath, perr := e.curationFilePath()
	if perr != nil {
		return nil, nil, perr
	}
	if curPath == "" {
		u, lerr := e.acquireDBLock(ctx)
		if lerr != nil {
			return nil, nil, lerr
		}
		return u, func() error { return nil }, nil
	}
	if err := e.checkPathUnderStoreAvailable(ctx, curPath); err != nil {
		return nil, nil, err
	}
	lockDir := filepath.Join(filepath.Dir(curPath), ".sidera-"+sanitizeFilePart(filepath.Base(curPath))+".lockdir")
	waitCtx, cancel := context.WithTimeout(ctx, fsutil.DefaultDirLockWait)
	defer cancel()
	dl, lerr := fsutil.AcquireDirLockHandle(waitCtx, lockDir, defaultActor(actor), fsutil.DefaultDirLockLease)
	if lerr != nil {
		return nil, nil, fmt.Errorf("acquire curation overlay lock: %w", lerr)
	}
	return dl.Unlock, dl.VerifyOwnership, nil
}

func (e *CoreEngine) resolveCurationHistoryDir() (base, propDir, histDir string, enabled bool, err error) {
	base, propDir, _, enabled, err = e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", "", "", false, err
	}
	return base, propDir, filepath.Join(base, curationHistorySubdir), true, nil
}

func (e *CoreEngine) acquireCurationHistoryBufLock(ctx context.Context) (func() error, error) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		return fsutil.AcquireFileLock(ctx, e.handles.Path+".curhistbuf.lock")
	}
	e.curHistBufMu.Lock()
	return func() error {
		e.curHistBufMu.Unlock()
		return nil
	}, nil
}

func (e *CoreEngine) tryAcquireCurationHistoryFlushLock() (func() error, bool) {
	if e.handles != nil && e.handles.Path != "" && e.handles.Path != ":memory:" && !strings.HasPrefix(e.handles.Path, "file::memory:") {
		u, ok, err := fsutil.TryAcquireFileLock(e.handles.Path + ".curhistflush.lock")
		if err != nil || !ok {
			return nil, false
		}
		return u, true
	}
	if !e.curHistFlushMu.TryLock() {
		return nil, false
	}
	return func() error {
		e.curHistFlushMu.Unlock()
		return nil
	}, true
}

func (e *CoreEngine) readPendingCurationHistory(ctx context.Context) []memory.CurationChangeRecord {
	if e.handles == nil || e.handles.RO == nil {
		return nil
	}
	var raw string
	if e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingCurationHistoryKey).Scan(&raw) != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var pending []memory.CurationChangeRecord
	_ = json.Unmarshal([]byte(raw), &pending)
	return pending
}

func (e *CoreEngine) bufferPendingCurationHistory(ctx context.Context, rec memory.CurationChangeRecord) bool {
	if e.handles == nil || e.handles.RW == nil {
		return false
	}
	unlock, err := e.acquireCurationHistoryBufLock(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = unlock() }()

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer func() { _ = tx.Rollback() }()

	var raw string
	var pending []memory.CurationChangeRecord
	if tx.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingCurationHistoryKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &pending)
	}
	pending = append(pending, rec)
	data, err := json.Marshal(pending)
	if err != nil {
		return false
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingCurationHistoryKey, string(data)); err != nil {
		return false
	}
	return tx.Commit() == nil
}

// unstagePendingCurationHistory removes a staged pending curation history record
// if saveCurationOverlay failed before mutating curation.yaml (#255 pt 2).
func (e *CoreEngine) unstagePendingCurationHistory(ctx context.Context, changeID string) {
	if changeID == "" || e.handles == nil || e.handles.RW == nil {
		return
	}
	lctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unlock, err := e.acquireCurationHistoryBufLock(lctx)
	if err != nil {
		return
	}
	defer func() { _ = unlock() }()
	tx, err := e.handles.RW.BeginTx(lctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	var raw string
	var cur []memory.CurationChangeRecord
	if tx.QueryRowContext(lctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingCurationHistoryKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cur)
	}
	var rem []memory.CurationChangeRecord
	for _, r := range cur {
		if r.ChangeID != changeID {
			rem = append(rem, r)
		}
	}
	if len(rem) == 0 {
		_, _ = tx.ExecContext(lctx, `DELETE FROM sidera_meta WHERE key = ?`, pendingCurationHistoryKey)
	} else if data, merr := json.Marshal(rem); merr == nil {
		_, _ = tx.ExecContext(lctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingCurationHistoryKey, string(data))
	}
	_ = tx.Commit()
}

func (e *CoreEngine) isCurationChangePending(ctx context.Context, changeID string) bool {
	if changeID == "" {
		return false
	}
	for _, r := range e.readPendingCurationHistory(ctx) {
		if r.ChangeID == changeID {
			return true
		}
	}
	return false
}

// flushPendingCurationHistory flushes any locally buffered curation history
// records into <proposal_store>/curation-history/ within curationHistorySyncFlushWindow (#240 pt 2).
func (e *CoreEngine) flushPendingCurationHistory(ctx context.Context) int {
	fctx, cancel := context.WithTimeout(ctx, curationHistorySyncFlushWindow)
	defer cancel()
	return e.flushPendingCurationHistoryBounded(fctx)
}

func (e *CoreEngine) flushPendingCurationHistoryBounded(ctx context.Context) int {
	if e.handles == nil || e.handles.RW == nil {
		return 0
	}
	base, propDir, histDir, enabled, err := e.resolveCurationHistoryDir()
	if err != nil || !enabled {
		return 0
	}
	flushUnlock, ok := e.tryAcquireCurationHistoryFlushLock()
	if !ok {
		return 0
	}
	defer func() { _ = flushUnlock() }()

	bufCtx, bufCancel := context.WithTimeout(context.Background(), 2*time.Second)
	bufUnlock, berr := e.acquireCurationHistoryBufLock(bufCtx)
	var pending []memory.CurationChangeRecord
	if berr == nil {
		pending = e.readPendingCurationHistory(bufCtx)
		_ = bufUnlock()
	}
	bufCancel()
	if len(pending) == 0 {
		return 0
	}

	if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
		return 0
	}
	if _, merr := e.ensureProposalStoreMarker(ctx, base); merr != nil {
		return 0
	}
	machID := e.machineID(ctx)
	lines := make([][]byte, 0, len(pending))
	for _, rec := range pending {
		cp := rec
		cp.Pending = false
		if data, merr := json.Marshal(cp); merr == nil {
			lines = append(lines, data)
		}
	}
	if len(lines) == 0 {
		return 0
	}
	lockDir := filepath.Join(base, ".locks", "curhist-"+sanitizeFilePart(machID)+".lockdir")
	if err := appendJSONLToCappedMachineShard(ctx, lockDir, histDir, machID, maxCurationHistoryFiles, curationHistoryRotateBytes, lines); err != nil {
		return 0
	}

	flushedIDs := make(map[string]bool, len(pending))
	for _, r := range pending {
		flushedIDs[r.ChangeID] = true
	}

	var evs []memory.WatchEvent
	for _, rec := range pending {
		evs = append(evs, memory.WatchEvent{
			EventID:   e.newID("ev"),
			Kind:      "curation_updated",
			TargetRef: rec.TargetKey,
			Actor:     rec.Actor,
			Summary:   fmt.Sprintf("curation %s on %s (%s)", rec.Op, rec.TargetKey, rec.ChangeID),
			CreatedAt: rec.CreatedAt,
		})
	}

	clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer clearCancel()
	if bufUnlock, berr := e.acquireCurationHistoryBufLock(clearCtx); berr == nil {
		var evUnlock func() error
		var everr error
		if len(evs) > 0 {
			evUnlock, everr = e.acquireWatchEventBufferLock(clearCtx)
		}
		if tx, terr := e.handles.RW.BeginTx(clearCtx, nil); terr == nil {
			var raw string
			var cur []memory.CurationChangeRecord
			if tx.QueryRowContext(clearCtx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingCurationHistoryKey).Scan(&raw) == nil && strings.TrimSpace(raw) != "" {
				_ = json.Unmarshal([]byte(raw), &cur)
			}
			var remaining []memory.CurationChangeRecord
			for _, r := range cur {
				if !flushedIDs[r.ChangeID] {
					remaining = append(remaining, r)
				}
			}
			if len(remaining) == 0 {
				_, _ = tx.ExecContext(clearCtx, `DELETE FROM sidera_meta WHERE key = ?`, pendingCurationHistoryKey)
			} else if data, merr := json.Marshal(remaining); merr == nil {
				_, _ = tx.ExecContext(clearCtx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingCurationHistoryKey, string(data))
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

	if len(evs) > 0 && ctx.Err() == nil {
		_ = e.flushPendingWatchEventsBounded(ctx, true)
	}
	return len(pending)
}

// stageCurationChange builds a CurationChangeRecord and durably buffers it in
// local SQLite BEFORE curation.yaml is saved so a kill between saving
// curation.yaml and post-write recording never loses the history entry (#255 pt 2).
func (e *CoreEngine) stageCurationChange(
	ctx context.Context,
	op, targetKey, newTargetKey, actor string,
	before, after, destBefore, destAfter *CurationEntry,
	affectedBefore, affectedAfter map[string]CurationEntry,
) (memory.CurationChangeRecord, bool) {
	changeID := e.newID("cur")
	nowStr := e.nowRFC3339Nano()
	machID := e.machineID(ctx)
	rec := memory.CurationChangeRecord{
		ChangeID:     changeID,
		Op:           op,
		TargetKey:    targetKey,
		NewTargetKey: newTargetKey,
		Actor:        defaultActor(actor),
		MachineID:    machID,
		CreatedAt:    nowStr,
	}
	if before != nil {
		rec.Before = curationEntryToState(*before)
	}
	if after != nil {
		rec.After = curationEntryToState(*after)
	}
	if destBefore != nil {
		rec.DestBefore = curationEntryToState(*destBefore)
	}
	if destAfter != nil {
		rec.DestAfter = curationEntryToState(*destAfter)
	}
	if len(affectedBefore) > 0 {
		rec.AffectedBefore = make(map[string]*memory.TargetCurationState, len(affectedBefore))
		for k, v := range affectedBefore {
			rec.AffectedBefore[k] = curationEntryToState(v)
		}
	}
	if len(affectedAfter) > 0 {
		rec.AffectedAfter = make(map[string]*memory.TargetCurationState, len(affectedAfter))
		for k, v := range affectedAfter {
			rec.AffectedAfter[k] = curationEntryToState(v)
		}
	}

	_, _, _, enabled, err := e.resolveCurationHistoryDir()
	if err != nil || !enabled {
		return rec, false
	}
	localCtx, localCancel := context.WithTimeout(context.Background(), 2*time.Second)
	buffered := e.bufferPendingCurationHistory(localCtx, rec)
	localCancel()
	return rec, buffered
}

// finalizeCurationChange records local audit_events and attempts a bounded
// immediate flush of a previously staged CurationChangeRecord. Returns
// (changeID, historyPending, historyWarning) where historyPending is true ONLY
// when the record is durably stored locally for a later sync (#255 pt 1).
func (e *CoreEngine) finalizeCurationChange(ctx context.Context, rec memory.CurationChangeRecord, buffered bool) (string, bool, string) {
	if e.handles != nil && e.handles.RW != nil {
		_ = e.logAudit(ctx, e.handles.RW, "curation.history", "curation", rec.ChangeID, rec.Actor,
			rec,
			map[string]any{"op": rec.Op, "target_key": rec.TargetKey, "new_target_key": rec.NewTargetKey},
		)
	}

	base, propDir, histDir, enabled, err := e.resolveCurationHistoryDir()
	if err != nil || !enabled {
		return rec.ChangeID, false, ""
	}

	flushCtx, flushCancel := context.WithTimeout(context.Background(), curationHistoryImmediateWindow)
	defer flushCancel()
	if buffered {
		_ = e.flushPendingCurationHistoryBounded(flushCtx)
		return rec.ChangeID, e.isCurationChangePending(context.Background(), rec.ChangeID), ""
	}

	// Fallback if local buffer failed: try writing directly to store.
	if e.checkProposalStoreAvailable(flushCtx, propDir) == nil {
		if _, merr := e.ensureProposalStoreMarker(flushCtx, base); merr == nil {
			if data, jerr := json.Marshal(rec); jerr == nil {
				lockDir := filepath.Join(base, ".locks", "curhist-"+sanitizeFilePart(rec.MachineID)+".lockdir")
				if appendJSONLToCappedMachineShard(flushCtx, lockDir, histDir, rec.MachineID, maxCurationHistoryFiles, curationHistoryRotateBytes, [][]byte{data}) == nil {
					e.emitWatchEventBestEffort(flushCtx, memory.WatchEvent{
						Kind:      "curation_updated",
						TargetRef: rec.TargetKey,
						Actor:     rec.Actor,
						Summary:   fmt.Sprintf("curation %s on %s (%s)", rec.Op, rec.TargetKey, rec.ChangeID),
						CreatedAt: rec.CreatedAt,
					})
					return rec.ChangeID, false, ""
				}
			}
		}
	}
	// #255 pt 1: Never report history_pending=true when the record could not be
	// persisted locally OR to the shared store.
	return rec.ChangeID, false, fmt.Sprintf("curation history record %s could not be persisted locally or to the shared store", rec.ChangeID)
}

// listCurationHistory returns cross-machine curation change records from
// <proposal_store>/curation-history/ merged with any locally buffered pending
// records (and falls back to local pending + audit records with a warning when
// the store is temporarily unavailable), newest first (#236, #240 pt 2).
func (e *CoreEngine) listCurationHistory(ctx context.Context, targetKeyFilter string, limit int) ([]memory.CurationChangeRecord, string, error) {
	if limit <= 0 {
		limit = 100
	}
	filter := strings.TrimSpace(targetKeyFilter)
	byID := make(map[string]memory.CurationChangeRecord)
	storeWarning := ""

	_, propDir, histDir, enabled, err := e.resolveCurationHistoryDir()
	if err != nil {
		return nil, "", err
	}
	readFromStore := false
	if enabled {
		if serr := e.checkProposalStoreAvailable(ctx, propDir); serr != nil {
			storeWarning = serr.Error()
		} else if entries, rerr := os.ReadDir(histDir); rerr == nil {
			readFromStore = true
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".jsonl") {
					continue
				}
				f, oerr := os.Open(filepath.Join(histDir, ent.Name()))
				if oerr != nil {
					continue
				}
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					if line == "" {
						continue
					}
					var rec memory.CurationChangeRecord
					if json.Unmarshal([]byte(line), &rec) == nil && rec.ChangeID != "" {
						rec.Pending = false
						byID[rec.ChangeID] = rec
					}
				}
				_ = f.Close()
			}
		} else if errorsIsNotExist(rerr) {
			readFromStore = true
		} else {
			storeWarning = rerr.Error()
		}
	}

	// Always include locally buffered pending curation changes so this machine
	// sees and can restore them even before they flush to the shared store (#240 pt 2).
	for _, rec := range e.readPendingCurationHistory(ctx) {
		if rec.ChangeID == "" {
			continue
		}
		if _, exists := byID[rec.ChangeID]; !exists {
			rec.Pending = true
			byID[rec.ChangeID] = rec
		}
	}

	if !readFromStore && e.handles != nil && e.handles.RO != nil {
		rows, qerr := e.handles.RO.QueryContext(ctx, `
			SELECT before_json FROM audit_events
			WHERE event_type = 'curation.history'
			ORDER BY created_at DESC LIMIT ?`, limit*2)
		if qerr == nil {
			for rows.Next() {
				var raw string
				if rows.Scan(&raw) == nil && raw != "" {
					var rec memory.CurationChangeRecord
					if json.Unmarshal([]byte(raw), &rec) == nil && rec.ChangeID != "" {
						if _, exists := byID[rec.ChangeID]; !exists {
							byID[rec.ChangeID] = rec
						}
					}
				}
			}
			rows.Close()
		}
	}

	out := make([]memory.CurationChangeRecord, 0, len(byID))
	for _, rec := range byID {
		if filter != "" && rec.TargetKey != filter && rec.NewTargetKey != filter {
			if _, ok := rec.AffectedBefore[filter]; !ok {
				continue
			}
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ChangeID > out[j].ChangeID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, storeWarning, nil
}

func errorsIsNotExist(err error) bool {
	return err != nil && os.IsNotExist(err)
}

// discoverRestoreCuration restores the earlier curation value recorded by
// req.RestoreChangeID across machines (#236, #240 pt 1/2/4). Restoring a rename
// undoes the target move AND all superseded_by rewrites; restoring a restore
// restores the exact state right before that restore.
func (e *CoreEngine) discoverRestoreCuration(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if isAdapterDefaultActor(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: restore_curation requires an explicit non-default actor (got %q)", memory.ErrForbidden, req.Actor)
	}
	changeID := strings.TrimSpace(req.RestoreChangeID)
	if changeID == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: restore_change_id is required for restore_curation", memory.ErrInvalidInput)
	}

	records, storeWarn, err := e.listCurationHistory(ctx, "", 10000)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	var found *memory.CurationChangeRecord
	for i := range records {
		if records[i].ChangeID == changeID {
			cp := records[i]
			found = &cp
			break
		}
	}
	if found == nil {
		if storeWarn != "" {
			return memory.DiscoverResponse{}, fmt.Errorf("%w: curation change %q not found in local history (shared store unavailable: %s)", memory.ErrNotFound, changeID, storeWarn)
		}
		return memory.DiscoverResponse{}, fmt.Errorf("%w: curation change %q not found in curation history", memory.ErrNotFound, changeID)
	}

	unlock, verifyLock, lerr := e.acquireCurationOverlayLock(ctx, req.Actor)
	if lerr != nil {
		return memory.DiscoverResponse{}, fmt.Errorf("acquire curation restore lock: %w", lerr)
	}
	ov, oerr := e.loadCurationOverlay()
	if oerr != nil {
		_ = unlock()
		return memory.DiscoverResponse{}, oerr
	}

	nowStr := e.nowRFC3339()
	actor := defaultActor(req.Actor)

	curBefore := cloneCurationEntry(ov.Targets[found.TargetKey])
	var restoredAfter CurationEntry
	if found.Before == nil {
		delete(ov.Targets, found.TargetKey)
	} else {
		restoredAfter = stateToCurationEntry(found.Before)
		restoredAfter.UpdatedAt = nowStr
		restoredAfter.UpdatedBy = actor
		ov.Targets[found.TargetKey] = restoredAfter
	}

	var curDestBeforePtr, curDestAfterPtr *CurationEntry
	if found.NewTargetKey != "" {
		curDestBefore := cloneCurationEntry(ov.Targets[found.NewTargetKey])
		curDestBeforePtr = &curDestBefore
		var destAfter CurationEntry
		if found.DestBefore == nil {
			delete(ov.Targets, found.NewTargetKey)
		} else {
			destAfter = stateToCurationEntry(found.DestBefore)
			destAfter.UpdatedAt = nowStr
			destAfter.UpdatedBy = actor
			ov.Targets[found.NewTargetKey] = destAfter
		}
		curDestAfterPtr = &destAfter
	}

	var curAffectedBefore, curAffectedAfter map[string]CurationEntry
	var affectedKeys []string
	if len(found.AffectedBefore) > 0 {
		curAffectedBefore = make(map[string]CurationEntry, len(found.AffectedBefore))
		curAffectedAfter = make(map[string]CurationEntry, len(found.AffectedBefore))
		for k := range found.AffectedBefore {
			affectedKeys = append(affectedKeys, k)
		}
		sort.Strings(affectedKeys)
		for _, k := range affectedKeys {
			prevSt := found.AffectedBefore[k]
			curEntry := cloneCurationEntry(ov.Targets[k])
			curAffectedBefore[k] = curEntry
			if prevSt == nil {
				delete(ov.Targets, k)
				curAffectedAfter[k] = CurationEntry{}
			} else {
				// #255 pt 4: Restoring a rename (or restore of a rename) only reverts
				// the superseded_by field that the rename changed on other entries,
				// preserving any later edits made to other fields of those entries.
				updated := curEntry
				updated.SupersededBy = prevSt.SupersededBy
				if isEmptyCurationEntry(updated) {
					delete(ov.Targets, k)
					curAffectedAfter[k] = CurationEntry{}
				} else {
					updated.UpdatedAt = nowStr
					updated.UpdatedBy = actor
					ov.Targets[k] = updated
					curAffectedAfter[k] = updated
				}
			}
		}
	}

	if verr := verifyLock(); verr != nil {
		_ = unlock()
		return memory.DiscoverResponse{}, fmt.Errorf("curation overlay lock lost before write: %w", verr)
	}
	stagedRec, stagedBuf := e.stageCurationChange(
		ctx, "restore", found.TargetKey, found.NewTargetKey, req.Actor,
		&curBefore, &restoredAfter, curDestBeforePtr, curDestAfterPtr,
		curAffectedBefore, curAffectedAfter,
	)
	if serr := e.saveCurationOverlay(ov); serr != nil {
		if stagedBuf {
			e.unstagePendingCurationHistory(ctx, stagedRec.ChangeID)
		}
		_ = unlock()
		return memory.DiscoverResponse{}, serr
	}
	_ = unlock()

	// Re-index affected target(s) without overwriting drift baselines for unprivileged callers.
	var refreshedTargets []memory.TargetSummary
	refreshKey := func(tk string, entry CurationEntry) {
		parts := strings.SplitN(tk, ":", 2)
		if len(parts) != 2 {
			return
		}
		root, rerr := e.getRootByID(ctx, parts[0])
		if rerr != nil {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET superseded_by = ?, updated_at = ? WHERE target_key = ?`, entry.SupersededBy, nowStr, tk)
			return
		}
		rel := cleanRelPath(parts[1])
		confined, cerr := confinedPath(root.AbsPath, rel, false)
		if cerr != nil {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET superseded_by = ?, updated_at = ? WHERE target_key = ?`, entry.SupersededBy, nowStr, tk)
			return
		}
		meta, hashHex, merr := extractFileMetadata(confined, rel, root)
		if merr != nil {
			_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET superseded_by = ?, updated_at = ? WHERE target_key = ?`, entry.SupersededBy, nowStr, tk)
			return
		}
		effectiveHash := hashHex
		if !e.canAcceptDriftBaseline(req.Actor, req) {
			var prevHash string
			if e.handles.RO.QueryRowContext(ctx, `SELECT content_hash FROM knowledge_targets WHERE target_key = ?`, tk).Scan(&prevHash) == nil {
				effectiveHash = prevHash
			} else {
				effectiveHash = ""
			}
		}
		rowInput := mergeTargetPrecedence(root, rel, meta, effectiveHash, entry, nil)
		if _, uerr := e.upsertTargetRowWithOpts(ctx, root, rowInput, false); uerr == nil {
			_ = e.recomputeSingleTargetAndFamily(ctx, root, tk, rel)
			if t, gerr := e.getTargetByKey(ctx, tk); gerr == nil {
				refreshedTargets = append(refreshedTargets, t)
			}
		}
	}
	refreshKey(found.TargetKey, restoredAfter)
	if found.NewTargetKey != "" {
		refreshKey(found.NewTargetKey, ov.Targets[found.NewTargetKey])
	}
	for _, k := range affectedKeys {
		refreshKey(k, ov.Targets[k])
	}

	newChangeID, historyPending, historyWarning := e.finalizeCurationChange(ctx, stagedRec, stagedBuf)

	respMeta := map[string]any{
		"restored_change_id": changeID,
		"new_change_id":      newChangeID,
		"target_key":         found.TargetKey,
		"curation_file":      e.CurationFilePath(),
	}
	if found.NewTargetKey != "" {
		respMeta["new_target_key"] = found.NewTargetKey
	}
	if len(affectedKeys) > 0 {
		respMeta["restored_affected_keys"] = affectedKeys
	}
	if historyPending {
		respMeta["history_pending"] = true
	}
	if historyWarning != "" {
		respMeta["history_warning"] = historyWarning
	}
	return memory.DiscoverResponse{
		Status:  "ok",
		Targets: refreshedTargets,
		Meta:    respMeta,
	}, nil
}
