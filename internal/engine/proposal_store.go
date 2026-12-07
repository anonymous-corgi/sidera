package engine

import (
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
	Status           string   `yaml:"status,omitempty"`
	CreatedBy        string   `yaml:"created_by,omitempty"`
	RevisedBy        string   `yaml:"revised_by,omitempty"`
	Authors          []string `yaml:"authors,omitempty"`
	ApprovedPatchRev int      `yaml:"approved_patch_rev,omitempty"`
	ApprovedPatchSHA string   `yaml:"approved_patch_sha,omitempty"`
	ApprovedBy       string   `yaml:"approved_by,omitempty"`
	AppliedBy        string   `yaml:"applied_by,omitempty"`
	Created          string   `yaml:"created,omitempty"`
}

// evidenceFrontmatter matches the 1:1 per-session immutable Markdown evidence file contract.
type evidenceFrontmatter struct {
	ProposalID    string `yaml:"proposal_id"`
	Kind          string `yaml:"kind"` // hit | verified | failed | objection
	PatchRev      int    `yaml:"patch_rev"`
	PatchSHA      string `yaml:"patch_sha,omitempty"`
	RootConvID    string `yaml:"root_conv_id"`
	TaskID        string `yaml:"task_id"`
	TaskType      string `yaml:"task_type,omitempty"`
	Identity      string `yaml:"identity,omitempty"`
	ObjectionType string `yaml:"objection_type,omitempty"`
	Created       string `yaml:"created"`
}

// fileSnapshotDisk is the portable snapshot mirror written to proposal_store/snapshots/
// so one-step revert survives a full local SQLite DB drop & rebuild.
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

func (e *CoreEngine) resolveProposalStoreDirs(overrideDir string) (base, propDir, evDir, snapDir string, enabled bool, err error) {
	dir := strings.TrimSpace(overrideDir)
	if dir == "" {
		dir = strings.TrimSpace(e.cfg.ProposalStore.Dir)
	}
	if dir == "" {
		return "", "", "", "", false, nil
	}
	base, err = config.ExpandPath(dir)
	if err != nil {
		return "", "", "", "", false, err
	}
	pSub := e.cfg.ProposalStore.ProposalsSubdir
	if pSub == "" {
		pSub = "proposals"
	}
	eSub := e.cfg.ProposalStore.EvidenceSubdir
	if eSub == "" {
		eSub = "evidence"
	}
	sSub := e.cfg.ProposalStore.SnapshotsSubdir
	if sSub == "" {
		sSub = "snapshots"
	}
	return base, filepath.Join(base, pSub), filepath.Join(base, eSub), filepath.Join(base, sSub), true, nil
}

// canonicalPatchSHA computes a stable SHA-256 hex digest for a unified diff patch.
func canonicalPatchSHA(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	norm := strings.TrimRight(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") + "\n"
	return sha256Hex([]byte(norm))
}

// proposalStatusRank defines the monotonic lifecycle rank at the same patch_rev (#35):
// open (pending/contested/approved) < applied < reverted/rejected.
func proposalStatusRank(status string) int {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "contested", "approved":
		return 1
	case "applied":
		return 2
	case "reverted", "rejected":
		return 3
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
	var extra map[string]any
	for k, v := range payload {
		if k == "patch" || k == "source_file" || strings.HasPrefix(k, "_") {
			continue
		}
		if extra == nil {
			extra = make(map[string]any)
		}
		extra[k] = v
	}
	return extra
}

// writeProposalMarkdown writes/updates proposals/<id>.md atomically when proposal_store is configured,
// enforcing CAS against higher disk patch_rev or higher monotonic status rank (#32).
func (e *CoreEngine) writeProposalMarkdown(p memory.Proposal) (string, error) {
	_, propDir, _, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", err
	}
	if err := fsutil.EnsureDir(propDir, 0o755); err != nil {
		return "", fmt.Errorf("create proposals dir: %w", err)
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
			if diskRev > localRev {
				return "", fmt.Errorf("refusing to overwrite %q: disk patch_rev %d > local patch_rev %d", dest, diskRev, localRev)
			}
			if diskRev == localRev && proposalStatusRank(diskFM.Status) > proposalStatusRank(p.Status) {
				return "", fmt.Errorf("refusing to downgrade %q status from %q to %q at rev %d", dest, diskFM.Status, p.Status, localRev)
			}
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "", fmt.Errorf("read existing proposal file %q before write: %w", dest, rerr)
	}

	fmKind := p.ChangeKind
	if fmKind == "" {
		fmKind = p.Kind
	}
	rootID := ""
	if parts := strings.SplitN(p.TargetRef, ":", 2); len(parts) == 2 {
		rootID = parts[0]
	}
	patchStr, _ := stringField(p.Payload, "patch")
	patchSHA := strings.TrimSpace(p.PatchSHA)
	if strings.TrimSpace(patchStr) != "" {
		patchSHA = canonicalPatchSHA(patchStr)
	}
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
		Status:           p.Status,
		CreatedBy:        p.CreatedBy,
		RevisedBy:        p.RevisedBy,
		Authors:          collectProposalAuthors(p),
		ApprovedPatchRev: p.ApprovedPatchRev,
		ApprovedPatchSHA: p.ApprovedPatchSHA,
		ApprovedBy:       p.ApprovedBy,
		AppliedBy:        p.AppliedBy,
		Created:          p.CreatedAt,
	}
	if fm.Signature == "" {
		fm.Signature = p.Summary
	}

	fmBytes, err := yaml.Marshal(fm)
	if err != nil {
		return "", err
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
	if strings.TrimSpace(patchStr) != "" {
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

	if err := atomicWriteFile(dest, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

func (e *CoreEngine) evidenceMarkdownPath(ev memory.ProposalEvidence) (string, bool, error) {
	_, _, evDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", false, err
	}
	dir := filepath.Join(evDir, sanitizeFilePart(ev.ProposalID))
	fileName := fmt.Sprintf("%s--%s--rev%d--%s.md",
		sanitizeFilePart(ev.RootConvID),
		sanitizeFilePart(ev.TaskID),
		max(ev.PatchRev, 1),
		sanitizeFilePart(ev.Kind),
	)
	return filepath.Join(dir, fileName), true, nil
}

// writeEvidenceMarkdown writes one immutable per-session evidence file:
// <evidence_dir>/<proposal_id>/<root_conv_id>--<task_id>--rev<patch_rev>--<kind>.md.
func (e *CoreEngine) writeEvidenceMarkdown(ev memory.ProposalEvidence, counterPatch string) (string, error) {
	dest, enabled, err := e.evidenceMarkdownPath(ev)
	if err != nil || !enabled {
		return "", err
	}
	if err := fsutil.EnsureDir(filepath.Dir(dest), 0o755); err != nil {
		return "", fmt.Errorf("create evidence dir: %w", err)
	}

	fm := evidenceFrontmatter{
		ProposalID:    ev.ProposalID,
		Kind:          ev.Kind,
		PatchRev:      max(ev.PatchRev, 1),
		PatchSHA:      ev.PatchSHA,
		RootConvID:    ev.RootConvID,
		TaskID:        ev.TaskID,
		TaskType:      ev.TaskType,
		Identity:      ev.Identity,
		ObjectionType: ev.ObjectionType,
		Created:       ev.CreatedAt,
	}
	fmBytes, err := yaml.Marshal(fm)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("---\n")
	b.Write(fmBytes)
	b.WriteString("---\n\n")
	if strings.TrimSpace(ev.Note) != "" {
		b.WriteString(strings.TrimSpace(ev.Note))
		b.WriteString("\n")
	}
	if strings.TrimSpace(counterPatch) != "" {
		patchBody := strings.TrimSuffix(strings.ReplaceAll(counterPatch, "\r\n", "\n"), "\n")
		fence := fenceForBlock(patchBody)
		b.WriteString("\n" + fence + "diff\n")
		b.WriteString(patchBody)
		b.WriteString("\n" + fence + "\n")
	}

	if err := atomicWriteFile(dest, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

// ErrSnapshotMirrorExists indicates a pre-apply snapshot mirror already exists
// on disk at the target (proposal_id, patch_rev) slot (#107).
var ErrSnapshotMirrorExists = errors.New("snapshot mirror already exists")

func snapshotMirrorFileName(proposalID string, patchRev int) string {
	return fmt.Sprintf("%s--rev%d.json", sanitizeFilePart(proposalID), max(patchRev, 1))
}

func (e *CoreEngine) writeSnapshotMirror(snap fileSnapshotDisk) (string, error) {
	_, _, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return "", err
	}
	if err := fsutil.EnsureDir(snapDir, 0o755); err != nil {
		return "", fmt.Errorf("create snapshots dir: %w", err)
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
	_, _, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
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
	_, _, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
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

// loadSnapshotMirrorForProposal loads the pre-apply snapshot mirror matching
// (proposalID, patchRev, patchSHA), preferring exact rev and falling back to
// legacy unversioned <id>.json only when compatible (#172).
func (e *CoreEngine) loadSnapshotMirrorForProposal(proposalID string, patchRev int, patchSHA string) (*fileSnapshotDisk, error) {
	_, _, _, snapDir, enabled, err := e.resolveProposalStoreDirs("")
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
		if _, werr := e.writeProposalMarkdown(p); werr != nil {
			warnings = append(warnings, fmt.Sprintf("retry markdown write-back for %q failed: %v", pid, werr))
			continue
		}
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
	SyncedEvidence  int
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
// so dry-run previews and live syncs stay 100% consistent (#173, P1).
func mergeDiskProposal(disk memory.Proposal, existing *memory.Proposal, singleWriteRootID string) mergedProposalResult {
	res := mergedProposalResult{}
	p := disk
	incomingRev := max(p.PatchRev, 1)
	p.PatchRev = incomingRev
	hasExisting := existing != nil

	// #24: Never lower patch_rev during off-tx sync (protects against a
	// concurrent local SUPERSEDE between Phase 1 read and Phase 2 upsert).
	if hasExisting && incomingRev < existing.PatchRev {
		res.Prop = *existing
		res.SkipUpdate = true
		res.Warnings = append(res.Warnings, fmt.Sprintf("sync kept DB row for %q: disk patch_rev %d < DB patch_rev %d", p.ProposalID, incomingRev, existing.PatchRev))
		return res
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
	destChanged := false
	if hasExisting && isFileProp {
		exRef, _ := canonicalTargetRefAndPath(existing.TargetRef, existing.TargetPath)
		if exRef != "" && p.TargetRef != exRef {
			destChanged = true
			if incomingRev == existing.PatchRev && !isTerminalProposalStatus(existing.Status) {
				setMalformed(fmt.Sprintf("proposal %q destination changed from %q to %q at same patch_rev %d; increment patch_rev or supersede for fresh review", p.ProposalID, exRef, p.TargetRef, incomingRev))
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

	if p.SnapshotID == "" && hasExisting {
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
		if p.ResolutionNote == "" {
			p.ResolutionNote = existing.ResolutionNote
		}
		// #47: Preserve non-internal existing payload keys (e.g. keep_id, supersede_ids,
		// content) when syncing legacy Markdown files that omit a ## Payload section.
		if len(existing.Payload) > 0 {
			if p.Payload == nil {
				p.Payload = make(map[string]any)
			}
			for k, v := range existing.Payload {
				if k == "patch" || k == "source_file" || strings.HasPrefix(k, "_") {
					continue
				}
				if _, present := p.Payload[k]; !present {
					p.Payload[k] = v
				}
			}
		}
	} else {
		p.Authors = collectProposalAuthors(p)
	}

	res.Prop = p
	return res
}

// syncProposalsFromMarkdown ingests Markdown proposals, per-session evidence
// files, and mirrored snapshots from proposal_store into local SQLite.
// All disk reads and parsing happen BEFORE opening the SQLite write transaction
// so slow/network mounts never hold the SQLite write lock. Non-ENOENT I/O errors
// abort before pruning; malformed or duplicate-ID files emit warnings and
// quarantine stale open DB rows without blocking healthy proposals.
func (e *CoreEngine) syncProposalsFromMarkdown(ctx context.Context, overrideDir string) (proposalSyncReport, error) {
	rep := proposalSyncReport{}
	_, propDir, evDir, snapDir, enabled, err := e.resolveProposalStoreDirs(overrideDir)
	if err != nil {
		return rep, err
	}
	if !enabled {
		return rep, nil
	}

	singleWriteRootID := e.unambiguousWriteRootID(ctx)
	fallbackNow := e.nowRFC3339()

	// -----------------------------------------------------------------------
	// Phase 1: Read & parse everything from disk outside any SQLite transaction.
	// -----------------------------------------------------------------------
	type parsedPropItem struct {
		path string
		prop memory.Proposal
	}
	var rawProps []parsedPropItem
	seenProposalFiles := make(map[string]bool)
	malformedProposalFiles := make(map[string]string) // cleanPath -> error
	propDirScanned := false

	if entries, rerr := os.ReadDir(propDir); rerr == nil {
		propDirScanned = true
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
				continue
			}
			fullPath := filepath.Clean(filepath.Join(propDir, entry.Name()))
			seenProposalFiles[fullPath] = true
			p, perr := parseProposalMarkdown(fullPath, fallbackNow)
			if perr != nil {
				var pe markdownParseError
				if errors.As(perr, &pe) {
					msg := fmt.Sprintf("malformed proposal %q: %v", fullPath, pe.err)
					rep.Warnings = append(rep.Warnings, "skipped "+msg)
					malformedProposalFiles[fullPath] = msg
					continue
				}
				return rep, fmt.Errorf("read proposal %q: %w", fullPath, perr)
			}
			rawProps = append(rawProps, parsedPropItem{path: fullPath, prop: p})
		}
	} else if os.IsNotExist(rerr) {
		propDirScanned = true
	} else {
		return rep, fmt.Errorf("read proposals dir %q: %w", propDir, rerr)
	}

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
	seenProposalIDs := make(map[string]bool)
	quarantinedIDs := make(map[string]string)
	for _, id := range idOrder {
		items := byPropID[id]
		if len(items) == 1 {
			parsedProps = append(parsedProps, items[0])
			seenProposalIDs[id] = true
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
		} else {
			msg := fmt.Sprintf("duplicate proposal id %q across non-canonical files %v", id, skipped)
			rep.Warnings = append(rep.Warnings, "quarantined "+msg)
			quarantinedIDs[id] = msg
		}
	}

	type parsedEvItem struct {
		path string
		ev   memory.ProposalEvidence
	}
	var parsedEvs []parsedEvItem
	seenEvidenceFiles := make(map[string]bool)
	evDirScanned := false

	if propDirs, rerr := os.ReadDir(evDir); rerr == nil {
		evDirScanned = true
		sort.Slice(propDirs, func(i, j int) bool { return propDirs[i].Name() < propDirs[j].Name() })
		for _, pd := range propDirs {
			if !pd.IsDir() {
				continue
			}
			sub := filepath.Join(evDir, pd.Name())
			files, ferr := os.ReadDir(sub)
			if ferr != nil {
				if os.IsNotExist(ferr) {
					continue
				}
				return rep, fmt.Errorf("read evidence dir %q: %w", sub, ferr)
			}
			sort.Slice(files, func(i, j int) bool { return files[i].Name() < files[j].Name() })
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".md") {
					continue
				}
				fullPath := filepath.Clean(filepath.Join(sub, f.Name()))
				seenEvidenceFiles[fullPath] = true
				ev, eerr := parseEvidenceMarkdown(fullPath, pd.Name(), fallbackNow)
				if eerr != nil {
					var pe markdownParseError
					if errors.As(eerr, &pe) {
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped malformed evidence %q: %v", fullPath, pe.err))
						continue
					}
					return rep, fmt.Errorf("read evidence %q: %w", fullPath, eerr)
				}
				parsedEvs = append(parsedEvs, parsedEvItem{path: fullPath, ev: ev})
			}
		}
	} else if os.IsNotExist(rerr) {
		evDirScanned = true
	} else {
		return rep, fmt.Errorf("read evidence dir %q: %w", evDir, rerr)
	}

	type parsedSnapItem struct {
		name string
		snap fileSnapshotDisk
	}
	var parsedSnaps []parsedSnapItem
	if snapFiles, rerr := os.ReadDir(snapDir); rerr == nil {
		for _, sf := range snapFiles {
			if sf.IsDir() || !strings.HasSuffix(strings.ToLower(sf.Name()), ".json") {
				continue
			}
			fullPath := filepath.Join(snapDir, sf.Name())
			data, err := os.ReadFile(fullPath)
			if err != nil {
				return rep, fmt.Errorf("read snapshot mirror %q: %w", fullPath, err)
			}
			var snap fileSnapshotDisk
			if err := json.Unmarshal(data, &snap); err != nil || snap.ProposalID == "" {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped malformed snapshot mirror %q", fullPath))
				continue
			}
			parsedSnaps = append(parsedSnaps, parsedSnapItem{name: sf.Name(), snap: snap})
		}
	} else if !os.IsNotExist(rerr) {
		return rep, fmt.Errorf("read snapshots dir %q: %w", snapDir, rerr)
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
		merged := mergeDiskProposal(item.prop, existingPtr, singleWriteRootID)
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
				status = excluded.status,
				created_by = CASE WHEN excluded.created_by != '' THEN excluded.created_by ELSE proposals.created_by END,
				revised_by = excluded.revised_by,
				authors_json = excluded.authors_json,
				approved_patch_rev = excluded.approved_patch_rev,
				approved_patch_sha = excluded.approved_patch_sha,
				approved_by = excluded.approved_by,
				applied_by = CASE WHEN excluded.applied_by != '' THEN excluded.applied_by ELSE proposals.applied_by END`,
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
	}

	// #23 & #26: Quarantine open DB rows whose source Markdown failed to parse
	// or collided on duplicate IDs so live curator never applies stale rows, and
	// prune rows whose Markdown source file was deleted.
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
					if seenProposalIDs[pid] {
						continue
					}
					pm := unmarshalMap(pJSON)
					if pm == nil {
						pm = make(map[string]any)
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
		}
	}

	// 2. Upsert evidence (emitting a warning for orphaned evidence whose proposal has no DB row).
	for _, item := range parsedEvs {
		ev := item.ev
		var exists int
		_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM proposals WHERE proposal_id = ?`, ev.ProposalID).Scan(&exists)
		if exists == 0 {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("orphaned evidence %q references missing or malformed proposal %q", item.path, ev.ProposalID))
			continue
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO proposal_evidence (
				evidence_id, proposal_id, kind, patch_rev, patch_sha, root_conv_id, task_id,
				task_type, identity, objection_type, note, source_file, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(proposal_id, patch_rev, root_conv_id, task_id, kind) DO UPDATE SET
				patch_sha = excluded.patch_sha,
				task_type = excluded.task_type,
				identity = excluded.identity,
				objection_type = excluded.objection_type,
				note = excluded.note,
				source_file = excluded.source_file,
				created_at = excluded.created_at`,
			e.newID("evi"), ev.ProposalID, ev.Kind, max(ev.PatchRev, 1), ev.PatchSHA, ev.RootConvID, ev.TaskID,
			ev.TaskType, ev.Identity, ev.ObjectionType, ev.Note, item.path, ev.CreatedAt,
		)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped evidence %q on upsert: %v", item.path, err))
			continue
		}
		rep.SyncedEvidence++
	}

	// Prune evidence rows whose Markdown source file belonged to evDir and was deleted.
	if evDirScanned {
		eRows, eerr := tx.QueryContext(ctx, `SELECT evidence_id, source_file FROM proposal_evidence WHERE source_file != ''`)
		if eerr == nil {
			var toDelete []string
			for eRows.Next() {
				var eid, sf string
				if err := eRows.Scan(&eid, &sf); err == nil {
					cleanSF := filepath.Clean(sf)
					if isUnderDir(evDir, cleanSF) && !seenEvidenceFiles[cleanSF] {
						// #62: Re-stat before pruning concurrently created evidence files.
						if _, serr := os.Stat(cleanSF); serr != nil && errors.Is(serr, os.ErrNotExist) {
							toDelete = append(toDelete, eid)
						}
					}
				}
			}
			eRows.Close()
			for _, eid := range toDelete {
				_, _ = tx.ExecContext(ctx, `DELETE FROM proposal_evidence WHERE evidence_id = ?`, eid)
			}
		}
	}

	// Recompute proposals.last_evidence_at accurately using time.Time (never raw string MAX).
	for pid := range seenProposalIDs {
		tsRows, terr := tx.QueryContext(ctx, `SELECT created_at FROM proposal_evidence WHERE proposal_id = ?`, pid)
		if terr != nil {
			continue
		}
		var maxTime time.Time
		hasMax := false
		for tsRows.Next() {
			var tsStr string
			if err := tsRows.Scan(&tsStr); err == nil {
				if parsed, perr := time.Parse(time.RFC3339Nano, tsStr); perr == nil {
					if !hasMax || parsed.After(maxTime) {
						maxTime = parsed.UTC()
						hasMax = true
					}
				}
			}
		}
		tsRows.Close()
		if hasMax {
			_, _ = tx.ExecContext(ctx, `UPDATE proposals SET last_evidence_at = ? WHERE proposal_id = ?`, maxTime.Format(time.RFC3339Nano), pid)
		} else {
			_, _ = tx.ExecContext(ctx, `UPDATE proposals SET last_evidence_at = NULL WHERE proposal_id = ?`, pid)
		}
	}

	// 3. Ingest mirrored snapshots/<proposal_id>--rev<N>.json (or legacy <id>.json)
	// so revert survives DB rebuild, binding snapshot_id strictly by (patch_rev, patch_sha) (#172).
	type boundSnapChoice struct {
		snapshotID string
		exactRev   bool
	}
	chosenSnaps := make(map[string]boundSnapChoice)
	for _, item := range parsedSnaps {
		snap := item.snap
		var propRev int
		var propPatchSHA, propSnapID string
		if err := tx.QueryRowContext(ctx, `SELECT patch_rev, patch_sha, snapshot_id FROM proposals WHERE proposal_id = ?`, snap.ProposalID).Scan(&propRev, &propPatchSHA, &propSnapID); err != nil {
			continue
		}
		preBytes, _ := base64.StdEncoding.DecodeString(snap.PreContentB64)
		if preBytes == nil {
			preBytes = []byte{}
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
		if propSnapID != "" {
			continue
		}
		if matches, exact := snapshotMirrorMatchesProposal(snap, item.name, propRev, propPatchSHA); matches {
			prev, hasPrev := chosenSnaps[snap.ProposalID]
			if !hasPrev || (exact && !prev.exactRev) {
				chosenSnaps[snap.ProposalID] = boundSnapChoice{snapshotID: snap.SnapshotID, exactRev: exact}
			}
		}
	}
	for pid, choice := range chosenSnaps {
		_, _ = tx.ExecContext(ctx, `UPDATE proposals SET snapshot_id = ? WHERE proposal_id = ? AND snapshot_id = ''`, choice.snapshotID, pid)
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

	_, propDir, _, _, enabled, err := e.resolveProposalStoreDirs("")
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
			// #173a: Match live sync pruning strictly — if the DB row's source_file
			// belonged to propDir and no longer exists on disk, treat as pruned (ErrNotFound).
			if hasDB {
				if sf, ok := stringField(dbProp.Payload, "source_file"); ok {
					cleanSF := filepath.Clean(sf)
					if isUnderDir(propDir, cleanSF) {
						if _, sfErr := os.Stat(cleanSF); errors.Is(sfErr, os.ErrNotExist) {
							return memory.Proposal{}, fmt.Errorf("%w: proposal %q (source file pruned from proposal_store)", memory.ErrNotFound, proposalID)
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
	merged := mergeDiskProposal(p, existingPtr, singleWriteRootID)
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
	_, propDir, evDir, _, enabled, err := e.resolveProposalStoreDirs("")
	if err != nil || !enabled {
		return err
	}

	propPath := filepath.Clean(filepath.Join(propDir, sanitizeFilePart(proposalID)+".md"))
	if _, statErr := os.Stat(propPath); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			// #173a: Match full sync pruning — if a DB row's source_file belonged
			// to propDir and was deleted from disk, prune it here too.
			var pJSON string
			if e.handles.RO.QueryRowContext(ctx, `SELECT payload_json FROM proposals WHERE proposal_id = ?`, proposalID).Scan(&pJSON) == nil {
				if sf, ok := stringField(unmarshalMap(pJSON), "source_file"); ok {
					cleanSF := filepath.Clean(sf)
					if isUnderDir(propDir, cleanSF) {
						if _, sfErr := os.Stat(cleanSF); errors.Is(sfErr, os.ErrNotExist) {
							_, _ = e.handles.RW.ExecContext(ctx, `DELETE FROM proposals WHERE proposal_id = ?`, proposalID)
						}
					}
				}
			}
			return nil
		}
		return fmt.Errorf("stat proposal %q: %w", propPath, statErr)
	}

	singleWriteRootID := e.unambiguousWriteRootID(ctx)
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

	// Also read any evidence files under evidence/<proposal_id>/ outside the tx.
	type evItem struct {
		path string
		ev   memory.ProposalEvidence
	}
	var parsedEvs []evItem
	subDir := filepath.Join(evDir, sanitizeFilePart(proposalID))
	if files, rerr := os.ReadDir(subDir); rerr == nil {
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".md") {
				continue
			}
			fullPath := filepath.Clean(filepath.Join(subDir, f.Name()))
			if ev, eerr := parseEvidenceMarkdown(fullPath, proposalID, fallbackNow); eerr == nil {
				parsedEvs = append(parsedEvs, evItem{path: fullPath, ev: ev})
			}
		}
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
	merged := mergeDiskProposal(p, existingPtr, singleWriteRootID)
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
				status = excluded.status,
				created_by = CASE WHEN excluded.created_by != '' THEN excluded.created_by ELSE proposals.created_by END,
				revised_by = excluded.revised_by,
				authors_json = excluded.authors_json,
				approved_patch_rev = excluded.approved_patch_rev,
				approved_patch_sha = excluded.approved_patch_sha,
				approved_by = excluded.approved_by,
				applied_by = CASE WHEN excluded.applied_by != '' THEN excluded.applied_by ELSE proposals.applied_by END`,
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

	for _, item := range parsedEvs {
		ev := item.ev
		_, _ = tx.ExecContext(ctx, `
			INSERT INTO proposal_evidence (
				evidence_id, proposal_id, kind, patch_rev, patch_sha, root_conv_id, task_id,
				task_type, identity, objection_type, note, source_file, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(proposal_id, patch_rev, root_conv_id, task_id, kind) DO UPDATE SET
				patch_sha = excluded.patch_sha,
				task_type = excluded.task_type,
				identity = excluded.identity,
				objection_type = excluded.objection_type,
				note = excluded.note,
				source_file = excluded.source_file,
				created_at = excluded.created_at`,
			e.newID("evi"), ev.ProposalID, ev.Kind, max(ev.PatchRev, 1), ev.PatchSHA, ev.RootConvID, ev.TaskID,
			ev.TaskType, ev.Identity, ev.ObjectionType, ev.Note, item.path, ev.CreatedAt,
		)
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
	summary := strings.TrimSpace(fm.Signature)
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
	if patchText != "" {
		payload["patch"] = patchText
	}
	// #99b / #75: Always recompute patch_sha from the actual patch body rather
	// than trusting frontmatter patch_sha (prevents edited Markdown bypassing pin).
	patchSHA := ""
	if patchText != "" {
		patchSHA = canonicalPatchSHA(patchText)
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
		Status:           status,
		CreatedBy:        strings.TrimSpace(fm.CreatedBy),
		RevisedBy:        strings.TrimSpace(fm.RevisedBy),
		Authors:          fm.Authors,
		ApprovedPatchRev: fm.ApprovedPatchRev,
		ApprovedPatchSHA: strings.TrimSpace(fm.ApprovedPatchSHA),
		ApprovedBy:       strings.TrimSpace(fm.ApprovedBy),
		AppliedBy:        strings.TrimSpace(fm.AppliedBy),
		CreatedAt:        created,
	}, nil
}

func parseEvidenceMarkdown(path, fallbackProposalID, fallbackNow string) (memory.ProposalEvidence, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return memory.ProposalEvidence{}, err
	}
	fmRaw, body := splitMarkdownFrontmatter(string(raw))
	var fm evidenceFrontmatter
	if fmRaw != "" {
		if err := yaml.Unmarshal([]byte(fmRaw), &fm); err != nil {
			return memory.ProposalEvidence{}, markdownParseError{fmt.Errorf("evidence frontmatter yaml: %w", err)}
		}
	}

	propID := strings.TrimSpace(fm.ProposalID)
	if propID == "" {
		propID = fallbackProposalID
	}
	kind := strings.ToLower(strings.TrimSpace(fm.Kind))
	switch kind {
	case "hit", "verified", "failed", "objection":
	case "":
		return memory.ProposalEvidence{}, markdownParseError{fmt.Errorf("evidence file missing kind")}
	default:
		return memory.ProposalEvidence{}, markdownParseError{fmt.Errorf("invalid evidence kind %q", fm.Kind)}
	}
	if strings.TrimSpace(fm.RootConvID) == "" || strings.TrimSpace(fm.TaskID) == "" {
		return memory.ProposalEvidence{}, markdownParseError{fmt.Errorf("evidence file missing root_conv_id or task_id")}
	}
	objType := strings.ToLower(strings.TrimSpace(fm.ObjectionType))
	if kind != "objection" {
		objType = ""
	} else if objType != "" {
		switch objType {
		case "wrong", "narrower", "conflicts", "outdated":
		default:
			return memory.ProposalEvidence{}, markdownParseError{fmt.Errorf("invalid objection_type %q", fm.ObjectionType)}
		}
	}
	patchRev := fm.PatchRev
	if patchRev <= 0 {
		patchRev = 1
	}
	created, err := normalizeRFC3339UTC(fm.Created, fallbackNow)
	if err != nil {
		return memory.ProposalEvidence{}, markdownParseError{fmt.Errorf("evidence created timestamp: %w", err)}
	}

	return memory.ProposalEvidence{
		ProposalID:    propID,
		Kind:          kind,
		PatchRev:      patchRev,
		PatchSHA:      strings.TrimSpace(fm.PatchSHA),
		RootConvID:    strings.TrimSpace(fm.RootConvID),
		TaskID:        strings.TrimSpace(fm.TaskID),
		TaskType:      strings.TrimSpace(fm.TaskType),
		Identity:      strings.TrimSpace(fm.Identity),
		ObjectionType: objType,
		Note:          strings.TrimSpace(body),
		SourceFile:    path,
		CreatedAt:     created,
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
