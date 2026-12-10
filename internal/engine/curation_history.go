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

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

const (
	curationHistorySubdir       = "curation-history"
	maxCurationHistoryFiles     = 16
	curationHistoryRotateBytes  = 256 * 1024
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

func (e *CoreEngine) resolveCurationHistoryDir() (base, propDir, histDir string, enabled bool, err error) {
	base, propDir, _, enabled, err = e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", "", "", false, err
	}
	return base, propDir, filepath.Join(base, curationHistorySubdir), true, nil
}

// recordCurationChange records a curation mutation with full before/after state
// into both local SQLite audit_events and the shared <proposal_store>/curation-history/
// JSONL stream (plus a curation_updated watch event) so maintenance on any
// machine can inspect worker curation changes and restore earlier values (#236).
func (e *CoreEngine) recordCurationChange(
	ctx context.Context,
	op, targetKey, newTargetKey, actor string,
	before, after, destBefore *CurationEntry,
) string {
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

	if e.handles != nil && e.handles.RW != nil {
		_ = e.logAudit(ctx, e.handles.RW, "curation.history", "curation", changeID, rec.Actor,
			rec,
			map[string]any{"op": op, "target_key": targetKey, "new_target_key": newTargetKey},
		)
	}

	base, propDir, histDir, enabled, err := e.resolveCurationHistoryDir()
	if err == nil && enabled {
		wctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if e.checkProposalStoreAvailable(wctx, propDir) == nil {
			if data, merr := json.Marshal(rec); merr == nil {
				lockDir := filepath.Join(base, ".locks", "curhist-"+sanitizeFilePart(machID)+".lockdir")
				_ = appendJSONLToCappedMachineShard(wctx, lockDir, histDir, machID, maxCurationHistoryFiles, curationHistoryRotateBytes, [][]byte{data})
			}
			e.emitWatchEventBestEffort(wctx, memory.WatchEvent{
				Kind:      "curation_updated",
				TargetRef: targetKey,
				Actor:     rec.Actor,
				Summary:   fmt.Sprintf("curation %s on %s (%s)", op, targetKey, changeID),
				CreatedAt: nowStr,
			})
		}
	}
	return changeID
}

// listCurationHistory returns cross-machine curation change records from
// <proposal_store>/curation-history/ (or local audit_events when no store is
// configured), newest first, optionally filtered by targetKey (#236).
func (e *CoreEngine) listCurationHistory(ctx context.Context, targetKeyFilter string, limit int) ([]memory.CurationChangeRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	filter := strings.TrimSpace(targetKeyFilter)
	byID := make(map[string]memory.CurationChangeRecord)

	_, propDir, histDir, enabled, err := e.resolveCurationHistoryDir()
	if err != nil {
		return nil, err
	}
	readFromStore := false
	if enabled {
		if serr := e.checkProposalStoreAvailable(ctx, propDir); serr != nil {
			return nil, serr
		}
		if entries, rerr := os.ReadDir(histDir); rerr == nil {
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
						byID[rec.ChangeID] = rec
					}
				}
				_ = f.Close()
			}
		} else if errorsIsNotExist(rerr) {
			readFromStore = true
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
						byID[rec.ChangeID] = rec
					}
				}
			}
			rows.Close()
		}
	}

	out := make([]memory.CurationChangeRecord, 0, len(byID))
	for _, rec := range byID {
		if filter != "" && rec.TargetKey != filter && rec.NewTargetKey != filter {
			continue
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
	return out, nil
}

func errorsIsNotExist(err error) bool {
	return err != nil && os.IsNotExist(err)
}

// discoverRestoreCuration restores the earlier curation value recorded by
// req.RestoreChangeID across machines (#236).
func (e *CoreEngine) discoverRestoreCuration(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if isAdapterDefaultActor(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: restore_curation requires an explicit non-default actor (got %q)", memory.ErrForbidden, req.Actor)
	}
	changeID := strings.TrimSpace(req.RestoreChangeID)
	if changeID == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: restore_change_id is required for restore_curation", memory.ErrInvalidInput)
	}

	records, err := e.listCurationHistory(ctx, "", 10000)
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
		return memory.DiscoverResponse{}, fmt.Errorf("%w: curation change %q not found in curation history", memory.ErrNotFound, changeID)
	}

	unlock, lerr := e.acquireDBLock(ctx)
	if lerr != nil {
		return memory.DiscoverResponse{}, fmt.Errorf("acquire curation restore lock: %w", lerr)
	}
	ov, oerr := e.loadCurationOverlay()
	if oerr != nil {
		_ = unlock()
		return memory.DiscoverResponse{}, oerr
	}

	curBefore := ov.Targets[found.TargetKey]
	var restoredAfter CurationEntry
	if found.Before == nil {
		delete(ov.Targets, found.TargetKey)
	} else {
		restoredAfter = stateToCurationEntry(found.Before)
		restoredAfter.UpdatedAt = e.nowRFC3339()
		restoredAfter.UpdatedBy = defaultActor(req.Actor)
		ov.Targets[found.TargetKey] = restoredAfter
	}
	if found.Op == "rename" && found.NewTargetKey != "" {
		if found.DestBefore == nil {
			delete(ov.Targets, found.NewTargetKey)
		} else {
			destRestored := stateToCurationEntry(found.DestBefore)
			ov.Targets[found.NewTargetKey] = destRestored
		}
	}

	if serr := e.saveCurationOverlay(ov); serr != nil {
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
			return
		}
		rel := cleanRelPath(parts[1])
		confined, cerr := confinedPath(root.AbsPath, rel, false)
		if cerr != nil {
			return
		}
		meta, hashHex, merr := extractFileMetadata(confined, rel, root)
		if merr != nil {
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
	if found.Op == "rename" && found.NewTargetKey != "" {
		refreshKey(found.NewTargetKey, ov.Targets[found.NewTargetKey])
	}

	newChangeID := e.recordCurationChange(ctx, "restore", found.TargetKey, found.NewTargetKey, req.Actor, &curBefore, &restoredAfter, nil)

	return memory.DiscoverResponse{
		Status:  "ok",
		Targets: refreshedTargets,
		Meta: map[string]any{
			"restored_change_id": changeID,
			"new_change_id":      newChangeID,
			"target_key":         found.TargetKey,
			"curation_file":      e.CurationFilePath(),
		},
	}, nil
}
