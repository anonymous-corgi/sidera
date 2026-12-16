package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Reflect implements memory.Engine.Reflect.
//
//   - mode="diagnose" (default): strictly read-only diagnostic worklist for a
//     Maintenance Conversation Session (never blindly deletes or archives).
//   - mode="propose": proposal-level 4-way admission (ADD, REINFORCE, SUPERSEDE,
//     NOOP) with optional Markdown persistence in proposal_store.
func (e *CoreEngine) Reflect(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "diagnose"
	}

	switch mode {
	case "diagnose":
		return e.reflectDiagnose(ctx, req)
	case "propose":
		return e.reflectPropose(ctx, req)
	case "feedback":
		return e.reflectFeedback(ctx, req)
	case "dismiss":
		return e.reflectDismiss(ctx, req)
	case "compact_signals":
		return e.compactSharedSignals(ctx, req.Actor)
	default:
		return memory.ReflectResponse{}, fmt.Errorf("%w: unsupported reflect mode %q (expected diagnose, propose, feedback, dismiss, or compact_signals)", memory.ErrInvalidInput, req.Mode)
	}
}

// validDiagnoseTasks lists all 14 canonical task names accepted by reflect
// diagnose (12 default tasks + direct_applies + shared_signals — #232).
var validDiagnoseTasks = []string{
	"stale",
	"duplicates",
	"suspects",
	"promotions",
	"dormant_sources",
	"drift",
	"pending_proposals",
	"unenriched_targets",
	"version_conflicts",
	"stale_stateful",
	"search_telemetry",
	"curation_anomalies",
	"direct_applies",
	"shared_signals",
}

func (e *CoreEngine) reflectDiagnose(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	tasks := req.Tasks
	if len(tasks) == 0 {
		tasks = []string{
			"stale", "duplicates", "suspects", "promotions", "dormant_sources", "drift",
			"pending_proposals", "unenriched_targets", "version_conflicts",
			"stale_stateful", "search_telemetry", "curation_anomalies",
		}
	} else {
		// #232: Validate every requested task name strictly and refuse any
		// unknown name with ErrInvalidInput listing all 14 valid task names.
		normTasks := make([]string, 0, len(tasks))
		for _, raw := range tasks {
			t := strings.ToLower(strings.TrimSpace(raw))
			if !slices.Contains(validDiagnoseTasks, t) {
				return memory.ReflectResponse{}, fmt.Errorf("%w: unknown reflect task %q (valid tasks: %s)",
					memory.ErrInvalidInput, raw, strings.Join(validDiagnoseTasks, ", "))
			}
			normTasks = append(normTasks, t)
		}
		tasks = normTasks
	}
	want := func(name string) bool {
		return slices.Contains(tasks, name)
	}

	resp := memory.ReflectResponse{Mode: "diagnose", Status: "ok"}
	sectionErrors := map[string]string{}
	recordSectionErr := func(name string, err error) {
		if err != nil {
			sectionErrors[name] = err.Error()
		}
	}

	ensureMeta := func() {
		if resp.Meta == nil {
			resp.Meta = make(map[string]any)
		}
	}

	if want("stale") {
		stale, total, truncated, err := e.findStaleMemories(ctx, req.Scope)
		if err != nil {
			recordSectionErr("stale", err)
		} else {
			resp.StaleMemories = stale
			ensureMeta()
			resp.Meta["stale_memories_total"] = total
			resp.Meta["stale_memories_truncated"] = truncated
		}
	}

	if want("duplicates") {
		dups, total, truncated, err := e.findDuplicatePairs(ctx, req.Scope)
		if err != nil {
			recordSectionErr("duplicates", err)
		} else {
			resp.DuplicatePairs = dups
			ensureMeta()
			resp.Meta["duplicate_pairs_total"] = total
			resp.Meta["duplicate_pairs_truncated"] = truncated
		}
	}

	if want("suspects") {
		suspects, err := e.findOverrideSuspects(ctx, req.Scope)
		if err != nil {
			recordSectionErr("suspects", err)
		} else {
			resp.OverrideSuspects = suspects
		}
	}

	if want("promotions") {
		clusters, err := e.findPromotionClusters(ctx, req.Scope)
		if err != nil {
			recordSectionErr("promotions", err)
		} else {
			resp.PromotionCandidates = clusters
		}
	}

	if want("dormant_sources") {
		dormant, err := e.findDormantSources(ctx, req.Scope)
		if err != nil {
			recordSectionErr("dormant_sources", err)
		} else {
			resp.DormantSources = dormant
		}
	}

	if want("drift") {
		drift, err := e.computeDrift(ctx, "", req.Scope, false)
		if err != nil {
			recordSectionErr("drift", err)
		} else {
			// #125 + #149: Filter out dismissed missing targets ONLY while the stored
			// seen_value (content_hash at dismissal) still matches d.OldHash so a file
			// that reappears with new content and later disappears resurfaces!
			dismissedMissing := e.loadDismissalsByKind(ctx, "missing_target")
			if len(dismissedMissing) > 0 {
				var kept []memory.DriftItem
				for _, d := range drift {
					if d.Kind == "missing" {
						seenVal, ok := dismissedMissing[makeTargetKey(d.RootID, d.RelPath)]
						if !ok {
							seenVal, ok = dismissedMissing[d.TargetID]
						}
						if ok && (seenVal == "" || d.OldHash == "" || seenVal == d.OldHash) {
							continue
						}
					}
					kept = append(kept, d)
				}
				drift = kept
			}
			resp.FileDrift = drift
		}
	}

	if want("pending_proposals") {
		pending, total, truncated, err := e.findPendingProposalsDetailed(ctx, req.Scope)
		if err != nil {
			recordSectionErr("pending_proposals", err)
		} else {
			resp.PendingProposals = pending
			ensureMeta()
			resp.Meta["pending_proposals_total"] = total
			resp.Meta["pending_proposals_truncated"] = truncated
			if unsynced := e.findUnsyncedProposalWriteBacks(ctx); len(unsynced) > 0 {
				resp.Meta["unsynced_writebacks"] = unsynced
			}
			if pendingAdopt := e.listPendingRootAdoptions(ctx); len(pendingAdopt) > 0 {
				resp.Meta["pending_root_adoptions"] = pendingAdopt
			}
		}
	}

	if want("direct_applies") {
		directs, daMeta, err := e.buildDirectAppliesReport(ctx, req.Scope, req.Since)
		if err != nil {
			recordSectionErr("direct_applies", err)
		} else {
			resp.DirectApplies = directs
			ensureMeta()
			resp.Meta["direct_applies_total"] = len(directs)
			for k, v := range daMeta {
				resp.Meta[k] = v
			}
		}
	}

	if want("shared_signals") {
		sigs, err := e.buildSharedSignalsReport(ctx, req.Scope, req.Since)
		if err != nil {
			recordSectionErr("shared_signals", err)
		} else {
			resp.SharedSignals = sigs
		}
	}

	if want("unenriched_targets") {
		unenriched, total, truncated, err := e.findUnenrichedTargets(ctx, req.Scope)
		if err != nil {
			recordSectionErr("unenriched_targets", err)
		} else {
			resp.UnenrichedTargets = unenriched
			ensureMeta()
			resp.Meta["unenriched_targets_total"] = total
			resp.Meta["unenriched_targets_truncated"] = truncated
		}
	}

	if want("version_conflicts") {
		conflicts, err := e.findVersionConflicts(ctx, req.Scope)
		if err != nil {
			recordSectionErr("version_conflicts", err)
		} else {
			resp.VersionConflicts = conflicts
		}
	}

	if want("stale_stateful") {
		staleStateful, err := e.findStaleStatefulTargets(ctx, req.Scope)
		if err != nil {
			recordSectionErr("stale_stateful", err)
		} else {
			resp.StaleStatefulTargets = staleStateful
		}
	}

	if want("search_telemetry") {
		telemetry, err := e.buildSearchTelemetrySummary(ctx, req.Scope)
		if err != nil {
			recordSectionErr("search_telemetry", err)
		} else {
			resp.SearchTelemetry = telemetry
		}
	}

	if want("curation_anomalies") {
		anomalies, err := e.findCurationAnomalies(ctx)
		if err != nil {
			recordSectionErr("curation_anomalies", err)
		}
		if len(anomalies) > 0 {
			resp.CurationAnomalies = anomalies
		}
	}

	if len(sectionErrors) > 0 {
		ensureMeta()
		resp.Meta["section_errors"] = sectionErrors
	}
	if cw := e.ConfigWarnings(ctx); len(cw) > 0 {
		ensureMeta()
		resp.Meta["config_warnings"] = cw
	}

	return resp, nil
}

func canonicalDuplicatePairKey(idA, idB string) string {
	a := strings.TrimSpace(idA)
	b := strings.TrimSpace(idB)
	if a > b {
		a, b = b, a
	}
	return a + "|" + b
}

func (e *CoreEngine) loadDismissalsByKind(ctx context.Context, kind string) map[string]string {
	out := make(map[string]string)
	rows, err := e.handles.RO.QueryContext(ctx, `SELECT item_key, seen_value FROM diagnose_dismissals WHERE kind = ?`, kind)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, seen string
		if rows.Scan(&k, &seen) == nil && k != "" {
			out[k] = seen
		}
	}
	return out
}

func (e *CoreEngine) reflectDismiss(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	if req.Dismiss == nil {
		return memory.ReflectResponse{}, fmt.Errorf("%w: dismiss payload is required for mode=dismiss", memory.ErrInvalidInput)
	}
	kind := strings.ToLower(strings.TrimSpace(req.Dismiss.Kind))

	// #149: Read-only listing of active dismissals (optionally filtered by kind).
	if req.Dismiss.List {
		q := `SELECT kind, item_key, seen_value, reason, actor, created_at FROM diagnose_dismissals`
		var args []any
		if kind != "" {
			q += ` WHERE kind = ?`
			args = append(args, kind)
		}
		q += ` ORDER BY kind ASC, item_key ASC`
		rows, err := e.handles.RO.QueryContext(ctx, q, args...)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("list diagnose dismissals: %w", err)
		}
		defer rows.Close()
		var list []memory.DismissalEntry
		for rows.Next() {
			var d memory.DismissalEntry
			if err := rows.Scan(&d.Kind, &d.Key, &d.SeenValue, &d.Reason, &d.Actor, &d.CreatedAt); err != nil {
				return memory.ReflectResponse{}, err
			}
			list = append(list, d)
		}
		return memory.ReflectResponse{
			Mode:       "dismiss",
			Status:     "ok",
			Action:     "list",
			Dismissals: list,
		}, rows.Err()
	}

	if !e.isCurationAuthorized(req.Actor) {
		return memory.ReflectResponse{}, fmt.Errorf("%w: reflect dismiss requires a guardian/admin/human actor (got %q)", memory.ErrForbidden, req.Actor)
	}
	key := strings.TrimSpace(req.Dismiss.Key)
	switch kind {
	case "duplicate_pair":
		parts := strings.Split(key, "|")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return memory.ReflectResponse{}, fmt.Errorf("%w: duplicate_pair key must be 'idA|idB' (got %q)", memory.ErrInvalidInput, key)
		}
		key = canonicalDuplicatePairKey(parts[0], parts[1])
	case "zero_hit_query":
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" {
			return memory.ReflectResponse{}, fmt.Errorf("%w: query key is required for dismiss kind %q", memory.ErrInvalidInput, kind)
		}
	case "override_suspect", "missing_target":
		if key == "" {
			return memory.ReflectResponse{}, fmt.Errorf("%w: key is required for dismiss kind %q", memory.ErrInvalidInput, kind)
		}
	default:
		return memory.ReflectResponse{}, fmt.Errorf("%w: invalid dismiss kind %q (expected duplicate_pair, override_suspect, missing_target, or zero_hit_query)", memory.ErrInvalidInput, req.Dismiss.Kind)
	}

	actor := defaultActor(req.Actor)

	// #149: Undo an existing dismissal cleanly.
	if req.Dismiss.Undo {
		res, err := e.handles.RW.ExecContext(ctx, `DELETE FROM diagnose_dismissals WHERE kind = ? AND item_key = ?`, kind, key)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("undo diagnose dismissal: %w", err)
		}
		affected, _ := res.RowsAffected()
		_ = e.logAudit(ctx, e.handles.RW, "diagnose.dismiss_undo", kind, key, actor, nil, map[string]any{
			"kind":    kind,
			"key":     key,
			"removed": affected > 0,
		})
		return memory.ReflectResponse{
			Mode:   "dismiss",
			Status: "applied",
			Action: "undo",
			Meta: map[string]any{
				"kind":    kind,
				"key":     key,
				"removed": affected > 0,
			},
		}, nil
	}

	// #149 + #150: Capture the current state value at dismissal time so the
	// finding automatically resurfaces if it later worsens or recurs!
	nowStr := e.nowRFC3339()
	seenValue := ""
	switch kind {
	case "override_suspect":
		var ovCnt int
		if err := e.handles.RO.QueryRowContext(ctx, `SELECT override_count FROM memories WHERE id = ?`, key).Scan(&ovCnt); err == nil {
			seenValue = strconv.Itoa(ovCnt)
		}
	case "missing_target":
		var contentHash string
		if err := e.handles.RO.QueryRowContext(ctx, `SELECT content_hash FROM knowledge_targets WHERE target_key = ? OR target_id = ? LIMIT 1`, key, key).Scan(&contentHash); err == nil {
			seenValue = contentHash
		}
	case "zero_hit_query":
		var lastZero string
		if err := e.handles.RO.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(created_at), '')
			FROM recall_logs
			WHERE LOWER(TRIM(query)) = ? AND (memory_hits + target_hits + source_hits) = 0`, key).Scan(&lastZero); err == nil && lastZero != "" {
			seenValue = lastZero
		} else {
			seenValue = nowStr
		}
	}

	if _, err := e.handles.RW.ExecContext(ctx, `
		INSERT INTO diagnose_dismissals (kind, item_key, seen_value, reason, actor, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(kind, item_key) DO UPDATE SET
			seen_value = excluded.seen_value,
			reason = excluded.reason,
			actor = excluded.actor,
			created_at = excluded.created_at`,
		kind, key, seenValue, strings.TrimSpace(req.Dismiss.Reason), actor, nowStr,
	); err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("persist diagnose dismissal: %w", err)
	}
	_ = e.logAudit(ctx, e.handles.RW, "diagnose.dismiss", kind, key, actor, nil, map[string]any{
		"kind":       kind,
		"key":        key,
		"seen_value": seenValue,
		"reason":     strings.TrimSpace(req.Dismiss.Reason),
	})
	return memory.ReflectResponse{
		Mode:   "dismiss",
		Status: "applied",
		Action: kind,
		Meta: map[string]any{
			"kind":       kind,
			"key":        key,
			"seen_value": seenValue,
		},
	}, nil
}

func (e *CoreEngine) findStaleMemories(ctx context.Context, scopePrefix string) ([]memory.MemoryCard, int, bool, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') AND m.pinned = 0`)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()

	now := e.now()
	episodicCutoff := now.AddDate(0, 0, -e.cfg.Lifecycle.EpisodicTTLDays)
	candidateCutoff := now.AddDate(0, 0, -e.cfg.Lifecycle.CandidateTTLDays)

	var out []memory.MemoryCard
	for rows.Next() {
		m, err := scanMemoryRow(rows, false)
		if err != nil {
			return nil, 0, false, err
		}
		if !scopePrefixMatch(m.Scope, scopePrefix) {
			continue
		}
		isStale := false
		if m.ExpiresAt != "" {
			if exp, err := time.Parse(time.RFC3339, m.ExpiresAt); err == nil && !exp.After(now) {
				isStale = true
			}
		}
		if !isStale {
			if lastUsed, err := time.Parse(time.RFC3339, m.LastUsedAt); err == nil {
				if m.Status == "candidate" && lastUsed.Before(candidateCutoff) {
					isStale = true
				} else if m.MemoryType == "episodic" && lastUsed.Before(episodicCutoff) {
					isStale = true
				}
			}
		}
		if isStale {
			out = append(out, m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	// #126: Sort deterministically (oldest last_used_at first) and cap at 100.
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastUsedAt != out[j].LastUsedAt {
			return out[i].LastUsedAt < out[j].LastUsedAt
		}
		return out[i].ID < out[j].ID
	})
	total := len(out)
	const maxStale = 100
	truncated := total > maxStale
	if truncated {
		out = out[:maxStale]
	}
	return out, total, truncated, nil
}

func sortedUint32Overlap(a, b []uint32) int {
	i, j, inter := 0, 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			inter++
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return inter
}

// findDuplicatePairs detects near-duplicate active/candidate memories within
// each scope using exact prefix-filtered Jaccard >= 0.55 on pre-tokenized dense
// integer IDs (#151), maintaining a bounded top-25 result slice while reporting
// total count and truncation status.
func (e *CoreEngine) findDuplicatePairs(ctx context.Context, scopePrefix string) ([]memory.DuplicatePair, int, bool, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') ORDER BY m.scope, m.created_at ASC, m.id ASC`)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()

	byScope := make(map[string][]memory.MemoryCard)
	for rows.Next() {
		m, err := scanMemoryRow(rows, false)
		if err != nil {
			return nil, 0, false, err
		}
		if !scopePrefixMatch(m.Scope, scopePrefix) {
			continue
		}
		byScope[m.Scope] = append(byScope[m.Scope], m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}

	dismissed := e.loadDismissalsByKind(ctx, "duplicate_pair")
	scopes := make([]string, 0, len(byScope))
	for sc := range byScope {
		scopes = append(scopes, sc)
	}
	sort.Strings(scopes)

	const maxPairs = 25
	type pairRef struct {
		scopeIdx int
		first    int
		second   int
		sim      float64
		idA      string
		idB      string
	}
	lessPair := func(a, b pairRef) bool {
		if a.scopeIdx != b.scopeIdx {
			return a.scopeIdx < b.scopeIdx
		}
		if a.sim != b.sim {
			return a.sim > b.sim
		}
		if a.idA != b.idA {
			return a.idA < b.idA
		}
		return a.idB < b.idB
	}

	var top []pairRef
	total := 0

	for scIdx, scope := range scopes {
		list := byScope[scope]
		n := len(list)
		if n < 2 {
			continue
		}

		// Pre-tokenize every memory in this scope ONCE.
		rawSets := make([]map[string]struct{}, n)
		df := make(map[string]int, n*4)
		for i, m := range list {
			ts := tokenSet(m.Title + " " + m.Summary)
			rawSets[i] = ts
			for tok := range ts {
				df[tok]++
			}
		}

		// Intern tokens ordered by ascending document frequency (rarest first)
		// for exact AllPairs prefix filtering.
		vocab := make([]string, 0, len(df))
		for tok := range df {
			vocab = append(vocab, tok)
		}
		sort.Slice(vocab, func(a, b int) bool {
			if df[vocab[a]] != df[vocab[b]] {
				return df[vocab[a]] < df[vocab[b]]
			}
			return vocab[a] < vocab[b]
		})
		tokToID := make(map[string]uint32, len(vocab))
		for idx, tok := range vocab {
			tokToID[tok] = uint32(idx)
		}

		tokIDs := make([][]uint32, n)
		for i, ts := range rawSets {
			if len(ts) == 0 {
				continue
			}
			ids := make([]uint32, 0, len(ts))
			for tok := range ts {
				ids = append(ids, tokToID[tok])
			}
			slices.Sort(ids)
			tokIDs[i] = ids
		}

		postings := make([][]int, len(vocab))
		seenStamp := make([]int, n)

		for i := 0; i < n; i++ {
			ti := tokIDs[i]
			lenI := len(ti)
			if lenI == 0 {
				continue
			}
			minOverlap := int(math.Ceil(0.55 * float64(lenI)))
			prefLen := lenI - minOverlap + 1
			if prefLen < 1 {
				prefLen = 1
			}
			if prefLen > lenI {
				prefLen = lenI
			}

			stamp := i + 1
			for _, tid := range ti[:prefLen] {
				for _, j := range postings[tid] {
					if seenStamp[j] == stamp {
						continue
					}
					seenStamp[j] = stamp
					tj := tokIDs[j]
					lenJ := len(tj)
					// Exact Jaccard >= 0.55 (= 11/20) length bound.
					if lenI*20 < lenJ*11 || lenJ*20 < lenI*11 {
						continue
					}
					if _, isDis := dismissed[canonicalDuplicatePairKey(list[j].ID, list[i].ID)]; isDis {
						continue
					}
					inter := sortedUint32Overlap(tj, ti)
					union := lenI + lenJ - inter
					if union == 0 {
						continue
					}
					sim := float64(inter) / float64(union)
					if sim >= 0.55 {
						total++
						cand := pairRef{
							scopeIdx: scIdx,
							first:    j,
							second:   i,
							sim:      sim,
							idA:      list[j].ID,
							idB:      list[i].ID,
						}
						if len(top) < maxPairs {
							top = append(top, cand)
							for k := len(top) - 1; k > 0 && lessPair(top[k], top[k-1]); k-- {
								top[k], top[k-1] = top[k-1], top[k]
							}
						} else if lessPair(cand, top[maxPairs-1]) {
							top[maxPairs-1] = cand
							for k := maxPairs - 1; k > 0 && lessPair(top[k], top[k-1]); k-- {
								top[k], top[k-1] = top[k-1], top[k]
							}
						}
					}
				}
				postings[tid] = append(postings[tid], i)
			}
		}
	}

	pairs := make([]memory.DuplicatePair, 0, len(top))
	for _, ref := range top {
		sc := scopes[ref.scopeIdx]
		list := byScope[sc]
		pairs = append(pairs, memory.DuplicatePair{
			Scope:      sc,
			Similarity: ref.sim,
			First:      list[ref.first],
			Second:     list[ref.second],
		})
	}
	return pairs, total, total > maxPairs, nil
}

func (e *CoreEngine) findOverrideSuspects(ctx context.Context, scopePrefix string) ([]memory.MemoryCard, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') AND m.override_count >= ? ORDER BY m.override_count DESC, m.id ASC`,
		e.cfg.Lifecycle.OverrideSuspectThresh,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	dismissed := e.loadDismissalsByKind(ctx, "override_suspect")
	var out []memory.MemoryCard
	for rows.Next() {
		m, err := scanMemoryRow(rows, false)
		if err != nil {
			return nil, err
		}
		// #149: Suppress dismissed suspect ONLY while override_count has not grown
		// past the count seen at dismissal (resurfaces automatically if overridden again!).
		if seenVal, ok := dismissed[m.ID]; ok {
			seenCnt := e.cfg.Lifecycle.OverrideSuspectThresh
			if seenVal != "" {
				if parsed, perr := strconv.Atoi(seenVal); perr == nil {
					seenCnt = parsed
				}
			}
			if m.OverrideCount <= seenCnt {
				continue
			}
		}
		if scopePrefixMatch(m.Scope, scopePrefix) {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func (e *CoreEngine) findPromotionClusters(ctx context.Context, scopePrefix string) ([]memory.PromotionCluster, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+memorySelectCols+` FROM memories m WHERE m.status IN ('active', 'candidate') AND m.hit_count >= ? AND m.override_count = 0 ORDER BY m.scope, m.hit_count DESC`,
		e.cfg.Lifecycle.PromotionHitThreshold,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// #98e: Exclude memories already referenced in an open proposal so guardian-drafted
	// promotion proposals do not return as unproposed promotion_candidates every run.
	coveredMemIDs := make(map[string]bool)
	if pRows, perr := e.handles.RO.QueryContext(ctx, `
		SELECT evidence_ids_json FROM proposals
		WHERE status IN ('pending', 'contested', 'approved')
		  AND kind IN ('promote_to_target', 'file_patch')`); perr == nil {
		for pRows.Next() {
			var evJSON string
			if pRows.Scan(&evJSON) == nil {
				for _, id := range unmarshalStringSlice(evJSON) {
					coveredMemIDs[id] = true
				}
			}
		}
		pRows.Close()
	}

	grouped := make(map[string][]memory.MemoryCard)
	var scopeOrder []string
	for rows.Next() {
		m, err := scanMemoryRow(rows, true)
		if err != nil {
			return nil, err
		}
		if !scopePrefixMatch(m.Scope, scopePrefix) || coveredMemIDs[m.ID] {
			continue
		}
		if _, exists := grouped[m.Scope]; !exists {
			scopeOrder = append(scopeOrder, m.Scope)
		}
		grouped[m.Scope] = append(grouped[m.Scope], m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	writableTargets, _ := e.listWritableTargets(ctx)

	out := make([]memory.PromotionCluster, 0, len(scopeOrder))
	for _, sc := range scopeOrder {
		var suggested []memory.TargetSummary
		for _, t := range writableTargets {
			if ok, _ := scopeMatches(t.Scope, sc); ok {
				suggested = append(suggested, t)
			}
		}
		if len(suggested) == 0 && len(writableTargets) > 0 {
			maxSug := min(3, len(writableTargets))
			suggested = writableTargets[:maxSug]
		}
		out = append(out, memory.PromotionCluster{
			Scope:            sc,
			Memories:         grouped[sc],
			SuggestedTargets: suggested,
		})
	}
	return out, nil
}

func (e *CoreEngine) listWritableTargets(ctx context.Context) ([]memory.TargetSummary, error) {
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT `+targetSelectCols+`
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		LEFT JOIN target_stats ts ON ts.target_key = t.target_key
		WHERE t.status = 'active' AND r.status = 'active' AND r.access_mode IN ('write_target', 'read_write')
		ORDER BY t.updated_at DESC LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.TargetSummary
	for rows.Next() {
		t, err := scanTargetSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (e *CoreEngine) classifyProposalAwaitingHuman(ctx context.Context, p *memory.Proposal) {
	if p.Kind != "file_patch" && p.Kind != "promote_to_target" {
		return
	}
	rootID, relPath, ok := splitTargetRef(*p)
	if !ok {
		return
	}
	root, err := e.getRootByID(ctx, rootID)
	if err != nil {
		return
	}
	noHumanNote := ""
	if len(e.cfg.Governance.HumanActors) == 0 {
		noHumanNote = " (note: governance.human_actors is empty in memory.yaml)"
	}
	// #185: Do not return early for disabled roots — approval is impossible on
	// any disabled root and guardian cannot reject disabled read_only/scan_only
	// leftovers, so escalate them to the human digest with an explicit reason.
	if root.Status != "active" {
		p.AwaitingHuman = true
		p.AwaitingHumanReason = fmt.Sprintf("root %q is disabled: approval impossible; human review/cleanup required%s", root.RootID, noHumanNote)
		return
	}
	if root.AccessMode == "scan_only" || root.PromotionPolicy == "read_only" {
		p.AwaitingHuman = true
		p.AwaitingHumanReason = fmt.Sprintf("read_only/scan_only root %q cannot be approved; human rejection required%s", root.RootID, noHumanNote)
		return
	}
	switch root.PromotionPolicy {
	case "human_review":
		p.AwaitingHuman = true
		p.AwaitingHumanReason = "human_review root requires human approval" + noHumanNote
		return
	case "pr_only":
		p.AwaitingHuman = true
		p.AwaitingHumanReason = "pr_only root requires human approval (no direct filesystem writes)" + noHumanNote
		return
	case "auto":
		return
	case "guardian":
		// Continue to guardian policy & author attribution checks below.
	default:
		p.AwaitingHuman = true
		p.AwaitingHumanReason = fmt.Sprintf("unsupported promotion_policy %q on root %q; migrate root in memory.yaml", root.PromotionPolicy, root.RootID)
		return
	}

	// #138: Check guardian policy FIRST so if a path matches no path_rule or uses
	// an unknown/migrated risk_class (blocking human approval too), we surface the
	// real policy blocker instead of masking it behind author attribution!
	pol, perr := LoadPolicy(root.AbsPath, root.PolicyFile)
	if perr != nil {
		p.AwaitingHuman = true
		p.AwaitingHumanReason = "blocked by invalid guardian policy_file (human also blocked until fixed): " + perr.Error()
		return
	}
	effKind := strings.ToLower(strings.TrimSpace(p.ChangeKind))
	if rawPatch, ok := stringField(p.Payload, "patch"); ok && strings.TrimSpace(rawPatch) != "" {
		if pd, derr := ParseUnifiedDiff(rawPatch); derr == nil {
			if ek, kerr := EffectiveChangeKind(pd, p.ChangeKind); kerr == nil {
				effKind = ek
			}
		}
	}
	rule, rerr := pol.ResolveRuleForChangeStrict(relPath, p.RiskClass, effKind, true)
	if rerr != nil {
		p.AwaitingHuman = true
		p.AwaitingHumanReason = "blocked by guardian policy (human also blocked until policy/proposal updated): " + rerr.Error()
		return
	}
	if rule.Protected || rule.HumanOnly {
		p.AwaitingHuman = true
		if rule.Protected {
			p.AwaitingHumanReason = fmt.Sprintf("Tier 2 protected path %q%s", relPath, noHumanNote)
		} else {
			p.AwaitingHumanReason = fmt.Sprintf("Tier 2 human_only (%s)%s", rule.RiskClass, noHumanNote)
		}
		return
	}

	// #233 (Decision 9): Default/unattributed proposals can be approved by
	// maintenance like any other proposal; only flag guardian-authored proposals
	// for anti-self-approval.
	authors := collectProposalAuthors(*p)
	for _, auth := range authors {
		if isAdapterDefaultActor(auth) {
			continue
		}
		if !e.isHumanActor(auth) && isGuardianActor(auth) {
			p.AwaitingHuman = true
			p.AwaitingHumanReason = fmt.Sprintf("authored/revised by guardian actor %q (anti-self-approval)%s", auth, noHumanNote)
			return
		}
	}
	if p.Status == "approved" && !e.cfg.Lifecycle.GuardianLiveApply {
		p.AwaitingHuman = true
		p.AwaitingHumanReason = "approved-but-unapplied while lifecycle.guardian_live_apply is false" + noHumanNote
		return
	}

	// #160: If a leftover conflicting snapshot mirror blocks apply on disk, surface
	// the proposal as awaiting_human with the mirror path so maintenance runs do not
	// retry a blocked apply in a loop.
	if confined, cerr := confinedPath(root.AbsPath, relPath, true); cerr == nil {
		curBytes, rerr := os.ReadFile(confined)
		existed := rerr == nil
		if rerr == nil || errors.Is(rerr, os.ErrNotExist) {
			curSHA := ""
			if existed {
				curSHA = sha256Hex(curBytes)
			}
			var pd *ParsedDiff
			actualPatchSHA := strings.TrimSpace(p.PatchSHA)
			contentB64, _ := stringField(p.Payload, "content_b64")
			if rawPatch, ok := stringField(p.Payload, "patch"); ok && strings.TrimSpace(rawPatch) != "" {
				actualPatchSHA = canonicalProposalPatchSHA(rawPatch, contentB64)
				if parsed, perr := ParseUnifiedDiff(rawPatch); perr == nil {
					pd = parsed
				}
			} else if strings.TrimSpace(contentB64) != "" {
				actualPatchSHA = canonicalProposalPatchSHA("", contentB64)
			}
			if _, blockedReason, mirrorPath := e.evaluateSnapshotMirror(*p, actualPatchSHA, pd, effKind, existed, curSHA); blockedReason != "" {
				p.AwaitingHuman = true
				p.AwaitingHumanReason = fmt.Sprintf("%s (mirror: %s)", blockedReason, mirrorPath)
				return
			}
		}
	}
}

func (e *CoreEngine) findPendingProposalsDetailed(ctx context.Context, scopePrefix string) ([]memory.Proposal, int, bool, error) {
	// #105 + #123: Include approved-but-unapplied file proposals, filter scope in
	// SQL BEFORE capping, order actionable Tier-1 items BEFORE awaiting_human,
	// and report exact total & truncated counts.
	where := `(status IN ('pending', 'contested') OR (status = 'approved' AND kind IN ('file_patch', 'promote_to_target')))`
	var args []any
	if scopePrefix != "" {
		esc := escapeSQLLike(scopePrefix)
		where += ` AND (scope = ? OR scope LIKE ? ESCAPE '\' OR scope LIKE ? ESCAPE '\')`
		args = append(args, scopePrefix, esc+":%", esc+"/%")
	}

	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+proposalSelectCols+` FROM proposals WHERE `+where+` ORDER BY created_at ASC`, args...)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	var actionable, awaiting []memory.Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, 0, false, err
		}
		if !scopePrefixMatch(p.Scope, scopePrefix) {
			continue
		}
		e.classifyProposalAwaitingHuman(ctx, &p)
		if p.AwaitingHuman {
			awaiting = append(awaiting, p)
		} else {
			actionable = append(actionable, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	all := append(actionable, awaiting...)
	total := len(all)
	const maxItems = 100
	truncated := total > maxItems
	if truncated {
		all = all[:maxItems]
	}
	return all, total, truncated, nil
}

// findUnsyncedProposalWriteBacks inspects terminal DB proposals against their
// Markdown mirror read-only (#106, #126) so diagnose surfaces lagging write-backs
// without mutating disk.
func (e *CoreEngine) findUnsyncedProposalWriteBacks(ctx context.Context) []string {
	_, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return nil
	}
	rows, err := e.handles.RO.QueryContext(ctx, `SELECT proposal_id, status, patch_rev FROM proposals WHERE status IN ('applied', 'reverted', 'rejected')`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var unsynced []string
	for rows.Next() {
		var pid, status string
		var rev int
		if rows.Scan(&pid, &status, &rev) != nil {
			continue
		}
		dest := filepath.Join(propDir, sanitizeFilePart(pid)+".md")
		raw, rerr := os.ReadFile(dest)
		if rerr != nil {
			continue
		}
		fmRaw, _ := splitMarkdownFrontmatter(string(raw))
		if fmRaw == "" {
			continue
		}
		diskProp, perr := parseProposalMarkdown(dest, e.nowRFC3339())
		if perr != nil {
			continue
		}
		diskRev := max(diskProp.PatchRev, 1)
		if diskRev <= rev && proposalStatusRank(status) > proposalStatusRank(diskProp.Status) {
			unsynced = append(unsynced, pid)
		}
	}
	sort.Strings(unsynced)
	return unsynced
}

func (e *CoreEngine) findUnenrichedTargets(ctx context.Context, scopePrefix string) ([]memory.TargetSummary, int, bool, error) {
	// #123 + #224 pt 2(e): Push scope prefix filter into SQL BEFORE LIMIT 100,
	// and never treat an unaccepted row (content_hash = '') as already enriched.
	whereSQL := `WHERE t.status = 'active' AND t.canonical_status != 'archived' AND (t.content_hash = '' OR t.enriched_hash != t.content_hash)`
	var args []any
	if strings.TrimSpace(scopePrefix) != "" {
		sp := strings.TrimSpace(scopePrefix)
		esc := escapeSQLLike(sp)
		whereSQL += ` AND (t.scope = ? OR t.scope LIKE ? ESCAPE '\' OR t.scope LIKE ? ESCAPE '\')`
		args = append(args, sp, esc+":%", esc+"/%")
	}

	var total int
	_ = e.handles.RO.QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_targets t `+whereSQL, args...).Scan(&total)

	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT `+targetSelectCols+`
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		LEFT JOIN target_stats ts ON ts.target_key = t.target_key
		`+whereSQL+`
		ORDER BY COALESCE(ts.impression_count, 0) DESC, t.inlink_count DESC, t.updated_at DESC, t.target_key ASC
		LIMIT 100`, args...)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	var out []memory.TargetSummary
	for rows.Next() {
		t, err := scanTargetSummary(rows)
		if err != nil {
			return nil, 0, false, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	if total < len(out) {
		total = len(out)
	}
	return out, total, total > len(out), nil
}

func (e *CoreEngine) findVersionConflicts(ctx context.Context, scopePrefix string) ([]memory.VersionConflictGroup, error) {
	ov, _ := e.loadCurationOverlay()
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT `+targetSelectCols+`
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		LEFT JOIN target_stats ts ON ts.target_key = t.target_key
		WHERE t.status = 'active' AND t.canonical_status != 'archived'
		ORDER BY t.root_id, t.rel_path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var all []memory.TargetSummary
	for rows.Next() {
		t, err := scanTargetSummary(rows)
		if err != nil {
			return nil, err
		}
		if scopePrefixMatch(t.Scope, scopePrefix) {
			all = append(all, t)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Group by root_id + family_key AND track max /vN/ dir version per baseDir.
	byFamily := make(map[string][]memory.TargetSummary)
	maxDirVerByBase := make(map[string]int)
	byDir := make(map[string][]memory.TargetSummary)

	for _, t := range all {
		info := computeVersionFamily(t.RelPath)
		fk := t.RootID + ":" + info.FamilyKey
		byFamily[fk] = append(byFamily[fk], t)
		bdKey := t.RootID + ":" + info.BaseDir
		if info.DirVersion > maxDirVerByBase[bdKey] {
			maxDirVerByBase[bdKey] = info.DirVersion
		}
		byDir[bdKey] = append(byDir[bdKey], t)
	}

	var groups []memory.VersionConflictGroup
	seenGroup := make(map[string]bool)

	isConfirmedInOverlay := func(tk string) bool {
		entry, ok := ov.Targets[tk]
		if !ok {
			return false
		}
		// #114c: Only a valid explicit canonical_status counts as confirming a
		// version family — verified_at or aliases alone must not silence conflicts!
		return entry.CanonicalStatus != "" && validCanonicalStatuses[entry.CanonicalStatus]
	}

	// 1. Multi-member families not yet confirmed in curation.yaml overlay.
	for fk, members := range byFamily {
		if len(members) < 2 {
			continue
		}
		hasUnconfirmed := false
		suggestedHead := ""
		for _, m := range members {
			if m.SupersededBy != "" && suggestedHead == "" {
				suggestedHead = m.SupersededBy
			}
			if !isConfirmedInOverlay(m.TargetKey) {
				hasUnconfirmed = true
			}
		}
		if hasUnconfirmed {
			groups = append(groups, memory.VersionConflictGroup{
				FamilyKey:     fk,
				Reason:        "unconfirmed_family",
				SuggestedHead: suggestedHead,
				Members:       members,
			})
			seenGroup[fk] = true
		}
	}

	// 2. Orphan files inside an older /vN/ directory when a higher /vM/ dir exists in same baseDir (Opus B2).
	for _, t := range all {
		info := computeVersionFamily(t.RelPath)
		bdKey := t.RootID + ":" + info.BaseDir
		fk := t.RootID + ":" + info.FamilyKey
		if info.DirVersion > 0 && info.DirVersion < maxDirVerByBase[bdKey] && !seenGroup[fk] {
			if !isConfirmedInOverlay(t.TargetKey) {
				groups = append(groups, memory.VersionConflictGroup{
					FamilyKey: fk,
					Reason:    "orphan_versioned_dir",
					Members:   []memory.TargetSummary{t},
				})
				seenGroup[fk] = true
			}
		}
	}

	sort.Slice(groups, func(i, j int) bool {
		return groups[i].FamilyKey < groups[j].FamilyKey
	})
	return groups, nil
}

func (e *CoreEngine) findStaleStatefulTargets(ctx context.Context, scopePrefix string) ([]memory.TargetSummary, error) {
	staleDays := e.cfg.Search.StatefulStaleDays
	if staleDays <= 0 {
		staleDays = 90
	}
	cutoff := e.now().AddDate(0, 0, -staleDays)

	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT `+targetSelectCols+`
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		LEFT JOIN target_stats ts ON ts.target_key = t.target_key
		WHERE t.status = 'active'
		  AND t.volatility = 'stateful'
		  AND t.canonical_status IN ('canonical', 'active')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.TargetSummary
	for rows.Next() {
		t, err := scanTargetSummary(rows)
		if err != nil {
			return nil, err
		}
		if !scopePrefixMatch(t.Scope, scopePrefix) {
			continue
		}
		anchor := t.ContentChangedAt
		if t.VerifiedAt > anchor {
			anchor = t.VerifiedAt
		}
		if ts, err := time.Parse(time.RFC3339, anchor); err == nil && ts.Before(cutoff) {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func (e *CoreEngine) buildSearchTelemetrySummary(ctx context.Context, scopePrefix string) (*memory.SearchTelemetrySummary, error) {
	// #126: Strictly read-only — retention pruning moved to discoverPresaturate /
	// Discover(mode="prune_telemetry"), and scan the full 30-day window (no LIMIT 2000).
	const windowDays = 30
	winCutoff := e.now().AddDate(0, 0, -windowDays).Format(time.RFC3339)

	summary := &memory.SearchTelemetrySummary{WindowDays: windowDays}
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT query, scope, (memory_hits + target_hits + source_hits) AS total_hits, top_score, created_at
		FROM recall_logs
		WHERE created_at >= ?
		ORDER BY created_at DESC, log_id DESC`, winCutoff)
	if err != nil {
		return summary, nil
	}

	type agg struct {
		query      string
		count      int
		zeroHits   int
		scoreSum   float64
		lastSeen   string
		lastZeroAt string
		latestHits int
	}
	byQ := make(map[string]*agg)
	for rows.Next() {
		var q, sc, created string
		var hits int
		var topScore float64
		if err := rows.Scan(&q, &sc, &hits, &topScore, &created); err != nil {
			continue
		}
		if scopePrefix != "" && sc != "" && !scopePrefixMatch(sc, scopePrefix) {
			continue
		}
		summary.TotalQueries++
		if hits == 0 {
			summary.ZeroHitCount++
		}
		key := strings.ToLower(strings.TrimSpace(q))
		a, ok := byQ[key]
		if !ok {
			// Rows arrive ordered by created_at DESC, log_id DESC, so the first
			// occurrence seen for a normalized query is its latest run (#124).
			a = &agg{query: q, lastSeen: created, latestHits: hits}
			byQ[key] = a
		}
		a.count++
		if hits == 0 {
			a.zeroHits++
			if created > a.lastZeroAt {
				a.lastZeroAt = created
			}
		}
		a.scoreSum += topScore
		if created > a.lastSeen {
			a.lastSeen = created
		}
	}
	rows.Close()

	dismissedZero := e.loadDismissalsByKind(ctx, "zero_hit_query")
	var allStats, zeroStats []memory.QueryStat
	for key, a := range byQ {
		qs := memory.QueryStat{
			Query:       a.query,
			Count:       a.count,
			AvgTopScore: a.scoreSum / float64(a.count),
			ZeroHits:    a.zeroHits,
			LastSeenAt:  a.lastSeen,
			LastZeroAt:  a.lastZeroAt,
		}
		allStats = append(allStats, qs)
		// #124 + #150: Surface a query in ZeroHitQueries ONLY while its latest
		// logged run still returned 0 hits AND no zero_hit_query dismissal covers
		// its latest zero-hit timestamp (resurfaces if a NEW zero-hit happens later!).
		if a.zeroHits > 0 && a.latestHits == 0 {
			if seenLastZero, ok := dismissedZero[key]; ok && (seenLastZero == "" || a.lastZeroAt <= seenLastZero) {
				continue
			}
			zeroStats = append(zeroStats, qs)
		}
	}
	sort.Slice(allStats, func(i, j int) bool {
		if allStats[i].Count != allStats[j].Count {
			return allStats[i].Count > allStats[j].Count
		}
		if allStats[i].LastSeenAt != allStats[j].LastSeenAt {
			return allStats[i].LastSeenAt > allStats[j].LastSeenAt
		}
		return allStats[i].Query < allStats[j].Query
	})
	if len(allStats) > 15 {
		allStats = allStats[:15]
	}
	sort.Slice(zeroStats, func(i, j int) bool {
		if zeroStats[i].ZeroHits != zeroStats[j].ZeroHits {
			return zeroStats[i].ZeroHits > zeroStats[j].ZeroHits
		}
		if zeroStats[i].LastSeenAt != zeroStats[j].LastSeenAt {
			return zeroStats[i].LastSeenAt > zeroStats[j].LastSeenAt
		}
		return zeroStats[i].Query < zeroStats[j].Query
	})
	if len(zeroStats) > 15 {
		zeroStats = zeroStats[:15]
	}
	summary.TopQueries = allStats
	summary.ZeroHitQueries = zeroStats

	// High-impression / low-adoption or negative-feedback targets.
	stRows, err := e.handles.RO.QueryContext(ctx, `
		SELECT t.target_key, t.title, ts.impression_count, ts.adoption_count, ts.negative_count
		FROM target_stats ts
		JOIN knowledge_targets t ON t.target_key = ts.target_key
		WHERE t.status = 'active' AND (ts.negative_count > 0 OR (ts.impression_count >= 5 AND ts.adoption_count = 0))
		ORDER BY ts.negative_count DESC, ts.impression_count DESC
		LIMIT 15`)
	if err == nil {
		for stRows.Next() {
			var st memory.TargetAdoptionStat
			if err := stRows.Scan(&st.TargetKey, &st.Title, &st.ImpressionCount, &st.AdoptionCount, &st.NegativeCount); err == nil {
				summary.LowAdoptionTargets = append(summary.LowAdoptionTargets, st)
			}
		}
		stRows.Close()
	}

	return summary, nil
}

func (e *CoreEngine) findCurationAnomalies(ctx context.Context) ([]memory.CurationAnomaly, error) {
	ov, valueAnomalies, err := e.loadCurationOverlayWithAnomalies()
	if err != nil {
		// #111 / #112: Surface YAML parse errors as an anomaly + section_error
		// instead of crashing the entire diagnose report.
		return []memory.CurationAnomaly{{
			Kind:      "invalid_overlay_yaml",
			TargetKey: e.CurationFilePath(),
			Detail:    err.Error(),
		}}, err
	}
	activeKeys := make(map[string]bool)
	activeCanon := make(map[string]string)
	supByMap := make(map[string]string)

	rows, err := e.handles.RO.QueryContext(ctx, `SELECT target_key, canonical_status, superseded_by FROM knowledge_targets WHERE status = 'active'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var tk, cs, sb string
		if err := rows.Scan(&tk, &cs, &sb); err == nil {
			activeKeys[tk] = true
			activeCanon[tk] = cs
			if sb != "" {
				supByMap[tk] = sb
			}
		}
	}
	rows.Close()

	out := append([]memory.CurationAnomaly{}, valueAnomalies...)
	for k := range ov.Targets {
		if !activeKeys[k] {
			out = append(out, memory.CurationAnomaly{
				Kind:      "orphan_overlay_key",
				TargetKey: k,
				Detail:    "curation.yaml entry does not match any active crawled target (file renamed or removed)",
			})
		}
	}
	for tk, sb := range supByMap {
		if !activeKeys[sb] {
			out = append(out, memory.CurationAnomaly{
				Kind:      "dangling_superseded_by",
				TargetKey: tk,
				Detail:    fmt.Sprintf("superseded_by points to %q which is not an active target", sb),
			})
		} else if activeCanon[sb] == "archived" || activeCanon[sb] == "superseded" {
			// #144: Flag archived or already-superseded successors as dangling!
			out = append(out, memory.CurationAnomaly{
				Kind:      "dangling_superseded_by",
				TargetKey: tk,
				Detail:    fmt.Sprintf("superseded_by points to %q whose canonical_status is %q", sb, activeCanon[sb]),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].TargetKey < out[j].TargetKey
	})
	return out, nil
}

func (e *CoreEngine) reflectFeedback(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	if req.Feedback == nil {
		return memory.ReflectResponse{}, fmt.Errorf("feedback payload is required for mode=feedback")
	}
	fb := req.Feedback
	sig := strings.ToLower(strings.TrimSpace(fb.Signal))
	switch sig {
	case "adopted", "verified", "misleading", "clear_misleading":
	default:
		return memory.ReflectResponse{}, fmt.Errorf("%w: invalid feedback signal %q (expected adopted, verified, misleading, or clear_misleading)", memory.ErrInvalidInput, fb.Signal)
	}
	// #237 (Decision 9): Any named session can record verified and clear_misleading.
	if (sig == "verified" || sig == "clear_misleading") && isAdapterDefaultActor(req.Actor) {
		return memory.ReflectResponse{}, fmt.Errorf("%w: feedback signal %q requires an explicit non-default actor (got %q)", memory.ErrForbidden, sig, req.Actor)
	}

	targetKey := strings.TrimSpace(fb.TargetKey)
	if targetKey == "" && strings.TrimSpace(fb.TargetID) != "" {
		_ = e.handles.RO.QueryRowContext(ctx, `SELECT target_key FROM knowledge_targets WHERE target_id = ?`, strings.TrimSpace(fb.TargetID)).Scan(&targetKey)
	}
	if targetKey == "" {
		return memory.ReflectResponse{}, fmt.Errorf("%w: target_key (root_id:rel_path) or valid target_id is required for mode=feedback", memory.ErrInvalidInput)
	}

	target, err := e.getTargetByKey(ctx, targetKey)
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("%w: target %q not found: %v", memory.ErrNotFound, targetKey, err)
	}

	now := e.now()
	nowStr := now.Format(time.RFC3339)
	dayUTC := now.Format("2006-01-02")
	actor := defaultActor(req.Actor)
	deduped := false

	// #255 pt 5: For verified feedback, perform the shared curation.yaml overlay
	// update BEFORE mutating local SQLite (target_feedback_events / target_stats /
	// knowledge_targets) so a failed verified call (e.g. store away or lock error)
	// leaves ZERO dirty rows in local DB and retries cleanly without false dedup.
	var verifiedChangeID string
	var verifiedHistoryPending bool
	var verifiedHistoryWarning string
	var stagedVerifiedRec memory.CurationChangeRecord
	var stagedVerifiedBuf bool
	hasVerifiedOverlayWrite := false
	if sig == "verified" {
		if path, perr := e.curationFilePath(); perr != nil {
			return memory.ReflectResponse{}, perr
		} else if path != "" {
			unlock, verifyLock, lerr := e.acquireCurationOverlayLock(ctx, actor)
			if lerr != nil {
				return memory.ReflectResponse{}, fmt.Errorf("acquire curation lock for verified: %w", lerr)
			}
			ov, oerr := e.loadCurationOverlay()
			if oerr != nil {
				_ = unlock()
				return memory.ReflectResponse{}, oerr
			}
			cur := ov.Targets[targetKey]
			beforeEntry := cloneCurationEntry(cur)
			cur.VerifiedAt = nowStr
			cur.UpdatedAt = nowStr
			cur.UpdatedBy = actor
			ov.Targets[targetKey] = cur
			afterEntry := cloneCurationEntry(cur)
			if verr := verifyLock(); verr != nil {
				_ = unlock()
				return memory.ReflectResponse{}, fmt.Errorf("curation overlay lock lost before write: %w", verr)
			}
			stagedVerifiedRec, stagedVerifiedBuf = e.stageCurationChange(ctx, "verified", targetKey, "", actor, &beforeEntry, &afterEntry, nil, nil, nil, nil)
			if serr := e.saveCurationOverlay(ov); serr != nil {
				if stagedVerifiedBuf {
					e.unstagePendingCurationHistory(ctx, stagedVerifiedRec.ChangeID)
				}
				_ = unlock()
				return memory.ReflectResponse{}, serr
			}
			_ = unlock()
			hasVerifiedOverlayWrite = true
		}
	}

	if sig == "clear_misleading" {
		if _, err := e.handles.RW.ExecContext(ctx, `UPDATE target_stats SET negative_count = 0 WHERE target_key = ?`, targetKey); err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("clear target negative_count: %w", err)
		}
		if _, err := e.handles.RW.ExecContext(ctx, `UPDATE target_feedback_events SET cleared_at = ? WHERE target_key = ? AND signal = 'misleading' AND cleared_at = ''`, nowStr, targetKey); err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("clear target feedback events: %w", err)
		}
	} else {
		// #120: Dedupe per (target_key, actor, signal, day_utc). Re-reporting after
		// an explicit clear (cleared_at != '') re-activates the event cleanly.
		res, ierr := e.handles.RW.ExecContext(ctx, `
			INSERT INTO target_feedback_events (target_key, actor, signal, content_hash, day_utc, created_at, cleared_at)
			VALUES (?, ?, ?, ?, ?, ?, '')
			ON CONFLICT(target_key, actor, signal, day_utc) DO UPDATE SET
				content_hash = excluded.content_hash,
				created_at = excluded.created_at,
				cleared_at = ''
			WHERE target_feedback_events.cleared_at != ''`,
			targetKey, actor, sig, target.ContentHash, dayUTC, nowStr,
		)
		if ierr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("record target feedback event: %w", ierr)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			deduped = true
		} else {
			switch sig {
			case "adopted", "verified":
				_, err = e.handles.RW.ExecContext(ctx, `
					INSERT INTO target_stats (target_key, impression_count, adoption_count, negative_count, last_recalled_at)
					VALUES (?, 0, 1, 0, ?)
					ON CONFLICT(target_key) DO UPDATE SET
						adoption_count = target_stats.adoption_count + 1,
						last_recalled_at = excluded.last_recalled_at`,
					targetKey, nowStr,
				)
			case "misleading":
				_, err = e.handles.RW.ExecContext(ctx, `
					INSERT INTO target_stats (target_key, impression_count, adoption_count, negative_count, last_recalled_at)
					VALUES (?, 0, 0, 1, ?)
					ON CONFLICT(target_key) DO UPDATE SET
						negative_count = target_stats.negative_count + 1`,
					targetKey, nowStr,
				)
			}
			if err != nil {
				return memory.ReflectResponse{}, fmt.Errorf("record target feedback: %w", err)
			}
		}
	}

	if sig == "verified" {
		if hasVerifiedOverlayWrite {
			verifiedChangeID, verifiedHistoryPending, verifiedHistoryWarning = e.finalizeCurationChange(ctx, stagedVerifiedRec, stagedVerifiedBuf)
		}
		_, _ = e.handles.RW.ExecContext(ctx, `UPDATE knowledge_targets SET verified_at = ?, updated_at = ? WHERE target_key = ?`, nowStr, nowStr, targetKey)
	}

	fbAfter := map[string]any{
		"signal":  sig,
		"note":    fb.Note,
		"deduped": deduped,
	}
	if sig == "verified" {
		fbAfter["verified_at"] = nowStr
		if verifiedChangeID != "" {
			fbAfter["change_id"] = verifiedChangeID
		}
	}
	_ = e.logAudit(ctx, e.handles.RW, "target.feedback", "target", targetKey, actor, nil, fbAfter)

	// #212 & #242 pt 5: Propagate target feedback across machines via
	// <proposal_store>/signals/. Use nanosecond timestamps and causal
	// clear_misleading IDs so clears never hide misleading signals emitted
	// in the same second or from a machine with a slower clock.
	usageSig := memory.UsageSignal{
		Kind:        "target_feedback",
		Actor:       actor,
		TargetKey:   targetKey,
		Scope:       target.Scope,
		Signal:      sig,
		Note:        fb.Note,
		ContentHash: target.ContentHash,
		CreatedAt:   e.nowRFC3339Nano(),
	}
	if sig == "clear_misleading" {
		usageSig.CausalClear = true
		seenClear := make(map[string]bool)
		if rep, rerr := e.buildSharedSignalsReport(ctx, "", ""); rerr == nil && rep != nil {
			for _, ms := range rep.MisleadingFeedback {
				if ms.TargetKey == targetKey && ms.SignalID != "" && !seenClear[ms.SignalID] {
					seenClear[ms.SignalID] = true
					usageSig.ClearsSignalIDs = append(usageSig.ClearsSignalIDs, ms.SignalID)
				}
			}
		} else {
			for _, ps := range e.listPendingUsageSignals(ctx) {
				if ps.Kind == "target_feedback" && ps.Signal == "misleading" && ps.TargetKey == targetKey && ps.SignalID != "" && !seenClear[ps.SignalID] {
					seenClear[ps.SignalID] = true
					usageSig.ClearsSignalIDs = append(usageSig.ClearsSignalIDs, ps.SignalID)
				}
			}
		}
	}
	e.emitUsageSignalBestEffort(ctx, usageSig)

	refreshed, _ := e.getTargetByKey(ctx, targetKey)
	if refreshed.TargetKey != "" {
		target = refreshed
	}
	var respMeta map[string]any
	if deduped || verifiedChangeID != "" || verifiedHistoryPending || verifiedHistoryWarning != "" {
		respMeta = map[string]any{}
		if deduped {
			respMeta["deduped"] = true
		}
		if verifiedChangeID != "" {
			respMeta["change_id"] = verifiedChangeID
		}
		if verifiedHistoryPending {
			respMeta["history_pending"] = true
		}
		if verifiedHistoryWarning != "" {
			respMeta["history_warning"] = verifiedHistoryWarning
		}
	}
	return memory.ReflectResponse{
		Mode:           "feedback",
		Status:         "applied",
		Action:         sig,
		FeedbackTarget: &target,
		Meta:           respMeta,
	}, nil
}

func (e *CoreEngine) findDormantSources(ctx context.Context, scopePrefix string) ([]memory.SourceEntry, error) {
	cutoff := e.now().AddDate(0, 0, -e.cfg.Lifecycle.SourceDormantDays)
	sources, err := e.listSources(ctx, scopePrefix, "active", false, 200)
	if err != nil {
		return nil, err
	}
	var out []memory.SourceEntry
	for _, s := range sources {
		ts := s.LastReferencedAt
		if ts == "" {
			ts = s.UpdatedAt
		}
		if t, err := time.Parse(time.RFC3339, ts); err == nil && t.Before(cutoff) {
			out = append(out, s)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// S2: Proposal-Level 4-Way Admission (ADD / REINFORCE / SUPERSEDE / NOOP)
// ---------------------------------------------------------------------------

func (e *CoreEngine) reflectPropose(ctx context.Context, req memory.ReflectRequest) (memory.ReflectResponse, error) {
	return e.reflectProposeInternal(ctx, req, false)
}

func (e *CoreEngine) reflectProposeInternal(ctx context.Context, req memory.ReflectRequest, alreadyLocked bool) (memory.ReflectResponse, error) {
	if req.Proposal == nil {
		return memory.ReflectResponse{}, fmt.Errorf("proposal draft is required for mode=propose")
	}
	d := *req.Proposal

	decision := strings.ToUpper(strings.TrimSpace(d.Decision))
	mode := strings.ToLower(strings.TrimSpace(d.Mode))
	if mode == "" {
		mode = "auto_check"
	}

	// Normalize kind / change_kind / target_path / target_ref.
	d.ChangeKind = strings.ToLower(strings.TrimSpace(d.ChangeKind))
	if d.Kind == "" && (d.ChangeKind != "" || strings.TrimSpace(d.Patch) != "") {
		d.Kind = "file_patch"
	}
	if d.Kind == "add" || d.Kind == "modify" || d.Kind == "delete" {
		d.ChangeKind = d.Kind
		d.Kind = "file_patch"
	}
	if d.Kind == "file_patch" && d.ChangeKind == "" && strings.TrimSpace(d.Patch) == "" {
		d.ChangeKind = "modify"
	}

	if d.TargetPath == "" && strings.Contains(d.TargetRef, ":") {
		parts := strings.SplitN(d.TargetRef, ":", 2)
		d.TargetPath = cleanRelPath(parts[1])
	}
	if d.TargetRef == "" && d.TargetPath != "" {
		d.TargetPath = cleanRelPath(d.TargetPath)
		if rootID := e.unambiguousWriteRootID(ctx); rootID != "" {
			d.TargetRef = rootID + ":" + d.TargetPath
		} else {
			d.TargetRef = d.TargetPath
		}
	}
	d.TargetRef, d.TargetPath = canonicalTargetRefAndPath(d.TargetRef, d.TargetPath)
	if d.Signature == "" {
		d.Signature = d.Summary
	}
	if d.Summary == "" {
		d.Summary = d.Signature
	}
	if d.Scope == "" && d.TargetPath != "" {
		d.Scope = "path:" + filepath.ToSlash(filepath.Dir(d.TargetPath))
	}

	if decision == "" {
		if mode == "force" {
			decision = "ADD"
		} else {
			cands, err := e.findSimilarProposals(ctx, d.TargetPath, d.TargetRef, d.Signature, d.Summary)
			if err != nil {
				return memory.ReflectResponse{}, err
			}
			if len(cands) > 0 {
				return memory.ReflectResponse{
					Mode:               "propose",
					Status:             "needs_decision",
					ProposalCandidates: cands,
					Meta: map[string]any{
						"hint": "Similar open proposals exist for this target. Re-call Reflect(mode=propose) with decision=ADD|REINFORCE|SUPERSEDE|NOOP and target_proposal_id if applicable.",
					},
				}, nil
			}
			decision = "ADD"
		}
	}

	switch decision {
	case "ADD":
		return e.proposeAddInternal(ctx, d, req.Actor, alreadyLocked)
	case "REINFORCE":
		return e.proposeReinforceInternal(ctx, d, req.Actor, alreadyLocked)
	case "SUPERSEDE":
		return e.proposeSupersedeInternal(ctx, d, req.Actor, alreadyLocked)
	case "NOOP":
		_ = e.logAudit(ctx, e.handles.RW, "proposal.noop", "proposal", d.TargetProposalID, req.Actor, nil, map[string]any{
			"target_ref": d.TargetRef,
			"summary":    d.Summary,
		})
		return memory.ReflectResponse{Mode: "propose", Status: "noop", Action: "NOOP"}, nil
	default:
		return memory.ReflectResponse{}, fmt.Errorf("invalid proposal decision %q (expected ADD, REINFORCE, SUPERSEDE, or NOOP)", d.Decision)
	}
}

func (e *CoreEngine) findSimilarProposals(ctx context.Context, targetPath, targetRef, signature, summary string) ([]memory.Proposal, error) {
	rows, err := e.handles.RO.QueryContext(ctx,
		`SELECT `+proposalSelectCols+` FROM proposals WHERE status IN ('pending', 'contested') ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	normRef, normPath := canonicalTargetRefAndPath(targetRef, targetPath)
	normSig := strings.ToLower(strings.TrimSpace(signature))
	queryText := strings.TrimSpace(signature + " " + summary)
	var matches []memory.Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		pRef, pPath := canonicalTargetRefAndPath(p.TargetRef, p.TargetPath)
		sameTarget := (normPath != "" && pPath == normPath) || (normRef != "" && pRef == normRef)
		if !sameTarget {
			continue
		}
		sameSig := normSig != "" && strings.ToLower(strings.TrimSpace(p.Signature)) == normSig
		sim := jaccardSimilarity(queryText, p.Signature+" "+p.Summary)
		if sameSig || sim >= 0.45 {
			matches = append(matches, p)
			if len(matches) >= 3 {
				break
			}
		}
	}
	return matches, rows.Err()
}

func (e *CoreEngine) proposeAddInternal(ctx context.Context, d memory.ProposalDraft, actor string, alreadyLocked bool) (memory.ReflectResponse, error) {
	validKinds := map[string]bool{
		"promote_to_target": true,
		"file_patch":        true,
		"merge_memories":    true,
		"retire_source":     true,
		"flag_suspect":      true,
		"custom":            true,
	}
	if !validKinds[d.Kind] {
		return memory.ReflectResponse{}, fmt.Errorf("%w: invalid proposal kind %q", memory.ErrInvalidInput, d.Kind)
	}
	if d.ChangeKind != "" && d.ChangeKind != "add" && d.ChangeKind != "modify" && d.ChangeKind != "delete" {
		return memory.ReflectResponse{}, fmt.Errorf("%w: invalid change_kind %q (expected add, modify, or delete)", memory.ErrInvalidInput, d.ChangeKind)
	}
	if strings.TrimSpace(d.Scope) == "" || strings.TrimSpace(d.TargetRef) == "" || strings.TrimSpace(d.Summary) == "" {
		return memory.ReflectResponse{}, fmt.Errorf("%w: scope, target_ref, and summary are required for proposal", memory.ErrInvalidInput)
	}
	// #215 + #228: Refuse flag_suspect on document targets (<root_id>:<rel_path>
	// OR --target-path on single/multi-root setups) at propose time; documents
	// report issues via cross-machine misleading feedback (#212).
	if d.Kind == "flag_suspect" && (strings.Contains(d.TargetRef, ":") || strings.TrimSpace(d.TargetPath) != "") {
		docRef := strings.TrimSpace(d.TargetRef)
		if docRef == "" {
			docRef = strings.TrimSpace(d.TargetPath)
		}
		return memory.ReflectResponse{}, fmt.Errorf("%w: flag_suspect applies to memories only; to report a wrong or outdated document (%q), run 'sidera reflect feedback --target-key %s --signal misleading --note \"<evidence>\"'", memory.ErrInvalidInput, docRef, docRef)
	}

	if strings.TrimSpace(d.BaseSHA) != "" && !isValidSHA256Hex(d.BaseSHA) {
		return memory.ReflectResponse{}, fmt.Errorf("%w: invalid base_sha %q (expected 64-char hex SHA-256)", memory.ErrInvalidInput, d.BaseSHA)
	}

	// #43 & #44 & #104b: Reject unknown or disabled root_id at propose time for file proposals.
	var targetRoot *memory.RootEntry
	var targetRelPath string
	if d.Kind == "file_patch" || d.Kind == "promote_to_target" {
		rootID, rel, hasRoot := splitTargetRef(memory.Proposal{TargetRef: d.TargetRef})
		if !hasRoot {
			var writableIDs []string
			if wRows, werr := e.handles.RO.QueryContext(ctx, `
				SELECT root_id FROM knowledge_roots
				WHERE status = 'active'
				  AND access_mode IN ('write_target', 'read_write')
				  AND promotion_policy IN ('guardian', 'human_review', 'pr_only', 'auto')
				ORDER BY root_id ASC`); werr == nil {
				for wRows.Next() {
					var id string
					if wRows.Scan(&id) == nil && id != "" {
						writableIDs = append(writableIDs, id)
					}
				}
				wRows.Close()
			}
			if len(writableIDs) > 1 {
				return memory.ReflectResponse{}, fmt.Errorf("%w: target_ref for %q is ambiguous (%q omits root_id while multiple writable roots [%s] exist); specify explicit --target-ref '<root_id>:<rel_path>'",
					memory.ErrInvalidInput, d.Kind, d.TargetRef, strings.Join(writableIDs, ", "))
			}
			return memory.ReflectResponse{}, fmt.Errorf("%w: target_ref for %q must be '<root_id>:<rel_path>' (got %q); no active writable root is registered (register a writable root or specify -c memory.yaml)",
				memory.ErrInvalidInput, d.Kind, d.TargetRef)
		}
		r, rerr := e.getRootByID(ctx, rootID)
		if rerr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("unknown root_id %q in target_ref %q (check memory.yaml roots or pass -c): %w", rootID, d.TargetRef, rerr)
		}
		if r.Status != "active" {
			return memory.ReflectResponse{}, fmt.Errorf("%w: root %q is disabled (removed from config)", memory.ErrForbidden, r.RootID)
		}
		// #174: Refuse file proposals up front on roots that can never be approved.
		if r.AccessMode == "scan_only" || r.PromotionPolicy == "read_only" {
			return memory.ReflectResponse{}, fmt.Errorf("%w: root %q is %s (promotion_policy=%q); file proposals cannot be submitted against read-only or scan-only roots", memory.ErrForbidden, r.RootID, r.AccessMode, r.PromotionPolicy)
		}
		if !validPolicies[r.PromotionPolicy] {
			return memory.ReflectResponse{}, fmt.Errorf("%w: root %q uses unsupported promotion_policy %q; update memory.yaml before submitting proposals", memory.ErrForbidden, r.RootID, r.PromotionPolicy)
		}
		targetRoot = &r
		targetRelPath = rel
	}

	payload := make(map[string]any)
	for k, v := range d.Payload {
		payload[k] = v
	}
	patchSHA := ""
	rawPatchInput := d.Patch
	if strings.TrimSpace(rawPatchInput) == "" {
		if pp, ok := stringField(payload, "patch"); ok && strings.TrimSpace(pp) != "" {
			rawPatchInput = pp
		}
	}
	if strings.TrimSpace(rawPatchInput) != "" {
		pd, err := ParseUnifiedDiff(rawPatchInput)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("%w: invalid unified diff patch: %v", memory.ErrInvalidInput, err)
		}
		effKind, kerr := EffectiveChangeKind(pd, d.ChangeKind)
		if kerr != nil {
			return memory.ReflectResponse{}, kerr
		}
		d.ChangeKind = effKind
		if d.TargetPath != "" {
			if err := ValidateDiffTargetPath(pd, d.TargetPath); err != nil {
				return memory.ReflectResponse{}, err
			}
		}
		formatted := FormatUnifiedDiff(pd)
		payload["patch"] = formatted
		contentB64, _ := stringField(payload, "content_b64")
		patchSHA = canonicalProposalPatchSHA(formatted, contentB64)
	}

	// #58 & P0-a/b + symlink defense + #104a overlapping root defense.
	if targetRoot != nil {
		confined, resolvedRel, hasSymlink, cerr := confinedPathWithRel(targetRoot.AbsPath, targetRelPath, true)
		if cerr != nil {
			return memory.ReflectResponse{}, cerr
		}
		if oerr := e.checkMostSpecificRoot(ctx, *targetRoot, confined); oerr != nil {
			return memory.ReflectResponse{}, oerr
		}
		rejectSymlink := targetRoot.PromotionPolicy == "guardian"
		if xerr := e.checkRootWriteExclusion(*targetRoot, targetRelPath, resolvedRel, confined, hasSymlink, targetRoot.PromotionPolicy == "guardian", rejectSymlink); xerr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("%w: %v", memory.ErrForbidden, xerr)
		}
		if targetRoot.PromotionPolicy == "guardian" || targetRoot.PolicyFile != "" {
			pol, perr := LoadPolicy(targetRoot.AbsPath, targetRoot.PolicyFile)
			if perr != nil {
				return memory.ReflectResponse{}, fmt.Errorf("load policy for root %q: %w", targetRoot.RootID, perr)
			}
			defaultDeny := targetRoot.PromotionPolicy == "guardian"
			effRule, rerr := pol.ResolveRuleForDualPaths(targetRelPath, resolvedRel, d.RiskClass, d.ChangeKind, defaultDeny)
			if rerr != nil {
				return memory.ReflectResponse{}, fmt.Errorf("%w: %v", memory.ErrForbidden, rerr)
			}
			// #219 & #261 pt 1: Compute advisory notes for the current proposal revision
			// (never gates), preserving any incoming line_endings: notes supplied by Write.
			var incomingEOLNotes []string
			if d.Payload != nil {
				for _, n := range stringSliceFromAny(d.Payload["advisory_notes"]) {
					if strings.HasPrefix(n, "line_endings:") {
						incomingEOLNotes = append(incomingEOLNotes, n)
					}
				}
			}
			if patchText, ok := stringField(payload, "patch"); ok && strings.TrimSpace(patchText) != "" {
				if pd, perr := ParseUnifiedDiff(patchText); perr == nil {
					notes := mergeAdvisoryNotes(LintPatchWithLimits(pd, patchText, effRule.MaxDiffLines, effRule.MaxAddedLines, effRule.MaxRemovedLines), incomingEOLNotes)
					if len(notes) > 0 {
						payload["advisory_notes"] = notes
					} else {
						delete(payload, "advisory_notes")
					}
				}
			} else if len(incomingEOLNotes) > 0 {
				payload["advisory_notes"] = incomingEOLNotes
			}
		}
	}

	if !alreadyLocked {
		unlock, err := e.acquireDBLock(ctx)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("acquire propose lock: %w", err)
		}
		defer func() { _ = unlock() }()
	}

	id := strings.TrimSpace(d.ProposalID)
	if id == "" {
		id = e.newID("prop")
	} else {
		// #31: Refuse ADD when proposals/<id>.md already exists on disk (e.g.
		// written by another host sharing proposal_store).
		if _, propDir, _, enabled, perr := e.resolveProposalStoreDirs(""); perr == nil && enabled {
			dest := filepath.Join(propDir, sanitizeFilePart(id)+".md")
			if _, serr := os.Stat(dest); serr == nil {
				return memory.ReflectResponse{}, fmt.Errorf("%w: proposal %q already exists on disk (%s); use REINFORCE or SUPERSEDE", memory.ErrConflict, id, dest)
			}
		}
	}
	nowStr := e.nowRFC3339()
	// #98: Preserve raw trimmed actor (do not synthesize an unattributed default)
	// and populate authors_json so anti-self-approval tracks every author faithfully.
	createdBy := strings.TrimSpace(actor)
	var authors []string
	if createdBy != "" {
		authors = []string{createdBy}
	}

	// #78 + #151: Write the Markdown proposal file BEFORE inserting into SQLite
	// so a failed Markdown write never leaves behind an orphan pending DB row!
	draftProp := memory.Proposal{
		ProposalID:  id,
		Kind:        d.Kind,
		ChangeKind:  d.ChangeKind,
		RiskClass:   d.RiskClass,
		Scope:       d.Scope,
		TargetRef:   d.TargetRef,
		TargetPath:  d.TargetPath,
		BaseSHA:     d.BaseSHA,
		PatchRev:    1,
		PatchSHA:    patchSHA,
		Signature:   d.Signature,
		Summary:     d.Summary,
		Rationale:   d.Rationale,
		Payload:     payload,
		EvidenceIDs: d.EvidenceIDs,
		Status:      "pending",
		CreatedBy:   createdBy,
		Authors:     authors,
		CreatedAt:   nowStr,
	}
	mdPath, merr := e.writeProposalMarkdown(draftProp)
	if merr != nil {
		return memory.ReflectResponse{}, fmt.Errorf("write proposal markdown: %w", merr)
	}
	if mdPath != "" {
		payload["source_file"] = mdPath
	}

	_, err := e.handles.RW.ExecContext(ctx, `
		INSERT INTO proposals (
			proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
			base_sha, patch_rev, patch_sha, signature, summary, rationale,
			payload_json, evidence_ids_json, discussion_json, status, created_by, revised_by, authors_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, '[]', 'pending', ?, '', ?, ?)
		ON CONFLICT(proposal_id) DO NOTHING`,
		id, d.Kind, d.ChangeKind, d.RiskClass, d.Scope, d.TargetRef, d.TargetPath,
		d.BaseSHA, patchSHA, d.Signature, d.Summary, d.Rationale,
		marshalJSONString(payload, "{}"), marshalJSONString(d.EvidenceIDs, "[]"),
		createdBy, marshalJSONString(authors, "[]"), nowStr,
	)
	if err != nil {
		if mdPath != "" {
			_ = os.Remove(mdPath)
		}
		return memory.ReflectResponse{}, fmt.Errorf("insert proposal: %w", err)
	}

	_ = e.logAudit(ctx, e.handles.RW, "proposal.add", "proposal", id, actor, nil, map[string]any{
		"kind":        d.Kind,
		"change_kind": d.ChangeKind,
		"risk_class":  d.RiskClass,
		"target_ref":  d.TargetRef,
		"patch_rev":   1,
		"patch_sha":   patchSHA,
	})

	prop, err := e.getProposalByID(ctx, id)
	if err != nil {
		return memory.ReflectResponse{}, err
	}

	e.emitWatchEventBestEffort(ctx, memory.WatchEvent{
		Kind:          "proposal_pending",
		ProposalID:    prop.ProposalID,
		TargetRef:     prop.TargetRef,
		ChangeKind:    prop.ChangeKind,
		Actor:         actor,
		Summary:       prop.Summary,
		AdvisoryNotes: stringSliceFromAny(prop.Payload["advisory_notes"]),
	})

	resp := memory.ReflectResponse{
		Mode:     "propose",
		Status:   "recorded",
		Action:   "ADD",
		Proposal: &prop,
		Meta:     e.attachConfigMeta(nil),
	}
	// #136: Warn immediately when a proposal on a guardian root is authored by an
	// empty or adapter-default actor (cli/mcp/http) so workers know it will be awaiting_human.
	if targetRoot != nil && targetRoot.PromotionPolicy == "guardian" && isAdapterDefaultActor(actor) {
		resp.Meta["warning"] = fmt.Sprintf("proposal authored by adapter-default actor %q on guardian root %q will require human approval (governance.human_actors); pass an explicit worker identity (e.g. --actor worker-1 or sidera mcp --actor worker-1) so Guardian sessions can review and apply Tier-1 changes", defaultActor(actor), targetRoot.RootID)
	}
	return resp, nil
}

func (e *CoreEngine) proposeReinforceInternal(ctx context.Context, d memory.ProposalDraft, actor string, alreadyLocked bool) (memory.ReflectResponse, error) {
	targetID := strings.TrimSpace(d.TargetProposalID)
	if targetID == "" {
		return memory.ReflectResponse{}, fmt.Errorf("%w: target_proposal_id is required for proposal REINFORCE", memory.ErrInvalidInput)
	}
	noteText := strings.TrimSpace(d.Rationale)
	if noteText == "" {
		noteText = strings.TrimSpace(d.Summary)
	}
	if noteText == "" && len(d.EvidenceIDs) == 0 {
		return memory.ReflectResponse{}, fmt.Errorf("%w: rationale, summary, or evidence_ids is required to REINFORCE proposal %q", memory.ErrInvalidInput, targetID)
	}

	if !alreadyLocked {
		unlock, err := e.acquireDBLock(ctx)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("acquire reinforce lock: %w", err)
		}
		defer func() { _ = unlock() }()
	}

	if err := e.syncSingleProposalFromDisk(ctx, targetID); err != nil {
		return memory.ReflectResponse{}, err
	}

	prop, err := e.getProposalByID(ctx, targetID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	if prop.Status != "pending" && prop.Status != "contested" {
		return memory.ReflectResponse{}, fmt.Errorf("%w: cannot REINFORCE proposal %q in status %q (expected pending or contested)", memory.ErrConflict, targetID, prop.Status)
	}

	nowStr := e.nowRFC3339()
	disc := append([]memory.DiscussionNote(nil), prop.Discussion...)
	if noteText != "" {
		disc = append(disc, memory.DiscussionNote{
			Timestamp: nowStr,
			Actor:     defaultActor(actor),
			Body:      "REINFORCE: " + noteText,
		})
	}
	evIDs := unionFoldedStrings(prop.EvidenceIDs, d.EvidenceIDs)
	updatedProp := prop
	updatedProp.Discussion = disc
	updatedProp.EvidenceIDs = evIDs

	if _, err := e.writeProposalMarkdown(updatedProp); err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("write reinforced proposal markdown: %w", err)
	}
	if _, err := e.handles.RW.ExecContext(ctx, `
		UPDATE proposals
		SET discussion_json = ?, evidence_ids_json = ?
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		marshalJSONString(disc, "[]"), marshalJSONString(evIDs, "[]"), targetID, prop.PatchRev,
	); err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("reinforce proposal: %w", err)
	}
	_ = e.logAudit(ctx, e.handles.RW, "proposal.reinforce", "proposal", targetID, actor, nil, map[string]any{
		"note":         noteText,
		"evidence_ids": d.EvidenceIDs,
	})
	updated, err := e.getProposalByID(ctx, targetID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	return memory.ReflectResponse{
		Mode:     "propose",
		Status:   "applied",
		Action:   "REINFORCE",
		Proposal: &updated,
		Meta:     e.attachConfigMeta(nil),
	}, nil
}

func (e *CoreEngine) proposeSupersedeInternal(ctx context.Context, d memory.ProposalDraft, actor string, alreadyLocked bool) (memory.ReflectResponse, error) {
	targetID := strings.TrimSpace(d.TargetProposalID)
	if targetID == "" {
		return memory.ReflectResponse{}, fmt.Errorf("%w: target_proposal_id is required for proposal SUPERSEDE", memory.ErrInvalidInput)
	}

	// #258 pt 1/3: Serialize SUPERSEDE against concurrent approve/reject/direct-apply
	// on the same proposal across machines & DBs. Strict global lock order:
	// targetLock -> proposalLock -> DB .lock -> SQLite tx.
	if propLock, plerr := e.acquireCrossMachineProposalLockHandle(ctx, targetID, defaultActor(actor)); plerr != nil {
		return memory.ReflectResponse{}, fmt.Errorf("%w: acquire proposal lock for supersede: %v", memory.ErrConflict, plerr)
	} else {
		defer func() { _ = propLock.Unlock() }()
	}

	if !alreadyLocked {
		unlock, err := e.acquireDBLock(ctx)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("acquire supersede lock: %w", err)
		}
		defer func() { _ = unlock() }()
	}

	// #31: Refresh proposal from Markdown under lock so SUPERSEDE increments
	// from disk's latest patch_rev and never overwrites another host's rev.
	if err := e.syncSingleProposalFromDisk(ctx, targetID); err != nil {
		return memory.ReflectResponse{}, err
	}

	oldProp, err := e.getProposalByID(ctx, targetID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}
	if oldProp.Status != "pending" && oldProp.Status != "contested" {
		return memory.ReflectResponse{}, fmt.Errorf("%w: cannot SUPERSEDE proposal %q in status %q (expected pending or contested)", memory.ErrConflict, targetID, oldProp.Status)
	}
	// #108: SUPERSEDE revises an existing proposal for the same target; refuse
	// attempts to pivot target_ref/target_path to a different file.
	oldRef, oldPath := canonicalTargetRefAndPath(oldProp.TargetRef, oldProp.TargetPath)
	if d.TargetRef != "" && oldRef != "" && d.TargetRef != oldRef {
		return memory.ReflectResponse{}, fmt.Errorf("%w: SUPERSEDE cannot change target_ref from %q to %q", memory.ErrInvalidInput, oldRef, d.TargetRef)
	}
	if d.TargetPath != "" && oldPath != "" && cleanRelPath(d.TargetPath) != cleanRelPath(oldPath) {
		return memory.ReflectResponse{}, fmt.Errorf("%w: SUPERSEDE cannot change target_path from %q to %q", memory.ErrInvalidInput, oldPath, d.TargetPath)
	}

	newRev := oldProp.PatchRev + 1
	payload := make(map[string]any)
	for k, v := range oldProp.Payload {
		payload[k] = v
	}
	for k, v := range d.Payload {
		payload[k] = v
	}
	delete(payload, "_malformed_source")

	changeKind := d.ChangeKind
	patchSHA := oldProp.PatchSHA
	rawSuperPatch := d.Patch
	if strings.TrimSpace(rawSuperPatch) == "" && d.Payload != nil {
		if pp, ok := stringField(d.Payload, "patch"); ok && strings.TrimSpace(pp) != "" {
			rawSuperPatch = pp
		}
	}
	if strings.TrimSpace(rawSuperPatch) != "" {
		pd, err := ParseUnifiedDiff(rawSuperPatch)
		if err != nil {
			return memory.ReflectResponse{}, fmt.Errorf("%w: invalid unified diff patch: %v", memory.ErrInvalidInput, err)
		}
		effKind, kerr := EffectiveChangeKind(pd, changeKind)
		if kerr != nil {
			return memory.ReflectResponse{}, kerr
		}
		changeKind = effKind
		targetPath := oldProp.TargetPath
		if targetPath == "" {
			if _, rel, ok := splitTargetRef(oldProp); ok {
				targetPath = rel
			}
		}
		if targetPath != "" {
			if err := ValidateDiffTargetPath(pd, targetPath); err != nil {
				return memory.ReflectResponse{}, err
			}
		}
		formatted := FormatUnifiedDiff(pd)
		payload["patch"] = formatted
		// On SUPERSEDE with a new patch, clear any inherited content_b64 unless
		// the incoming draft explicitly supplied one (#218).
		incomingContentB64 := ""
		if d.Payload != nil {
			incomingContentB64, _ = stringField(d.Payload, "content_b64")
		}
		if strings.TrimSpace(incomingContentB64) == "" {
			delete(payload, "content_b64")
			delete(payload, "display_patch")
		} else {
			payload["content_b64"] = strings.TrimSpace(incomingContentB64)
		}
		patchSHA = canonicalProposalPatchSHA(formatted, incomingContentB64)
	}
	if changeKind == "" {
		changeKind = oldProp.ChangeKind
	}

	baseSHA := d.BaseSHA
	if baseSHA == "" {
		baseSHA = oldProp.BaseSHA
	} else if !isValidSHA256Hex(baseSHA) {
		return memory.ReflectResponse{}, fmt.Errorf("%w: invalid base_sha %q (expected 64-char hex SHA-256)", memory.ErrInvalidInput, baseSHA)
	}
	summary := d.Summary
	if summary == "" {
		summary = oldProp.Summary
	}
	rationale := d.Rationale
	if rationale == "" {
		rationale = oldProp.Rationale
	}
	signature := d.Signature
	if signature == "" {
		signature = oldProp.Signature
	}
	riskClass := d.RiskClass
	if riskClass == "" {
		riskClass = oldProp.RiskClass
	}
	// #58 & #108 & #104a/b: Run full confinement, symlink, exclusion, overlapping-root,
	// and policy checks on guardian and policy-backed roots during SUPERSEDE!
	if rootID, rel, ok := splitTargetRef(oldProp); ok && (oldProp.Kind == "file_patch" || oldProp.Kind == "promote_to_target") {
		r, rerr := e.getRootByID(ctx, rootID)
		if rerr != nil {
			return memory.ReflectResponse{}, rerr
		}
		if r.Status != "active" {
			return memory.ReflectResponse{}, fmt.Errorf("%w: root %q is disabled (removed from config)", memory.ErrForbidden, r.RootID)
		}
		if r.AccessMode == "scan_only" || r.PromotionPolicy == "read_only" {
			return memory.ReflectResponse{}, fmt.Errorf("%w: root %q is %s (promotion_policy=%q); file proposals cannot be revised against read-only or scan-only roots", memory.ErrForbidden, r.RootID, r.AccessMode, r.PromotionPolicy)
		}
		if !validPolicies[r.PromotionPolicy] {
			return memory.ReflectResponse{}, fmt.Errorf("%w: root %q uses unsupported promotion_policy %q; update memory.yaml before revising proposals", memory.ErrForbidden, r.RootID, r.PromotionPolicy)
		}
		confined, resolvedRel, hasSymlink, cerr := confinedPathWithRel(r.AbsPath, rel, true)
		if cerr != nil {
			return memory.ReflectResponse{}, cerr
		}
		if oerr := e.checkMostSpecificRoot(ctx, r, confined); oerr != nil {
			return memory.ReflectResponse{}, oerr
		}
		rejectSymlink := r.PromotionPolicy == "guardian"
		if xerr := e.checkRootWriteExclusion(r, rel, resolvedRel, confined, hasSymlink, r.PromotionPolicy == "guardian", rejectSymlink); xerr != nil {
			return memory.ReflectResponse{}, fmt.Errorf("%w: %v", memory.ErrForbidden, xerr)
		}
		var lintRule EffectiveRule
		if r.PromotionPolicy == "guardian" || r.PolicyFile != "" {
			pol, perr := LoadPolicy(r.AbsPath, r.PolicyFile)
			if perr != nil {
				return memory.ReflectResponse{}, fmt.Errorf("load policy for root %q: %w", r.RootID, perr)
			}
			defaultDeny := r.PromotionPolicy == "guardian"
			effRule, rrErr := pol.ResolveRuleForDualPaths(rel, resolvedRel, riskClass, changeKind, defaultDeny)
			if rrErr != nil {
				return memory.ReflectResponse{}, fmt.Errorf("%w: %v", memory.ErrForbidden, rrErr)
			}
			lintRule = effRule
		} else {
			pol := DefaultPolicy()
			if effRule, rrErr := pol.ResolveRuleForDualPaths(rel, resolvedRel, riskClass, changeKind, false); rrErr == nil {
				lintRule = effRule
			}
		}
		// #219 pt 2/4, #252, #261 pt 1: Always recompute or clear advisory_notes on
		// SUPERSEDE (even on non-guardian roots without a policy_file) so stale notes
		// from an earlier revision never survive, while preserving line_endings: notes
		// explicitly supplied by the NEW revision's draft.
		var incomingEOLNotes []string
		if d.Payload != nil {
			for _, n := range stringSliceFromAny(d.Payload["advisory_notes"]) {
				if strings.HasPrefix(n, "line_endings:") {
					incomingEOLNotes = append(incomingEOLNotes, n)
				}
			}
		}
		if patchText, ok := stringField(payload, "patch"); ok && strings.TrimSpace(patchText) != "" {
			if pd, perr := ParseUnifiedDiff(patchText); perr == nil {
				notes := mergeAdvisoryNotes(LintPatchWithLimits(pd, patchText, lintRule.MaxDiffLines, lintRule.MaxAddedLines, lintRule.MaxRemovedLines), incomingEOLNotes)
				if len(notes) > 0 {
					payload["advisory_notes"] = notes
				} else {
					delete(payload, "advisory_notes")
				}
			}
		} else if len(incomingEOLNotes) > 0 {
			payload["advisory_notes"] = incomingEOLNotes
		} else {
			delete(payload, "advisory_notes")
		}
	}

	nowStr := e.nowRFC3339()
	revisedBy := strings.TrimSpace(actor)
	authors := appendUniqueAuthor(collectProposalAuthors(oldProp), revisedBy)
	disc := append([]memory.DiscussionNote{}, oldProp.Discussion...)
	disc = append(disc, memory.DiscussionNote{
		Timestamp: nowStr,
		Actor:     defaultActor(actor),
		Kind:      "supersede",
		Body:      fmt.Sprintf("Superseded to patch_rev %d: %s", newRev, summary),
	})

	// #78 / #106: Write updated Markdown proposal FIRST (atomic + disk CAS check)
	// before committing SQLite UPDATE so a failed Markdown write never leaves DB ahead.
	nextProp := oldProp
	nextProp.ChangeKind = changeKind
	nextProp.RiskClass = riskClass
	nextProp.BaseSHA = baseSHA
	nextProp.PatchRev = newRev
	nextProp.PatchSHA = patchSHA
	nextProp.Signature = signature
	nextProp.Summary = summary
	nextProp.Rationale = rationale
	nextProp.Payload = payload
	nextProp.Discussion = disc
	nextProp.Status = "pending"
	nextProp.RevisedBy = revisedBy
	nextProp.Authors = authors
	nextProp.ApprovedPatchRev = 0
	nextProp.ApprovedPatchSHA = ""
	nextProp.ApprovedBy = ""
	if mdPath, merr := e.writeProposalMarkdown(nextProp); merr != nil {
		return memory.ReflectResponse{}, fmt.Errorf("update proposal markdown: %w", merr)
	} else if mdPath != "" {
		payload["source_file"] = mdPath
	}

	res, err := e.handles.RW.ExecContext(ctx, `
		UPDATE proposals
		SET change_kind = ?, risk_class = ?, base_sha = ?, patch_rev = ?, patch_sha = ?, signature = ?,
		    summary = ?, rationale = ?, payload_json = ?, discussion_json = ?, status = 'pending',
		    revised_by = ?, authors_json = ?, approved_patch_rev = 0, approved_patch_sha = '', approved_by = ''
		WHERE proposal_id = ? AND patch_rev = ? AND status IN ('pending', 'contested')`,
		changeKind, riskClass, baseSHA, newRev, patchSHA, signature,
		summary, rationale, marshalJSONString(payload, "{}"), marshalJSONString(disc, "[]"),
		revisedBy, marshalJSONString(authors, "[]"), targetID, oldProp.PatchRev,
	)
	if err != nil {
		return memory.ReflectResponse{}, fmt.Errorf("supersede proposal: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return memory.ReflectResponse{}, fmt.Errorf("%w: cannot SUPERSEDE proposal %q: concurrent status or patch_rev change", memory.ErrConflict, targetID)
	}

	_ = e.logAudit(ctx, e.handles.RW, "proposal.supersede", "proposal", targetID, actor,
		map[string]any{"patch_rev": oldProp.PatchRev, "patch_sha": oldProp.PatchSHA, "status": oldProp.Status},
		map[string]any{"patch_rev": newRev, "patch_sha": patchSHA, "revised_by": revisedBy, "status": "pending"},
	)

	updated, err := e.getProposalByID(ctx, targetID)
	if err != nil {
		return memory.ReflectResponse{}, err
	}

	e.emitWatchEventBestEffort(ctx, memory.WatchEvent{
		Kind:          "proposal_updated",
		ProposalID:    updated.ProposalID,
		TargetRef:     updated.TargetRef,
		ChangeKind:    updated.ChangeKind,
		Actor:         actor,
		Summary:       updated.Summary,
		AdvisoryNotes: stringSliceFromAny(updated.Payload["advisory_notes"]),
	})

	resp := memory.ReflectResponse{
		Mode:     "propose",
		Status:   "recorded",
		Action:   "SUPERSEDE",
		Proposal: &updated,
		Meta:     e.attachConfigMeta(nil),
	}
	if rootID, _, ok := splitTargetRef(oldProp); ok {
		if r, rerr := e.getRootByID(ctx, rootID); rerr == nil && r.PromotionPolicy == "guardian" && isAdapterDefaultActor(actor) {
			resp.Meta["warning"] = fmt.Sprintf("proposal revised by adapter-default actor %q on guardian root %q will require human approval (governance.human_actors); pass an explicit worker identity (e.g. --actor worker-1 or sidera mcp --actor worker-1)", defaultActor(actor), r.RootID)
		}
	}
	return resp, nil
}

func (e *CoreEngine) getProposalByID(ctx context.Context, proposalID string) (memory.Proposal, error) {
	row := e.handles.RO.QueryRowContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE proposal_id = ?`, proposalID)
	p, err := scanProposal(row)
	if err != nil {
		return p, fmt.Errorf("load proposal %q: %w", proposalID, err)
	}
	return p, nil
}
