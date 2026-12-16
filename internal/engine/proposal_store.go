package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"gopkg.in/yaml.v3"
)

// proposalFrontmatter matches the 1:1 Markdown source-of-truth contract.
type proposalFrontmatter struct {
	ID               string   `yaml:"id"`
	Kind             string   `yaml:"kind"` // add | modify | delete (or classic proposal kind)
	RiskClass        string   `yaml:"risk_class,omitempty"`
	TargetPath       string   `yaml:"target_path,omitempty"`
	TargetRef        string   `yaml:"target_ref,omitempty"`
	RootID           string   `yaml:"root_id,omitempty"`
	Scope            string   `yaml:"scope,omitempty"`
	BaseSHA          string   `yaml:"base_sha,omitempty"`
	PatchRev         int      `yaml:"patch_rev,omitempty"`
	PatchSHA         string   `yaml:"patch_sha,omitempty"`
	Signature        string   `yaml:"signature,omitempty"`
	Summary          string   `yaml:"summary,omitempty"`
	SnapshotID       string   `yaml:"snapshot_id,omitempty"`
	Status           string   `yaml:"status,omitempty"`
	CreatedBy        string   `yaml:"created_by,omitempty"`
	RevisedBy        string   `yaml:"revised_by,omitempty"`
	Authors          []string `yaml:"authors,omitempty"`
	ApprovedPatchRev int      `yaml:"approved_patch_rev,omitempty"`
	ApprovedPatchSHA string   `yaml:"approved_patch_sha,omitempty"`
	ApprovedBy       string   `yaml:"approved_by,omitempty"`
	AppliedBy        string   `yaml:"applied_by,omitempty"`
	ResolvedAt       string   `yaml:"resolved_at,omitempty"`
	ResolvedBy       string   `yaml:"resolved_by,omitempty"`
	ResolutionNote   string   `yaml:"resolution_note,omitempty"`
	OpID             string   `yaml:"op_id,omitempty"`
	OpSeq            int64    `yaml:"op_seq,omitempty"`
	PrevOpID         string   `yaml:"prev_op_id,omitempty"`
	Created          string   `yaml:"created,omitempty"`
}

// fileSnapshotDisk is the portable snapshot mirror written to proposal_store/snapshots/
// so one-step revert survives a full local SQLite DB drop & rebuild.
// AppliedAt / AppliedBy are written ONLY after the apply transaction commits
// (Arch P1) so interrupted pre-apply mirrors can never be mistaken for applied snapshots.
type fileSnapshotDisk struct {
	SnapshotID    string `json:"snapshot_id"`
	ProposalID    string `json:"proposal_id"`
	PatchRev      int    `json:"patch_rev,omitempty"`
	PatchSHA      string `json:"patch_sha,omitempty"`
	RootID        string `json:"root_id"`
	RelPath       string `json:"rel_path"`
	Existed       bool   `json:"existed"`
	PreSHA        string `json:"pre_sha"`
	PostSHA       string `json:"post_sha"`
	PreContentB64 string `json:"pre_content_b64"`
	CreatedAt     string `json:"created_at"`
	AppliedAt     string `json:"applied_at,omitempty"`
	AppliedBy     string `json:"applied_by,omitempty"`
}

// appliedProposalBinding is the durable record stored under internal payload key
// "_applied_binding" binding an applied proposal to the exact revision, destination,
// post_sha, and snapshot_id that actually committed (Arch P1).
type appliedProposalBinding struct {
	SnapshotID string `json:"snapshot_id"`
	PatchRev   int    `json:"patch_rev"`
	PatchSHA   string `json:"patch_sha,omitempty"`
	RootID     string `json:"root_id"`
	RelPath    string `json:"rel_path"`
	PostSHA    string `json:"post_sha"`
	AppliedAt  string `json:"applied_at,omitempty"`
	AppliedBy  string `json:"applied_by,omitempty"`
}

const appliedBindingPayloadKey = "_applied_binding"

func extractAppliedBinding(payload map[string]any) (appliedProposalBinding, bool) {
	if len(payload) == 0 {
		return appliedProposalBinding{}, false
	}
	raw, ok := payload[appliedBindingPayloadKey]
	if !ok || raw == nil {
		return appliedProposalBinding{}, false
	}
	var b appliedProposalBinding
	switch v := raw.(type) {
	case appliedProposalBinding:
		b = v
	case *appliedProposalBinding:
		if v == nil {
			return appliedProposalBinding{}, false
		}
		b = *v
	default:
		enc, err := json.Marshal(v)
		if err != nil {
			return appliedProposalBinding{}, false
		}
		if err := json.Unmarshal(enc, &b); err != nil {
			return appliedProposalBinding{}, false
		}
	}
	b.SnapshotID = strings.TrimSpace(b.SnapshotID)
	b.RootID = strings.TrimSpace(b.RootID)
	b.RelPath = cleanRelPath(b.RelPath)
	if b.SnapshotID == "" || b.RootID == "" || b.RelPath == "" || b.RelPath == "." {
		return appliedProposalBinding{}, false
	}
	if b.PatchRev <= 0 {
		b.PatchRev = 1
	}
	return b, true
}

func withAppliedBinding(payload map[string]any, b appliedProposalBinding) map[string]any {
	out := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		out[k] = v
	}
	b.RelPath = cleanRelPath(b.RelPath)
	if b.PatchRev <= 0 {
		b.PatchRev = 1
	}
	out[appliedBindingPayloadKey] = b
	return out
}

var (
	safeFilePartRe   = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
	discussionLineRe = regexp.MustCompile(`^\[([^\]]*)\]\s+\(([^)]*)\):\s*(.*)$`)
)

// sanitizeFilePart converts an arbitrary identifier into a safe filename token.
// Already-clean <=80-byte tokens are returned verbatim; inputs that require
// character replacement or truncation receive a deterministic 8-hex-char SHA-256
// suffix so distinct inputs (e.g. "cl/456" vs "cl_456", or long shared prefixes)
// never collide on disk.
func sanitizeFilePart(s string) string {
	trimmed := strings.TrimSpace(s)
	out := safeFilePartRe.ReplaceAllString(trimmed, "_")
	out = strings.Trim(out, "._-")
	if out == "" {
		if trimmed == "" {
			return "unknown"
		}
		return "id_" + sha256Hex([]byte(trimmed))[:8]
	}
	if out == trimmed && len(out) <= 80 {
		return out
	}
	suffix := "_" + sha256Hex([]byte(trimmed))[:8]
	if len(out) > 80-len(suffix) {
		out = strings.TrimRight(out[:80-len(suffix)], "._-")
		if out == "" {
			out = "id"
		}
	}
	return out + suffix
}

func (e *CoreEngine) resolveProposalStoreDirs(overrideDir string) (base, propDir, snapDir string, enabled bool, err error) {
	dir := strings.TrimSpace(overrideDir)
	if dir == "" {
		dir = strings.TrimSpace(e.cfg.ProposalStore.Dir)
	}
	if dir == "" {
		return "", "", "", false, nil
	}
	base, err = config.ExpandPath(dir)
	if err != nil {
		return "", "", "", false, err
	}
	pSub := e.cfg.ProposalStore.ProposalsSubdir
	if pSub == "" {
		pSub = "proposals"
	}
	sSub := e.cfg.ProposalStore.SnapshotsSubdir
	if sSub == "" {
		sSub = "snapshots"
	}
	return base, filepath.Join(base, pSub), filepath.Join(base, sSub), true, nil
}

// canonicalPatchSHA computes a stable SHA-256 hex digest for a unified diff patch.
func canonicalPatchSHA(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	norm := strings.TrimRight(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") + "\n"
	return sha256Hex([]byte(norm))
}

// canonicalProposalPatchSHA binds the unified diff patch AND any exact-byte
// payload ("content_b64", used for non-UTF-8 or mixed-EOL normalization writes
// — #218) into a single stable SHA-256 digest. When contentB64 is empty it
// returns canonicalPatchSHA(raw) for complete compatibility with text diffs.
func canonicalProposalPatchSHA(raw, contentB64 string) string {
	b64 := strings.TrimSpace(contentB64)
	if b64 == "" {
		return canonicalPatchSHA(raw)
	}
	norm := ""
	if strings.TrimSpace(raw) != "" {
		norm = strings.TrimRight(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") + "\n"
	}
	return sha256Hex([]byte(norm + "\x00content_b64:" + b64))
}

// proposalStatusRank defines the monotonic lifecycle rank at the same patch_rev (#35):
// open (pending/contested/approved) < applied < reverted/rejected.
func proposalStatusRank(status string) int {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "contested":
		return 1
	case "approved":
		return 2
	case "rejected":
		return 3
	case "applied":
		return 4
	case "reverted":
		return 5
	default:
		return 0
	}
}

// canonicalTargetRefAndPath cleans the relative file portion of target_ref / target_path (#40).
func canonicalTargetRefAndPath(targetRef, targetPath string) (string, string) {
	tr := strings.TrimSpace(targetRef)
	tp := cleanRelPath(targetPath)
	if tp == "." {
		tp = ""
	}
	if parts := strings.SplitN(tr, ":", 2); len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[1]) != "" {
		rootID := strings.TrimSpace(parts[0])
		rel := cleanRelPath(parts[1])
		if rel != "" && rel != "." {
			tr = rootID + ":" + rel
			tp = rel
		}
	}
	return tr, tp
}

func extractExtraPayload(payload map[string]any) map[string]any {
	if len(payload) == 0 {
		return nil
	}
	contentB64, _ := stringField(payload, "content_b64")
	hasExactBytes := strings.TrimSpace(contentB64) != ""
	var extra map[string]any
	for k, v := range payload {
		if k == "patch" || k == "source_file" || strings.HasPrefix(k, "_") {
			continue
		}
		if k == "display_patch" && !hasExactBytes {
			continue
		}
		if extra == nil {
			extra = make(map[string]any)
		}
		extra[k] = v
	}
	if hasExactBytes {
		if patchStr, ok := stringField(payload, "patch"); ok && strings.TrimSpace(patchStr) != "" {
			if extra == nil {
				extra = make(map[string]any)
			}
			extra["display_patch"] = patchStr
		}
	}
	return extra
}

// renderProposalMarkdown serializes p into Sidera's canonical Markdown+YAML
// representation (shared by writeProposalMarkdown and safe disk-preserving
// root-adoption rewrites — #204, Arch P2b).
func renderProposalMarkdown(p memory.Proposal) ([]byte, error) {
	localRev := max(p.PatchRev, 1)
	fmKind := p.ChangeKind
	if fmKind == "" {
		fmKind = p.Kind
	}
	rootID := ""
	if parts := strings.SplitN(p.TargetRef, ":", 2); len(parts) == 2 {
		rootID = parts[0]
	}
	patchStr, _ := stringField(p.Payload, "patch")
	contentB64, _ := stringField(p.Payload, "content_b64")
	patchSHA := strings.TrimSpace(p.PatchSHA)
	if strings.TrimSpace(patchStr) != "" || strings.TrimSpace(contentB64) != "" {
		patchSHA = canonicalProposalPatchSHA(patchStr, contentB64)
	}
	opID, _ := stringField(p.Payload, "op_id")
	opSeq := int64FromPayload(p.Payload, "op_seq")
	prevOpID, _ := stringField(p.Payload, "prev_op_id")
	fm := proposalFrontmatter{
		ID:               p.ProposalID,
		Kind:             fmKind,
		RiskClass:        p.RiskClass,
		TargetPath:       p.TargetPath,
		TargetRef:        p.TargetRef,
		RootID:           rootID,
		Scope:            p.Scope,
		BaseSHA:          p.BaseSHA,
		PatchRev:         localRev,
		PatchSHA:         patchSHA,
		Signature:        p.Signature,
		Summary:          p.Summary,
		SnapshotID:       p.SnapshotID,
		Status:           p.Status,
		CreatedBy:        p.CreatedBy,
		RevisedBy:        p.RevisedBy,
		Authors:          collectProposalAuthors(p),
		ApprovedPatchRev: p.ApprovedPatchRev,
		ApprovedPatchSHA: p.ApprovedPatchSHA,
		ApprovedBy:       p.ApprovedBy,
		AppliedBy:        p.AppliedBy,
		ResolvedAt:       p.ResolvedAt,
		ResolvedBy:       p.ResolvedBy,
		ResolutionNote:   p.ResolutionNote,
		OpID:             opID,
		OpSeq:            opSeq,
		PrevOpID:         prevOpID,
		Created:          p.CreatedAt,
	}
	if fm.Signature == "" {
		fm.Signature = p.Summary
	}

	fmBytes, err := yaml.Marshal(fm)
	if err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString("---\n")
	b.Write(fmBytes)
	b.WriteString("---\n\n")
	b.WriteString("## Problem\n\n")
	if strings.TrimSpace(p.Rationale) != "" {
		b.WriteString(sanitizeRationaleForMarkdown(strings.TrimSpace(p.Rationale)))
	} else {
		b.WriteString(sanitizeRationaleForMarkdown(strings.TrimSpace(p.Summary)))
	}
	b.WriteString("\n\n")

	b.WriteString(fmt.Sprintf("## Patch (rev %d)\n\n", localRev))
	// #249 pt 1: When exact bytes are carried via content_b64 (e.g. non-UTF-8),
	// omit the display diff from ## Patch (storing it under ## Payload as
	// "display_patch" instead) so pre-0.5.0 binaries that do not understand
	// content_b64 cleanly refuse approval rather than writing lossy UTF-8 bytes.
	if strings.TrimSpace(contentB64) != "" {
		b.WriteString("_(exact-byte content_b64 payload; requires Sidera >= 0.5.0)_\n\n")
	} else if strings.TrimSpace(patchStr) != "" {
		patchBody := strings.TrimSuffix(strings.ReplaceAll(patchStr, "\r\n", "\n"), "\n")
		fence := fenceForBlock(patchBody)
		b.WriteString(fence + "diff\n")
		b.WriteString(patchBody)
		b.WriteString("\n" + fence + "\n\n")
	} else {
		b.WriteString("_(no patch body)_\n\n")
	}

	// #47: Serialize non-patch structured payload keys (keep_id, supersede_ids, content, etc.).
	if extra := extractExtraPayload(p.Payload); len(extra) > 0 {
		if extraBytes, jerr := json.MarshalIndent(extra, "", "  "); jerr == nil {
			extraStr := string(extraBytes)
			fence := fenceForBlock(extraStr)
			b.WriteString("## Payload\n\n")
			b.WriteString(fence + "json\n")
			b.WriteString(extraStr)
			b.WriteString("\n" + fence + "\n\n")
		}
	}

	b.WriteString("## Discussion\n\n")
	for _, note := range p.Discussion {
		bodyLine := strings.ReplaceAll(strings.ReplaceAll(note.Body, "\r\n", " "), "\n", " ")
		actorLine := strings.ReplaceAll(strings.ReplaceAll(note.Actor, "\r\n", " "), "\n", " ")
		b.WriteString(fmt.Sprintf("- [%s] (%s): %s\n", note.Timestamp, actorLine, bodyLine))
	}
	return []byte(b.String()), nil
}

// countProposalsUnderDir returns the number of rows in proposals whose
// payload.source_file lies under propDir.
func (e *CoreEngine) countProposalsUnderDir(ctx context.Context, propDir string) int {
	if e.handles == nil || e.handles.RO == nil || strings.TrimSpace(propDir) == "" {
		return 0
	}
	rows, err := e.handles.RO.QueryContext(ctx, `SELECT payload_json FROM proposals`)
	if err != nil {
		return 0
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var pJSON string
		if rows.Scan(&pJSON) != nil {
			continue
		}
		if sf, ok := stringField(unmarshalMap(pJSON), "source_file"); ok {
			if isUnderDir(propDir, filepath.Clean(sf)) {
				count++
			}
		}
	}
	return count
}

const (
	proposalStoreMarkerFile = ".sidera-store.json"
	proposalStoreIDMetaKey  = "proposal_store_id"
)

type proposalStoreMarker struct {
	Schema    int    `json:"schema"`
	StoreID   string `json:"store_id"`
	CreatedAt string `json:"created_at"`
}

func (e *CoreEngine) resolveStoreBaseDirForPropDir(propDir string) string {
	cleanProp := filepath.Clean(propDir)
	pSub := strings.TrimSpace(e.cfg.ProposalStore.ProposalsSubdir)
	if pSub == "" {
		pSub = "proposals"
	}
	subClean := filepath.Clean(pSub)
	if subClean != "." && subClean != string(filepath.Separator) && !filepath.IsAbs(subClean) {
		subParts := strings.Split(filepath.ToSlash(subClean), "/")
		propParts := strings.Split(filepath.ToSlash(cleanProp), "/")
		if len(propParts) > len(subParts) {
			match := true
			for i := range subParts {
				if propParts[len(propParts)-len(subParts)+i] != subParts[i] {
					match = false
					break
				}
			}
			if match {
				base := filepath.FromSlash(strings.Join(propParts[:len(propParts)-len(subParts)], "/"))
				if base == "" && filepath.IsAbs(cleanProp) {
					base = string(filepath.Separator)
				}
				return filepath.Clean(base)
			}
		}
	}
	return filepath.Dir(cleanProp)
}

func readProposalStoreMarker(baseDir string) (proposalStoreMarker, bool, error) {
	if strings.TrimSpace(baseDir) == "" {
		return proposalStoreMarker{}, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(baseDir, proposalStoreMarkerFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return proposalStoreMarker{}, false, nil
		}
		return proposalStoreMarker{}, false, err
	}
	var m proposalStoreMarker
	if err := json.Unmarshal(raw, &m); err != nil || strings.TrimSpace(m.StoreID) == "" {
		return proposalStoreMarker{}, false, fmt.Errorf("malformed %s in %q", proposalStoreMarkerFile, baseDir)
	}
	return m, true, nil
}

func (e *CoreEngine) loadRecordedStoreID(ctx context.Context, baseDir string) string {
	if e.handles == nil || e.handles.RO == nil || strings.TrimSpace(baseDir) == "" {
		return ""
	}
	var raw string
	if err := e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, proposalStoreIDMetaKey).Scan(&raw); err != nil {
		return ""
	}
	var m map[string]string
	if json.Unmarshal([]byte(raw), &m) != nil {
		return ""
	}
	return strings.TrimSpace(m[filepath.Clean(baseDir)])
}

func (e *CoreEngine) recordStoreID(ctx context.Context, baseDir, storeID string) {
	if e.handles == nil || e.handles.RW == nil || strings.TrimSpace(baseDir) == "" || strings.TrimSpace(storeID) == "" {
		return
	}
	cleanBase := filepath.Clean(baseDir)
	m := make(map[string]string)
	var raw string
	if err := e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, proposalStoreIDMetaKey).Scan(&raw); err == nil {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	if m[cleanBase] == storeID {
		return
	}
	m[cleanBase] = storeID
	data, err := json.Marshal(m)
	if err != nil {
		return
	}
	_, _ = e.handles.RW.ExecContext(ctx, `
		INSERT INTO sidera_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		proposalStoreIDMetaKey, string(data),
	)
}

// createProposalStoreMarkerAtomic writes a complete, fsynced temp file and
// links it atomically into <baseDir>/.sidera-store.json using os.Link (falling
// back to a dir-locked rename only on filesystems without hardlinks) so no
// reader can EVER observe an empty or half-written marker and concurrent
// creators always converge on a single winner (#226 pt 1).
func (e *CoreEngine) createProposalStoreMarkerAtomic(ctx context.Context, baseDir, storeID string) (string, error) {
	if err := fsutil.EnsureDir(baseDir, 0o755); err != nil {
		return "", fmt.Errorf("create proposal_store dir %q: %w", baseDir, err)
	}
	m := proposalStoreMarker{
		Schema:    1,
		StoreID:   storeID,
		CreatedAt: e.nowRFC3339(),
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')

	markerPath := filepath.Join(baseDir, proposalStoreMarkerFile)
	tmpFile, err := os.CreateTemp(baseDir, ".sidera-tmp-marker-*.json")
	if err != nil {
		return "", fmt.Errorf("create temp store marker in %q: %w", baseDir, err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("write temp store marker: %w", err)
	}
	if err := tmpFile.Chmod(0o644); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("chmod temp store marker: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("sync temp store marker: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close temp store marker: %w", err)
	}

	if err := os.Link(tmpPath, markerPath); err == nil {
		return storeID, nil
	} else if errors.Is(err, os.ErrExist) {
		existing, ok, rerr := readProposalStoreMarker(baseDir)
		if rerr != nil {
			return "", fmt.Errorf("%w: %v", memory.ErrConflict, rerr)
		}
		if !ok {
			return "", fmt.Errorf("%w: %s disappeared after link race in %q", memory.ErrConflict, proposalStoreMarkerFile, baseDir)
		}
		return existing.StoreID, nil
	} else {
		// Filesystem without hardlink support (e.g. FAT/SMB): serialize via dir lock + atomic rename.
		unlock, lerr := fsutil.AcquireDirLock(ctx, filepath.Join(baseDir, ".locks", "store-marker.lockdir"), "store-marker", 15*time.Second)
		if lerr != nil {
			return "", fmt.Errorf("lock store marker in %q: %w", baseDir, lerr)
		}
		defer func() { _ = unlock() }()
		if existing, ok, rerr := readProposalStoreMarker(baseDir); rerr != nil {
			return "", fmt.Errorf("%w: %v", memory.ErrConflict, rerr)
		} else if ok {
			return existing.StoreID, nil
		}
		if rerr := os.Rename(tmpPath, markerPath); rerr != nil {
			return "", fmt.Errorf("install store marker %q: %w", markerPath, rerr)
		}
		return storeID, nil
	}
}

// ensureProposalStoreMarker ensures <baseDir>/.sidera-store.json exists on an
// initialized store and records its store_id in local sidera_meta, strictly
// refusing malformed markers, mismatched store IDs, or absent markers when this
// DB already recorded a store_id (#226).
func (e *CoreEngine) ensureProposalStoreMarker(ctx context.Context, baseDir string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", nil
	}
	expectedID := e.loadRecordedStoreID(ctx, baseDir)
	m, ok, err := readProposalStoreMarker(baseDir)
	if err != nil {
		return "", fmt.Errorf("%w: proposal_store unavailable: %v (run 'sidera discover --repair-store-marker --actor <actor>' to repair a damaged marker)", memory.ErrConflict, err)
	}
	if ok {
		if expectedID != "" && m.StoreID != expectedID {
			return "", fmt.Errorf("%w: proposal_store identity mismatch at %q (expected store_id %q, found %q; if this store was intentionally restored, run 'sidera discover --repair-store-marker --actor <actor>')", memory.ErrConflict, baseDir, expectedID, m.StoreID)
		}
		e.recordStoreID(ctx, baseDir, m.StoreID)
		return m.StoreID, nil
	}
	if expectedID != "" {
		return "", fmt.Errorf("%w: proposal_store unavailable: marker %s is missing in %q for previously observed store %q (remount the store, or run 'sidera discover --repair-store-marker --actor <actor>' if the marker file was lost)", memory.ErrConflict, proposalStoreMarkerFile, baseDir, expectedID)
	}
	winnerID, cerr := e.createProposalStoreMarkerAtomic(ctx, baseDir, e.newID("store"))
	if cerr != nil {
		return "", cerr
	}
	e.recordStoreID(ctx, baseDir, winnerID)
	return winnerID, nil
}

// validateProposalStoreMarkerHard enforces the strict marker invariants that
// MUST fail closed everywhere — including sync_proposals, dry-run, and revert:
//   - Malformed/unreadable marker is always an error (#226 pt 3).
//   - Mismatched store_id against recorded ID is always an error (#226 pt 4).
//   - Absent marker while proposals/ is present and this DB already recorded an
//     ID is always an error (#226 pt 2).
func (e *CoreEngine) validateProposalStoreMarkerHard(ctx context.Context, baseDir, propDir string) error {
	if strings.TrimSpace(baseDir) == "" {
		return nil
	}
	expectedID := e.loadRecordedStoreID(ctx, baseDir)
	m, ok, err := readProposalStoreMarker(baseDir)
	if err != nil {
		return fmt.Errorf("%w: proposal_store unavailable: %v (run 'sidera discover --repair-store-marker --actor <actor>' to repair a damaged marker)", memory.ErrConflict, err)
	}
	if ok {
		if expectedID != "" && m.StoreID != expectedID {
			return fmt.Errorf("%w: proposal_store identity mismatch at %q (expected store_id %q, found %q; if this store was intentionally restored, run 'sidera discover --repair-store-marker --actor <actor>')", memory.ErrConflict, baseDir, expectedID, m.StoreID)
		}
		return nil
	}
	if expectedID != "" {
		if fi, serr := os.Stat(propDir); serr == nil && fi.IsDir() {
			return fmt.Errorf("%w: proposal_store unavailable: marker %s is missing in %q for previously observed store %q (remount the store, or run 'sidera discover --repair-store-marker --actor <actor>' if the marker file was lost)", memory.ErrConflict, proposalStoreMarkerFile, baseDir, expectedID)
		}
	}
	return nil
}

// checkProposalStoreAvailable enforces the single unified store-availability
// and marker-identity rule across all readers and writers (#208, #226):
//  1. Malformed/unreadable .sidera-store.json -> refused everywhere.
//  2. Mismatched store_id vs recorded ID -> refused everywhere.
//  3. Missing .sidera-store.json when this DB already recorded an ID -> refused everywhere.
//  4. Missing proposals/ dir when local DB tracks >=1 proposal -> refused everywhere.
func (e *CoreEngine) checkProposalStoreAvailable(ctx context.Context, propDir string) error {
	if strings.TrimSpace(propDir) == "" {
		return nil
	}
	baseDir := e.resolveStoreBaseDirForPropDir(propDir)
	return e.checkProposalStoreAvailableAt(ctx, baseDir, propDir)
}

func (e *CoreEngine) checkProposalStoreAvailableAt(ctx context.Context, baseDir, propDir string) error {
	if strings.TrimSpace(propDir) == "" {
		return nil
	}
	expectedID := e.loadRecordedStoreID(ctx, baseDir)
	m, markerOK, markerErr := readProposalStoreMarker(baseDir)
	if markerErr != nil {
		return fmt.Errorf("%w: proposal_store unavailable: %v (run 'sidera discover --repair-store-marker --actor <actor>' to repair a damaged marker)", memory.ErrConflict, markerErr)
	}
	if markerOK && expectedID != "" && m.StoreID != expectedID {
		return fmt.Errorf("%w: proposal_store identity mismatch at %q (expected store_id %q, found %q; if this store was intentionally restored, run 'sidera discover --repair-store-marker --actor <actor>')", memory.ErrConflict, baseDir, expectedID, m.StoreID)
	}
	if !markerOK && expectedID != "" {
		return fmt.Errorf("%w: proposal_store unavailable: marker %s is missing in %q for previously observed store %q (remount the store, or run 'sidera discover --repair-store-marker --actor <actor>' if the marker file was lost)", memory.ErrConflict, proposalStoreMarkerFile, baseDir, expectedID)
	}

	fi, err := os.Stat(propDir)
	if err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%w: proposal_store %q is not a directory", memory.ErrConflict, propDir)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat proposals dir %q: %w", propDir, err)
	}
	if tracked := e.countProposalsUnderDir(ctx, propDir); tracked > 0 {
		return fmt.Errorf("%w: proposal_store unavailable: directory %q is missing while local DB tracks %d proposal(s) from it (remount the store, or recreate an empty %q directory if the store was intentionally cleared)", memory.ErrConflict, propDir, tracked, propDir)
	}
	return nil
}

// checkPathUnderStoreAvailable guards auxiliary writes (curation.yaml, manifest.json)
// whose configured path lies inside proposal_store.dir so writing them never
// recreates an unmounted store directory (#228).
func (e *CoreEngine) checkPathUnderStoreAvailable(ctx context.Context, targetPath string) error {
	if strings.TrimSpace(targetPath) == "" {
		return nil
	}
	base, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled || base == "" {
		return nil
	}
	absTarget, err := filepath.Abs(filepath.Clean(targetPath))
	if err != nil {
		return nil
	}
	absBase, err := filepath.Abs(filepath.Clean(base))
	if err != nil {
		return nil
	}
	if absTarget == absBase || isUnderDir(absBase, absTarget) {
		return e.checkProposalStoreAvailableAt(ctx, base, propDir)
	}
	return nil
}

// discoverRepairStoreMarker implements the explicit operator recovery command
// (`sidera discover --repair-store-marker`, #226 pt 5):
//   - If a valid .sidera-store.json exists on disk (e.g. an intentionally
//     restored backup store with a different store_id), binds this DB to that ID.
//   - If .sidera-store.json is missing or malformed, recreates it atomically
//     reusing this DB's recorded store_id when known (so peer machines stay in
//     sync) or generating a fresh store_id when unknown.
func (e *CoreEngine) discoverRepairStoreMarker(ctx context.Context, req memory.DiscoverRequest) (memory.DiscoverResponse, error) {
	if !e.isCurationAuthorized(req.Actor) {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: repair_store_marker requires a configured human, guardian/maintenance, or admin actor (pass --actor)", memory.ErrForbidden)
	}
	if e.handles == nil || e.handles.RW == nil {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: engine is opened read-only", memory.ErrForbidden)
	}
	base, propDir, _, enabled, err := e.resolveProposalStoreDirs(req.ProposalStoreDir)
	if err != nil {
		return memory.DiscoverResponse{}, err
	}
	if !enabled || base == "" {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: proposal_store.dir is not configured", memory.ErrInvalidInput)
	}
	fi, serr := os.Stat(base)
	if serr != nil || !fi.IsDir() {
		return memory.DiscoverResponse{}, fmt.Errorf("%w: proposal_store base directory %q does not exist or is not a directory", memory.ErrConflict, base)
	}

	prevRecorded := e.loadRecordedStoreID(ctx, base)
	m, ok, merr := readProposalStoreMarker(base)
	action := ""
	finalID := ""
	warning := ""
	if merr == nil && ok {
		// Valid marker on disk: bind this DB to its store_id (intentional restore/swap).
		finalID = m.StoreID
		e.recordStoreID(ctx, base, finalID)
		if prevRecorded == finalID {
			action = "verified_existing_marker"
		} else {
			action = "accepted_disk_store_id"
		}
	} else {
		// #248 pt 3: Refuse creating a fresh marker on an empty directory (e.g.
		// an unmounted mountpoint) unless --force is explicitly passed.
		if merr == nil && !ok && !req.Force {
			entries, rerr := os.ReadDir(base)
			if rerr == nil && len(entries) == 0 {
				return memory.DiscoverResponse{}, fmt.Errorf("%w: proposal_store directory %q is empty (may be an unmounted mountpoint); remount the store first or pass --force to initialize a marker", memory.ErrConflict, base)
			}
		}
		// Missing or malformed marker: replace atomically with recorded ID (or fresh ID).
		targetID := prevRecorded
		if targetID == "" {
			targetID = e.newID("store")
			warning = "this DB had no previously recorded store_id and generated a new store_id; every other DB sharing this store must run 'sidera discover --repair-store-marker --actor <actor>' to bind to the new ID"
		}
		if merr != nil {
			// Overwrite malformed marker atomically via temp+rename.
			nm := proposalStoreMarker{Schema: 1, StoreID: targetID, CreatedAt: e.nowRFC3339()}
			data, jerr := json.MarshalIndent(nm, "", "  ")
			if jerr != nil {
				return memory.DiscoverResponse{}, jerr
			}
			if werr := atomicWriteFile(filepath.Join(base, proposalStoreMarkerFile), append(data, '\n'), 0o644); werr != nil {
				return memory.DiscoverResponse{}, fmt.Errorf("rewrite store marker: %w", werr)
			}
			finalID = targetID
			action = "repaired_malformed_marker"
		} else {
			cid, cerr := e.createProposalStoreMarkerAtomic(ctx, base, targetID)
			if cerr != nil {
				return memory.DiscoverResponse{}, cerr
			}
			finalID = cid
			action = "created_missing_marker"
		}
		e.recordStoreID(ctx, base, finalID)
	}

	// #248 pt 3: Whenever binding this DB to a different store_id (e.g. a
	// restored backup store), invalidate proposal_sync_cache so files with the
	// same mtime/size/inode are re-ingested cleanly on the next sync.
	if finalID != prevRecorded && propDir != "" {
		_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, proposalSyncCacheMetaKey(propDir))
	}

	_ = e.logAudit(ctx, e.handles.RW, "store.repair_marker", "proposal_store", base, defaultActor(req.Actor),
		map[string]any{"previous_store_id": prevRecorded},
		map[string]any{"store_id": finalID, "action": action},
	)
	metaOut := map[string]any{
		"store_dir":         base,
		"store_id":          finalID,
		"previous_store_id": prevRecorded,
		"action":            action,
	}
	if warning != "" {
		metaOut["warning"] = warning
	}
	return memory.DiscoverResponse{
		Status: "ok",
		Meta:   metaOut,
	}, nil
}

// writeProposalMarkdown writes/updates proposals/<id>.md atomically when proposal_store is configured,
// enforcing CAS against higher disk patch_rev or higher monotonic status rank (#32).
func (e *CoreEngine) writeProposalMarkdown(p memory.Proposal) (string, error) {
	base, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", err
	}
	if err := e.checkProposalStoreAvailableAt(context.Background(), base, propDir); err != nil {
		return "", err
	}
	if err := fsutil.EnsureDir(propDir, 0o755); err != nil {
		return "", fmt.Errorf("create proposals dir: %w", err)
	}
	if _, merr := e.ensureProposalStoreMarker(context.Background(), base); merr != nil {
		return "", merr
	}

	dest := filepath.Join(propDir, sanitizeFilePart(p.ProposalID)+".md")
	localRev := max(p.PatchRev, 1)

	// #32: CAS check against existing disk file so a stale DB never overwrites
	// a newer SUPERSEDE or terminal transition written by another process/host.
	if existingRaw, rerr := os.ReadFile(dest); rerr == nil {
		fmRaw, _ := splitMarkdownFrontmatter(string(existingRaw))
		if fmRaw != "" {
			var diskFM proposalFrontmatter
			if uerr := yaml.Unmarshal([]byte(fmRaw), &diskFM); uerr != nil {
				return "", fmt.Errorf("refusing to overwrite malformed proposal file %q: %w", dest, uerr)
			}
			diskRev := max(diskFM.PatchRev, 1)
			localAppliedOrReverted := p.Status == "applied" || p.Status == "reverted"
			diskAppliedOrReverted := diskFM.Status == "applied" || diskFM.Status == "reverted"
			if localAppliedOrReverted && !diskAppliedOrReverted {
				// #258 pt 2: An already-committed applied/reverted disk mutation ALWAYS
				// dominates an unapplied disk status (pending/contested/approved/rejected),
				// even if another machine bumped patch_rev while write-back was pending.
				// Bump rendered (and local DB) patch_rev to max(localRev, diskRev) so
				// every peer converges cleanly to applied/reverted matching disk!
				if diskRev > localRev {
					p.PatchRev = diskRev
					if e.handles != nil && e.handles.RW != nil {
						_, _ = e.handles.RW.ExecContext(context.Background(), `UPDATE proposals SET patch_rev = ? WHERE proposal_id = ?`, diskRev, p.ProposalID)
					}
				}
			} else {
				if diskRev > localRev {
					return "", fmt.Errorf("refusing to overwrite %q: disk patch_rev %d > local patch_rev %d", dest, diskRev, localRev)
				}
				if diskRev == localRev && proposalStatusRank(diskFM.Status) > proposalStatusRank(p.Status) {
					return "", fmt.Errorf("refusing to downgrade %q status from %q to %q at rev %d", dest, diskFM.Status, p.Status, localRev)
				}
			}
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "", fmt.Errorf("read existing proposal file %q before write: %w", dest, rerr)
	}

	rendered, err := renderProposalMarkdown(p)
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(dest, rendered, 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

// pendingRootAdoption records a committed local root_id adoption whose shared
// proposal_store snapshot mirrors and proposal Markdown files still need to be
// published (Arch P2a, #204, Arch P2b). Stored in sidera_meta so store outages
// are retried automatically on later Open / sync_proposals runs.
type pendingRootAdoption struct {
	ID          string   `json:"id,omitempty"`
	OldID       string   `json:"old_id"`
	NewID       string   `json:"new_id"`
	ProposalIDs []string `json:"proposal_ids,omitempty"`
	CreatedAt   string   `json:"created_at"`
}

func (p pendingRootAdoption) ackKey() string {
	if strings.TrimSpace(p.ID) != "" {
		return "id:" + p.ID
	}
	return "legacy:" + p.OldID + "\x00" + p.NewID + "\x00" + p.CreatedAt
}

const pendingRootAdoptionsMetaKey = "pending_root_adoptions"

func (e *CoreEngine) listPendingRootAdoptions(ctx context.Context) []pendingRootAdoption {
	var raw string
	if err := e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingRootAdoptionsMetaKey).Scan(&raw); err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []pendingRootAdoption
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func enqueuePendingRootAdoptionTx(ctx context.Context, tx *sql.Tx, entry pendingRootAdoption) error {
	var existing []pendingRootAdoption
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingRootAdoptionsMetaKey).Scan(&raw); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &existing)
	}
	existing = append(existing, entry)
	data, err := json.Marshal(existing)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingRootAdoptionsMetaKey, string(data))
	return err
}

// ackPendingRootAdoptions removes ONLY the completed transition keys from the
// latest sidera_meta queue inside a short RW transaction so entries enqueued
// concurrently while disk I/O ran are never discarded (Arch P2 #2).
func (e *CoreEngine) ackPendingRootAdoptions(ctx context.Context, completedKeys map[string]bool) error {
	if e.handles == nil || e.handles.RW == nil || len(completedKeys) == 0 {
		return nil
	}
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var current []pendingRootAdoption
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, pendingRootAdoptionsMetaKey).Scan(&raw); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &current)
	}
	var remaining []pendingRootAdoption
	for _, item := range current {
		if completedKeys[item.ackKey()] {
			continue
		}
		remaining = append(remaining, item)
	}
	if len(remaining) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, pendingRootAdoptionsMetaKey); err != nil {
			return err
		}
	} else {
		data, err := json.Marshal(remaining)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, pendingRootAdoptionsMetaKey, string(data)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// rewriteFrontmatterLineScalar rewrites a single top-level YAML scalar line
// (`key: value`) by applying transform to its decoded scalar value, preserving
// key formatting, quoting style, trailing `# comment`, and line ending.
func matchFrontmatterKeyColon(body, key string) (prefix, rest string, ok bool) {
	candidates := []string{key, `"` + key + `"`, `'` + key + `'`}
	for _, cand := range candidates {
		if !strings.HasPrefix(body, cand) {
			continue
		}
		after := body[len(cand):]
		i := 0
		for i < len(after) && (after[i] == ' ' || after[i] == '\t') {
			i++
		}
		if i < len(after) && after[i] == ':' {
			return body[:len(cand)+i+1], after[i+1:], true
		}
	}
	return "", "", false
}

func rewriteFrontmatterLineScalar(line, key string, transform func(val string) (string, bool)) (string, bool) {
	eol := ""
	body := line
	if strings.HasSuffix(body, "\r\n") {
		eol = "\r\n"
		body = strings.TrimSuffix(body, "\r\n")
	} else if strings.HasSuffix(body, "\n") {
		eol = "\n"
		body = strings.TrimSuffix(body, "\n")
	}
	prefix, rest, ok := matchFrontmatterKeyColon(body, key)
	if !ok {
		return line, false
	}
	// Preserve exact whitespace between ":" and the value token.
	wsLen := 0
	for wsLen < len(rest) && (rest[wsLen] == ' ' || rest[wsLen] == '\t') {
		wsLen++
	}
	ws := rest[:wsLen]
	valAndComment := rest[wsLen:]
	if valAndComment == "" {
		return line, false
	}
	// Multi-line block scalar indicators (|, >) are handled by the yaml.Node fallback.
	if valAndComment[0] == '|' || valAndComment[0] == '>' {
		return line, false
	}

	// Parse the single line as a YAML mapping to extract the exact scalar string.
	var parsed map[string]string
	if err := yaml.Unmarshal([]byte(body), &parsed); err != nil {
		return line, false
	}
	oldVal, ok := parsed[key]
	if !ok {
		return line, false
	}
	newVal, changed := transform(oldVal)
	if !changed || newVal == oldVal {
		return line, false
	}

	// Split optional trailing comment while respecting single/double quotes.
	comment := ""
	quote := byte(0)
	if valAndComment[0] == '"' || valAndComment[0] == '\'' {
		quote = valAndComment[0]
		endIdx := -1
		for i := 1; i < len(valAndComment); i++ {
			if quote == '"' && valAndComment[i] == '\\' && i+1 < len(valAndComment) {
				i++
				continue
			}
			if quote == '\'' && valAndComment[i] == '\'' && i+1 < len(valAndComment) && valAndComment[i+1] == '\'' {
				i++
				continue
			}
			if valAndComment[i] == quote {
				endIdx = i
				break
			}
		}
		if endIdx > 0 {
			comment = valAndComment[endIdx+1:]
		}
	} else {
		if idx := strings.Index(valAndComment, " #"); idx >= 0 {
			comment = valAndComment[idx:]
		} else if idx := strings.Index(valAndComment, "\t#"); idx >= 0 {
			comment = valAndComment[idx:]
		}
	}

	var encoded string
	switch quote {
	case '"':
		encoded = strconv.Quote(newVal)
	case '\'':
		encoded = "'" + strings.ReplaceAll(newVal, "'", "''") + "'"
	default:
		// Use yaml.Marshal to safely quote only if newVal requires quoting.
		if b, merr := yaml.Marshal(newVal); merr == nil {
			encoded = strings.TrimRight(string(b), "\r\n")
		} else {
			encoded = strconv.Quote(newVal)
		}
	}
	if ws == "" {
		ws = " "
	}
	return prefix + ws + encoded + comment + eol, true
}

func rewriteFrontmatterYAMLNodeRootID(fmBlock, oldRootID, newRootID string) (string, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(fmBlock), &doc); err != nil || len(doc.Content) == 0 {
		return "", false
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return "", false
	}
	oldPrefix := oldRootID + ":"
	newPrefix := newRootID + ":"
	changed := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i]
		v := root.Content[i+1]
		if k.Kind != yaml.ScalarNode || v.Kind != yaml.ScalarNode {
			continue
		}
		switch k.Value {
		case "target_ref":
			if strings.HasPrefix(v.Value, oldPrefix) {
				v.Value = newPrefix + strings.TrimPrefix(v.Value, oldPrefix)
				v.Style = 0
				changed = true
			}
		case "root_id":
			if v.Value == oldRootID {
				v.Value = newRootID
				v.Style = 0
				changed = true
			}
		}
	}
	if !changed {
		return "", false
	}
	outBytes, err := yaml.Marshal(root)
	if err != nil {
		return "", false
	}
	return string(outBytes), true
}

// rewriteProposalFrontmatterRootID updates target_ref (oldRootID: -> newRootID:)
// and root_id (oldRootID -> newRootID) inside a proposal file's YAML frontmatter
// while preserving unknown frontmatter keys, YAML comments, and the Markdown
// body byte-for-byte (Arch P2 #3, #228). Handles quoted keys, spaces before
// colons, multi-line YAML values, and closing "--- " lines with trailing space.
func rewriteProposalFrontmatterRootID(raw []byte, oldRootID, newRootID string) ([]byte, bool) {
	s := string(raw)
	firstNL := strings.IndexByte(s, '\n')
	if firstNL < 0 {
		return nil, false
	}
	openTrim := strings.TrimRight(s[:firstNL], "\r \t")
	if openTrim != "---" {
		return nil, false
	}
	openerLen := firstNL + 1

	// Find the closing "---" line in the frontmatter block (allowing trailing horizontal whitespace).
	pos := openerLen
	fmEnd := -1
	for pos < len(s) {
		lineEnd := strings.IndexByte(s[pos:], '\n')
		var line string
		var nextPos int
		if lineEnd < 0 {
			line = s[pos:]
			nextPos = len(s)
		} else {
			line = s[pos : pos+lineEnd+1]
			nextPos = pos + lineEnd + 1
		}
		trimmed := strings.TrimRight(line, "\r\n \t")
		if trimmed == "---" {
			fmEnd = pos
			break
		}
		pos = nextPos
	}
	if fmEnd < 0 {
		return nil, false
	}

	opener := s[:openerLen]
	fmBlock := s[openerLen:fmEnd]
	tail := s[fmEnd:] // closing "---" and the entire Markdown body byte-for-byte

	oldPrefix := oldRootID + ":"
	newPrefix := newRootID + ":"

	// Check via YAML whether target_ref and/or root_id actually need rewriting.
	var parsedFM struct {
		TargetRef string `yaml:"target_ref"`
		RootID    string `yaml:"root_id"`
	}
	needTargetRef := false
	needRootID := false
	if yaml.Unmarshal([]byte(fmBlock), &parsedFM) == nil {
		needTargetRef = strings.HasPrefix(parsedFM.TargetRef, oldPrefix)
		needRootID = parsedFM.RootID == oldRootID
	}

	var out strings.Builder
	out.Grow(len(s) + 16)
	out.WriteString(opener)

	changed := false
	rewroteTargetRef := false
	rewroteRootID := false
	p := 0
	for p < len(fmBlock) {
		nl := strings.IndexByte(fmBlock[p:], '\n')
		var line string
		if nl < 0 {
			line = fmBlock[p:]
			p = len(fmBlock)
		} else {
			line = fmBlock[p : p+nl+1]
			p += nl + 1
		}
		if updated, ok := rewriteFrontmatterLineScalar(line, "target_ref", func(val string) (string, bool) {
			if strings.HasPrefix(val, oldPrefix) {
				return newPrefix + strings.TrimPrefix(val, oldPrefix), true
			}
			return val, false
		}); ok {
			out.WriteString(updated)
			changed = true
			rewroteTargetRef = true
			continue
		}
		if updated, ok := rewriteFrontmatterLineScalar(line, "root_id", func(val string) (string, bool) {
			if val == oldRootID {
				return newRootID, true
			}
			return val, false
		}); ok {
			out.WriteString(updated)
			changed = true
			rewroteRootID = true
			continue
		}
		out.WriteString(line)
	}

	// If YAML shows a key still needed rewriting (e.g. multi-line scalar value),
	// fall back to a comment-preserving yaml.Node rewrite of the frontmatter block.
	if (needTargetRef && !rewroteTargetRef) || (needRootID && !rewroteRootID) {
		if nodeFM, ok := rewriteFrontmatterYAMLNodeRootID(fmBlock, oldRootID, newRootID); ok {
			return []byte(opener + nodeFM + tail), true
		}
	}

	if !changed {
		return nil, false
	}
	out.WriteString(tail)
	return []byte(out.String()), true
}

// flushPendingRootAdoptions publishes any pending root_id adoptions to the
// shared proposal_store (snapshot mirrors + proposal Markdown files), preserving
// hand-written Markdown, unknown frontmatter keys, comments, discussion notes,
// and approvals byte-for-byte (#204, #207, #208, Arch P2 #1/#2/#3). Entries
// that fail (e.g. while the store is offline, an empty mountpoint, or unwritable)
// remain queued in sidera_meta and emit warnings until a later Open or
// sync_proposals succeeds.
func (e *CoreEngine) flushPendingRootAdoptions(ctx context.Context, overrideDir string) (flushed int, warnings []string) {
	if e.handles == nil || e.handles.RW == nil {
		return 0, nil
	}
	pending := e.listPendingRootAdoptions(ctx)
	if len(pending) == 0 {
		return 0, nil
	}
	base, propDir, snapDir, enabled, err := e.resolveProposalStoreDirs(overrideDir)
	if err != nil {
		return 0, []string{fmt.Sprintf("pending root adoption publication failed: %v", err)}
	}
	if !enabled {
		return 0, nil
	}

	// #208 & Arch P2 #1/#3: Require positive proof that the expected shared store
	// is actually mounted and readable BEFORE acknowledging ANY root adoption —
	// even on a host with zero locally cached proposals! An empty directory at
	// baseDir (missing both .sidera-store.json and proposals/) must NEVER ack.
	fi, statErr := os.Stat(base)
	if statErr != nil || !fi.IsDir() {
		for _, entry := range pending {
			warnings = append(warnings, fmt.Sprintf("pending root adoption publication (%s -> %s): proposal_store %q unavailable (%v); will retry when store is reachable", entry.OldID, entry.NewID, base, statErr))
		}
		return 0, warnings
	}
	if err := e.checkProposalStoreAvailableAt(ctx, base, propDir); err != nil {
		for _, entry := range pending {
			warnings = append(warnings, fmt.Sprintf("pending root adoption publication (%s -> %s): %v; will retry when store is reachable", entry.OldID, entry.NewID, err))
		}
		return 0, warnings
	}
	marker, markerOK, markerErr := readProposalStoreMarker(base)
	if markerErr != nil {
		for _, entry := range pending {
			warnings = append(warnings, fmt.Sprintf("pending root adoption publication (%s -> %s): %v; will retry when store is reachable", entry.OldID, entry.NewID, markerErr))
		}
		return 0, warnings
	}
	expectedStoreID := e.loadRecordedStoreID(ctx, base)
	if expectedStoreID != "" && (!markerOK || marker.StoreID != expectedStoreID) {
		for _, entry := range pending {
			warnings = append(warnings, fmt.Sprintf("pending root adoption publication (%s -> %s): expected store identity %q not present at %q; will retry when store is remounted", entry.OldID, entry.NewID, expectedStoreID, base))
		}
		return 0, warnings
	}
	propDirFI, propDirErr := os.Stat(propDir)
	propDirReady := propDirErr == nil && propDirFI.IsDir()
	if !propDirReady && !markerOK {
		for _, entry := range pending {
			warnings = append(warnings, fmt.Sprintf("pending root adoption publication (%s -> %s): proposal_store %q has no %s marker or proposals/ directory (possible unmounted mountpoint); will retry when store is reachable", entry.OldID, entry.NewID, base, proposalStoreMarkerFile))
		}
		return 0, warnings
	}
	if markerOK {
		e.recordStoreID(ctx, base, marker.StoreID)
	} else if propDirReady {
		if _, merr := e.ensureProposalStoreMarker(ctx, base); merr != nil {
			for _, entry := range pending {
				warnings = append(warnings, fmt.Sprintf("pending root adoption publication (%s -> %s): %v; will retry when store is reachable", entry.OldID, entry.NewID, merr))
			}
			return 0, warnings
		}
	}

	fallbackNow := e.nowRFC3339()
	completedKeys := make(map[string]bool)
	deferredRoots := make(map[string]bool)
	for _, entry := range pending {
		if deferredRoots[entry.OldID] {
			deferredRoots[entry.NewID] = true
			continue
		}
		if !propDirReady && len(entry.ProposalIDs) > 0 {
			deferredRoots[entry.NewID] = true
			warnings = append(warnings, fmt.Sprintf("pending root adoption publication (%s -> %s): proposal_store proposals directory %q missing while %d proposal(s) await publication; will retry when store is reachable", entry.OldID, entry.NewID, propDir, len(entry.ProposalIDs)))
			continue
		}
		entryOK := true
		oldPrefix := entry.OldID + ":"

		// 1. Update matching snapshot mirrors in snapshots/, preserving all fields & file mode.
		if snapEntries, rerr := os.ReadDir(snapDir); rerr == nil {
			for _, ent := range snapEntries {
				if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".json") {
					continue
				}
				mpath := filepath.Join(snapDir, ent.Name())
				rawBefore, rerr := os.ReadFile(mpath)
				if rerr != nil {
					entryOK = false
					warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): read mirror %q: %v", entry.OldID, entry.NewID, mpath, rerr))
					continue
				}
				var snap fileSnapshotDisk
				if uerr := json.Unmarshal(rawBefore, &snap); uerr != nil || snap.RootID != entry.OldID {
					continue
				}
				if _, verr := decodeAndVerifySnapshotMirror(snap); verr != nil {
					continue
				}
				perm := os.FileMode(0o644)
				if st, serr := os.Stat(mpath); serr == nil && st.Mode().Perm() != 0 {
					perm = st.Mode().Perm()
				}
				snap.RootID = entry.NewID
				data, merr := json.MarshalIndent(snap, "", "  ")
				if merr != nil {
					entryOK = false
					continue
				}
				// Guard against concurrent modification between read and write.
				if curBytes, cerr := os.ReadFile(mpath); cerr != nil || !bytes.Equal(curBytes, rawBefore) {
					entryOK = false
					warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): mirror %q changed concurrently; will retry", entry.OldID, entry.NewID, mpath))
					continue
				}
				if werr := atomicWriteFile(mpath, data, perm); werr != nil {
					entryOK = false
					warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): write mirror %q: %v", entry.OldID, entry.NewID, mpath, werr))
				}
			}
		} else if !errors.Is(rerr, os.ErrNotExist) {
			entryOK = false
			warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): read snapshots dir %q: %v", entry.OldID, entry.NewID, snapDir, rerr))
		}

		// 2. Update existing proposal .md files IN PLACE by surgically rewriting ONLY
		//    the root prefix in YAML frontmatter and preserving the Markdown body,
		//    unknown frontmatter keys, and comments byte-for-byte (#204, #207, Arch P2 #3).
		//    Deleted .md files are NEVER resurrected from local SQLite rows (#207).
		if propEntries, rerr := os.ReadDir(propDir); rerr == nil {
			for _, ent := range propEntries {
				if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".md") {
					continue
				}
				mdPath := filepath.Clean(filepath.Join(propDir, ent.Name()))
				rawBefore, rerr := os.ReadFile(mdPath)
				if rerr != nil {
					entryOK = false
					warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): read proposal %q: %v", entry.OldID, entry.NewID, mdPath, rerr))
					continue
				}
				parsed, perr := parseProposalMarkdownBytes(mdPath, rawBefore, fallbackNow)
				if perr != nil {
					// #204: Unparseable files are left alone.
					continue
				}
				if !strings.HasPrefix(parsed.TargetRef, oldPrefix) {
					// #204: Files targeting another root prefix are left alone.
					continue
				}
				rewritten, ok := rewriteProposalFrontmatterRootID(rawBefore, entry.OldID, entry.NewID)
				if !ok {
					// Fallback: if frontmatter omitted both target_ref and root_id (impossible when
					// parsed.TargetRef has oldPrefix), skip rather than clobbering hand-written content.
					continue
				}
				if _, verr := parseProposalMarkdownBytes(mdPath, rewritten, fallbackNow); verr != nil {
					entryOK = false
					warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): rewritten proposal %q failed validation: %v", entry.OldID, entry.NewID, mdPath, verr))
					continue
				}
				perm := os.FileMode(0o644)
				if st, serr := os.Stat(mdPath); serr == nil && st.Mode().Perm() != 0 {
					perm = st.Mode().Perm()
				}
				// Arch P2b: Guard write against concurrent changes to the shared Markdown file.
				if curBytes, cerr := os.ReadFile(mdPath); cerr != nil || !bytes.Equal(curBytes, rawBefore) {
					entryOK = false
					warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): proposal %q changed concurrently; will retry", entry.OldID, entry.NewID, mdPath))
					continue
				}
				if werr := atomicWriteFile(mdPath, rewritten, perm); werr != nil {
					entryOK = false
					warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): write proposal %q: %v", entry.OldID, entry.NewID, mdPath, werr))
				}
			}
		} else if !errors.Is(rerr, os.ErrNotExist) {
			entryOK = false
			warnings = append(warnings, fmt.Sprintf("pending root adoption (%s -> %s): read proposals dir %q: %v", entry.OldID, entry.NewID, propDir, rerr))
		}

		if entryOK {
			flushed++
			completedKeys[entry.ackKey()] = true
		} else {
			deferredRoots[entry.NewID] = true
		}
	}

	if e.testHookAfterAdoptionFlushIO != nil {
		e.testHookAfterAdoptionFlushIO()
	}

	if len(completedKeys) > 0 {
		_ = e.ackPendingRootAdoptions(ctx, completedKeys)
	}
	return flushed, warnings
}

// loadAdoptedRootPairs loads all (old_id, new_id) root-adoption pairs recorded
// in this DB's root.adopt_id audit_events where EXACTLY ONE of the two roots
// currently exists in knowledge_roots, mapping both directions to the surviving
// root_id (#205).
func (e *CoreEngine) loadAdoptedRootPairs(ctx context.Context) map[[2]string]string {
	existing := make(map[string]bool)
	if rRows, rerr := e.handles.RO.QueryContext(ctx, `SELECT root_id FROM knowledge_roots`); rerr == nil {
		for rRows.Next() {
			var rid string
			if rRows.Scan(&rid) == nil && rid != "" {
				existing[rid] = true
			}
		}
		rRows.Close()
	}
	pairs := make(map[[2]string]string)
	aRows, aerr := e.handles.RO.QueryContext(ctx, `SELECT before_json, after_json FROM audit_events WHERE event_type = 'root.adopt_id'`)
	if aerr != nil {
		return pairs
	}
	defer aRows.Close()
	for aRows.Next() {
		var beforeJSON, afterJSON string
		if aRows.Scan(&beforeJSON, &afterJSON) != nil {
			continue
		}
		oldID, _ := stringField(unmarshalMap(beforeJSON), "root_id")
		newID, _ := stringField(unmarshalMap(afterJSON), "root_id")
		oldID = strings.TrimSpace(oldID)
		newID = strings.TrimSpace(newID)
		if oldID == "" || newID == "" || oldID == newID {
			continue
		}
		hasOld := existing[oldID]
		hasNew := existing[newID]
		if hasNew && !hasOld {
			pairs[[2]string{oldID, newID}] = newID
			pairs[[2]string{newID, oldID}] = newID
		} else if hasOld && !hasNew {
			pairs[[2]string{oldID, newID}] = oldID
			pairs[[2]string{newID, oldID}] = oldID
		}
	}
	return pairs
}

// ErrSnapshotMirrorExists indicates a pre-apply snapshot mirror already exists
// on disk at the target (proposal_id, patch_rev) slot (#107).
var ErrSnapshotMirrorExists = errors.New("snapshot mirror already exists")

func snapshotMirrorFileName(proposalID string, patchRev int) string {
	return fmt.Sprintf("%s--rev%d.json", sanitizeFilePart(proposalID), max(patchRev, 1))
}

func (e *CoreEngine) writeSnapshotMirror(snap fileSnapshotDisk) (string, error) {
	base, propDir, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", err
	}
	if err := e.checkProposalStoreAvailableAt(context.Background(), base, propDir); err != nil {
		return "", err
	}
	if err := fsutil.EnsureDir(snapDir, 0o755); err != nil {
		return "", fmt.Errorf("create snapshots dir: %w", err)
	}
	if _, merr := e.ensureProposalStoreMarker(context.Background(), base); merr != nil {
		return "", merr
	}
	// #107: Key snapshot mirrors by both proposal_id and patch_rev so SUPERSEDE
	// revisions never collide on an older leftover mirror.
	dest := filepath.Join(snapDir, snapshotMirrorFileName(snap.ProposalID, snap.PatchRev))
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return "", err
	}
	// #33: Create snapshot mirror atomically with O_EXCL so two concurrent
	// writers can never race past a stat check and overwrite a pre-apply snapshot.
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return dest, fmt.Errorf("%w: %q; refusing to overwrite pre-apply snapshot", ErrSnapshotMirrorExists, dest)
		}
		return "", fmt.Errorf("create snapshot mirror %q: %w", dest, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(dest)
		return "", fmt.Errorf("write snapshot mirror %q: %w", dest, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(dest)
		return "", fmt.Errorf("sync snapshot mirror %q: %w", dest, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dest)
		return "", fmt.Errorf("close snapshot mirror %q: %w", dest, err)
	}
	return dest, nil
}

func (e *CoreEngine) writePreRevertSnapshotMirror(snap fileSnapshotDisk) (string, error) {
	_, propDir, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", err
	}
	if err := e.checkProposalStoreAvailable(context.Background(), propDir); err != nil {
		return "", err
	}
	if err := fsutil.EnsureDir(snapDir, 0o755); err != nil {
		return "", fmt.Errorf("create snapshots dir: %w", err)
	}
	name := fmt.Sprintf("%s--pre-revert-%s.json", sanitizeFilePart(snap.ProposalID), sanitizeFilePart(snap.SnapshotID))
	dest := filepath.Join(snapDir, name)
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(dest, data, 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

// findMatchingPreRevertMirror looks for an existing pre-revert safety snapshot
// mirror created by an earlier interrupted revert of proposalID (#254 pt 2).
func (e *CoreEngine) findMatchingPreRevertMirror(proposalID, expectedPreSHA, expectedPostSHA string) (*fileSnapshotDisk, string) {
	_, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled || strings.TrimSpace(snapDir) == "" {
		return nil, ""
	}
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return nil, ""
	}
	prefix := sanitizeFilePart(proposalID) + "--pre-revert-"
	var best *fileSnapshotDisk
	var bestPath string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		full := filepath.Join(snapDir, name)
		snap, lerr := e.loadSnapshotMirrorAtPath(full)
		if lerr != nil || snap == nil {
			continue
		}
		if snap.ProposalID != proposalID {
			continue
		}
		if !strings.EqualFold(snap.PreSHA, expectedPreSHA) || !strings.EqualFold(snap.PostSHA, expectedPostSHA) {
			continue
		}
		if best == nil || snap.CreatedAt > best.CreatedAt {
			best = snap
			bestPath = full
		}
	}
	return best, bestPath
}

func (e *CoreEngine) loadSnapshotMirrorAtPath(p string) (*fileSnapshotDisk, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var snap fileSnapshotDisk
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

func parseMirrorRev(name, prefix string) int {
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
		return 0
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// loadSnapshotMirrorExactRevWithPath loads only the mirror matching (proposalID, patchRev),
// plus legacy <id>.json when patchRev <= 1, and returns its path on disk (#107, #160).
func (e *CoreEngine) loadSnapshotMirrorExactRevWithPath(proposalID string, patchRev int) (*fileSnapshotDisk, string, error) {
	_, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return nil, "", nil
	}
	rev := max(patchRev, 1)
	p := filepath.Join(snapDir, snapshotMirrorFileName(proposalID, rev))
	if snap, err := e.loadSnapshotMirrorAtPath(p); err != nil || snap != nil {
		return snap, p, err
	}
	if rev <= 1 {
		legacyP := filepath.Join(snapDir, sanitizeFilePart(proposalID)+".json")
		if snap, err := e.loadSnapshotMirrorAtPath(legacyP); err != nil || snap != nil {
			return snap, legacyP, err
		}
	}
	return nil, "", nil
}

// snapshotMirrorEffectiveRev returns the revision encoded in snap.PatchRev or
// parsed from a <id>--rev<N>.json filename (0 for legacy unversioned <id>.json).
func snapshotMirrorEffectiveRev(snap fileSnapshotDisk, fileName string) int {
	if snap.PatchRev > 0 {
		return snap.PatchRev
	}
	if snap.ProposalID != "" && fileName != "" {
		prefix := sanitizeFilePart(snap.ProposalID) + "--rev"
		if r := parseMirrorRev(fileName, prefix); r > 0 {
			return r
		}
	}
	return 0
}

// snapshotMirrorMatchesProposal checks whether a pre-apply snapshot mirror
// belongs to (propRev, propPatchSHA) (#172). Pre-revert mirrors never match.
func snapshotMirrorMatchesProposal(snap fileSnapshotDisk, fileName string, propRev int, propPatchSHA string) (matches bool, exactRev bool) {
	if strings.Contains(fileName, "--pre-revert-") {
		return false, false
	}
	snapRev := snapshotMirrorEffectiveRev(snap, fileName)
	if propRev > 0 && snapRev > 0 && snapRev != propRev {
		return false, false
	}
	if snap.PatchSHA != "" && propPatchSHA != "" && !strings.EqualFold(snap.PatchSHA, propPatchSHA) {
		return false, false
	}
	return true, (propRev > 0 && snapRev == propRev)
}

// verifySnapshotIntegrity validates that preContent matches the snapshot's
// existed flag and recorded pre_sha digest (Arch P1). Prevents corrupted or
// truncated snapshots from silently restoring wrong bytes during revert.
func verifySnapshotIntegrity(existed bool, preSHA string, preContent []byte) error {
	preSHA = strings.TrimSpace(preSHA)
	if existed {
		if preSHA == "" {
			return fmt.Errorf("snapshot marked existed=true has empty pre_sha")
		}
		actual := sha256Hex(preContent)
		if !strings.EqualFold(actual, preSHA) {
			return fmt.Errorf("snapshot pre_content sha256 %q does not match recorded pre_sha %q", actual, preSHA)
		}
		return nil
	}
	if len(preContent) > 0 {
		return fmt.Errorf("snapshot marked existed=false has non-empty pre_content (%d bytes)", len(preContent))
	}
	if preSHA != "" {
		return fmt.Errorf("snapshot marked existed=false has non-empty pre_sha %q", preSHA)
	}
	return nil
}

// decodeAndVerifySnapshotMirror strictly base64-decodes a disk snapshot mirror
// and verifies its digest against snap.PreSHA (Arch P1).
func decodeAndVerifySnapshotMirror(snap fileSnapshotDisk) ([]byte, error) {
	preBytes, err := base64.StdEncoding.DecodeString(snap.PreContentB64)
	if err != nil {
		return nil, fmt.Errorf("decode snapshot mirror %q pre_content_b64: %w", snap.SnapshotID, err)
	}
	if preBytes == nil {
		preBytes = []byte{}
	}
	if err := verifySnapshotIntegrity(snap.Existed, snap.PreSHA, preBytes); err != nil {
		return nil, fmt.Errorf("snapshot mirror %q integrity check failed: %w", snap.SnapshotID, err)
	}
	return preBytes, nil
}

// listPreApplySnapshotMirrorsForProposal returns all non-pre-revert snapshot
// mirrors on disk belonging to proposalID (for #192 post_sha recovery).
func (e *CoreEngine) listPreApplySnapshotMirrorsForProposal(proposalID string) ([]fileSnapshotDisk, []error) {
	if strings.TrimSpace(proposalID) == "" {
		return nil, nil
	}
	_, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return nil, nil
	}
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return nil, nil
	}
	prefix := sanitizeFilePart(proposalID)
	var out []fileSnapshotDisk
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.Contains(name, "--pre-revert-") {
			continue
		}
		if name != prefix+".json" && !strings.HasPrefix(name, prefix+"--rev") {
			continue
		}
		snap, lerr := e.loadSnapshotMirrorAtPath(filepath.Join(snapDir, name))
		if lerr != nil {
			errs = append(errs, fmt.Errorf("load snapshot mirror %q: %w", name, lerr))
			continue
		}
		if snap != nil && snap.ProposalID == proposalID {
			if snap.PatchRev <= 0 {
				snap.PatchRev = snapshotMirrorEffectiveRev(*snap, name)
			}
			out = append(out, *snap)
		}
	}
	return out, errs
}

// snapshotMatchesDestination verifies that a snapshot's (root_id, rel_path)
// matches the proposal's canonical destination when the proposal specifies one.
func snapshotMatchesDestination(rootID, relPath string, prop memory.Proposal) bool {
	propRoot, propRel, ok := splitTargetRef(prop)
	if !ok {
		return true
	}
	return rootID == propRoot && cleanRelPath(relPath) == cleanRelPath(propRel)
}

// findMirrorRevForSnapshotID inspects proposal_store/snapshots/ for any
// pre-apply mirror of proposalID whose SnapshotID equals snapshotID and returns
// its effective patch_rev (>0 when rev-keyed). Used to detect stale cached DB
// snapshot_ids that belong to an older revision (Arch P2a).
func (e *CoreEngine) findMirrorRevForSnapshotID(snapshotID, proposalID string) (int, bool) {
	if strings.TrimSpace(snapshotID) == "" || strings.TrimSpace(proposalID) == "" {
		return 0, false
	}
	_, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return 0, false
	}
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return 0, false
	}
	prefix := sanitizeFilePart(proposalID)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.Contains(name, "--pre-revert-") {
			continue
		}
		if name != prefix+".json" && !strings.HasPrefix(name, prefix+"--rev") {
			continue
		}
		snap, lerr := e.loadSnapshotMirrorAtPath(filepath.Join(snapDir, name))
		if lerr != nil || snap == nil {
			continue
		}
		if snap.SnapshotID == snapshotID {
			return snapshotMirrorEffectiveRev(*snap, name), true
		}
	}
	return 0, false
}

// loadSnapshotMirrorForProposal loads the pre-apply snapshot mirror matching
// (proposalID, patchRev, patchSHA), preferring exact rev and falling back to
// legacy unversioned <id>.json only when compatible (#172).
func (e *CoreEngine) loadSnapshotMirrorForProposal(proposalID string, patchRev int, patchSHA string) (*fileSnapshotDisk, error) {
	_, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return nil, nil
	}
	rev := max(patchRev, 1)
	exactName := snapshotMirrorFileName(proposalID, rev)
	if snap, err := e.loadSnapshotMirrorAtPath(filepath.Join(snapDir, exactName)); err != nil {
		return nil, err
	} else if snap != nil {
		if ok, _ := snapshotMirrorMatchesProposal(*snap, exactName, rev, patchSHA); ok {
			return snap, nil
		}
	}
	legacyName := sanitizeFilePart(proposalID) + ".json"
	if snap, err := e.loadSnapshotMirrorAtPath(filepath.Join(snapDir, legacyName)); err != nil {
		return nil, err
	} else if snap != nil {
		if ok, _ := snapshotMirrorMatchesProposal(*snap, legacyName, rev, patchSHA); ok {
			return snap, nil
		}
	}
	return nil, nil
}

// findUnappliedMirrorForProposal searches <store>/snapshots for an unapplied
// pre-apply snapshot mirror (AppliedAt == "") for proposalID at patch_rev >= minRev
// (newest rev first). Used to recover/drop half-done revised direct applies (#258 pt 6).
func (e *CoreEngine) findUnappliedMirrorForProposal(proposalID string, minRev int) (*fileSnapshotDisk, string) {
	_, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled || strings.TrimSpace(snapDir) == "" {
		return nil, ""
	}
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return nil, ""
	}
	prefix := sanitizeFilePart(proposalID) + "--rev"
	var best *fileSnapshotDisk
	var bestPath string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		full := filepath.Join(snapDir, name)
		snap, lerr := e.loadSnapshotMirrorAtPath(full)
		if lerr != nil || snap == nil || snap.ProposalID != proposalID {
			continue
		}
		if strings.TrimSpace(snap.AppliedAt) != "" {
			continue
		}
		if max(snap.PatchRev, 1) < minRev {
			continue
		}
		if best == nil || snap.PatchRev > best.PatchRev || (snap.PatchRev == best.PatchRev && snap.CreatedAt > best.CreatedAt) {
			best = snap
			bestPath = full
		}
	}
	return best, bestPath
}

// markSnapshotMirrorApplied atomically stamps durable applied proof (applied_at,
// applied_by) onto the exact pre-apply snapshot mirror after the SQLite apply
// transaction commits (Arch P1). It verifies both snapshot_id and payload digest
// before rewriting so a mismatched or corrupt mirror is never marked applied.
func (e *CoreEngine) markSnapshotMirrorApplied(proposalID string, patchRev int, snapshotID, appliedAt, appliedBy string) error {
	if strings.TrimSpace(proposalID) == "" || strings.TrimSpace(snapshotID) == "" || strings.TrimSpace(appliedAt) == "" {
		return nil
	}
	snap, mirrorPath, err := e.loadSnapshotMirrorExactRevWithPath(proposalID, max(patchRev, 1))
	if err != nil || snap == nil || mirrorPath == "" {
		return err
	}
	if snap.SnapshotID != snapshotID {
		return nil
	}
	if _, verr := decodeAndVerifySnapshotMirror(*snap); verr != nil {
		return verr
	}
	if snap.AppliedAt == appliedAt && snap.AppliedBy == appliedBy {
		return nil
	}
	snap.AppliedAt = appliedAt
	if strings.TrimSpace(appliedBy) != "" {
		snap.AppliedBy = strings.TrimSpace(appliedBy)
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(mirrorPath, data, 0o644)
}

// retryPendingWriteBacks repairs terminal proposal statuses whose Markdown
// mirror lagged behind local SQLite (#106), independent of guardian_live_apply.
func (e *CoreEngine) retryPendingWriteBacks(ctx context.Context, proposalIDs []string) (repaired int, warnings []string) {
	seen := make(map[string]bool)
	for _, pid := range proposalIDs {
		if pid == "" || seen[pid] {
			continue
		}
		seen[pid] = true
		p, err := e.getProposalByID(ctx, pid)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("retry markdown write-back load %q failed: %v", pid, err))
			continue
		}
		if p.Status == "applied" {
			if b, ok := extractAppliedBinding(p.Payload); ok {
				_ = e.markSnapshotMirrorApplied(p.ProposalID, b.PatchRev, b.SnapshotID, b.AppliedAt, p.AppliedBy)
			}
		}
		mdPath, werr := e.writeProposalMarkdown(p)
		if werr != nil {
			warnings = append(warnings, fmt.Sprintf("retry markdown write-back for %q failed: %v", pid, werr))
			continue
		}
		e.clearProposalWriteBackPending(ctx, pid, mdPath)
		repaired++
	}
	return repaired, warnings
}

func isTerminalProposalStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "applied", "reverted", "rejected":
		return true
	default:
		return false
	}
}

func normalizeRFC3339UTC(raw, fallback string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return "", fmt.Errorf("invalid RFC3339 timestamp %q: %w", raw, err)
	}
	return t.UTC().Format(time.RFC3339Nano), nil
}

// markdownParseError distinguishes a malformed Markdown/YAML/enum file (logged
// as a per-file warning so other proposals keep syncing) from filesystem I/O
// errors (which abort sync before pruning).
type markdownParseError struct {
	err error
}

func (e markdownParseError) Error() string { return e.err.Error() }
func (e markdownParseError) Unwrap() error { return e.err }

type proposalSyncReport struct {
	SyncedProposals int
	Warnings        []string
	// NeedsWriteBack lists proposal IDs whose local DB terminal status is ahead
	// of the Markdown file at the same patch_rev so a future mutating run can
	// retry writing Markdown back (#36).
	NeedsWriteBack []string
}

type mergedProposalResult struct {
	Prop           memory.Proposal
	SkipUpdate     bool
	NeedsWriteBack bool
	Warnings       []string
}

// mergeDiskProposal computes the canonical merged proposal view from a parsed
// Markdown proposal and an optional existing SQLite row. Shared by
// syncProposalsFromMarkdown, syncSingleProposalFromDisk, and loadProposalReadOnly
// so dry-run previews and live syncs stay 100% consistent (#173, P1, #205).
func mergeDiskProposal(disk memory.Proposal, existing *memory.Proposal, singleWriteRootID string, adoptedPairs map[[2]string]string) mergedProposalResult {
	res := mergedProposalResult{}
	p := disk
	incomingRev := max(p.PatchRev, 1)
	p.PatchRev = incomingRev
	hasExisting := existing != nil

	// #24 & #217: Never lower patch_rev during off-tx sync (protects against a
	// concurrent local SUPERSEDE or direct-apply revise between Phase 1 read and
	// Phase 2 upsert). If the newer local row is terminal or has _writeback_pending,
	// trigger Markdown write-back so disk converges to the newer local state!
	if hasExisting && incomingRev < existing.PatchRev {
		res.Prop = *existing
		res.SkipUpdate = true
		if wb, _ := existing.Payload["_writeback_pending"].(bool); wb || isTerminalProposalStatus(existing.Status) {
			res.NeedsWriteBack = true
		}
		res.Warnings = append(res.Warnings, fmt.Sprintf("sync kept DB row for %q: disk patch_rev %d < DB patch_rev %d", p.ProposalID, incomingRev, existing.PatchRev))
		return res
	}

	// #244 pt 3 & #258 pt 2/4: NEVER downgrade an applied or reverted local row
	// to any unapplied status (including rejected or a higher-rev pending!), and
	// NEVER downgrade a committed local approved row with _writeback_pending back
	// to pending/contested at the same rev.
	if hasExisting && (existing.Status == "applied" || existing.Status == "reverted") {
		inRank := proposalStatusRank(p.Status)
		exRank := proposalStatusRank(existing.Status)
		wbPending, _ := existing.Payload["_writeback_pending"].(bool)
		if inRank < exRank || (wbPending && inRank <= exRank) {
			res.Prop = *existing
			res.SkipUpdate = true
			res.NeedsWriteBack = true
			res.Warnings = append(res.Warnings, fmt.Sprintf("sync preserved %s DB row for %q over %q disk rev %d", existing.Status, p.ProposalID, p.Status, incomingRev))
			return res
		}
	}
	if hasExisting && existing.Status == "approved" && incomingRev == existing.PatchRev {
		inRank := proposalStatusRank(p.Status)
		exRank := proposalStatusRank(existing.Status)
		wbPending, _ := existing.Payload["_writeback_pending"].(bool)
		if inRank < exRank || (wbPending && inRank <= exRank) {
			res.Prop = *existing
			res.SkipUpdate = true
			res.NeedsWriteBack = true
			res.Warnings = append(res.Warnings, fmt.Sprintf("sync preserved approved DB row for %q over %q disk rev %d", p.ProposalID, p.Status, incomingRev))
			return res
		}
	}

	setMalformed := func(msg string) {
		if p.Payload == nil {
			p.Payload = make(map[string]any)
		}
		p.Payload["_malformed_source"] = msg
		res.Warnings = append(res.Warnings, msg)
	}

	isFileProp := p.Kind == "file_patch" || p.Kind == "promote_to_target"
	// P1: Preserve existing canonical destination when legacy Markdown omits its root,
	// and require an explicit destination when multiple or zero writable roots exist.
	if isFileProp && !strings.Contains(p.TargetRef, ":") && p.TargetPath != "" {
		if hasExisting {
			if exRoot, _, ok := splitTargetRef(*existing); ok {
				p.TargetRef, p.TargetPath = canonicalTargetRefAndPath(exRoot+":"+p.TargetPath, p.TargetPath)
			} else if singleWriteRootID != "" {
				p.TargetRef, p.TargetPath = canonicalTargetRefAndPath(singleWriteRootID+":"+p.TargetPath, p.TargetPath)
			} else {
				setMalformed(fmt.Sprintf("proposal %q omits target_ref/root_id and no unambiguous writable root exists; specify explicit target_ref '<root_id>:<rel_path>'", p.ProposalID))
			}
		} else if singleWriteRootID != "" {
			p.TargetRef, p.TargetPath = canonicalTargetRefAndPath(singleWriteRootID+":"+p.TargetPath, p.TargetPath)
		} else {
			setMalformed(fmt.Sprintf("proposal %q omits target_ref/root_id while zero or multiple writable roots exist; specify explicit target_ref '<root_id>:<rel_path>'", p.ProposalID))
		}
	}

	// P1: Treat a changed destination as a new proposal revision requiring review.
	// #205: Exempt same-rev root_id changes when rel_paths match, (old, new) is
	// a root.adopt_id pair recorded by this DB, and exactly one of the two exists
	// in knowledge_roots — keeping the side whose root exists.
	destChanged := false
	if hasExisting && isFileProp {
		exRef, exPath := canonicalTargetRefAndPath(existing.TargetRef, existing.TargetPath)
		if exRef != "" && p.TargetRef != exRef {
			adoptedMatch := false
			if incomingRev == existing.PatchRev && len(adoptedPairs) > 0 {
				exRoot, exRel, exOK := splitTargetRef(memory.Proposal{TargetRef: exRef})
				inRoot, inRel, inOK := splitTargetRef(memory.Proposal{TargetRef: p.TargetRef})
				if exOK && inOK && cleanRelPath(exRel) == cleanRelPath(inRel) {
					if surviving, ok := adoptedPairs[[2]string{exRoot, inRoot}]; ok {
						p.TargetRef, p.TargetPath = canonicalTargetRefAndPath(surviving+":"+exRel, exRel)
						adoptedMatch = true
					}
				}
			}
			if !adoptedMatch {
				destChanged = true
				if incomingRev == existing.PatchRev {
					if !isTerminalProposalStatus(existing.Status) {
						setMalformed(fmt.Sprintf("proposal %q destination changed from %q to %q at same patch_rev %d; increment patch_rev or supersede for fresh review", p.ProposalID, exRef, p.TargetRef, incomingRev))
					}
					// Arch P1: Keep the prior reviewed destination in SQLite so repeated
					// syncs and read-only previews remain quarantined until disk restores
					// exRef or increments patch_rev for fresh review.
					p.TargetRef = exRef
					p.TargetPath = exPath
				}
			}
		}
	}

	// #24: Warn when patch text diverged from DB at the same patch_rev.
	if hasExisting && incomingRev == existing.PatchRev && (existing.Status == "pending" || existing.Status == "contested" || existing.Status == "approved") {
		existingPatch, _ := stringField(existing.Payload, "patch")
		incomingPatch, _ := stringField(p.Payload, "patch")
		if strings.TrimSpace(existingPatch) != "" && strings.TrimSpace(incomingPatch) != "" &&
			strings.TrimRight(existingPatch, "\n") != strings.TrimRight(incomingPatch, "\n") {
			res.Warnings = append(res.Warnings, fmt.Sprintf("proposal %q patch diverged from DB at same patch_rev %d", p.ProposalID, incomingRev))
		}
	}

	diskStatus := p.Status
	if p.Status == "" {
		if hasExisting && existing.Status != "" {
			p.Status = existing.Status
		} else {
			p.Status = "pending"
		}
		if hasExisting && incomingRev <= existing.PatchRev && isTerminalProposalStatus(existing.Status) {
			res.NeedsWriteBack = true
		}
	} else if hasExisting && incomingRev <= existing.PatchRev && proposalStatusRank(existing.Status) > proposalStatusRank(p.Status) {
		// #35: Monotonic lifecycle at the same patch_rev (open < applied < reverted/rejected).
		// Never downgrade applied -> pending or reverted -> applied when Markdown lagged.
		p.Status = existing.Status
		if isTerminalProposalStatus(existing.Status) {
			res.NeedsWriteBack = true
		}
	}
	_ = diskStatus

	// Arch P2a: Carry forward a cached snapshot_id ONLY when revision and
	// destination still match (and for non-terminal rows, patch_sha matches too).
	// When revision or destination changes, invalidate the stale snapshot_id so
	// revert binds to the applied revision's mirror instead of an older rev.
	sameSnapshotBasis := hasExisting && incomingRev == existing.PatchRev && !destChanged &&
		(isTerminalProposalStatus(existing.Status) || p.PatchSHA == "" || existing.PatchSHA == "" || strings.EqualFold(p.PatchSHA, existing.PatchSHA))
	if p.SnapshotID == "" && sameSnapshotBasis {
		p.SnapshotID = existing.SnapshotID
	}

	// #99b + P1: Carry forward approved_* pinning fields ONLY while rev, body
	// patch_sha, AND destination target_ref still match.
	if hasExisting && p.ApprovedPatchRev == 0 && existing.ApprovedPatchRev > 0 && !destChanged {
		p.ApprovedPatchRev = existing.ApprovedPatchRev
		p.ApprovedPatchSHA = existing.ApprovedPatchSHA
		p.ApprovedBy = existing.ApprovedBy
	}
	if destChanged {
		p.ApprovedPatchRev = 0
		p.ApprovedPatchSHA = ""
		p.ApprovedBy = ""
		if p.Status == "approved" {
			p.Status = "pending"
		}
	} else if p.Status == "approved" {
		if p.ApprovedPatchRev != incomingRev || (p.PatchSHA != "" && p.ApprovedPatchSHA != p.PatchSHA) {
			p.Status = "pending"
			p.ApprovedPatchRev = 0
			p.ApprovedPatchSHA = ""
			p.ApprovedBy = ""
		}
	}

	if hasExisting {
		if p.AppliedBy == "" {
			p.AppliedBy = existing.AppliedBy
		}
		if p.CreatedBy == "" {
			p.CreatedBy = existing.CreatedBy
		}
		if p.RevisedBy == "" && incomingRev == existing.PatchRev {
			p.RevisedBy = existing.RevisedBy
		}
		mergedAuthors := collectProposalAuthors(p)
		if len(mergedAuthors) == 0 && len(existing.Authors) > 0 {
			mergedAuthors = append([]string(nil), existing.Authors...)
		}
		p.Authors = mergedAuthors
		if p.ResolvedAt == "" {
			p.ResolvedAt = existing.ResolvedAt
		}
		if p.ResolvedBy == "" {
			p.ResolvedBy = existing.ResolvedBy
		}
		// #241: Only inherit local ResolutionNote when status AND revision did not
		// advance (e.g., syncing legacy Markdown lacking resolution_note at the same
		// status). A status transition (such as applied -> reverted) replaces or
		// clears the previous resolution_note instead of keeping direct_apply:direct.
		if p.ResolutionNote == "" && p.Status == existing.Status && incomingRev == existing.PatchRev {
			p.ResolutionNote = existing.ResolutionNote
		}
		// #47 + #239: Preserve non-internal existing payload keys ONLY at the SAME
		// patch_rev (for legacy Markdown files that omit a ## Payload section). Never
		// copy revision-specific keys (content_b64, advisory_notes, unattributed, etc.)
		// from an earlier revision into a newer revision!
		// Arch P1: Always preserve durable "_applied_binding" for applied/reverted rows
		// even when Markdown metadata (patch_rev or destination) was edited post-apply!
		if len(existing.Payload) > 0 {
			if p.Payload == nil {
				p.Payload = make(map[string]any)
			}
			if incomingRev == existing.PatchRev {
				for k, v := range existing.Payload {
					if k == "patch" || k == "source_file" || strings.HasPrefix(k, "_") {
						continue
					}
					if _, present := p.Payload[k]; !present {
						p.Payload[k] = v
					}
				}
			}
			if (existing.Status == "applied" || existing.Status == "reverted") &&
				(p.Status == "applied" || p.Status == "reverted") {
				if b, ok := extractAppliedBinding(existing.Payload); ok {
					p.Payload[appliedBindingPayloadKey] = b
				}
			}
		}
	} else {
		p.Authors = collectProposalAuthors(p)
	}

	res.Prop = p
	return res
}

type proposalSyncFileFingerprint struct {
	MtimeUnixNano int64  `json:"m"`
	CtimeUnixNano int64  `json:"c,omitempty"`
	Size          int64  `json:"s"`
	Inode         uint64 `json:"i"`
	ProposalID    string `json:"p,omitempty"`
	PatchRev      int    `json:"r,omitempty"`
	Status        string `json:"st,omitempty"`
	RowSig        string `json:"rs,omitempty"`
	SnapshotID    string `json:"k,omitempty"`
}

func proposalDBRowSig(status string, patchRev int, patchSHA, summary, resolutionNote, snapshotID, resolvedAt, resolvedBy string) string {
	return sha256Hex([]byte(status + "\x00" + strconv.Itoa(patchRev) + "\x00" + patchSHA + "\x00" + summary + "\x00" + resolutionNote + "\x00" + snapshotID + "\x00" + resolvedAt + "\x00" + resolvedBy))[:16]
}

type proposalSyncCache struct {
	ContextSig string                                 `json:"ctx"`
	PropFiles  map[string]proposalSyncFileFingerprint `json:"props"`
	SnapFiles  map[string]proposalSyncFileFingerprint `json:"snaps"`
}

func proposalSyncCacheMetaKey(propDir string) string {
	return "proposal_sync_cache:" + sha256Hex([]byte(filepath.Clean(propDir)))[:16]
}

func hashAdoptedPairs(pairs map[[2]string]string) string {
	if len(pairs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(pairs))
	for k, v := range pairs {
		keys = append(keys, k[0]+"\x00"+k[1]+"="+v)
	}
	sort.Strings(keys)
	return sha256Hex([]byte(strings.Join(keys, "\n")))[:16]
}

func (e *CoreEngine) loadProposalSyncCache(ctx context.Context, propDir string) *proposalSyncCache {
	if e.handles == nil || e.handles.RO == nil {
		return nil
	}
	var raw string
	if err := e.handles.RO.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, proposalSyncCacheMetaKey(propDir)).Scan(&raw); err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var c proposalSyncCache
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil
	}
	return &c
}

// syncProposalsFromMarkdown ingests Markdown proposals and mirrored snapshots
// from proposal_store into local SQLite. All disk reads and parsing happen
// BEFORE opening the SQLite write transaction so slow/network mounts never hold
// the SQLite write lock. Unchanged files older than 2s reuse their persisted
// fingerprint cache, and a clean no-op sync skips opening a SQLite write tx
// completely (eliminating SQLITE_BUSY under 50-session concurrency).
func (e *CoreEngine) syncProposalsFromMarkdown(ctx context.Context, overrideDir string) (proposalSyncReport, error) {
	rep := proposalSyncReport{}
	baseDir, propDir, snapDir, enabled, err := e.resolveProposalStoreDirs(overrideDir)
	if err != nil {
		return rep, err
	}
	if !enabled {
		return rep, nil
	}

	// Arch P2a: Retry any pending shared-store root adoption publications against
	// the configured proposal_store before reading the store so recovered outages
	// converge mirrors & .md files first, and surface warnings while unreachable.
	// Always flush against the configured store ("") so an ad-hoc overrideDir can
	// never falsely clear pending publications for the real configured store.
	if _, flushWarns := e.flushPendingRootAdoptions(ctx, ""); len(flushWarns) > 0 {
		rep.Warnings = append(rep.Warnings, flushWarns...)
	}

	singleWriteRootID := e.unambiguousWriteRootID(ctx)
	adoptedPairs := e.loadAdoptedRootPairs(ctx)
	fallbackNow := e.nowRFC3339()
	ctxSig := singleWriteRootID + "\x00" + hashAdoptedPairs(adoptedPairs)
	nowWall := time.Now()
	const racyGitWindow = 2 * time.Second

	// -----------------------------------------------------------------------
	// Phase 1: Stat directories and read/parse only changed/recent files outside
	// any SQLite transaction.
	// -----------------------------------------------------------------------
	type fileStatInfo struct {
		path    string
		name    string
		mtime   int64
		ctime   int64
		size    int64
		inode   uint64
		modTime time.Time
	}
	var propStatList []fileStatInfo
	seenProposalFiles := make(map[string]bool)
	propDirScanned := false

	// #226: Enforce unified marker invariants (malformed, identity mismatch, or
	// missing marker while proposals/ is present for a previously bound DB)
	// BEFORE reading or syncing any proposals from the store.
	if herr := e.validateProposalStoreMarkerHard(ctx, baseDir, propDir); herr != nil {
		return rep, herr
	}

	if entries, rerr := os.ReadDir(propDir); rerr == nil {
		propDirScanned = true
		if _, merr := e.ensureProposalStoreMarker(ctx, baseDir); merr != nil {
			return rep, merr
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
				continue
			}
			fullPath := filepath.Clean(filepath.Join(propDir, entry.Name()))
			seenProposalFiles[fullPath] = true
			fi, ierr := entry.Info()
			if ierr != nil {
				if errors.Is(ierr, os.ErrNotExist) {
					delete(seenProposalFiles, fullPath)
					continue
				}
				return rep, fmt.Errorf("stat proposal %q: %w", fullPath, ierr)
			}
			propStatList = append(propStatList, fileStatInfo{
				path:    fullPath,
				name:    entry.Name(),
				mtime:   fi.ModTime().UnixNano(),
				ctime:   fsutil.FileCtimeNano(fi),
				size:    fi.Size(),
				inode:   fsutil.FileInode(fi),
				modTime: fi.ModTime(),
			})
		}
	} else if os.IsNotExist(rerr) {
		// #208 & Arch P2 #1: NEVER treat a missing proposals/ dir as scanned even
		// if baseDir exists (e.g. an empty unmounted mountpoint). Warn when local
		// DB tracks proposals from this store.
		if availErr := e.checkProposalStoreAvailable(ctx, propDir); availErr != nil {
			rep.Warnings = append(rep.Warnings, availErr.Error())
		}
	} else {
		return rep, fmt.Errorf("read proposals dir %q: %w", propDir, rerr)
	}

	var snapStatList []fileStatInfo
	if snapFiles, rerr := os.ReadDir(snapDir); rerr == nil {
		sort.Slice(snapFiles, func(i, j int) bool { return snapFiles[i].Name() < snapFiles[j].Name() })
		for _, sf := range snapFiles {
			if sf.IsDir() || !strings.HasSuffix(strings.ToLower(sf.Name()), ".json") {
				continue
			}
			fullPath := filepath.Clean(filepath.Join(snapDir, sf.Name()))
			fi, ierr := sf.Info()
			if ierr != nil {
				if errors.Is(ierr, os.ErrNotExist) {
					continue
				}
				return rep, fmt.Errorf("stat snapshot mirror %q: %w", fullPath, ierr)
			}
			snapStatList = append(snapStatList, fileStatInfo{
				path:    fullPath,
				name:    sf.Name(),
				mtime:   fi.ModTime().UnixNano(),
				ctime:   fsutil.FileCtimeNano(fi),
				size:    fi.Size(),
				inode:   fsutil.FileInode(fi),
				modTime: fi.ModTime(),
			})
		}
	} else if !os.IsNotExist(rerr) {
		return rep, fmt.Errorf("read snapshots dir %q: %w", snapDir, rerr)
	}

	// Read existing DB proposal/snapshot index strictly via RO handle to power
	// incremental fingerprint skipping and zero-write-tx no-op fast paths.
	type dbPropBrief struct {
		status           string
		patchRev         int
		rowSig           string
		sourceFile       string
		writeBackPending bool
		malformed        bool
	}
	dbProps := make(map[string]dbPropBrief)
	var pendingWriteBackIDs []string
	if pRows, perr := e.handles.RO.QueryContext(ctx, `SELECT proposal_id, status, patch_rev, patch_sha, summary, COALESCE(resolution_note, ''), COALESCE(snapshot_id, ''), COALESCE(resolved_at, ''), COALESCE(resolved_by, ''), payload_json FROM proposals`); perr == nil {
		for pRows.Next() {
			var pid, st, pSHA, pSum, pNote, pSnap, pResAt, pResBy, pJSON string
			var rev int
			if pRows.Scan(&pid, &st, &rev, &pSHA, &pSum, &pNote, &pSnap, &pResAt, &pResBy, &pJSON) == nil {
				pm := unmarshalMap(pJSON)
				sf, _ := stringField(pm, "source_file")
				wb, _ := pm["_writeback_pending"].(bool)
				_, hasMal := pm["_malformed_source"]
				if wb {
					pendingWriteBackIDs = append(pendingWriteBackIDs, pid)
				}
				cleanSF := ""
				if strings.TrimSpace(sf) != "" {
					cleanSF = filepath.Clean(sf)
				}
				dbProps[pid] = dbPropBrief{
					status:           st,
					patchRev:         rev,
					rowSig:           proposalDBRowSig(st, rev, pSHA, pSum, pNote, pSnap, pResAt, pResBy),
					sourceFile:       cleanSF,
					writeBackPending: wb,
					malformed:        hasMal,
				}
			}
		}
		pRows.Close()
	}
	sort.Strings(pendingWriteBackIDs)
	hasPendingWriteBacks := len(pendingWriteBackIDs) > 0
	dbSnaps := make(map[string]bool)
	if sRows, serr := e.handles.RO.QueryContext(ctx, `SELECT snapshot_id FROM file_snapshots`); serr == nil {
		for sRows.Next() {
			var sid string
			if sRows.Scan(&sid) == nil {
				dbSnaps[sid] = true
			}
		}
		sRows.Close()
	}

	cache := e.loadProposalSyncCache(ctx, propDir)
	cacheValid := cache != nil && cache.ContextSig == ctxSig

	// #244 pt 4: When proposals/ does not exist yet on an available/fresh store,
	// still enqueue locally committed _writeback_pending proposals so
	// retryPendingWriteBacks creates proposals/<pid>.md cleanly!
	if !propDirScanned {
		if hasPendingWriteBacks && e.checkProposalStoreAvailable(ctx, propDir) == nil {
			rep.NeedsWriteBack = append(rep.NeedsWriteBack, pendingWriteBackIDs...)
		}
		if len(snapStatList) == 0 {
			return rep, nil
		}
	}

	// Fast path: 100% cache hit across all proposals and snapshots -> zero file
	// reads, zero YAML/JSON parses, zero SQLite write transaction!
	if propDirScanned && cacheValid && !hasPendingWriteBacks && len(propStatList) == len(cache.PropFiles) && len(snapStatList) == len(cache.SnapFiles) {
		allHit := true
		cachedIDs := make(map[string]bool, len(propStatList))
		for _, st := range propStatList {
			ce, ok := cache.PropFiles[st.path]
			if !ok || ce.MtimeUnixNano != st.mtime || ce.CtimeUnixNano != st.ctime || ce.Size != st.size || ce.Inode != st.inode || nowWall.Sub(st.modTime) < racyGitWindow {
				allHit = false
				break
			}
			dbRow, exists := dbProps[ce.ProposalID]
			if !exists || dbRow.patchRev != ce.PatchRev || dbRow.status != ce.Status || (ce.RowSig != "" && dbRow.rowSig != ce.RowSig) || dbRow.malformed || dbRow.writeBackPending || dbRow.sourceFile != st.path {
				allHit = false
				break
			}
			cachedIDs[ce.ProposalID] = true
		}
		if allHit {
			for _, st := range snapStatList {
				ce, ok := cache.SnapFiles[st.path]
				if !ok || ce.MtimeUnixNano != st.mtime || ce.CtimeUnixNano != st.ctime || ce.Size != st.size || ce.Inode != st.inode || nowWall.Sub(st.modTime) < racyGitWindow {
					allHit = false
					break
				}
				if ce.SnapshotID != "" && !dbSnaps[ce.SnapshotID] {
					allHit = false
					break
				}
			}
		}
		if allHit {
			// Verify no unpruned DB rows exist under propDir outside seenProposalFiles
			// and no quarantined/pending-writeback rows remain.
			for pid, dbRow := range dbProps {
				if dbRow.writeBackPending || dbRow.malformed {
					allHit = false
					break
				}
				if cachedIDs[pid] {
					continue
				}
				if dbRow.sourceFile != "" && isUnderDir(propDir, dbRow.sourceFile) && !seenProposalFiles[dbRow.sourceFile] {
					allHit = false
					break
				}
			}
		}
		if allHit {
			rep.SyncedProposals = len(propStatList)
			return rep, nil
		}
	}

	// Incremental Phase 1: parse only changed/recent/uncached proposal files.
	type parsedPropItem struct {
		path string
		stat fileStatInfo
		prop memory.Proposal
	}
	var rawProps []parsedPropItem
	malformedProposalFiles := make(map[string]string) // cleanPath -> error
	seenProposalIDs := make(map[string]bool)
	cachedPropByID := make(map[string]fileStatInfo) // for duplicate-ID collision re-parse
	newPropCache := make(map[string]proposalSyncFileFingerprint, len(propStatList))
	cachedSkippedCount := 0

	for _, st := range propStatList {
		if cacheValid {
			if ce, ok := cache.PropFiles[st.path]; ok &&
				ce.MtimeUnixNano == st.mtime && ce.CtimeUnixNano == st.ctime && ce.Size == st.size && ce.Inode == st.inode &&
				nowWall.Sub(st.modTime) >= racyGitWindow {
				if dbRow, exists := dbProps[ce.ProposalID]; exists && dbRow.patchRev == ce.PatchRev && dbRow.status == ce.Status && (ce.RowSig == "" || dbRow.rowSig == ce.RowSig) && !dbRow.malformed && !dbRow.writeBackPending && dbRow.sourceFile == st.path {
					seenProposalIDs[ce.ProposalID] = true
					cachedPropByID[ce.ProposalID] = st
					newPropCache[st.path] = ce
					cachedSkippedCount++
					continue
				}
			}
		}
		p, perr := parseProposalMarkdown(st.path, fallbackNow)
		if perr != nil {
			var pe markdownParseError
			if errors.As(perr, &pe) {
				msg := fmt.Sprintf("malformed proposal %q: %v", st.path, pe.err)
				rep.Warnings = append(rep.Warnings, "skipped "+msg)
				malformedProposalFiles[st.path] = msg
				continue
			}
			return rep, fmt.Errorf("read proposal %q: %w", st.path, perr)
		}
		rawProps = append(rawProps, parsedPropItem{path: st.path, stat: st, prop: p})
	}

	// If any freshly parsed proposal shares an ID with a cached-skipped file,
	// re-parse the cached file too so #26 duplicate-ID resolution sees both!
	recheckIDs := make(map[string]bool)
	for _, item := range rawProps {
		if _, collided := cachedPropByID[item.prop.ProposalID]; collided && !recheckIDs[item.prop.ProposalID] {
			recheckIDs[item.prop.ProposalID] = true
			st := cachedPropByID[item.prop.ProposalID]
			delete(seenProposalIDs, item.prop.ProposalID)
			delete(newPropCache, st.path)
			cachedSkippedCount--
			p, perr := parseProposalMarkdown(st.path, fallbackNow)
			if perr != nil {
				var pe markdownParseError
				if errors.As(perr, &pe) {
					msg := fmt.Sprintf("malformed proposal %q: %v", st.path, pe.err)
					rep.Warnings = append(rep.Warnings, "skipped "+msg)
					malformedProposalFiles[st.path] = msg
					continue
				}
				return rep, fmt.Errorf("read proposal %q: %w", st.path, perr)
			}
			rawProps = append(rawProps, parsedPropItem{path: st.path, stat: st, prop: p})
		}
	}
	rep.SyncedProposals += cachedSkippedCount

	// #26: Detect duplicate frontmatter proposal IDs across files.
	// If multiple files share an ID, prefer the canonical filename sanitizeFilePart(id)+".md"
	// and skip the others with a warning; if none matches, quarantine the ID.
	byPropID := make(map[string][]parsedPropItem)
	var idOrder []string
	for _, item := range rawProps {
		id := item.prop.ProposalID
		if _, ok := byPropID[id]; !ok {
			idOrder = append(idOrder, id)
		}
		byPropID[id] = append(byPropID[id], item)
	}

	var parsedProps []parsedPropItem
	quarantinedIDs := make(map[string]string)
	parsedPropIDSet := make(map[string]bool)
	for _, id := range idOrder {
		items := byPropID[id]
		if len(items) == 1 {
			parsedProps = append(parsedProps, items[0])
			seenProposalIDs[id] = true
			parsedPropIDSet[id] = true
			continue
		}
		canonicalName := sanitizeFilePart(id) + ".md"
		var chosen *parsedPropItem
		var skipped []string
		for idx := range items {
			if filepath.Base(items[idx].path) == canonicalName && chosen == nil {
				chosen = &items[idx]
			} else {
				skipped = append(skipped, items[idx].path)
			}
		}
		if chosen != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("duplicate proposal id %q: keeping canonical %q, skipping %v", id, chosen.path, skipped))
			parsedProps = append(parsedProps, *chosen)
			seenProposalIDs[id] = true
			parsedPropIDSet[id] = true
		} else {
			msg := fmt.Sprintf("duplicate proposal id %q across non-canonical files %v", id, skipped)
			rep.Warnings = append(rep.Warnings, "quarantined "+msg)
			quarantinedIDs[id] = msg
		}
	}

	type parsedSnapItem struct {
		name string
		stat fileStatInfo
		snap fileSnapshotDisk
	}
	var parsedSnaps []parsedSnapItem
	newSnapCache := make(map[string]proposalSyncFileFingerprint, len(snapStatList))
	for _, st := range snapStatList {
		if cacheValid {
			if ce, ok := cache.SnapFiles[st.path]; ok &&
				ce.MtimeUnixNano == st.mtime && ce.CtimeUnixNano == st.ctime && ce.Size == st.size && ce.Inode == st.inode &&
				nowWall.Sub(st.modTime) >= racyGitWindow &&
				!parsedPropIDSet[ce.ProposalID] &&
				(ce.SnapshotID == "" || dbSnaps[ce.SnapshotID]) {
				newSnapCache[st.path] = ce
				continue
			}
		}
		data, err := os.ReadFile(st.path)
		if err != nil {
			return rep, fmt.Errorf("read snapshot mirror %q: %w", st.path, err)
		}
		var snap fileSnapshotDisk
		if err := json.Unmarshal(data, &snap); err != nil || snap.ProposalID == "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped malformed snapshot mirror %q", st.path))
			continue
		}
		parsedSnaps = append(parsedSnaps, parsedSnapItem{name: st.name, stat: st, snap: snap})
	}

	// -----------------------------------------------------------------------
	// Phase 2: Short immediate SQLite transaction (zero disk I/O inside tx).
	// -----------------------------------------------------------------------
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return rep, err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Upsert proposals (preserving monotonic patch_rev, destination roots, and terminal statuses).
	for _, item := range parsedProps {
		var existingPtr *memory.Proposal
		if exRow, qerr := scanProposal(tx.QueryRowContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE proposal_id = ?`, item.prop.ProposalID)); qerr == nil {
			existingPtr = &exRow
		}
		merged := mergeDiskProposal(item.prop, existingPtr, singleWriteRootID, adoptedPairs)
		rep.Warnings = append(rep.Warnings, merged.Warnings...)
		if merged.NeedsWriteBack {
			rep.NeedsWriteBack = append(rep.NeedsWriteBack, merged.Prop.ProposalID)
		}
		if merged.SkipUpdate {
			continue
		}
		p := merged.Prop

		_, err := tx.ExecContext(ctx, `
			INSERT INTO proposals (
				proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
				base_sha, patch_rev, patch_sha, signature, summary, rationale, payload_json,
				evidence_ids_json, discussion_json, snapshot_id, status, created_by, revised_by,
				authors_json, approved_patch_rev, approved_patch_sha, approved_by, applied_by,
				created_at, resolved_at, resolved_by, resolution_note
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''))
			ON CONFLICT(proposal_id) DO UPDATE SET
				kind = excluded.kind,
				change_kind = excluded.change_kind,
				risk_class = excluded.risk_class,
				scope = excluded.scope,
				target_ref = excluded.target_ref,
				target_path = excluded.target_path,
				base_sha = excluded.base_sha,
				patch_rev = excluded.patch_rev,
				patch_sha = excluded.patch_sha,
				signature = excluded.signature,
				summary = excluded.summary,
				rationale = excluded.rationale,
				payload_json = excluded.payload_json,
				discussion_json = excluded.discussion_json,
				snapshot_id = excluded.snapshot_id,
				status = excluded.status,
				created_by = CASE WHEN excluded.created_by != '' THEN excluded.created_by ELSE proposals.created_by END,
				revised_by = excluded.revised_by,
				authors_json = excluded.authors_json,
				approved_patch_rev = excluded.approved_patch_rev,
				approved_patch_sha = excluded.approved_patch_sha,
				approved_by = excluded.approved_by,
				applied_by = CASE WHEN excluded.applied_by != '' THEN excluded.applied_by ELSE proposals.applied_by END,
				resolved_at = CASE WHEN excluded.resolved_at IS NOT NULL AND excluded.resolved_at != '' THEN excluded.resolved_at ELSE proposals.resolved_at END,
				resolved_by = CASE WHEN excluded.resolved_by IS NOT NULL AND excluded.resolved_by != '' THEN excluded.resolved_by ELSE proposals.resolved_by END,
				resolution_note = excluded.resolution_note`,
			p.ProposalID, p.Kind, p.ChangeKind, p.RiskClass, p.Scope, p.TargetRef, p.TargetPath,
			p.BaseSHA, p.PatchRev, p.PatchSHA, p.Signature, p.Summary, p.Rationale,
			marshalJSONString(p.Payload, "{}"), marshalJSONString(p.EvidenceIDs, "[]"),
			marshalJSONString(p.Discussion, "[]"), p.SnapshotID, p.Status, p.CreatedBy, p.RevisedBy,
			marshalJSONString(p.Authors, "[]"), p.ApprovedPatchRev, p.ApprovedPatchSHA, p.ApprovedBy, p.AppliedBy,
			p.CreatedAt, p.ResolvedAt, p.ResolvedBy, p.ResolutionNote,
		)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped proposal %q (%q) on upsert: %v", p.ProposalID, item.path, err))
			continue
		}
		rep.SyncedProposals++
		if !merged.NeedsWriteBack && len(merged.Warnings) == 0 && len(byPropID[p.ProposalID]) == 1 {
			if _, hasMal := p.Payload["_malformed_source"]; !hasMal {
				newPropCache[item.path] = proposalSyncFileFingerprint{
					MtimeUnixNano: item.stat.mtime,
					CtimeUnixNano: item.stat.ctime,
					Size:          item.stat.size,
					Inode:         item.stat.inode,
					ProposalID:    p.ProposalID,
					PatchRev:      p.PatchRev,
					Status:        p.Status,
					RowSig:        proposalDBRowSig(p.Status, p.PatchRev, p.PatchSHA, p.Summary, p.ResolutionNote, p.SnapshotID, p.ResolvedAt, p.ResolvedBy),
				}
			}
		}
	}

	// #23, #26 & #217: Quarantine open DB rows whose source Markdown failed to
	// parse or collided on duplicate IDs, enqueue any rows with _writeback_pending
	// (never pruning them!), and prune rows whose previously written Markdown
	// source file was deleted from the store.
	if propDirScanned {
		pRows, perr := tx.QueryContext(ctx, `SELECT proposal_id, status, payload_json FROM proposals`)
		if perr == nil {
			var toDelete []string
			type quarantineOp struct {
				pid         string
				payloadJSON string
			}
			var toQuarantine []quarantineOp
			for pRows.Next() {
				var pid, pStatus, pJSON string
				if err := pRows.Scan(&pid, &pStatus, &pJSON); err == nil {
					pm := unmarshalMap(pJSON)
					if pm == nil {
						pm = make(map[string]any)
					}
					if wb, _ := pm["_writeback_pending"].(bool); wb {
						// #217: Direct apply (or terminal write) committed in SQLite
						// before its Markdown file was written. NEVER prune it; schedule
						// Markdown write-back repair right away!
						rep.NeedsWriteBack = append(rep.NeedsWriteBack, pid)
						continue
					}
					if seenProposalIDs[pid] {
						continue
					}
					if qMsg, isQ := quarantinedIDs[pid]; isQ {
						if !isTerminalProposalStatus(pStatus) {
							pm["_malformed_source"] = qMsg
							toQuarantine = append(toQuarantine, quarantineOp{pid: pid, payloadJSON: marshalJSONString(pm, "{}")})
						}
						continue
					}
					if sf, ok := stringField(pm, "source_file"); ok {
						cleanSF := filepath.Clean(sf)
						if mMsg, isMal := malformedProposalFiles[cleanSF]; isMal {
							if !isTerminalProposalStatus(pStatus) {
								pm["_malformed_source"] = mMsg
								toQuarantine = append(toQuarantine, quarantineOp{pid: pid, payloadJSON: marshalJSONString(pm, "{}")})
							}
							continue
						}
						if isUnderDir(propDir, cleanSF) && !seenProposalFiles[cleanSF] {
							// #62: Re-stat before pruning so a file created between Phase 1
							// read and Phase 2 commit is never dropped from SQLite.
							if _, serr := os.Stat(cleanSF); serr != nil && errors.Is(serr, os.ErrNotExist) {
								toDelete = append(toDelete, pid)
							}
						}
					}
				}
			}
			pRows.Close()
			for _, q := range toQuarantine {
				_, _ = tx.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, q.payloadJSON, q.pid)
			}
			for _, pid := range toDelete {
				_, _ = tx.ExecContext(ctx, `DELETE FROM proposals WHERE proposal_id = ?`, pid)
			}
			// #252: Deleting a pruned proposal cascade-deletes its file_snapshots row;
			// clear SnapshotID on any cached mirror entry for that proposal so the
			// next sync hits the zero-write fast path immediately.
			if len(toDelete) > 0 {
				delSet := make(map[string]bool, len(toDelete))
				for _, pid := range toDelete {
					delSet[pid] = true
				}
				for sp, ce := range newSnapCache {
					if delSet[ce.ProposalID] && ce.SnapshotID != "" {
						ce.SnapshotID = ""
						newSnapCache[sp] = ce
					}
				}
			}
		}
	}

	// 2. Ingest mirrored snapshots/<proposal_id>--rev<N>.json (or legacy <id>.json)
	// so revert survives DB rebuild. Only bind proposals.snapshot_id for applied/reverted
	// proposals (never bind leftover mirrors onto pending rows — Arch P2a), preferring
	// exact (patch_rev, patch_sha) match, then legacy patch_sha match, then exact rev (#184).
	type boundSnapChoice struct {
		snapshotID string
		rank       int // 3 = exactRev+patchSHA, 2 = legacy+patchSHA, 1 = exactRev only (#184)
	}
	chosenSnaps := make(map[string]boundSnapChoice)
	// Arch P1: Track verified mirrors carrying durable applied proof (AppliedAt != "")
	// so DB rebuilds persist "_applied_binding" when unambiguous.
	// #201: Also track exact-matching verified mirrors (same rev, patch_sha, destination)
	// for applied proposals lacking a durable record so one sync adopts "_applied_binding"
	// without mutating/stamping the mirror on disk.
	type appliedMirrorEntry struct {
		binding appliedProposalBinding
	}
	appliedMirrorsByProp := make(map[string][]appliedMirrorEntry)
	exactAdoptByProp := make(map[string]map[string]appliedProposalBinding)
	for _, item := range parsedSnaps {
		snap := item.snap
		var propRev int
		var propPatchSHA, propSnapID, propStatus, propTargetRef, propTargetPath string
		if err := tx.QueryRowContext(ctx, `SELECT patch_rev, patch_sha, snapshot_id, status, target_ref, target_path FROM proposals WHERE proposal_id = ?`, snap.ProposalID).Scan(&propRev, &propPatchSHA, &propSnapID, &propStatus, &propTargetRef, &propTargetPath); err != nil {
			// #228: Cache orphan snapshot mirrors whose proposal is gone so they
			// do not disable the incremental sync fast path permanently.
			newSnapCache[item.stat.path] = proposalSyncFileFingerprint{
				MtimeUnixNano: item.stat.mtime,
				CtimeUnixNano: item.stat.ctime,
				Size:          item.stat.size,
				Inode:         item.stat.inode,
				ProposalID:    snap.ProposalID,
				SnapshotID:    "",
			}
			continue
		}
		preBytes, derr := decodeAndVerifySnapshotMirror(snap)
		if derr != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped corrupt snapshot mirror %q: %v", item.name, derr))
			continue
		}
		existedInt := 0
		if snap.Existed {
			existedInt = 1
		}
		_, _ = tx.ExecContext(ctx, `
			INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(snapshot_id) DO NOTHING`,
			snap.SnapshotID, snap.ProposalID, snap.RootID, snap.RelPath, existedInt,
			snap.PreSHA, snap.PostSHA, preBytes, snap.CreatedAt,
		)
		newSnapCache[item.stat.path] = proposalSyncFileFingerprint{
			MtimeUnixNano: item.stat.mtime,
			CtimeUnixNano: item.stat.ctime,
			Size:          item.stat.size,
			Inode:         item.stat.inode,
			ProposalID:    snap.ProposalID,
			SnapshotID:    snap.SnapshotID,
		}
		if propStatus != "applied" && propStatus != "reverted" {
			continue
		}
		if strings.Contains(item.name, "--pre-revert-") {
			continue
		}
		if strings.TrimSpace(snap.AppliedAt) != "" {
			effRev := snapshotMirrorEffectiveRev(snap, item.name)
			if effRev <= 0 {
				effRev = max(snap.PatchRev, 1)
			}
			appliedMirrorsByProp[snap.ProposalID] = append(appliedMirrorsByProp[snap.ProposalID], appliedMirrorEntry{
				binding: appliedProposalBinding{
					SnapshotID: snap.SnapshotID,
					PatchRev:   effRev,
					PatchSHA:   strings.TrimSpace(snap.PatchSHA),
					RootID:     snap.RootID,
					RelPath:    cleanRelPath(snap.RelPath),
					PostSHA:    snap.PostSHA,
					AppliedAt:  strings.TrimSpace(snap.AppliedAt),
					AppliedBy:  strings.TrimSpace(snap.AppliedBy),
				},
			})
		}
		if !snapshotMatchesDestination(snap.RootID, snap.RelPath, memory.Proposal{TargetRef: propTargetRef, TargetPath: propTargetPath}) {
			continue
		}
		rank := 0
		if matches, exact := snapshotMirrorMatchesProposal(snap, item.name, propRev, propPatchSHA); matches {
			if exact {
				rank = 3
				if propStatus == "applied" && strings.TrimSpace(propPatchSHA) != "" &&
					strings.EqualFold(strings.TrimSpace(snap.PatchSHA), strings.TrimSpace(propPatchSHA)) {
					if exactAdoptByProp[snap.ProposalID] == nil {
						exactAdoptByProp[snap.ProposalID] = make(map[string]appliedProposalBinding)
					}
					exactAdoptByProp[snap.ProposalID][snap.SnapshotID] = appliedProposalBinding{
						SnapshotID: snap.SnapshotID,
						PatchRev:   max(propRev, 1),
						PatchSHA:   strings.TrimSpace(snap.PatchSHA),
						RootID:     snap.RootID,
						RelPath:    cleanRelPath(snap.RelPath),
						PostSHA:    snap.PostSHA,
					}
				}
			} else {
				rank = 2
			}
		} else {
			snapRev := snapshotMirrorEffectiveRev(snap, item.name)
			if propRev > 0 && (snapRev == propRev || (snapRev == 0 && propRev <= 1)) {
				rank = 1
			}
		}
		if rank == 0 {
			continue
		}
		prev, hasPrev := chosenSnaps[snap.ProposalID]
		if !hasPrev || rank > prev.rank {
			chosenSnaps[snap.ProposalID] = boundSnapChoice{snapshotID: snap.SnapshotID, rank: rank}
		}
	}
	for pid, choice := range chosenSnaps {
		if choice.rank >= 3 {
			// Exact rev+patch_sha mirror also repairs any stale cached snapshot_id.
			_, _ = tx.ExecContext(ctx, `UPDATE proposals SET snapshot_id = ? WHERE proposal_id = ?`, choice.snapshotID, pid)
		} else {
			_, _ = tx.ExecContext(ctx, `UPDATE proposals SET snapshot_id = ? WHERE proposal_id = ? AND snapshot_id = ''`, choice.snapshotID, pid)
		}
	}
	for pid, entries := range appliedMirrorsByProp {
		// Pick the unique highest-rev applied mirror (skip if multiple distinct
		// mirrors tie at the highest rev, leaving ambiguity for revert to refuse).
		maxRev := 0
		for _, ent := range entries {
			if ent.binding.PatchRev > maxRev {
				maxRev = ent.binding.PatchRev
			}
		}
		var top []appliedProposalBinding
		for _, ent := range entries {
			if ent.binding.PatchRev == maxRev {
				top = append(top, ent.binding)
			}
		}
		if len(top) != 1 {
			continue
		}
		best := top[0]
		var payloadJSON string
		if qerr := tx.QueryRowContext(ctx, `SELECT payload_json FROM proposals WHERE proposal_id = ?`, pid).Scan(&payloadJSON); qerr != nil {
			continue
		}
		pm := unmarshalMap(payloadJSON)
		if existingB, ok := extractAppliedBinding(pm); ok && existingB.PatchRev >= best.PatchRev {
			continue
		}
		pm = withAppliedBinding(pm, best)
		_, _ = tx.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pm, "{}"), pid)
	}
	// #201 + #203: Adopt "_applied_binding" once for applied proposals that lack a
	// binding (or only hold a binding for an older patch_rev), when verified mirrors
	// matching exact (patch_rev, patch_sha, destination) uniquely identify one
	// snapshot. Does NOT mutate/stamp the mirror file on disk.
	for pid, bySnap := range exactAdoptByProp {
		if len(bySnap) != 1 {
			continue
		}
		var only appliedProposalBinding
		for _, b := range bySnap {
			only = b
		}
		var pStatus, payloadJSON string
		if qerr := tx.QueryRowContext(ctx, `SELECT status, payload_json FROM proposals WHERE proposal_id = ?`, pid).Scan(&pStatus, &payloadJSON); qerr != nil || pStatus != "applied" {
			continue
		}
		pm := unmarshalMap(payloadJSON)
		if existingB, hasB := extractAppliedBinding(pm); hasB && existingB.PatchRev >= only.PatchRev {
			continue
		}
		pm = withAppliedBinding(pm, only)
		_, _ = tx.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pm, "{}"), pid)
	}

	if propDirScanned && len(malformedProposalFiles) == 0 && len(quarantinedIDs) == 0 && len(rep.NeedsWriteBack) == 0 {
		if cacheBytes, cerr := json.Marshal(proposalSyncCache{
			ContextSig: ctxSig,
			PropFiles:  newPropCache,
			SnapFiles:  newSnapCache,
		}); cerr == nil {
			_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES (?, ?)`, proposalSyncCacheMetaKey(propDir), string(cacheBytes))
		}
	}

	if err := tx.Commit(); err != nil {
		return rep, err
	}
	return rep, nil
}

// loadProposalReadOnly builds an up-to-date in-memory view of one proposal
// (merging SQLite and proposal_store Markdown when checkDisk is true) WITHOUT
// writing to SQLite, audit_events, or Markdown files. Uses the same merge and
// prune/malformed semantics as live sync so dry-run and live agree (#173).
func (e *CoreEngine) loadProposalReadOnly(ctx context.Context, proposalID string, checkDisk bool) (memory.Proposal, error) {
	dbProp, dbErr := e.getProposalByID(ctx, proposalID)
	hasDB := dbErr == nil
	if dbErr != nil && !errors.Is(dbErr, memory.ErrNotFound) && !errors.Is(dbErr, sql.ErrNoRows) {
		return memory.Proposal{}, dbErr
	}
	if !checkDisk || strings.TrimSpace(proposalID) == "" {
		if !hasDB {
			return memory.Proposal{}, fmt.Errorf("%w: proposal %q", memory.ErrNotFound, proposalID)
		}
		return dbProp, nil
	}

	_, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil {
		return memory.Proposal{}, err
	}
	if !enabled {
		if !hasDB {
			return memory.Proposal{}, fmt.Errorf("%w: proposal %q", memory.ErrNotFound, proposalID)
		}
		return dbProp, nil
	}

	propPath := filepath.Clean(filepath.Join(propDir, sanitizeFilePart(proposalID)+".md"))
	if _, statErr := os.Stat(propPath); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			// #173a: Match live sync pruning strictly — only prune when propDir itself
			// is present and readable (matching syncProposalsFromMarkdown's propDirScanned),
			// so an offline store or empty unmounted mountpoint preserves dbProp.
			if hasDB {
				// #244 pt 6: Match live sync — never treat a _writeback_pending row
				// as pruned just because its Markdown file has not been written yet.
				if wb, _ := dbProp.Payload["_writeback_pending"].(bool); wb {
					return dbProp, nil
				}
				if st, pErr := os.Stat(propDir); pErr == nil && st.IsDir() {
					if sf, ok := stringField(dbProp.Payload, "source_file"); ok {
						cleanSF := filepath.Clean(sf)
						if isUnderDir(propDir, cleanSF) {
							if _, sfErr := os.Stat(cleanSF); errors.Is(sfErr, os.ErrNotExist) {
								return memory.Proposal{}, fmt.Errorf("%w: proposal %q (source file pruned from proposal_store)", memory.ErrNotFound, proposalID)
							}
						}
					}
				}
				return dbProp, nil
			}
			return memory.Proposal{}, fmt.Errorf("%w: proposal %q", memory.ErrNotFound, proposalID)
		}
		return memory.Proposal{}, fmt.Errorf("stat proposal %q: %w", propPath, statErr)
	}

	singleWriteRootID := e.unambiguousWriteRootID(ctx)
	fallbackNow := e.nowRFC3339()

	p, perr := parseProposalMarkdown(propPath, fallbackNow)
	if perr != nil {
		var pe markdownParseError
		if errors.As(perr, &pe) {
			// #173b: Match live sync — malformed Markdown with no existing DB row is
			// skipped (never inserted), so both dry-run and live return ErrNotFound.
			if !hasDB {
				return memory.Proposal{}, fmt.Errorf("%w: proposal %q (malformed source not imported: %v)", memory.ErrNotFound, proposalID, pe.err)
			}
			if !isTerminalProposalStatus(dbProp.Status) {
				cp := dbProp
				pm := make(map[string]any, len(dbProp.Payload)+1)
				for k, v := range dbProp.Payload {
					pm[k] = v
				}
				pm["_malformed_source"] = fmt.Sprintf("malformed proposal %q: %v", propPath, pe.err)
				cp.Payload = pm
				return cp, nil
			}
			return dbProp, nil
		}
		return memory.Proposal{}, fmt.Errorf("read proposal %q: %w", propPath, perr)
	}
	if p.ProposalID != proposalID {
		if !hasDB {
			return memory.Proposal{}, fmt.Errorf("%w: proposal %q", memory.ErrNotFound, proposalID)
		}
		return dbProp, nil
	}

	var existingPtr *memory.Proposal
	if hasDB {
		existingPtr = &dbProp
	}
	merged := mergeDiskProposal(p, existingPtr, singleWriteRootID, e.loadAdoptedRootPairs(ctx))
	return merged.Prop, nil
}

// syncSingleProposalFromDisk refreshes one proposal (and its evidence subdir)
// from proposal_store Markdown into local SQLite before a single-proposal write
// (SUPERSEDE, evidence, approve, reject) so a stale local DB never overwrites
// a newer revision or attaches evidence to a superseded rev (#31).
func (e *CoreEngine) syncSingleProposalFromDisk(ctx context.Context, proposalID string) error {
	if strings.TrimSpace(proposalID) == "" {
		return nil
	}
	_, propDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return err
	}
	if err := e.checkProposalStoreAvailable(ctx, propDir); err != nil {
		return err
	}

	propPath := filepath.Clean(filepath.Join(propDir, sanitizeFilePart(proposalID)+".md"))
	if _, statErr := os.Stat(propPath); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			// #173a: Match full sync pruning — only prune when propDir itself is online.
			if st, pErr := os.Stat(propDir); pErr == nil && st.IsDir() {
				var pJSON string
				if e.handles.RO.QueryRowContext(ctx, `SELECT payload_json FROM proposals WHERE proposal_id = ?`, proposalID).Scan(&pJSON) == nil {
					pm := unmarshalMap(pJSON)
					if wb, _ := pm["_writeback_pending"].(bool); wb {
						// #217: Never prune a row whose Markdown file was not written yet.
						return nil
					}
					if sf, ok := stringField(pm, "source_file"); ok {
						cleanSF := filepath.Clean(sf)
						if isUnderDir(propDir, cleanSF) {
							if _, sfErr := os.Stat(cleanSF); errors.Is(sfErr, os.ErrNotExist) {
								_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM proposals WHERE proposal_id = ?`, proposalID)
							}
						}
					}
				}
			}
			return nil
		}
		return fmt.Errorf("stat proposal %q: %w", propPath, statErr)
	}

	singleWriteRootID := e.unambiguousWriteRootID(ctx)
	adoptedPairs := e.loadAdoptedRootPairs(ctx)
	fallbackNow := e.nowRFC3339()

	p, perr := parseProposalMarkdown(propPath, fallbackNow)
	if perr != nil {
		var pe markdownParseError
		if errors.As(perr, &pe) {
			// Quarantine any open DB row whose source file turned malformed.
			var pStatus, pJSON string
			if e.handles.RO.QueryRowContext(ctx, `SELECT status, payload_json FROM proposals WHERE proposal_id = ?`, proposalID).Scan(&pStatus, &pJSON) == nil && !isTerminalProposalStatus(pStatus) {
				pm := unmarshalMap(pJSON)
				if pm == nil {
					pm = make(map[string]any)
				}
				pm["_malformed_source"] = fmt.Sprintf("malformed proposal %q: %v", propPath, pe.err)
				_, _ = e.handles.RW.ExecContext(ctx, `UPDATE proposals SET payload_json = ? WHERE proposal_id = ?`, marshalJSONString(pm, "{}"), proposalID)
			}
			return nil
		}
		return fmt.Errorf("read proposal %q: %w", propPath, perr)
	}
	if p.ProposalID != proposalID {
		return nil
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existingPtr *memory.Proposal
	if exRow, qerr := scanProposal(tx.QueryRowContext(ctx, `SELECT `+proposalSelectCols+` FROM proposals WHERE proposal_id = ?`, p.ProposalID)); qerr == nil {
		existingPtr = &exRow
	}
	merged := mergeDiskProposal(p, existingPtr, singleWriteRootID, adoptedPairs)
	needsWriteBack := merged.NeedsWriteBack

	if !merged.SkipUpdate {
		mp := merged.Prop
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO proposals (
				proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path,
				base_sha, patch_rev, patch_sha, signature, summary, rationale, payload_json,
				evidence_ids_json, discussion_json, snapshot_id, status, created_by, revised_by,
				authors_json, approved_patch_rev, approved_patch_sha, approved_by, applied_by,
				created_at, resolved_at, resolved_by, resolution_note
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''))
			ON CONFLICT(proposal_id) DO UPDATE SET
				kind = excluded.kind,
				change_kind = excluded.change_kind,
				risk_class = excluded.risk_class,
				scope = excluded.scope,
				target_ref = excluded.target_ref,
				target_path = excluded.target_path,
				base_sha = excluded.base_sha,
				patch_rev = excluded.patch_rev,
				patch_sha = excluded.patch_sha,
				signature = excluded.signature,
				summary = excluded.summary,
				rationale = excluded.rationale,
				payload_json = excluded.payload_json,
				discussion_json = excluded.discussion_json,
				snapshot_id = excluded.snapshot_id,
				status = excluded.status,
				created_by = CASE WHEN excluded.created_by != '' THEN excluded.created_by ELSE proposals.created_by END,
				revised_by = excluded.revised_by,
				authors_json = excluded.authors_json,
				approved_patch_rev = excluded.approved_patch_rev,
				approved_patch_sha = excluded.approved_patch_sha,
				approved_by = excluded.approved_by,
				applied_by = CASE WHEN excluded.applied_by != '' THEN excluded.applied_by ELSE proposals.applied_by END,
				resolved_at = CASE WHEN excluded.resolved_at IS NOT NULL AND excluded.resolved_at != '' THEN excluded.resolved_at ELSE proposals.resolved_at END,
				resolved_by = CASE WHEN excluded.resolved_by IS NOT NULL AND excluded.resolved_by != '' THEN excluded.resolved_by ELSE proposals.resolved_by END,
				resolution_note = excluded.resolution_note`,
			mp.ProposalID, mp.Kind, mp.ChangeKind, mp.RiskClass, mp.Scope, mp.TargetRef, mp.TargetPath,
			mp.BaseSHA, mp.PatchRev, mp.PatchSHA, mp.Signature, mp.Summary, mp.Rationale,
			marshalJSONString(mp.Payload, "{}"), marshalJSONString(mp.EvidenceIDs, "[]"),
			marshalJSONString(mp.Discussion, "[]"), mp.SnapshotID, mp.Status, mp.CreatedBy, mp.RevisedBy,
			marshalJSONString(mp.Authors, "[]"), mp.ApprovedPatchRev, mp.ApprovedPatchSHA, mp.ApprovedBy, mp.AppliedBy,
			mp.CreatedAt, mp.ResolvedAt, mp.ResolvedBy, mp.ResolutionNote,
		); err != nil {
			return fmt.Errorf("sync single proposal %q: %w", proposalID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if needsWriteBack {
		_, _ = e.retryPendingWriteBacks(ctx, []string{proposalID})
	}
	return nil
}

// unambiguousWriteRootID returns the sole active writable root_id if and only
// if exactly one exists; returns "" when zero or multiple writable roots exist
// so root-omitted Markdown files never silently jump across workspaces (P1).
func (e *CoreEngine) unambiguousWriteRootID(ctx context.Context) string {
	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT root_id FROM knowledge_roots
		WHERE status = 'active'
		  AND access_mode IN ('write_target', 'read_write')
		  AND promotion_policy IN ('guardian', 'human_review', 'pr_only', 'auto')
		ORDER BY root_id ASC LIMIT 2`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 1 {
		return ids[0]
	}
	return ""
}

func parseProposalMarkdown(path, fallbackNow string) (memory.Proposal, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return memory.Proposal{}, err
	}
	return parseProposalMarkdownBytes(path, raw, fallbackNow)
}

func parseProposalMarkdownBytes(path string, raw []byte, fallbackNow string) (memory.Proposal, error) {
	fmRaw, body := splitMarkdownFrontmatter(string(raw))
	var fm proposalFrontmatter
	if fmRaw != "" {
		if err := yaml.Unmarshal([]byte(fmRaw), &fm); err != nil {
			return memory.Proposal{}, markdownParseError{fmt.Errorf("frontmatter yaml: %w", err)}
		}
	}

	id := strings.TrimSpace(fm.ID)
	if id == "" {
		id = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}

	propKind := "file_patch"
	changeKind := strings.ToLower(strings.TrimSpace(fm.Kind))
	switch changeKind {
	case "add", "modify", "delete":
		propKind = "file_patch"
	case "promote_to_target", "merge_memories", "retire_source", "flag_suspect", "file_patch", "custom":
		propKind = changeKind
		changeKind = ""
	case "":
		// Leave empty here; if a patch is present, EffectiveChangeKind derives
		// add/modify/delete from the unified diff instead of trusting a default (#20).
		changeKind = ""
	default:
		return memory.Proposal{}, markdownParseError{fmt.Errorf("invalid proposal kind %q", fm.Kind)}
	}

	status := strings.ToLower(strings.TrimSpace(fm.Status))
	if status != "" {
		switch status {
		case "pending", "approved", "rejected", "applied", "contested", "reverted":
		default:
			return memory.Proposal{}, markdownParseError{fmt.Errorf("invalid proposal status %q", fm.Status)}
		}
	}

	targetPath := cleanRelPath(fm.TargetPath)
	if targetPath == "." {
		targetPath = ""
	}
	targetRef := strings.TrimSpace(fm.TargetRef)
	if targetRef == "" {
		rootID := strings.TrimSpace(fm.RootID)
		if rootID != "" && targetPath != "" {
			targetRef = rootID + ":" + targetPath
		} else {
			targetRef = targetPath
		}
	}
	targetRef, targetPath = canonicalTargetRefAndPath(targetRef, targetPath)

	scope := strings.TrimSpace(fm.Scope)
	if scope == "" {
		if targetPath != "" {
			scope = "path:" + filepath.ToSlash(filepath.Dir(targetPath))
		} else {
			scope = "global"
		}
	}

	patchRev := fm.PatchRev
	if patchRev <= 0 {
		patchRev = 1
	}
	created, err := normalizeRFC3339UTC(fm.Created, fallbackNow)
	if err != nil {
		return memory.Proposal{}, markdownParseError{fmt.Errorf("proposal created timestamp: %w", err)}
	}

	problemSec, patchSec, payloadSec, discSec := parseProposalBodySections(body)
	patchText := extractFirstFencedBlock(patchSec)
	if propKind == "file_patch" && changeKind == "" && patchText == "" {
		changeKind = "modify"
	}
	summary := strings.TrimSpace(fm.Summary)
	if summary == "" {
		summary = strings.TrimSpace(fm.Signature)
	}
	if summary == "" {
		summary = firstNonEmptyLine(problemSec)
	}
	if summary == "" {
		summary = id
	}

	payload := map[string]any{
		"source_file": path,
	}
	// #47 + #94: Parse structured non-patch payload section if present, surfacing
	// malformed JSON as a parse error instead of silently dropping it.
	if extraBlock := extractFirstFencedBlock(payloadSec); strings.TrimSpace(extraBlock) != "" {
		var extra map[string]any
		if uerr := json.Unmarshal([]byte(extraBlock), &extra); uerr != nil {
			return memory.Proposal{}, markdownParseError{fmt.Errorf("invalid JSON in ## Payload section: %w", uerr)}
		}
		for k, v := range extra {
			if k == "source_file" || strings.HasPrefix(k, "_") {
				continue
			}
			payload[k] = v
		}
	}
	if strings.TrimSpace(fm.OpID) != "" {
		payload["op_id"] = strings.TrimSpace(fm.OpID)
	}
	if fm.OpSeq > 0 {
		payload["op_seq"] = fm.OpSeq
	}
	if strings.TrimSpace(fm.PrevOpID) != "" {
		payload["prev_op_id"] = strings.TrimSpace(fm.PrevOpID)
	}
	if patchText != "" {
		payload["patch"] = patchText
	} else if dp, ok := stringField(payload, "display_patch"); ok && strings.TrimSpace(dp) != "" {
		// #249 pt 1: Restore display diff stored in ## Payload for content_b64 proposals.
		patchText = dp
		payload["patch"] = dp
	}
	// #99b / #75 / #218: Always recompute patch_sha from the actual patch body
	// (and any exact-byte content_b64 payload) rather than trusting frontmatter
	// patch_sha (prevents edited Markdown bypassing pin).
	patchSHA := ""
	contentB64, _ := stringField(payload, "content_b64")
	if patchText != "" || strings.TrimSpace(contentB64) != "" {
		patchSHA = canonicalProposalPatchSHA(patchText, contentB64)
	}

	resolvedAt := ""
	if strings.TrimSpace(fm.ResolvedAt) != "" {
		rNorm, rerr := normalizeRFC3339UTC(fm.ResolvedAt, "")
		if rerr != nil {
			return memory.Proposal{}, markdownParseError{fmt.Errorf("proposal resolved_at timestamp: %w", rerr)}
		}
		resolvedAt = rNorm
	} else if status == "reverted" {
		if ts, ok := stringField(payload, "reverted_at"); ok && ts != "" {
			resolvedAt = ts
		}
	} else if status == "applied" {
		if ts, ok := stringField(payload, "applied_at"); ok && ts != "" {
			resolvedAt = ts
		}
	}

	return memory.Proposal{
		ProposalID:       id,
		Kind:             propKind,
		ChangeKind:       changeKind,
		RiskClass:        strings.TrimSpace(fm.RiskClass),
		Scope:            scope,
		TargetRef:        targetRef,
		TargetPath:       targetPath,
		BaseSHA:          strings.TrimSpace(fm.BaseSHA),
		PatchRev:         patchRev,
		PatchSHA:         patchSHA,
		Signature:        strings.TrimSpace(fm.Signature),
		Summary:          summary,
		Rationale:        strings.TrimSpace(problemSec),
		Payload:          payload,
		Discussion:       parseDiscussionLines(discSec),
		SnapshotID:       strings.TrimSpace(fm.SnapshotID),
		Status:           status,
		CreatedBy:        strings.TrimSpace(fm.CreatedBy),
		RevisedBy:        strings.TrimSpace(fm.RevisedBy),
		Authors:          fm.Authors,
		ApprovedPatchRev: fm.ApprovedPatchRev,
		ApprovedPatchSHA: strings.TrimSpace(fm.ApprovedPatchSHA),
		ApprovedBy:       strings.TrimSpace(fm.ApprovedBy),
		AppliedBy:        strings.TrimSpace(fm.AppliedBy),
		CreatedAt:        created,
		ResolvedAt:       resolvedAt,
		ResolvedBy:       strings.TrimSpace(fm.ResolvedBy),
		ResolutionNote:   strings.TrimSpace(fm.ResolutionNote),
	}, nil
}

func splitMarkdownFrontmatter(s string) (fm, body string) {
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return "", norm
	}
	rest := strings.TrimPrefix(norm, "---\n")
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return "", norm
	}
	after := rest[idx+4:]
	after = strings.TrimPrefix(after, "\n")
	return rest[:idx], after
}

// fenceForBlock returns a backtick fence string strictly longer than any
// consecutive run of backticks inside content (minimum 3 backticks).
func fenceForBlock(content string) string {
	maxRun := 0
	curRun := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '`' {
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	return strings.Repeat("`", max(3, maxRun+1))
}

// parseOpeningFence matches a CommonMark fenced code block opener strictly at
// column 0 (>=3 consecutive '`' or '~'). Requiring column 0 guarantees unified
// diff body lines (which start with ' ', '+', '-', or '@') cannot open or close
// fences even when reading legacy 3-backtick proposal files.
func parseOpeningFence(line string) (char byte, length int, ok bool) {
	if len(line) < 3 {
		return 0, 0, false
	}
	ch := line[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(line) && line[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(line[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

// isClosingFence matches a CommonMark closing fence strictly at column 0:
// at least minLen repetitions of char followed only by optional spaces/tabs.
func isClosingFence(line string, char byte, minLen int) bool {
	if len(line) < minLen || line[0] != char {
		return false
	}
	n := 0
	for n < len(line) && line[n] == char {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.Trim(line[n:], " \t") == ""
}

func isColumn0SectionHeading(line, heading string) bool {
	if len(line) < len(heading) {
		return false
	}
	if !strings.EqualFold(line[:len(heading)], heading) {
		return false
	}
	if len(line) == len(heading) {
		return true
	}
	switch line[len(heading)] {
	case ' ', '\t', '(', ':':
		return true
	default:
		return false
	}
}

// sanitizeRationaleForMarkdown prevents free-form rationale text from corrupting
// the surrounding proposal Markdown structure:
//   - Column-0 "## Problem" / "## Patch" / "## Discussion" outside code fences
//     are downgraded to "### ..." so they cannot hijack section splitting.
//   - Any code fence left unclosed in the rationale is automatically closed at
//     the end so it cannot swallow "## Patch (rev N)".
func sanitizeRationaleForMarkdown(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	inFence := false
	var fenceChar byte
	var fenceLen int
	out := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		if inFence {
			if isClosingFence(line, fenceChar, fenceLen) {
				inFence = false
			}
			out = append(out, line)
			continue
		}
		if ch, n, ok := parseOpeningFence(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			out = append(out, line)
			continue
		}
		if isColumn0SectionHeading(line, "## problem") ||
			isColumn0SectionHeading(line, "## patch") ||
			isColumn0SectionHeading(line, "## payload") ||
			isColumn0SectionHeading(line, "## discussion") {
			out = append(out, "#"+line)
			continue
		}
		out = append(out, line)
	}
	if inFence {
		out = append(out, strings.Repeat(string(fenceChar), fenceLen))
	}
	return strings.Join(out, "\n")
}

func parseProposalBodySections(body string) (problem, patchSec, payloadSec, discussion string) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	cur := "problem"
	inFence := false
	var fenceChar byte
	var fenceLen int
	var probLines, patchLines, payloadLines, discLines []string
	for _, line := range lines {
		if inFence {
			if isClosingFence(line, fenceChar, fenceLen) {
				inFence = false
			}
		} else {
			if ch, n, ok := parseOpeningFence(line); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
			} else if isColumn0SectionHeading(line, "## problem") {
				cur = "problem"
				continue
			} else if isColumn0SectionHeading(line, "## patch") {
				// Always take the LAST "## Patch" section so any quoted heading
				// earlier in prose cannot hijack the actual patch block.
				cur = "patch"
				patchLines = nil
				continue
			} else if isColumn0SectionHeading(line, "## payload") {
				cur = "payload"
				payloadLines = nil
				continue
			} else if isColumn0SectionHeading(line, "## discussion") {
				cur = "discussion"
				continue
			}
		}
		switch cur {
		case "problem":
			probLines = append(probLines, line)
		case "patch":
			patchLines = append(patchLines, line)
		case "payload":
			payloadLines = append(payloadLines, line)
		case "discussion":
			discLines = append(discLines, line)
		}
	}
	return strings.TrimSpace(strings.Join(probLines, "\n")),
		strings.Trim(strings.Join(patchLines, "\n"), "\n"),
		strings.Trim(strings.Join(payloadLines, "\n"), "\n"),
		strings.TrimSpace(strings.Join(discLines, "\n"))
}

func extractFirstFencedBlock(sec string) string {
	lines := strings.Split(strings.ReplaceAll(sec, "\r\n", "\n"), "\n")
	inFence := false
	var fenceChar byte
	var fenceLen int
	var block []string
	for _, line := range lines {
		if !inFence {
			if ch, n, ok := parseOpeningFence(line); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
			}
			continue
		}
		if isClosingFence(line, fenceChar, fenceLen) {
			break
		}
		block = append(block, line)
	}
	if len(block) == 0 {
		return ""
	}
	return strings.Join(block, "\n") + "\n"
}

func parseDiscussionLines(sec string) []memory.DiscussionNote {
	if strings.TrimSpace(sec) == "" {
		return nil
	}
	var out []memory.DiscussionNote
	for _, line := range strings.Split(sec, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		t = strings.TrimPrefix(t, "- ")
		if m := discussionLineRe.FindStringSubmatch(t); m != nil {
			out = append(out, memory.DiscussionNote{
				Timestamp: strings.TrimSpace(m[1]),
				Actor:     strings.TrimSpace(m[2]),
				Body:      strings.TrimSpace(m[3]),
			})
			continue
		}
		out = append(out, memory.DiscussionNote{Body: t})
	}
	return out
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return fsutil.AtomicWriteFile(path, data, perm)
}

func isUnderDir(parent, target string) bool {
	if strings.TrimSpace(parent) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}
