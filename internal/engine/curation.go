package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"gopkg.in/yaml.v3"
)

// CurationOverlay is the durable YAML Source of Truth for human/Guardian target
// curation metadata, keyed by natural key "root_id:rel_path". SQLite mirrors
// this overlay as a rebuildable cache.
type CurationOverlay struct {
	Version int                      `yaml:"version"`
	Targets map[string]CurationEntry `yaml:"targets"`
}

// CurationEntry stores Guardian/human-curated overrides for one target_key.
type CurationEntry struct {
	Role            string   `yaml:"role,omitempty" json:"role,omitempty"`
	Scope           string   `yaml:"scope,omitempty" json:"scope,omitempty"`
	Title           string   `yaml:"title,omitempty" json:"title,omitempty"`
	Summary         string   `yaml:"summary,omitempty" json:"summary,omitempty"`
	KnowledgeKind   string   `yaml:"knowledge_kind,omitempty" json:"knowledge_kind,omitempty"`
	Volatility      string   `yaml:"volatility,omitempty" json:"volatility,omitempty"`
	CanonicalStatus string   `yaml:"canonical_status,omitempty" json:"canonical_status,omitempty"`
	SupersededBy    string   `yaml:"superseded_by,omitempty" json:"superseded_by,omitempty"`
	AuthorityWeight *float64 `yaml:"authority_weight,omitempty" json:"authority_weight,omitempty"`
	EnrichedSummary string   `yaml:"enriched_summary,omitempty" json:"enriched_summary,omitempty"`
	Aliases         []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	Tags            []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	VerifiedAt      string   `yaml:"verified_at,omitempty" json:"verified_at,omitempty"`
	EnrichedHash    string   `yaml:"enriched_hash,omitempty" json:"enriched_hash,omitempty"`
	UpdatedAt       string   `yaml:"updated_at,omitempty" json:"updated_at,omitempty"`
	UpdatedBy       string   `yaml:"updated_by,omitempty" json:"updated_by,omitempty"`
}

func isEmptyCurationEntry(e CurationEntry) bool {
	return strings.TrimSpace(e.Role) == "" &&
		strings.TrimSpace(e.Scope) == "" &&
		strings.TrimSpace(e.Title) == "" &&
		strings.TrimSpace(e.Summary) == "" &&
		strings.TrimSpace(e.KnowledgeKind) == "" &&
		strings.TrimSpace(e.Volatility) == "" &&
		strings.TrimSpace(e.CanonicalStatus) == "" &&
		strings.TrimSpace(e.SupersededBy) == "" &&
		e.AuthorityWeight == nil &&
		strings.TrimSpace(e.EnrichedSummary) == "" &&
		len(e.Aliases) == 0 &&
		len(e.Tags) == 0 &&
		strings.TrimSpace(e.VerifiedAt) == "" &&
		strings.TrimSpace(e.EnrichedHash) == ""
}

var (
	validKnowledgeKinds = map[string]bool{
		"":           true,
		"fact_sheet": true,
		"ledger":     true,
		"design":     true,
		"note":       true,
	}
	validVolatilities = map[string]bool{
		"evergreen": true,
		"stateful":  true,
	}
	validCanonicalStatuses = map[string]bool{
		"canonical":            true,
		"active":               true,
		"draft":                true,
		"superseded_heuristic": true,
		"superseded":           true,
		"archived":             true,
	}
	// Anchored at the END of filename stem ONLY (Opus B2), so mid-stem tokens
	// like "home-network-current-state-v4-udr7" are never mangled.
	stemVersionSuffixRe = regexp.MustCompile(`(?i)(?:--?|_)(v(\d+)|master|draft|old|archive)$`)
	dirVersionSegRe     = regexp.MustCompile(`(?i)^v(\d+)$`)
	mdLinkRe            = regexp.MustCompile(`\[[^\]]+\]\(([^)#\s]+)(?:#[^)]*)?\)`)
	wikiLinkRe          = regexp.MustCompile(`\[\[([^\]|#]+)(?:#[^\]|]*)?(?:\|[^\]]*)?\]\]`)
	// Linear-time filename token extractor (#113, #115): greedily captures full
	// filename tokens so "plan.md" never false-matches inside "backup-plan.md".
	filenameTokenRe = regexp.MustCompile(`(?i)[a-z0-9][a-z0-9._-]*\.(?:md|mdx|txt|rst|yaml|yml|toml|json)`)
)

func makeTargetKey(rootID, relPath string) string {
	return rootID + ":" + cleanRelPath(relPath)
}

func deterministicTargetID(targetKey string) string {
	sum := sha256.Sum256([]byte(targetKey))
	return "tgt_" + hex.EncodeToString(sum[:])[:12]
}

// isGuardianActor reports whether actor identifies a Guardian/Maintenance agent
// (#97d, #151: matches substring tokens so "Guardian Agent" or "sidera-guardian"
// never slip past guardian checks).
func isGuardianActor(actor string) bool {
	a := strings.ToLower(strings.TrimSpace(actor))
	return strings.Contains(a, "guardian") || strings.Contains(a, "maintenance")
}

// isAdapterDefaultActor reports whether actor is missing or a generic adapter
// default (never trusted as a human identity or attributed author on guardian roots, #97/#98).
func isAdapterDefaultActor(actor string) bool {
	switch strings.ToLower(strings.TrimSpace(actor)) {
	case "", "cli", "mcp", "http", "agent", "default":
		return true
	default:
		return false
	}
}

// IsHumanActor reports whether actor explicitly matches a configured
// governance.human_actors entry (#97 inverted default, #155a MCP check).
func (e *CoreEngine) IsHumanActor(actor string) bool {
	return e.isHumanActor(actor)
}

// isHumanActor reports whether actor explicitly matches a configured
// governance.human_actors entry (#97 inverted default).
func (e *CoreEngine) isHumanActor(actor string) bool {
	a := strings.TrimSpace(actor)
	if a == "" || isAdapterDefaultActor(a) {
		return false
	}
	for _, h := range e.cfg.Governance.HumanActors {
		if strings.TrimSpace(h) != "" && strings.EqualFold(strings.TrimSpace(h), a) {
			return true
		}
	}
	return false
}

// isCurationAuthorized enforces Tier-0 curation authorization (#97c, #114b):
// requires an explicit guardian/maintenance actor, a configured human_actors
// identity, or an explicit admin/curator identity — NEVER accepts empty, cli,
// mcp, http, or unprivileged worker actors.
func (e *CoreEngine) isCurationAuthorized(actor string) bool {
	a := strings.ToLower(strings.TrimSpace(actor))
	if a == "" || isAdapterDefaultActor(a) {
		return false
	}
	if isGuardianActor(a) || e.isHumanActor(actor) {
		return true
	}
	switch a {
	case "admin", "operator", "curator":
		return true
	}
	return strings.HasPrefix(a, "admin-")
}

// collectProposalAuthors returns the deduplicated set of all authors associated
// with a proposal (created_by, revised_by, and authors_json) for anti-self-approval (#98).
func collectProposalAuthors(prop memory.Proposal) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		t := strings.TrimSpace(s)
		if t == "" {
			return
		}
		k := strings.ToLower(t)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, t)
	}
	add(prop.CreatedBy)
	add(prop.RevisedBy)
	for _, a := range prop.Authors {
		add(a)
	}
	return out
}

func appendUniqueAuthor(authors []string, actor string) []string {
	t := strings.TrimSpace(actor)
	if t == "" {
		return authors
	}
	for _, a := range authors {
		if strings.EqualFold(strings.TrimSpace(a), t) {
			return authors
		}
	}
	return append(append([]string{}, authors...), t)
}

func isValidSHA256Hex(s string) bool {
	t := strings.TrimSpace(s)
	if len(t) != 64 {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// IsPrivilegedDiscoverRequest reports whether a DiscoverRequest mutates
// privileged root-lifecycle or destructive target state (register_root,
// retire_root, mark_missing). Under Decision 9 (#236), document curation
// (upsert_target curation fields, remove_curation, rename_curation,
// restore_curation) is open to any named session with full history tracking.
func IsPrivilegedDiscoverRequest(req memory.DiscoverRequest) bool {
	switch strings.ToLower(strings.TrimSpace(req.Mode)) {
	case "mark_missing", "retire_root", "register_root", "repair_store_marker":
		return true
	case "upsert_target":
		return strings.TrimSpace(req.PromotionPolicy) != ""
	default:
		return false
	}
}

// PresaturateWouldRegisterNewRoot reports whether a presaturate request's
// root_paths contain any path that does not resolve to (or inside) an existing
// active root (#186). Matches discoverPresaturate's enclosing-root check so
// workers can presaturate an already-registered root or subfolder while ad-hoc
// registration of a new root remains guardian/admin-only.
func (e *CoreEngine) PresaturateWouldRegisterNewRoot(ctx context.Context, rootPaths []string) bool {
	if len(rootPaths) == 0 {
		return false
	}
	scanRoots, writeRoots, err := e.listRoots(ctx, false)
	if err != nil {
		return true
	}
	existingActive := append(scanRoots, writeRoots...)
	for _, p := range rootPaths {
		absP, aerr := resolveRootPath(p)
		if aerr != nil {
			return true
		}
		cleanP := filepath.Clean(absP)
		enclosed := false
		for i := range existingActive {
			erClean := filepath.Clean(existingActive[i].AbsPath)
			if erClean == cleanP || isUnderDir(erClean, cleanP) {
				enclosed = true
				break
			}
		}
		if !enclosed {
			return true
		}
	}
	return false
}

// IsPrivilegedReflectRequest reports whether a ReflectRequest mutates
// maintenance-only worklist/housekeeping state (dismissals, compact_signals).
// Under Decision 9 (#237), verified and clear_misleading feedback are open to
// any named session; read-only dismiss listing remains open to all callers.
func IsPrivilegedReflectRequest(req memory.ReflectRequest) bool {
	switch strings.ToLower(strings.TrimSpace(req.Mode)) {
	case "dismiss":
		return req.Dismiss == nil || !req.Dismiss.List
	case "compact_signals":
		return true
	}
	return false
}

// HasCurationFields reports whether a DiscoverRequest attempts to mutate
// privileged Tier-0 curation fields (used by both CoreEngine and MCP adapter).
func HasCurationFields(req memory.DiscoverRequest) bool {
	return strings.TrimSpace(req.Role) != "" ||
		strings.TrimSpace(req.Scope) != "" ||
		strings.TrimSpace(req.Title) != "" ||
		strings.TrimSpace(req.Summary) != "" ||
		len(req.Tags) > 0 ||
		strings.TrimSpace(req.PromotionPolicy) != "" ||
		strings.TrimSpace(req.KnowledgeKind) != "" ||
		strings.TrimSpace(req.Volatility) != "" ||
		strings.TrimSpace(req.CanonicalStatus) != "" ||
		strings.TrimSpace(req.SupersededBy) != "" ||
		req.AuthorityWeight != nil ||
		strings.TrimSpace(req.EnrichedSummary) != "" ||
		len(req.Aliases) > 0 ||
		len(req.AddAliases) > 0 ||
		strings.TrimSpace(req.VerifiedAt) != "" ||
		req.MarkEnriched ||
		req.ClearAliases ||
		req.ClearTags ||
		req.ClearEnrichedSummary ||
		req.ClearSupersededBy ||
		req.ClearVerifiedAt ||
		req.ClearCanonicalStatus ||
		req.ClearRole ||
		req.ClearTitle ||
		req.ClearSummary ||
		req.ClearScope ||
		req.RemoveCuration ||
		strings.TrimSpace(req.RenameTo) != ""
}

func clampAuthorityWeight(w float64) float64 {
	if math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 {
		return 1.0
	}
	if w < 0.5 {
		return 0.5
	}
	if w > 2.0 {
		return 2.0
	}
	return w
}

// curationFilePath resolves the durable curation.yaml path (#109, #139c, #158b):
// 1. explicit config curation.file
// 2. existing sibling curation.yaml next to memory.yaml (LoadedFrom) for backwards
//    compatibility with pre-v6 deployments that did not set curation.file explicitly
// 3. sibling curation.yaml next to on-disk memory.db (so fresh -c memory.yaml and
//    SIDERA_DB=... agree on the same default overlay path)
// 4. sibling curation.yaml next to memory.yaml (LoadedFrom) for in-memory DBs
// 5. empty string only for pure in-memory DBs with no config file.
func (e *CoreEngine) curationFilePath() (string, error) {
	if p := strings.TrimSpace(e.cfg.Curation.File); p != "" {
		return config.ExpandPath(p)
	}
	if lf := strings.TrimSpace(e.cfg.LoadedFrom); lf != "" {
		if exp, err := config.ExpandPath(lf); err == nil && exp != "" {
			cfgSib := filepath.Join(filepath.Dir(exp), "curation.yaml")
			if _, statErr := os.Stat(cfgSib); statErr == nil {
				return cfgSib, nil
			}
		}
	}
	if e.handles != nil {
		dbp := strings.TrimSpace(e.handles.Path)
		if dbp != "" && dbp != ":memory:" && !strings.HasPrefix(dbp, "file::memory:") {
			return filepath.Join(filepath.Dir(dbp), "curation.yaml"), nil
		}
	}
	if lf := strings.TrimSpace(e.cfg.LoadedFrom); lf != "" {
		if exp, err := config.ExpandPath(lf); err == nil && exp != "" {
			return filepath.Join(filepath.Dir(exp), "curation.yaml"), nil
		}
	}
	return "", nil
}

// dualCurationOverlayWarning returns an actionable warning when curation.file
// is unset and BOTH <config_dir>/curation.yaml and <db_dir>/curation.yaml exist
// at distinct paths (#165).
func (e *CoreEngine) dualCurationOverlayWarning() string {
	if strings.TrimSpace(e.cfg.Curation.File) != "" {
		return ""
	}
	lf := strings.TrimSpace(e.cfg.LoadedFrom)
	if lf == "" || e.handles == nil {
		return ""
	}
	dbp := strings.TrimSpace(e.handles.Path)
	if dbp == "" || dbp == ":memory:" || strings.HasPrefix(dbp, "file::memory:") {
		return ""
	}
	expLF, err := config.ExpandPath(lf)
	if err != nil || expLF == "" {
		return ""
	}
	cfgSib := filepath.Clean(filepath.Join(filepath.Dir(expLF), "curation.yaml"))
	dbSib := filepath.Clean(filepath.Join(filepath.Dir(dbp), "curation.yaml"))
	if cfgSib == dbSib {
		return ""
	}
	if _, err1 := os.Stat(cfgSib); err1 != nil {
		return ""
	}
	if _, err2 := os.Stat(dbSib); err2 != nil {
		return ""
	}
	return fmt.Sprintf("multiple default curation overlays exist (%q and %q); using %q while curation.file is unset (a process using only SIDERA_DB will read %q) — set curation.file explicitly in memory.yaml and merge/remove the duplicate", cfgSib, dbSib, cfgSib, dbSib)
}

func sameFoldedStringSet(a, b []string) bool {
	sa := make(map[string]struct{}, len(a))
	for _, s := range a {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			sa[t] = struct{}{}
		}
	}
	sb := make(map[string]struct{}, len(b))
	for _, s := range b {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			sb[t] = struct{}{}
		}
	}
	if len(sa) != len(sb) {
		return false
	}
	for k := range sa {
		if _, ok := sb[k]; !ok {
			return false
		}
	}
	return true
}

func subtractFoldedStrings(all, exclude []string) []string {
	if len(all) == 0 {
		return nil
	}
	ex := make(map[string]struct{}, len(exclude))
	for _, s := range exclude {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			ex[t] = struct{}{}
		}
	}
	var out []string
	for _, s := range all {
		t := strings.TrimSpace(s)
		if t == "" {
			continue
		}
		if _, skip := ex[strings.ToLower(t)]; !skip {
			out = append(out, t)
		}
	}
	return out
}

// replayCurationAudit replays target curation and root-adoption audit events
// chronologically so missing-overlay rebuild and missing-overlay single-target
// reindex can recover exact explicit curation entries (including across
// root_id adoption — #166, #169, #181, Arch P2b).
func (e *CoreEngine) replayCurationAudit(ctx context.Context) (map[string]CurationEntry, map[string]bool) {
	auditEntries := make(map[string]CurationEntry)
	legacyAuditCurated := make(map[string]bool)
	aRows, aerr := e.handles.RO.QueryContext(ctx, `
		SELECT event_type, entity_id, COALESCE(before_json, ''), COALESCE(after_json, '')
		FROM audit_events
		WHERE event_type IN ('target.upsert', 'target.curation_remove', 'target.curation_rename', 'target.curation_update', 'target.feedback', 'root.adopt_id')
		ORDER BY rowid ASC`)
	if aerr != nil {
		return auditEntries, legacyAuditCurated
	}
	defer aRows.Close()

	for aRows.Next() {
		var evType, eid, beforeRaw, afterRaw string
		if aRows.Scan(&evType, &eid, &beforeRaw, &afterRaw) != nil || eid == "" {
			continue
		}
		switch evType {
		case "target.upsert":
			var after struct {
				CurationWrite bool           `json:"curation_write"`
				CurationEntry *CurationEntry `json:"curation_entry"`
			}
			if json.Unmarshal([]byte(afterRaw), &after) == nil && after.CurationWrite {
				if after.CurationEntry != nil {
					if isEmptyCurationEntry(*after.CurationEntry) {
						delete(auditEntries, eid)
					} else {
						auditEntries[eid] = *after.CurationEntry
					}
					delete(legacyAuditCurated, eid)
				} else {
					legacyAuditCurated[eid] = true
				}
			}
		case "target.curation_remove":
			delete(auditEntries, eid)
			delete(legacyAuditCurated, eid)
		case "target.curation_rename":
			var before struct {
				OldKey string `json:"old_key"`
			}
			_ = json.Unmarshal([]byte(beforeRaw), &before)
			var after struct {
				CurationEntry *CurationEntry `json:"curation_entry"`
			}
			_ = json.Unmarshal([]byte(afterRaw), &after)
			if after.CurationEntry != nil {
				if !isEmptyCurationEntry(*after.CurationEntry) {
					auditEntries[eid] = *after.CurationEntry
				}
				delete(legacyAuditCurated, eid)
			} else if before.OldKey != "" {
				if oldEntry, ok := auditEntries[before.OldKey]; ok {
					auditEntries[eid] = oldEntry
				} else if legacyAuditCurated[before.OldKey] {
					legacyAuditCurated[eid] = true
				}
			}
			if before.OldKey != "" && before.OldKey != eid {
				delete(auditEntries, before.OldKey)
				delete(legacyAuditCurated, before.OldKey)
			}
		case "target.curation_update":
			var after struct {
				CurationEntry *CurationEntry `json:"curation_entry"`
			}
			if json.Unmarshal([]byte(afterRaw), &after) == nil && after.CurationEntry != nil {
				if isEmptyCurationEntry(*after.CurationEntry) {
					delete(auditEntries, eid)
				} else {
					auditEntries[eid] = *after.CurationEntry
				}
				delete(legacyAuditCurated, eid)
			}
		case "target.feedback":
			var after struct {
				Signal     string `json:"signal"`
				VerifiedAt string `json:"verified_at"`
			}
			if json.Unmarshal([]byte(afterRaw), &after) == nil && after.Signal == "verified" && strings.TrimSpace(after.VerifiedAt) != "" {
				cur := auditEntries[eid]
				cur.VerifiedAt = strings.TrimSpace(after.VerifiedAt)
				auditEntries[eid] = cur
			}
		case "root.adopt_id":
			var before, after struct {
				RootID string `json:"root_id"`
			}
			_ = json.Unmarshal([]byte(beforeRaw), &before)
			_ = json.Unmarshal([]byte(afterRaw), &after)
			oldID := strings.TrimSpace(before.RootID)
			newID := strings.TrimSpace(after.RootID)
			if oldID != "" && newID != "" && oldID != newID {
				oldPref := oldID + ":"
				newPref := newID + ":"
				rekeyed := make(map[string]CurationEntry, len(auditEntries))
				for k, v := range auditEntries {
					nk := k
					if strings.HasPrefix(k, oldPref) {
						nk = newPref + strings.TrimPrefix(k, oldPref)
					}
					if strings.HasPrefix(v.SupersededBy, oldPref) {
						v.SupersededBy = newPref + strings.TrimPrefix(v.SupersededBy, oldPref)
					}
					rekeyed[nk] = v
				}
				auditEntries = rekeyed
				rekeyedLegacy := make(map[string]bool, len(legacyAuditCurated))
				for k, v := range legacyAuditCurated {
					if strings.HasPrefix(k, oldPref) {
						rekeyedLegacy[newPref+strings.TrimPrefix(k, oldPref)] = v
					} else {
						rekeyedLegacy[k] = v
					}
				}
				legacyAuditCurated = rekeyedLegacy
			}
		}
	}
	return auditEntries, legacyAuditCurated
}

// isCuratedStatusDiff reports whether (rowStatus, rowSupBy) represents a genuine
// curation override over (baseStatus, baseSupBy), ignoring version-family
// heuristics (superseded_heuristic, draft stem, master stem) unless explicitly
// curated in audit_events.
func isCuratedStatusDiff(relPath, rowStatus, rowSupBy, baseStatus, baseSupBy, auditedStatus string) bool {
	rowStatus = strings.TrimSpace(rowStatus)
	rowSupBy = strings.TrimSpace(rowSupBy)
	baseStatus = strings.TrimSpace(baseStatus)
	baseSupBy = strings.TrimSpace(baseSupBy)
	if rowStatus == "" || rowStatus == "superseded_heuristic" {
		return false
	}
	fam := computeVersionFamily(relPath)
	if rowStatus == "draft" && fam.IsDraft && auditedStatus != "draft" {
		return false
	}
	if rowStatus == "canonical" && fam.IsMaster && rowSupBy == "" && baseStatus == "active" && auditedStatus != "canonical" {
		return false
	}
	if rowStatus != baseStatus {
		return true
	}
	if rowSupBy != "" && rowSupBy != baseSupBy {
		return true
	}
	return false
}

// exportSQLiteCurationIfMissing (#139, #143, #158, #162, #166, #169, #181): when
// curation.yaml does NOT exist on disk yet, export genuinely curated SQLite
// columns into ov and write curation.yaml instead of wiping them on crawl,
// without mistaking frontmatter metadata or role_rules/default_role config
// changes for curation. Refuses to recreate a missing parent directory when
// curation.file is explicitly set.
func (e *CoreEngine) exportSQLiteCurationIfMissing(ctx context.Context, ov *CurationOverlay) (int, string, error) {
	curPath, err := e.curationFilePath()
	if err != nil || curPath == "" {
		return 0, "", err
	}
	if _, statErr := os.Stat(curPath); statErr == nil {
		return 0, "", nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return 0, "", nil
	}
	// #158b: Never recreate a missing parent directory for an explicit curation.file
	// (for example an unmounted or temporarily unavailable shared directory).
	if strings.TrimSpace(e.cfg.Curation.File) != "" {
		if _, dirErr := os.Stat(filepath.Dir(curPath)); errors.Is(dirErr, os.ErrNotExist) {
			return 0, "", nil
		}
	}

	auditEntries, legacyAuditCurated := e.replayCurationAudit(ctx)

	rootCache := make(map[string]memory.RootEntry)
	loadRoot := func(rid string) (memory.RootEntry, bool) {
		if r, ok := rootCache[rid]; ok {
			return r, true
		}
		r, rerr := e.getRootByID(ctx, rid)
		if rerr != nil {
			return r, false
		}
		rootCache[rid] = r
		return r, true
	}

	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT target_key, root_id, rel_path, content_hash, role, scope, title, summary, tags_json,
		       knowledge_kind, volatility, canonical_status, superseded_by, authority_weight,
		       enriched_summary, aliases_json, verified_at, enriched_hash
		FROM knowledge_targets
		WHERE status = 'active'`)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()

	if ov.Targets == nil {
		ov.Targets = make(map[string]CurationEntry)
	}
	nowStr := e.nowRFC3339()
	exported := 0
	for rows.Next() {
		var tk, rootID, relPath, rowHash, role, scope, title, summary, tagsJSON string
		var kk, vol, canon, supBy, enrSum, aliasJSON, verAt, enrHash string
		var weight float64
		if scanErr := rows.Scan(
			&tk, &rootID, &relPath, &rowHash, &role, &scope, &title, &summary, &tagsJSON,
			&kk, &vol, &canon, &supBy, &weight,
			&enrSum, &aliasJSON, &verAt, &enrHash,
		); scanErr != nil {
			continue
		}

		exactEntry, hasAuditEntry := auditEntries[tk]
		if hasAuditEntry && isEmptyCurationEntry(exactEntry) {
			hasAuditEntry = false
		}
		isLegacyAudit := legacyAuditCurated[tk]
		tags := unmarshalStringSlice(tagsJSON)
		aliases := unmarshalStringSlice(aliasJSON)

		// Compare against a fresh crawl of the file on disk FIRST so frontmatter
		// aliases/status/weight on never-curated docs never count as curation (#181).
		var base *targetUpsertInput
		if root, ok := loadRoot(rootID); ok {
			if confined, cerr := confinedPath(root.AbsPath, relPath, false); cerr == nil {
				if meta, hashHex, merr := extractFileMetadata(confined, relPath, root); merr == nil {
					b := mergeTargetPrecedence(root, relPath, meta, hashHex, CurationEntry{}, nil)
					base = &b
				}
			}
		}
		fileChanged := base != nil && (rowHash == "" || !strings.EqualFold(rowHash, base.ContentHash))

		// #224 pt 2(a): Never export unaccepted rows (content_hash = '') as curated
		// overlays unless backed by explicit curation audit evidence.
		if rowHash == "" && !hasAuditEntry && !isLegacyAudit {
			continue
		}

		hasEnrichedOnly := strings.TrimSpace(enrSum) != "" || strings.TrimSpace(enrHash) != ""
		hasDiffedAliases := len(aliases) > 0 && (base == nil || (!fileChanged && !sameFoldedStringSet(aliases, base.Aliases)))
		hasDiffedVerifiedAt := strings.TrimSpace(verAt) != "" && (base == nil || (!fileChanged && strings.TrimSpace(verAt) != strings.TrimSpace(base.VerifiedAt)))
		hasDiffedStatus := false
		if base != nil && !fileChanged {
			hasDiffedStatus = isCuratedStatusDiff(relPath, canon, supBy, base.CanonicalStatus, base.SupersededBy, exactEntry.CanonicalStatus)
		} else if base == nil {
			hasDiffedStatus = canon == "superseded" || canon == "archived" || (canon == "canonical" && !computeVersionFamily(relPath).IsMaster)
		}
		hasDiffedWeight := weight >= 0.5 && weight <= 2.0 && ((base == nil && math.Abs(weight-1.0) > 0.0001) || (base != nil && !fileChanged && math.Abs(weight-base.AuthorityWeight) > 0.0001))
		hasDiffedFileFields := base != nil && !fileChanged && (
			(title != "" && title != base.Title) ||
				(summary != "" && summary != base.Summary) ||
				(len(tags) > 0 && !sameFoldedStringSet(tags, base.Tags)) ||
				(scope != "" && scope != base.Scope))

		// #162 + #181: Fast-skip targets with zero genuine curation signals so
		// ordinary file edits, frontmatter metadata, or role_rules/default_role
		// config changes are NEVER pinned as curation.
		if !hasAuditEntry && !isLegacyAudit && !hasEnrichedOnly && !hasDiffedAliases && !hasDiffedVerifiedAt && !hasDiffedStatus && !hasDiffedWeight && !hasDiffedFileFields {
			continue
		}

		// #166: When the file on disk CHANGED (or is unreadable), prefer audit_events'
		// exact CurationEntry so post-curation file edits are never pinned stale.
		if hasAuditEntry && (fileChanged || base == nil) {
			exactEntry.UpdatedAt = nowStr
			exactEntry.UpdatedBy = "sqlite-auto-export"
			ov.Targets[tk] = exactEntry
			exported++
			continue
		}

		var entry CurationEntry
		changed := false
		if strings.TrimSpace(enrSum) != "" {
			entry.EnrichedSummary = strings.TrimSpace(enrSum)
			changed = true
		}
		if strings.TrimSpace(enrHash) != "" {
			entry.EnrichedHash = strings.TrimSpace(enrHash)
			changed = true
		}

		// #166a: When the file changed on disk and the target has NO curation audit
		// record, frontmatter fields cannot be distinguished from edited frontmatter —
		// export ONLY enriched_summary and enriched_hash above.
		if fileChanged && !isLegacyAudit {
			if !changed {
				continue
			}
			entry.UpdatedAt = nowStr
			entry.UpdatedBy = "sqlite-auto-export"
			ov.Targets[tk] = entry
			exported++
			continue
		}

		if hasDiffedAliases {
			// #231: Never copy live frontmatter aliases into curation.yaml.
			curatedAliases := aliases
			if base != nil && len(base.Aliases) > 0 {
				curatedAliases = subtractFoldedStrings(aliases, base.Aliases)
			}
			if len(curatedAliases) > 0 {
				entry.Aliases = curatedAliases
				changed = true
			}
		}
		if hasDiffedVerifiedAt {
			entry.VerifiedAt = strings.TrimSpace(verAt)
			changed = true
		}
		if hasDiffedStatus || (isLegacyAudit && fileChanged && isCuratedStatusDiff(relPath, canon, supBy, base.CanonicalStatus, base.SupersededBy, "")) {
			entry.CanonicalStatus = canon
			if strings.TrimSpace(supBy) != "" {
				entry.SupersededBy = strings.TrimSpace(supBy)
			}
			changed = true
		}
		if hasDiffedWeight || (isLegacyAudit && fileChanged && weight >= 0.5 && weight <= 2.0 && math.Abs(weight-base.AuthorityWeight) > 0.0001) {
			w := clampAuthorityWeight(weight)
			entry.AuthorityWeight = &w
			changed = true
		}

		// #162 + #166b + #169 + #181 + Arch P2b:
		// - Config-independent file fields (scope, title, summary, tags): when
		//   the file is unchanged (!fileChanged && base != nil), a SQLite diff
		//   against base can only come from curation (local, multi-machine, or
		//   hand-edit), never from role_rules/default_role changes.
		// - Config-dependent fields (role, knowledge_kind, volatility): export
		//   ONLY when backed by curation evidence for that field (exactEntry sets
		//   that field, or legacy pre-curation_entry audit) so adding role_rules
		//   or changing default_role never pins old roles onto curated docs (#181).
		if (!fileChanged && base != nil) || isLegacyAudit {
			if base != nil {
				if (isLegacyAudit || exactEntry.Role != "") && role != "" && role != base.Role {
					entry.Role = role
					changed = true
				}
				if scope != "" && scope != base.Scope {
					entry.Scope = scope
					changed = true
				}
				if !fileChanged {
					if title != "" && title != base.Title {
						entry.Title = title
						changed = true
					}
					if summary != "" && summary != base.Summary {
						entry.Summary = summary
						changed = true
					}
					if len(tags) > 0 && !sameFoldedStringSet(tags, base.Tags) {
						entry.Tags = tags
						changed = true
					}
				}
				if (isLegacyAudit || exactEntry.KnowledgeKind != "") && kk != "" && kk != base.KnowledgeKind {
					entry.KnowledgeKind = kk
					changed = true
				}
				if (isLegacyAudit || exactEntry.Volatility != "") && vol != "" && vol != base.Volatility {
					entry.Volatility = vol
					changed = true
				}
			} else {
				if (isLegacyAudit || exactEntry.Role != "") && role != "" {
					entry.Role = role
					changed = true
				}
				if scope != "" {
					entry.Scope = scope
					changed = true
				}
				if title != "" {
					entry.Title = title
					changed = true
				}
				if summary != "" {
					entry.Summary = summary
					changed = true
				}
				if len(tags) > 0 {
					entry.Tags = tags
					changed = true
				}
				if (isLegacyAudit || exactEntry.KnowledgeKind != "") && kk != "" {
					entry.KnowledgeKind = kk
					changed = true
				}
				if (isLegacyAudit || exactEntry.Volatility != "") && vol != "" {
					entry.Volatility = vol
					changed = true
				}
			}
		}

		if !changed {
			continue
		}
		entry.UpdatedAt = nowStr
		entry.UpdatedBy = "sqlite-auto-export"
		ov.Targets[tk] = entry
		exported++
	}
	if exported == 0 {
		return 0, "", nil
	}

	unlock, lerr := fsutil.AcquireFileLock(ctx, e.handles.Path+".lock")
	if lerr != nil {
		return exported, fmt.Sprintf("curation overlay %q was missing; preserved %d SQLite curated target(s) in memory (lock failed: %v)", curPath, exported, lerr), nil
	}
	defer func() { _ = unlock() }()
	if serr := e.saveCurationOverlay(*ov); serr != nil {
		return exported, fmt.Sprintf("curation overlay %q was missing; preserved %d SQLite curated target(s) in memory (save failed: %v)", curPath, exported, serr), nil
	}
	warn := fmt.Sprintf("curation overlay %q did not exist; exported %d curated target(s) from SQLite to preserve them instead of wiping", curPath, exported)
	return exported, warn, nil
}

// CurationFilePath returns the resolved durable curation.yaml path (empty for in-memory DBs).
func (e *CoreEngine) CurationFilePath() string {
	p, err := e.curationFilePath()
	if err != nil {
		return ""
	}
	return p
}

// loadCurationOverlayWithAnomalies loads curation.yaml, normalizes enum fields,
// and reports any invalid field values as CurationAnomaly items instead of
// silently dropping them (#112).
func (e *CoreEngine) loadCurationOverlayWithAnomalies() (CurationOverlay, []memory.CurationAnomaly, error) {
	out := CurationOverlay{
		Version: 1,
		Targets: make(map[string]CurationEntry),
	}
	path, err := e.curationFilePath()
	if err != nil || path == "" {
		return out, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil, nil
		}
		return out, nil, fmt.Errorf("read curation overlay %q: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return out, nil, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return out, nil, fmt.Errorf("parse curation overlay %q: %w", path, err)
	}
	if out.Version == 0 {
		out.Version = 1
	}
	if out.Targets == nil {
		out.Targets = make(map[string]CurationEntry)
	}

	var anomalies []memory.CurationAnomaly
	for tk, entry := range out.Targets {
		if r := strings.ToLower(strings.TrimSpace(entry.Role)); r != "" {
			if !validRoles[r] {
				anomalies = append(anomalies, memory.CurationAnomaly{
					Kind:      "invalid_overlay_value",
					TargetKey: tk,
					Detail:    fmt.Sprintf("invalid role %q in curation.yaml (ignored)", entry.Role),
				})
				entry.Role = ""
			} else {
				entry.Role = r
			}
		}
		if kk := strings.ToLower(strings.TrimSpace(entry.KnowledgeKind)); kk != "" {
			if !validKnowledgeKinds[kk] {
				anomalies = append(anomalies, memory.CurationAnomaly{
					Kind:      "invalid_overlay_value",
					TargetKey: tk,
					Detail:    fmt.Sprintf("invalid knowledge_kind %q in curation.yaml (ignored)", entry.KnowledgeKind),
				})
				entry.KnowledgeKind = ""
			} else {
				entry.KnowledgeKind = kk
			}
		}
		if vol := strings.ToLower(strings.TrimSpace(entry.Volatility)); vol != "" {
			if !validVolatilities[vol] {
				anomalies = append(anomalies, memory.CurationAnomaly{
					Kind:      "invalid_overlay_value",
					TargetKey: tk,
					Detail:    fmt.Sprintf("invalid volatility %q in curation.yaml (ignored)", entry.Volatility),
				})
				entry.Volatility = ""
			} else {
				entry.Volatility = vol
			}
		}
		if cs := strings.ToLower(strings.TrimSpace(entry.CanonicalStatus)); cs != "" {
			if !validCanonicalStatuses[cs] {
				anomalies = append(anomalies, memory.CurationAnomaly{
					Kind:      "invalid_overlay_value",
					TargetKey: tk,
					Detail:    fmt.Sprintf("invalid canonical_status %q in curation.yaml (ignored)", entry.CanonicalStatus),
				})
				entry.CanonicalStatus = ""
			} else {
				entry.CanonicalStatus = cs
			}
		}
		if va := strings.TrimSpace(entry.VerifiedAt); va != "" {
			if norm, verr := normalizeRFC3339UTC(va, ""); verr != nil {
				anomalies = append(anomalies, memory.CurationAnomaly{
					Kind:      "invalid_overlay_value",
					TargetKey: tk,
					Detail:    fmt.Sprintf("invalid verified_at %q in curation.yaml (ignored): %v", entry.VerifiedAt, verr),
				})
				entry.VerifiedAt = ""
			} else {
				entry.VerifiedAt = norm
			}
		}
		if entry.AuthorityWeight != nil {
			w := *entry.AuthorityWeight
			if math.IsNaN(w) || math.IsInf(w, 0) || w < 0.5 || w > 2.0 {
				anomalies = append(anomalies, memory.CurationAnomaly{
					Kind:      "invalid_overlay_value",
					TargetKey: tk,
					Detail:    fmt.Sprintf("authority_weight %v out of [0.5, 2.0] in curation.yaml (clamped)", w),
				})
				clamped := clampAuthorityWeight(w)
				entry.AuthorityWeight = &clamped
			}
		}
		entry.SupersededBy = strings.TrimSpace(entry.SupersededBy)
		out.Targets[tk] = entry
	}
	return out, anomalies, nil
}

func (e *CoreEngine) loadCurationOverlay() (CurationOverlay, error) {
	ov, _, err := e.loadCurationOverlayWithAnomalies()
	return ov, err
}

func (e *CoreEngine) saveCurationOverlay(ov CurationOverlay) error {
	path, err := e.curationFilePath()
	if err != nil || path == "" {
		return err
	}
	if ov.Version == 0 {
		ov.Version = 1
	}
	if ov.Targets == nil {
		ov.Targets = make(map[string]CurationEntry)
	}
	// #228: If curation.yaml lives inside proposal_store.dir, verify store
	// availability before EnsureDir so an outage never recreates the store dir.
	if err := e.checkPathUnderStoreAvailable(context.Background(), path); err != nil {
		return err
	}
	if err := fsutil.EnsureDir(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create curation overlay dir: %w", err)
	}
	data, err := yaml.Marshal(ov)
	if err != nil {
		return fmt.Errorf("marshal curation overlay: %w", err)
	}
	return atomicWriteFile(path, data, 0o644)
}

// matchRoleRule evaluates per-root role_rules first-match-wins against relPath.
func matchRoleRule(relPath string, rules []memory.RoleRule) (memory.RoleRule, bool) {
	norm := cleanRelPath(relPath)
	for _, r := range rules {
		if strings.TrimSpace(r.Glob) == "" {
			continue
		}
		if matchGlob(r.Glob, norm) {
			return r, true
		}
	}
	return memory.RoleRule{}, false
}

// versionFamilyInfo holds deterministic version-family metadata extracted from rel_path.
type versionFamilyInfo struct {
	FamilyKey       string
	BaseDir         string // dir with /vN/ stripped
	DirVersion      int    // >0 if inside a /vN/ segment
	StemVersion     int    // >0 if stem ended in -vN / --vN / _vN
	IsMaster        bool
	IsDraft         bool
	ExplicitVersion string // e.g. "v1", "v2", "master", "draft" for N3 explicit-version lookup
	Rank            int    // higher wins head selection
}

// computeVersionFamily implements Opus B2:
// family_key = (dir with /vN/ segments stripped) + "/" + stripped_stem + ext,
// with version/status markers anchored strictly at the END of the stem.
func computeVersionFamily(relPath string) versionFamilyInfo {
	norm := cleanRelPath(relPath)
	dir := filepath.Dir(norm)
	base := filepath.Base(norm)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)

	// 1. Strip /vN/ directory segments (preserving remaining folder path so README.md
	//    or 00-index.md never collide across unrelated folders).
	var dirSegs []string
	dirVer := 0
	if dir != "." && dir != "" {
		for _, seg := range strings.Split(dir, "/") {
			if m := dirVersionSegRe.FindStringSubmatch(seg); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > dirVer {
					dirVer = n
				}
				continue
			}
			dirSegs = append(dirSegs, seg)
		}
	}
	baseDir := strings.Join(dirSegs, "/")

	// 2. Strip anchored end-of-stem version/status markers only.
	cleanStem := stem
	stemVer := 0
	isMaster := false
	isDraft := false
	explicitTok := ""

	for {
		m := stemVersionSuffixRe.FindStringSubmatchIndex(cleanStem)
		if m == nil {
			break
		}
		marker := strings.ToLower(cleanStem[m[2]:m[3]])
		switch {
		case marker == "master":
			isMaster = true
			if explicitTok == "" {
				explicitTok = "master"
			}
		case marker == "draft" || marker == "old" || marker == "archive":
			isDraft = true
			if explicitTok == "" {
				explicitTok = marker
			}
		case strings.HasPrefix(marker, "v") && m[4] >= 0 && m[5] >= 0:
			if n, err := strconv.Atoi(cleanStem[m[4]:m[5]]); err == nil && n > stemVer {
				stemVer = n
				if explicitTok == "" {
					explicitTok = fmt.Sprintf("v%d", n)
				}
			}
		}
		trimmed := cleanStem[:m[0]]
		if trimmed == "" {
			// Never strip the entire stem to empty.
			break
		}
		cleanStem = trimmed
	}

	if explicitTok == "" && dirVer > 0 {
		explicitTok = fmt.Sprintf("v%d", dirVer)
	}

	// 3. Build family key.
	familyFile := strings.ToLower(cleanStem + ext)
	familyKey := familyFile
	if baseDir != "" {
		familyKey = baseDir + "/" + familyFile
	}

	// 4. Compute deterministic head rank:
	//    master > highest numeric vN > unversioned non-draft (treated as v1) > draft/old/archive.
	rank := 1001 // unversioned non-draft behaves as v1 when v2+ or master exists
	switch {
	case isMaster:
		rank = 1_000_000
	case isDraft:
		rank = 100
		if stemVer > 0 {
			rank += stemVer
		} else if dirVer > 0 {
			rank += dirVer
		}
	case stemVer > 0:
		rank = 1000 + stemVer
	case dirVer > 0:
		rank = 1000 + dirVer
	}

	return versionFamilyInfo{
		FamilyKey:       familyKey,
		BaseDir:         baseDir,
		DirVersion:      dirVer,
		StemVersion:     stemVer,
		IsMaster:        isMaster,
		IsDraft:         isDraft,
		ExplicitVersion: explicitTok,
		Rank:            rank,
	}
}

// inferKnowledgeKindAndVolatility derives conservative crawl defaults from path/stem
// (lowest precedence, always overridden by role_rules, frontmatter, or curation.yaml).
func inferCrawlDefaults(relPath, role string) (knowledgeKind, volatility string) {
	if role == "rule" || role == "skill" || role == "domain" {
		return "", "evergreen"
	}
	lower := strings.ToLower(cleanRelPath(relPath))
	base := strings.ToLower(filepath.Base(lower))

	switch {
	case strings.Contains(base, "confirmed-facts") ||
		strings.Contains(base, "device-specs") ||
		strings.Contains(base, "hosts-inventory") ||
		strings.Contains(base, "current-state") ||
		strings.Contains(base, "deployment-result"):
		return "fact_sheet", "stateful"
	case strings.Contains(base, "history") ||
		strings.Contains(base, "inventory") ||
		strings.Contains(base, "audit") ||
		strings.Contains(base, "purchase-gaps"):
		return "ledger", "stateful"
	case strings.Contains(base, "design") ||
		strings.Contains(base, "plan") ||
		strings.Contains(base, "architecture") ||
		strings.Contains(base, "review") ||
		strings.Contains(base, "sop"):
		return "design", "evergreen"
	default:
		return "note", "evergreen"
	}
}

type linkEdge struct {
	srcType string
	srcKey  string
	dstKey  string
	kind    string
}

func isFilenameBoundaryChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// extractTargetLinks extracts markdown links, wiki links, and bounded unique
// filename mentions from a single document in linear O(len(content)) time (#113, #115).
func extractTargetLinks(
	rootID, relPath, srcKey, content string,
	byKey map[string]bool,
	byRootRel map[string]string,
	byBasename map[string][]string,
) []linkEdge {
	seen := make(map[linkEdge]bool)
	var out []linkEdge
	add := func(dstKey, kind string) {
		if dstKey == "" || dstKey == srcKey || !byKey[dstKey] {
			return
		}
		e := linkEdge{srcType: "target", srcKey: srcKey, dstKey: dstKey, kind: kind}
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}

	srcDir := filepath.Dir(relPath)

	// 1. Markdown links: [text](path.md)
	for _, m := range mdLinkRe.FindAllStringSubmatch(content, -1) {
		if len(m) < 2 {
			continue
		}
		rawTarget := strings.TrimSpace(m[1])
		if strings.HasPrefix(rawTarget, "http://") || strings.HasPrefix(rawTarget, "https://") || strings.HasPrefix(rawTarget, "mailto:") {
			continue
		}
		rawTarget = strings.TrimPrefix(rawTarget, "file://")
		relCandidate := cleanRelPath(filepath.Join(srcDir, rawTarget))
		if dst, ok := byRootRel[rootID+":"+strings.ToLower(relCandidate)]; ok {
			add(dst, "md_link")
			continue
		}
		if dst, ok := byRootRel[rootID+":"+strings.ToLower(cleanRelPath(rawTarget))]; ok {
			add(dst, "md_link")
			continue
		}
		bn := strings.ToLower(filepath.Base(rawTarget))
		if cands := byBasename[bn]; len(cands) == 1 {
			add(cands[0], "md_link")
		}
	}

	// 2. Wiki links: [[note]]
	for _, m := range wikiLinkRe.FindAllStringSubmatch(content, -1) {
		if len(m) < 2 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(m[1]))
		if !strings.HasSuffix(name, ".md") {
			name += ".md"
		}
		if cands := byBasename[name]; len(cands) == 1 {
			add(cands[0], "md_link")
		}
	}

	// 3. Linear-time bounded filename mentions in prose (#113, #115):
	//    filenameTokenRe matches full tokens greedily (so "backup-plan.md" never
	//    emits a sub-match for "plan.md"), and boundary checks guard left/right edges.
	for _, loc := range filenameTokenRe.FindAllStringIndex(content, -1) {
		start, end := loc[0], loc[1]
		if start > 0 && isFilenameBoundaryChar(content[start-1]) {
			continue
		}
		if end < len(content) && isFilenameBoundaryChar(content[end]) {
			continue
		}
		bn := strings.ToLower(content[start:end])
		if cands := byBasename[bn]; len(cands) == 1 {
			add(cands[0], "path_mention")
		}
	}

	return out
}

// detectSupersededByCycle returns an error if setting startKey -> nextKey creates
// a self-reference or cycle across explicit curation.yaml + SQLite superseded_by
// links (#115, #143c: ignores superseded_heuristic links so curating a heuristic
// head as superseded by an older version is never falsely rejected as a cycle).
func (e *CoreEngine) detectSupersededByCycle(ctx context.Context, ov CurationOverlay, startKey, nextKey string) error {
	start := strings.TrimSpace(startKey)
	cur := strings.TrimSpace(nextKey)
	if cur == "" {
		return nil
	}
	if cur == start {
		return fmt.Errorf("%w: target %q cannot supersede itself", memory.ErrInvalidInput, start)
	}
	dbSup := make(map[string]string)
	if rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT target_key, superseded_by
		FROM knowledge_targets
		WHERE superseded_by != '' AND canonical_status != 'superseded_heuristic'`); err == nil {
		for rows.Next() {
			var tk, sb string
			if rows.Scan(&tk, &sb) == nil {
				dbSup[tk] = strings.TrimSpace(sb)
			}
		}
		rows.Close()
	}
	visited := map[string]bool{start: true}
	for hop := 0; hop < 64 && cur != ""; hop++ {
		if visited[cur] {
			return fmt.Errorf("%w: superseded_by cycle detected involving %q -> %q", memory.ErrInvalidInput, start, nextKey)
		}
		visited[cur] = true
		next := ""
		if entry, ok := ov.Targets[cur]; ok && strings.TrimSpace(entry.SupersededBy) != "" && entry.CanonicalStatus != "superseded_heuristic" {
			next = strings.TrimSpace(entry.SupersededBy)
		} else {
			next = dbSup[cur]
		}
		cur = next
	}
	return nil
}

// recomputeLinksAndFamilies rebuilds knowledge_links, updates inlink_count and
// parent_skill_key, applies deterministic version-family heuristics, and replays
// curation.yaml overlay so precedence (overlay > frontmatter > heuristic > default)
// holds deterministically after every presaturate or recompute_ranks call.
func (e *CoreEngine) recomputeLinksAndFamilies(ctx context.Context) (int, error) {
	ov, err := e.loadCurationOverlay()
	if err != nil {
		return 0, err
	}

	type targetRec struct {
		TargetID        string
		TargetKey       string
		RootID          string
		RootAbs         string
		RelPath         string
		Role            string
		FamilyKey       string
		ParentSkillKey  string
		CanonicalStatus string
		SupersededBy    string
		BodyExcerpt     string
		Summary         string
		ContentHash     string
	}

	rows, err := e.handles.RO.QueryContext(ctx, `
		SELECT t.target_id, t.target_key, t.root_id, r.abs_path, t.rel_path, t.role,
		       t.family_key, t.canonical_status, t.superseded_by, t.body_excerpt, t.summary, t.content_hash
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active'`)
	if err != nil {
		return 0, err
	}
	var all []targetRec
	byKey := make(map[string]bool)
	byRootRel := make(map[string]string)   // root_id + ":" + lower(rel) -> target_key
	byBasename := make(map[string][]string) // lower(basename) -> []target_key
	skillDirToKey := make(map[string]string) // root_id + ":" + skill_dir -> SKILL.md target_key

	for rows.Next() {
		var r targetRec
		if err := rows.Scan(
			&r.TargetID, &r.TargetKey, &r.RootID, &r.RootAbs, &r.RelPath, &r.Role,
			&r.FamilyKey, &r.CanonicalStatus, &r.SupersededBy, &r.BodyExcerpt, &r.Summary, &r.ContentHash,
		); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for i := range all {
		r := &all[i]
		byKey[r.TargetKey] = true
		byRootRel[r.RootID+":"+strings.ToLower(r.RelPath)] = r.TargetKey
		bn := strings.ToLower(filepath.Base(r.RelPath))
		if bn != "readme.md" && bn != "index.md" && bn != "skill.md" && bn != "00-index.md" && len(bn) >= 6 {
			byBasename[bn] = append(byBasename[bn], r.TargetKey)
		}
		if strings.EqualFold(filepath.Base(r.RelPath), "SKILL.md") {
			skillDir := filepath.ToSlash(filepath.Dir(r.RelPath))
			if skillDir != "." && skillDir != "" {
				skillDirToKey[r.RootID+":"+skillDir] = r.TargetKey
			}
		}
	}

	// 1. Resolve parent_skill_key for bundled skill sub-assets.
	for i := range all {
		r := &all[i]
		if strings.EqualFold(filepath.Base(r.RelPath), "SKILL.md") {
			r.ParentSkillKey = ""
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(r.RelPath))
		for dir != "." && dir != "" && dir != "/" {
			if sk, ok := skillDirToKey[r.RootID+":"+dir]; ok {
				r.ParentSkillKey = sk
				break
			}
			next := filepath.ToSlash(filepath.Dir(dir))
			if next == dir {
				break
			}
			dir = next
		}
	}

	// 2. Extract internal links (markdown links + bounded unique filename mentions + memories.source_ref).
	edges := make(map[linkEdge]struct{})
	inlinks := make(map[string]map[string]struct{}) // dst_key -> set(src_key)
	addEdge := func(edge linkEdge) {
		if edge.dstKey == "" || edge.dstKey == edge.srcKey || !byKey[edge.dstKey] {
			return
		}
		edges[edge] = struct{}{}
		if inlinks[edge.dstKey] == nil {
			inlinks[edge.dstKey] = make(map[string]struct{})
		}
		inlinks[edge.dstKey][edge.srcType+":"+edge.srcKey] = struct{}{}
	}

	for _, r := range all {
		// Read full body from disk when available for accurate link extraction; fall back to excerpt.
		content := r.BodyExcerpt
		if full, err := os.ReadFile(filepath.Join(r.RootAbs, r.RelPath)); err == nil {
			content = string(full)
		}
		for _, edge := range extractTargetLinks(r.RootID, r.RelPath, r.TargetKey, content, byKey, byRootRel, byBasename) {
			addEdge(edge)
		}
	}

	// Memories source_ref -> target links.
	if mRows, err := e.handles.RO.QueryContext(ctx, `SELECT id, source_ref FROM memories WHERE status IN ('active', 'candidate') AND source_ref != ''`); err == nil {
		for mRows.Next() {
			var mid, ref string
			if err := mRows.Scan(&mid, &ref); err == nil {
				if byKey[ref] {
					addEdge(linkEdge{srcType: "memory", srcKey: mid, dstKey: ref, kind: "source_ref"})
					continue
				}
				bn := strings.ToLower(filepath.Base(ref))
				if cands := byBasename[bn]; len(cands) == 1 {
					addEdge(linkEdge{srcType: "memory", srcKey: mid, dstKey: cands[0], kind: "source_ref"})
				}
			}
		}
		mRows.Close()
	}

	// 3. Deterministic version family heuristics (grouped by root_id + family_key).
	type famMember struct {
		idx  int
		info versionFamilyInfo
	}
	families := make(map[string][]famMember)
	infos := make([]versionFamilyInfo, len(all))
	for i, r := range all {
		info := computeVersionFamily(r.RelPath)
		infos[i] = info
		all[i].FamilyKey = info.FamilyKey
		fk := r.RootID + ":" + info.FamilyKey
		families[fk] = append(families[fk], famMember{idx: i, info: info})
	}

	// Compute desired heuristic canonical_status & superseded_by (#115):
	// Standalone files (len(members) < 2) default to "active" instead of
	// auto-demoting standalone *-archive / *-old / *-draft or auto-promoting *-master.
	heurStatus := make([]string, len(all))
	heurSuperseded := make([]string, len(all))
	for i := range all {
		heurStatus[i] = "active"
	}
	isExplicitlyDemoted := func(tk, curStatus string) bool {
		if entry, ok := ov.Targets[tk]; ok {
			if entry.CanonicalStatus == "superseded" || entry.CanonicalStatus == "archived" {
				return true
			}
			if entry.CanonicalStatus == "canonical" || entry.CanonicalStatus == "active" {
				return false
			}
		}
		return curStatus == "superseded" || curStatus == "archived"
	}

	for _, members := range families {
		if len(members) < 2 {
			continue
		}
		sort.Slice(members, func(a, b int) bool {
			// #143c: Never choose a curated superseded/archived member as the
			// heuristic family head over an active/canonical member!
			da := isExplicitlyDemoted(all[members[a].idx].TargetKey, all[members[a].idx].CanonicalStatus)
			db := isExplicitlyDemoted(all[members[b].idx].TargetKey, all[members[b].idx].CanonicalStatus)
			if da != db {
				return !da
			}
			if members[a].info.Rank != members[b].info.Rank {
				return members[a].info.Rank > members[b].info.Rank
			}
			return all[members[a].idx].RelPath > all[members[b].idx].RelPath
		})
		headIdx := members[0].idx
		headKey := all[headIdx].TargetKey
		if isExplicitlyDemoted(headKey, all[headIdx].CanonicalStatus) {
			continue
		}
		if members[0].info.IsMaster {
			heurStatus[headIdx] = "canonical"
		} else {
			heurStatus[headIdx] = "active"
		}
		heurSuperseded[headIdx] = ""
		for _, m := range members[1:] {
			// Only demote when strictly lower rank than head.
			if m.info.Rank < members[0].info.Rank {
				if m.info.IsDraft {
					heurStatus[m.idx] = "draft"
				} else {
					heurStatus[m.idx] = "superseded_heuristic"
				}
				heurSuperseded[m.idx] = headKey
			}
		}
	}

	// 4. Write links + updated family_key, parent_skill_key, inlink_count, and
	//    strict precedence (overlay > frontmatter-explicit > crawl heuristic).
	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_links`); err != nil {
		return 0, err
	}
	for edge := range edges {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO knowledge_links (src_type, src_key, dst_key, link_kind) VALUES (?, ?, ?, ?)`,
			edge.srcType, edge.srcKey, edge.dstKey, edge.kind,
		); err != nil {
			return 0, err
		}
	}

	for i, r := range all {
		inCnt := len(inlinks[r.TargetKey])
		effStatus := r.CanonicalStatus
		effSuperseded := r.SupersededBy

		// Only overwrite crawl-default/heuristic statuses; preserve explicit frontmatter
		// canonical/superseded/archived unless overlay explicitly overrides below.
		if effStatus == "" || effStatus == "active" || effStatus == "superseded_heuristic" || (effStatus == "draft" && infos[i].IsDraft) {
			effStatus = heurStatus[i]
			effSuperseded = heurSuperseded[i]
		}

		// Highest precedence: curation.yaml overlay.
		if entry, ok := ov.Targets[r.TargetKey]; ok {
			if entry.CanonicalStatus != "" && validCanonicalStatuses[entry.CanonicalStatus] {
				effStatus = entry.CanonicalStatus
			}
			if entry.SupersededBy != "" {
				effSuperseded = entry.SupersededBy
			} else if entry.CanonicalStatus == "canonical" || entry.CanonicalStatus == "active" {
				effSuperseded = ""
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_targets
			SET family_key = ?, parent_skill_key = ?, inlink_count = ?,
			    canonical_status = ?, superseded_by = ?
			WHERE target_id = ?`,
			r.FamilyKey, r.ParentSkillKey, inCnt, effStatus, effSuperseded, r.TargetID,
		); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(edges), nil
}

// recomputeSingleTargetAndFamily updates ONLY one target's outbound links,
// affected destination inlink_counts, parent_skill_key, and its single version
// family without re-reading the entire corpus from disk (#113).
func (e *CoreEngine) recomputeSingleTargetAndFamily(ctx context.Context, root memory.RootEntry, targetKey, relPath string) error {
	return e.recomputeSingleTargetAndFamilyWithHash(ctx, root, targetKey, relPath, "", "")
}

// recomputeSingleTargetAndFamilyWithHash runs the single-target link/family
// recompute and, when commitHash is non-empty, atomically advances the target's
// content_hash (and content_changed_at) in the SAME transaction (Arch P3a).
// If the transaction fails or ctx is cancelled, content_hash remains unadvanced
// with zero compensating writes required so the next check_drift always retries.
func (e *CoreEngine) recomputeSingleTargetAndFamilyWithHash(ctx context.Context, root memory.RootEntry, targetKey, relPath, commitHash, commitChangedAt string) error {
	ov, oerr := e.loadCurationOverlay()
	if oerr != nil {
		ov = CurationOverlay{Version: 1, Targets: map[string]CurationEntry{}}
	}

	relSlash := cleanRelPath(relPath)
	famInfo := computeVersionFamily(relSlash)

	// Load lightweight key, basename, and body_excerpt lookup maps from SQLite (no disk reads for other files).
	rows, err := e.handles.RO.QueryContext(ctx, `SELECT target_id, target_key, root_id, rel_path, family_key, canonical_status, superseded_by, body_excerpt FROM knowledge_targets WHERE status = 'active'`)
	if err != nil {
		return err
	}
	type liteRec struct {
		targetID, targetKey, rootID, relPath, familyKey, canonicalStatus, supersededBy, bodyExcerpt string
	}
	byKey := make(map[string]bool)
	byRootRel := make(map[string]string)
	byBasename := make(map[string][]string)
	skillDirToKey := make(map[string]string)
	var allLite []liteRec
	var famMembers []liteRec
	var thisRec *liteRec

	for rows.Next() {
		var r liteRec
		if err := rows.Scan(&r.targetID, &r.targetKey, &r.rootID, &r.relPath, &r.familyKey, &r.canonicalStatus, &r.supersededBy, &r.bodyExcerpt); err != nil {
			rows.Close()
			return err
		}
		allLite = append(allLite, r)
		byKey[r.targetKey] = true
		byRootRel[r.rootID+":"+strings.ToLower(r.relPath)] = r.targetKey
		bn := strings.ToLower(filepath.Base(r.relPath))
		if bn != "readme.md" && bn != "index.md" && bn != "skill.md" && bn != "00-index.md" && len(bn) >= 6 {
			byBasename[bn] = append(byBasename[bn], r.targetKey)
		}
		if strings.EqualFold(filepath.Base(r.relPath), "SKILL.md") {
			sd := filepath.ToSlash(filepath.Dir(r.relPath))
			if sd != "." && sd != "" {
				skillDirToKey[r.rootID+":"+sd] = r.targetKey
			}
		}
		if r.rootID == root.RootID && computeVersionFamily(r.relPath).FamilyKey == famInfo.FamilyKey {
			famMembers = append(famMembers, r)
		}
		if r.targetKey == targetKey {
			cp := r
			thisRec = &cp
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Read ONLY this target file from disk for outbound links.
	var newEdges []linkEdge
	var inboundEdges []linkEdge
	if thisRec != nil {
		if full, rerr := os.ReadFile(filepath.Join(root.AbsPath, relSlash)); rerr == nil {
			newEdges = extractTargetLinks(root.RootID, relSlash, targetKey, string(full), byKey, byRootRel, byBasename)
		}

		// #143b: Also discover inbound links pointing TO this newly indexed/updated
		// target from existing targets' SQLite body_excerpt and memories.source_ref.
		onlyKey := map[string]bool{targetKey: true}
		onlyRootRel := map[string]string{root.RootID + ":" + strings.ToLower(relSlash): targetKey}
		onlyBasename := map[string][]string{}
		thisBN := strings.ToLower(filepath.Base(relSlash))
		if cands := byBasename[thisBN]; len(cands) == 1 && cands[0] == targetKey {
			onlyBasename[thisBN] = cands
		}
		thisStem := strings.TrimSuffix(thisBN, filepath.Ext(thisBN))
		for _, other := range allLite {
			if other.targetKey == targetKey || other.bodyExcerpt == "" {
				continue
			}
			lowBody := strings.ToLower(other.bodyExcerpt)
			if !strings.Contains(lowBody, thisBN) && (thisStem == "" || !strings.Contains(lowBody, "[["+thisStem)) {
				continue
			}
			inboundEdges = append(inboundEdges, extractTargetLinks(other.rootID, other.relPath, other.targetKey, other.bodyExcerpt, onlyKey, onlyRootRel, onlyBasename)...)
		}
		if mRows, merr := e.handles.RO.QueryContext(ctx, `SELECT id, source_ref FROM memories WHERE status IN ('active', 'candidate') AND source_ref != ''`); merr == nil {
			for mRows.Next() {
				var mid, ref string
				if mRows.Scan(&mid, &ref) == nil {
					if ref == targetKey {
						inboundEdges = append(inboundEdges, linkEdge{srcType: "memory", srcKey: mid, dstKey: targetKey, kind: "source_ref"})
					} else if len(onlyBasename) > 0 && strings.ToLower(filepath.Base(ref)) == thisBN {
						inboundEdges = append(inboundEdges, linkEdge{srcType: "memory", srcKey: mid, dstKey: targetKey, kind: "source_ref"})
					}
				}
			}
			mRows.Close()
		}
	}

	// Resolve parent_skill_key for this target.
	parentSkill := ""
	if !strings.EqualFold(filepath.Base(relSlash), "SKILL.md") {
		dir := filepath.ToSlash(filepath.Dir(relSlash))
		for dir != "." && dir != "" && dir != "/" {
			if sk, ok := skillDirToKey[root.RootID+":"+dir]; ok {
				parentSkill = sk
				break
			}
			next := filepath.ToSlash(filepath.Dir(dir))
			if next == dir {
				break
			}
			dir = next
		}
	}

	tx, err := e.handles.RW.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Track previous outbound dst_keys so their inlink_count gets refreshed too.
	affectedDst := make(map[string]bool)
	if oldRows, qerr := tx.QueryContext(ctx, `SELECT dst_key FROM knowledge_links WHERE src_type = 'target' AND src_key = ?`, targetKey); qerr == nil {
		for oldRows.Next() {
			var dk string
			if oldRows.Scan(&dk) == nil && dk != "" {
				affectedDst[dk] = true
			}
		}
		oldRows.Close()
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_links WHERE src_type = 'target' AND src_key = ?`, targetKey); err != nil {
		return err
	}
	for _, edge := range newEdges {
		affectedDst[edge.dstKey] = true
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO knowledge_links (src_type, src_key, dst_key, link_kind) VALUES (?, ?, ?, ?)`,
			edge.srcType, edge.srcKey, edge.dstKey, edge.kind,
		); err != nil {
			return err
		}
	}
	if len(inboundEdges) > 0 {
		affectedDst[targetKey] = true
		for _, edge := range inboundEdges {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO knowledge_links (src_type, src_key, dst_key, link_kind) VALUES (?, ?, ?, ?)`,
				edge.srcType, edge.srcKey, edge.dstKey, edge.kind,
			); err != nil {
				return err
			}
		}
	}
	for dk := range affectedDst {
		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_targets
			SET inlink_count = (SELECT COUNT(DISTINCT src_type || ':' || src_key) FROM knowledge_links WHERE dst_key = ?)
			WHERE target_key = ?`, dk, dk); err != nil {
			return err
		}
	}

	if thisRec != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE knowledge_targets SET parent_skill_key = ?, family_key = ? WHERE target_key = ?`, parentSkill, famInfo.FamilyKey, targetKey); err != nil {
			return err
		}
	}

	// Recompute version-family heuristic ONLY for members of this family.
	if len(famMembers) > 0 {
		isExplicitlyDemoted := func(tk, curStatus string) bool {
			if entry, ok := ov.Targets[tk]; ok {
				if entry.CanonicalStatus == "superseded" || entry.CanonicalStatus == "archived" {
					return true
				}
				if entry.CanonicalStatus == "canonical" || entry.CanonicalStatus == "active" {
					return false
				}
			}
			return curStatus == "superseded" || curStatus == "archived"
		}
		type mf struct {
			rec  liteRec
			info versionFamilyInfo
		}
		mfs := make([]mf, len(famMembers))
		for i, m := range famMembers {
			mfs[i] = mf{rec: m, info: computeVersionFamily(m.relPath)}
		}
		heurStatus := make([]string, len(mfs))
		heurSup := make([]string, len(mfs))
		for i := range mfs {
			heurStatus[i] = "active"
		}
		if len(mfs) >= 2 {
			order := make([]int, len(mfs))
			for i := range order {
				order[i] = i
			}
			sort.Slice(order, func(a, b int) bool {
				ia, ib := mfs[order[a]], mfs[order[b]]
				da := isExplicitlyDemoted(ia.rec.targetKey, ia.rec.canonicalStatus)
				db := isExplicitlyDemoted(ib.rec.targetKey, ib.rec.canonicalStatus)
				if da != db {
					return !da
				}
				if ia.info.Rank != ib.info.Rank {
					return ia.info.Rank > ib.info.Rank
				}
				return ia.rec.relPath > ib.rec.relPath
			})
			head := order[0]
			headKey := mfs[head].rec.targetKey
			if !isExplicitlyDemoted(headKey, mfs[head].rec.canonicalStatus) {
				if mfs[head].info.IsMaster {
					heurStatus[head] = "canonical"
				} else {
					heurStatus[head] = "active"
				}
				for _, idx := range order[1:] {
					if mfs[idx].info.Rank < mfs[head].info.Rank {
						if mfs[idx].info.IsDraft {
							heurStatus[idx] = "draft"
						} else {
							heurStatus[idx] = "superseded_heuristic"
						}
						heurSup[idx] = headKey
					}
				}
			}
		}
		for i, m := range mfs {
			effStatus := m.rec.canonicalStatus
			effSup := m.rec.supersededBy
			if effStatus == "" || effStatus == "active" || effStatus == "superseded_heuristic" || (effStatus == "draft" && m.info.IsDraft) {
				effStatus = heurStatus[i]
				effSup = heurSup[i]
			}
			if entry, ok := ov.Targets[m.rec.targetKey]; ok {
				if entry.CanonicalStatus != "" && validCanonicalStatuses[entry.CanonicalStatus] {
					effStatus = entry.CanonicalStatus
				}
				if entry.SupersededBy != "" {
					effSup = entry.SupersededBy
				} else if entry.CanonicalStatus == "canonical" || entry.CanonicalStatus == "active" {
					effSup = ""
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE knowledge_targets SET family_key = ?, canonical_status = ?, superseded_by = ? WHERE target_id = ?`,
				m.info.FamilyKey, effStatus, effSup, m.rec.targetID); err != nil {
				return err
			}
		}
	}

	if commitHash != "" {
		nowStr := e.nowRFC3339()
		changedAt := commitChangedAt
		if changedAt == "" {
			changedAt = nowStr
		}
		var curHash string
		_ = tx.QueryRowContext(ctx, `SELECT content_hash FROM knowledge_targets WHERE target_key = ?`, targetKey).Scan(&curHash)
		if _, err := tx.ExecContext(ctx, `UPDATE knowledge_targets SET content_hash = ?, content_changed_at = ?, updated_at = ? WHERE target_key = ?`,
			commitHash, changedAt, nowStr, targetKey); err != nil {
			return err
		}
		// #120 + #195 + Arch P3: Auto-clear stale misleading feedback tied to the
		// previous content_hash inside the same transaction that advances the hash.
		if curHash != "" && !strings.EqualFold(curHash, commitHash) {
			if _, err := tx.ExecContext(ctx, `UPDATE target_stats SET negative_count = 0 WHERE target_key = ?`, targetKey); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE target_feedback_events SET cleared_at = ? WHERE target_key = ? AND signal = 'misleading' AND cleared_at = ''`, nowStr, targetKey); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}
