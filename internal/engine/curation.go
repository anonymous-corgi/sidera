package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	Role            string   `yaml:"role,omitempty"`
	KnowledgeKind   string   `yaml:"knowledge_kind,omitempty"`
	Volatility      string   `yaml:"volatility,omitempty"`
	CanonicalStatus string   `yaml:"canonical_status,omitempty"`
	SupersededBy    string   `yaml:"superseded_by,omitempty"`
	AuthorityWeight *float64 `yaml:"authority_weight,omitempty"`
	EnrichedSummary string   `yaml:"enriched_summary,omitempty"`
	Aliases         []string `yaml:"aliases,omitempty"`
	Tags            []string `yaml:"tags,omitempty"`
	VerifiedAt      string   `yaml:"verified_at,omitempty"`
	EnrichedHash    string   `yaml:"enriched_hash,omitempty"`
	UpdatedAt       string   `yaml:"updated_at,omitempty"`
	UpdatedBy       string   `yaml:"updated_by,omitempty"`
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
)

func makeTargetKey(rootID, relPath string) string {
	return rootID + ":" + cleanRelPath(relPath)
}

func deterministicTargetID(targetKey string) string {
	sum := sha256.Sum256([]byte(targetKey))
	return "tgt_" + hex.EncodeToString(sum[:])[:12]
}

// isGuardianActor reports whether actor identifies a Guardian/Maintenance agent.
func isGuardianActor(actor string) bool {
	a := strings.ToLower(strings.TrimSpace(actor))
	return a == "guardian" || strings.HasPrefix(a, "guardian-") || strings.HasPrefix(a, "guardian_") || strings.HasPrefix(a, "maintenance")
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

// HasCurationFields reports whether a DiscoverRequest attempts to mutate
// privileged Tier-0 curation fields (used by both CoreEngine and MCP adapter).
func HasCurationFields(req memory.DiscoverRequest) bool {
	return strings.TrimSpace(req.KnowledgeKind) != "" ||
		strings.TrimSpace(req.Volatility) != "" ||
		strings.TrimSpace(req.CanonicalStatus) != "" ||
		strings.TrimSpace(req.SupersededBy) != "" ||
		req.AuthorityWeight != nil ||
		strings.TrimSpace(req.EnrichedSummary) != "" ||
		len(req.Aliases) > 0 ||
		strings.TrimSpace(req.VerifiedAt) != "" ||
		req.MarkEnriched
}

func clampAuthorityWeight(w float64) float64 {
	if w <= 0 {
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

func (e *CoreEngine) curationFilePath() (string, error) {
	p := strings.TrimSpace(e.cfg.Curation.File)
	if p == "" {
		return "", nil
	}
	return config.ExpandPath(p)
}

func (e *CoreEngine) loadCurationOverlay() (CurationOverlay, error) {
	out := CurationOverlay{
		Version: 1,
		Targets: make(map[string]CurationEntry),
	}
	path, err := e.curationFilePath()
	if err != nil || path == "" {
		return out, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, fmt.Errorf("read curation overlay %q: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return out, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return out, fmt.Errorf("parse curation overlay %q: %w", path, err)
	}
	if out.Version == 0 {
		out.Version = 1
	}
	if out.Targets == nil {
		out.Targets = make(map[string]CurationEntry)
	}
	return out, nil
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
	byKey := make(map[string]*targetRec)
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
		byKey[r.TargetKey] = r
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

	// 2. Extract internal links (markdown links + unique basename mentions + memories.source_ref).
	type linkEdge struct {
		srcType string
		srcKey  string
		dstKey  string
		kind    string
	}
	edges := make(map[linkEdge]struct{})
	inlinks := make(map[string]map[string]struct{}) // dst_key -> set(src_key)
	addEdge := func(srcType, srcKey, dstKey, kind string) {
		if dstKey == "" || dstKey == srcKey {
			return
		}
		if _, exists := byKey[dstKey]; !exists {
			return
		}
		edges[linkEdge{srcType: srcType, srcKey: srcKey, dstKey: dstKey, kind: kind}] = struct{}{}
		if inlinks[dstKey] == nil {
			inlinks[dstKey] = make(map[string]struct{})
		}
		inlinks[dstKey][srcType+":"+srcKey] = struct{}{}
	}

	for _, r := range all {
		// Read full body from disk when available for accurate link extraction; fall back to excerpt.
		content := r.BodyExcerpt
		if full, err := os.ReadFile(filepath.Join(r.RootAbs, r.RelPath)); err == nil {
			content = string(full)
		}
		srcDir := filepath.Dir(r.RelPath)

		// Markdown links: [text](path.md)
		for _, m := range mdLinkRe.FindAllStringSubmatch(content, -1) {
			if len(m) < 2 {
				continue
			}
			rawTarget := strings.TrimSpace(m[1])
			if strings.HasPrefix(rawTarget, "http://") || strings.HasPrefix(rawTarget, "https://") || strings.HasPrefix(rawTarget, "mailto:") {
				continue
			}
			rawTarget = strings.TrimPrefix(rawTarget, "file://")
			// Try relative to current file's dir.
			relCandidate := cleanRelPath(filepath.Join(srcDir, rawTarget))
			if dst, ok := byRootRel[r.RootID+":"+strings.ToLower(relCandidate)]; ok {
				addEdge("target", r.TargetKey, dst, "md_link")
				continue
			}
			// Try relative to root.
			if dst, ok := byRootRel[r.RootID+":"+strings.ToLower(cleanRelPath(rawTarget))]; ok {
				addEdge("target", r.TargetKey, dst, "md_link")
				continue
			}
			// Try matching suffix across any root (e.g. absolute path inside ai-space).
			bn := strings.ToLower(filepath.Base(rawTarget))
			if cands := byBasename[bn]; len(cands) == 1 {
				addEdge("target", r.TargetKey, cands[0], "md_link")
			}
		}

		// Wiki links: [[note]]
		for _, m := range wikiLinkRe.FindAllStringSubmatch(content, -1) {
			if len(m) < 2 {
				continue
			}
			name := strings.ToLower(strings.TrimSpace(m[1]))
			if !strings.HasSuffix(name, ".md") {
				name += ".md"
			}
			if cands := byBasename[name]; len(cands) == 1 {
				addEdge("target", r.TargetKey, cands[0], "md_link")
			}
		}

		// Unique filename mentions in prose.
		lowerContent := strings.ToLower(content)
		for bn, cands := range byBasename {
			if len(cands) != 1 || cands[0] == r.TargetKey {
				continue
			}
			if strings.Contains(lowerContent, bn) {
				addEdge("target", r.TargetKey, cands[0], "path_mention")
			}
		}
	}

	// Memories source_ref -> target links.
	if mRows, err := e.handles.RO.QueryContext(ctx, `SELECT id, source_ref FROM memories WHERE status IN ('active', 'candidate') AND source_ref != ''`); err == nil {
		for mRows.Next() {
			var mid, ref string
			if err := mRows.Scan(&mid, &ref); err == nil {
				if _, ok := byKey[ref]; ok {
					addEdge("memory", mid, ref, "source_ref")
					continue
				}
				bn := strings.ToLower(filepath.Base(ref))
				if cands := byBasename[bn]; len(cands) == 1 {
					addEdge("memory", mid, cands[0], "source_ref")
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

	// Compute desired heuristic canonical_status & superseded_by.
	heurStatus := make([]string, len(all))
	heurSuperseded := make([]string, len(all))
	for i := range all {
		if infos[i].IsDraft {
			heurStatus[i] = "draft"
		} else if infos[i].IsMaster {
			heurStatus[i] = "canonical"
		} else {
			heurStatus[i] = "active"
		}
	}
	for _, members := range families {
		if len(members) < 2 {
			continue
		}
		sort.Slice(members, func(a, b int) bool {
			if members[a].info.Rank != members[b].info.Rank {
				return members[a].info.Rank > members[b].info.Rank
			}
			return all[members[a].idx].RelPath > all[members[b].idx].RelPath
		})
		headIdx := members[0].idx
		headKey := all[headIdx].TargetKey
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
