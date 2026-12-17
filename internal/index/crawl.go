package index

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/backup"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"gopkg.in/yaml.v3"
)

const (
	maxIndexedFileBytes       = 256 * 1024
	maxBodyExcerptRunes       = 16384
	defaultMaxDepth           = 5
	rootFullScannedMetaPrefix = "full_scanned:"
)

var (
	slugRegex = regexp.MustCompile(`[^a-z0-9_-]+`)

	skipDirNames = map[string]bool{
		".git": true, ".hg": true, ".svn": true, ".venv": true,
		"node_modules": true, "vendor": true, "dist": true, "build": true,
		"__pycache__": true, "target": true, ".idea": true, ".vscode": true,
	}
	skipFileNames = map[string]bool{
		"go.sum": true, "package-lock.json": true, "yarn.lock": true,
		"pnpm-lock.yaml": true, "Cargo.lock": true, "poetry.lock": true,
	}
	indexableExts = map[string]bool{
		".md": true, ".mdx": true, ".txt": true, ".rst": true,
		".yaml": true, ".yml": true, ".toml": true, ".json": true,
	}
	validRoles = map[string]bool{
		"skill": true, "rule": true, "knowledge": true, "memory": true,
		"domain": true, "reference": true, "custom": true,
	}
	validKnowledgeKinds = map[string]bool{
		"": true, "fact_sheet": true, "ledger": true, "design": true, "note": true,
	}
	validVolatilities = map[string]bool{
		"evergreen": true, "stateful": true,
	}
	validCanonicalStatuses = map[string]bool{
		"canonical": true, "active": true, "draft": true,
		"superseded_heuristic": true, "superseded": true, "archived": true,
	}

	stemVersionSuffixRe = regexp.MustCompile(`(?i)(?:--?|_)(v(\d+)|master|draft|old|archive)$`)
	dirVersionSegRe     = regexp.MustCompile(`(?i)^v(\d+)$`)
	mdLinkRe            = regexp.MustCompile(`\[[^\]]+\]\(([^)#\s]+)(?:#[^)]*)?\)`)
	wikiLinkRe          = regexp.MustCompile(`\[\[([^\]|#]+)(?:#[^\]|]*)?(?:\|[^\]]*)?\]\]`)
	filenameTokenRe     = regexp.MustCompile(`(?i)[a-z0-9][a-z0-9._-]*\.(?:md|mdx|txt|rst|yaml|yml|toml|json)`)
)

func cleanRelPath(p string) string { return fsutil.CleanRelPath(p) }

func makeTargetKey(rootID, relPath string) string { return rootID + ":" + cleanRelPath(relPath) }

func deterministicTargetID(targetKey string) string {
	sum := sha256.Sum256([]byte(targetKey))
	return "tgt_" + hex.EncodeToString(sum[:])[:12]
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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

func deriveScope(rootID, relPath string) string {
	slash := filepath.ToSlash(filepath.Clean(relPath))
	dir := filepath.Dir(slash)
	if dir == "." || dir == "" {
		return "root:" + rootID
	}
	top := strings.Split(dir, "/")[0]
	return "root:" + rootID + ":" + strings.ToLower(slugRegex.ReplaceAllString(top, "-"))
}

func truncateRunes(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen-1]) + "…"
}

func cleanGlobPattern(pattern string) string {
	s := filepath.ToSlash(strings.TrimSpace(pattern))
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	parts := strings.Split(s, "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		cleaned = append(cleaned, seg)
	}
	return strings.Join(cleaned, "/")
}

func cleanExcludeList(raw []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, s := range raw {
		c := cleanGlobPattern(s)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

func matchGlob(pattern, target string) bool {
	pat := cleanGlobPattern(pattern)
	tgt := cleanRelPath(target)
	if pat == "" {
		return false
	}
	return matchSegments(strings.Split(pat, "/"), strings.Split(tgt, "/"))
}

func matchSegments(pat, path []string) bool {
	if len(pat) == 0 {
		return len(path) == 0
	}
	if pat[0] == "**" {
		if matchSegments(pat[1:], path) {
			return true
		}
		if len(path) > 0 {
			return matchSegments(pat, path[1:])
		}
		return false
	}
	if len(path) == 0 {
		return false
	}
	ok, err := filepath.Match(pat[0], path[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], path[1:])
}

func resolveAbsForExclusion(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	p, err := fsutil.ResolveRootPath(raw)
	if err != nil {
		return ""
	}
	return p
}

func isPathExcluded(fullPath, relSlash string, isDir bool, patterns []string, skipAbs []string) bool {
	baseName := filepath.Base(relSlash)
	if strings.HasPrefix(baseName, ".sidera-tmp-") {
		return true
	}
	if fullPath != "" && len(skipAbs) > 0 {
		cleanFull := filepath.Clean(fullPath)
		for _, s := range skipAbs {
			if cleanFull == s || fsutil.IsUnderDir(s, cleanFull) {
				return true
			}
		}
	}
	cleanRel := cleanRelPath(relSlash)
	matchPatterns := func(rel string, dir bool) bool {
		bn := filepath.Base(rel)
		for _, pat := range patterns {
			if pat == "" {
				continue
			}
			if rel == pat || strings.HasPrefix(rel, pat+"/") {
				return true
			}
			if matchGlob(pat, rel) || matchGlob(pat, bn) {
				return true
			}
			if dir && strings.HasSuffix(pat, "/**") {
				dirPat := strings.TrimSuffix(pat, "/**")
				if dirPat != "" && (rel == dirPat || matchGlob(dirPat, rel)) {
					return true
				}
			}
		}
		return false
	}
	if matchPatterns(cleanRel, isDir) {
		return true
	}
	if strings.Contains(cleanRel, "/") {
		parts := strings.Split(cleanRel, "/")
		for i := 1; i < len(parts); i++ {
			if matchPatterns(strings.Join(parts[:i], "/"), true) {
				return true
			}
		}
	}
	return false
}

func inferGenericRole(relPath, defaultRole string) string {
	base := strings.ToUpper(filepath.Base(relPath))
	switch base {
	case "SKILL.MD", "CLAUDE.MD", "AGENTS.MD":
		return "skill"
	case "README.MD":
		return "knowledge"
	default:
		if validRoles[defaultRole] {
			return defaultRole
		}
		return "reference"
	}
}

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

type versionFamilyInfo struct {
	FamilyKey       string
	BaseDir         string
	DirVersion      int
	StemVersion     int
	IsMaster        bool
	IsDraft         bool
	ExplicitVersion string
	Rank            int
}

func computeVersionFamily(relPath string) versionFamilyInfo {
	norm := cleanRelPath(relPath)
	dir := filepath.Dir(norm)
	base := filepath.Base(norm)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)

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
			break
		}
		cleanStem = trimmed
	}

	if explicitTok == "" && dirVer > 0 {
		explicitTok = fmt.Sprintf("v%d", dirVer)
	}

	familyFile := strings.ToLower(cleanStem + ext)
	familyKey := familyFile
	if baseDir != "" {
		familyKey = baseDir + "/" + familyFile
	}

	rank := 1001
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

type parsedFileMeta struct {
	Title           string
	Summary         string
	HeadingsText    string
	BodyExcerpt     string
	Tags            []string
	Aliases         []string
	Role            string
	Scope           string
	KnowledgeKind   string
	Volatility      string
	CanonicalStatus string
	SupersededBy    string
	AuthorityWeight float64
	VerifiedAt      string
	ModTime         string
	Snippet         string
}

func matchRoleRule(relPath string, rules []config.RoleRuleConfig) (config.RoleRuleConfig, bool) {
	norm := cleanRelPath(relPath)
	for _, r := range rules {
		if strings.TrimSpace(r.Glob) == "" {
			continue
		}
		if matchGlob(r.Glob, norm) {
			return r, true
		}
	}
	return config.RoleRuleConfig{}, false
}

func extractFileMetadataFromBytes(data []byte, modTime, relPath string, root Root) (parsedFileMeta, string) {
	hashHex := sha256Hex(data)
	relSlash := cleanRelPath(relPath)

	// 1. Base role & defaults from per-root role_rules (first-match-wins), then generic fallback.
	role := inferGenericRole(relSlash, root.DefaultRole)
	ruleVolatility := ""
	ruleKind := ""
	if rr, ok := matchRoleRule(relSlash, root.RoleRules); ok {
		if validRoles[strings.ToLower(strings.TrimSpace(rr.Role))] {
			role = strings.ToLower(strings.TrimSpace(rr.Role))
		}
		if validVolatilities[strings.ToLower(strings.TrimSpace(rr.Volatility))] {
			ruleVolatility = strings.ToLower(strings.TrimSpace(rr.Volatility))
		}
		if validKnowledgeKinds[strings.ToLower(strings.TrimSpace(rr.KnowledgeKind))] {
			ruleKind = strings.ToLower(strings.TrimSpace(rr.KnowledgeKind))
		}
	}

	crawlKind, crawlVol := inferCrawlDefaults(relSlash, role)
	if ruleKind != "" {
		crawlKind = ruleKind
	}
	if ruleVolatility != "" {
		crawlVol = ruleVolatility
	}

	meta := parsedFileMeta{
		Role:            role,
		KnowledgeKind:   crawlKind,
		Volatility:      crawlVol,
		ModTime:         modTime,
		AuthorityWeight: 1.0,
	}

	body := string(data)
	if strings.HasPrefix(body, "---\n") || strings.HasPrefix(body, "---\r\n") {
		rest := strings.TrimPrefix(body, "---\r\n")
		rest = strings.TrimPrefix(rest, "---\n")
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			fmRaw := rest[:idx]
			body = rest[idx+4:]
			var fm struct {
				Title           string   `yaml:"title"`
				Name            string   `yaml:"name"`
				Description     string   `yaml:"description"`
				Summary         string   `yaml:"summary"`
				Role            string   `yaml:"role"`
				Scope           string   `yaml:"scope"`
				Tags            []string `yaml:"tags"`
				Aliases         []string `yaml:"aliases"`
				KnowledgeKind   string   `yaml:"knowledge_kind"`
				Volatility      string   `yaml:"volatility"`
				CanonicalStatus string   `yaml:"canonical_status"`
				Status          string   `yaml:"status"`
				SupersededBy    string   `yaml:"superseded_by"`
				AuthorityWeight *float64 `yaml:"authority_weight"`
				VerifiedAt      string   `yaml:"verified_at"`
			}
			if err := yaml.Unmarshal([]byte(fmRaw), &fm); err == nil {
				if fm.Title != "" {
					meta.Title = fm.Title
				} else if fm.Name != "" {
					meta.Title = fm.Name
				}
				if fm.Summary != "" {
					meta.Summary = fm.Summary
				} else if fm.Description != "" {
					meta.Summary = fm.Description
				}
				if validRoles[strings.ToLower(fm.Role)] {
					meta.Role = strings.ToLower(fm.Role)
				}
				if fm.Scope != "" {
					meta.Scope = fm.Scope
				}
				meta.Tags = fm.Tags
				meta.Aliases = fm.Aliases
				if k := strings.ToLower(strings.TrimSpace(fm.KnowledgeKind)); k != "" && validKnowledgeKinds[k] {
					meta.KnowledgeKind = k
				}
				if v := strings.ToLower(strings.TrimSpace(fm.Volatility)); v != "" && validVolatilities[v] {
					meta.Volatility = v
				}
				cs := strings.ToLower(strings.TrimSpace(fm.CanonicalStatus))
				if cs == "" {
					st := strings.ToLower(strings.TrimSpace(fm.Status))
					if st == "canonical" || st == "draft" || st == "superseded" || st == "archived" {
						cs = st
					}
				}
				if cs != "" && validCanonicalStatuses[cs] {
					meta.CanonicalStatus = cs
				}
				if strings.TrimSpace(fm.SupersededBy) != "" {
					meta.SupersededBy = strings.TrimSpace(fm.SupersededBy)
				}
				if fm.AuthorityWeight != nil {
					meta.AuthorityWeight = clampAuthorityWeight(*fm.AuthorityWeight)
				}
				if strings.TrimSpace(fm.VerifiedAt) != "" {
					if normV, verr := normalizeRFC3339UTC(fm.VerifiedAt, ""); verr == nil {
						meta.VerifiedAt = normV
					}
				}
			}
		}
	}

	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), maxIndexedFileBytes)
	var previewLines, headings []string
	var bodyBuf strings.Builder
	inCodeFence := false
	bodyRunes := 0

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "```") {
			inCodeFence = !inCodeFence
			continue
		}
		if !inCodeFence && strings.HasPrefix(line, "#") {
			hText := strings.TrimSpace(strings.TrimLeft(line, "#"))
			if hText != "" {
				if meta.Title == "" {
					meta.Title = hText
				}
				headings = append(headings, hText)
			}
		} else if !inCodeFence && len(previewLines) < 2 {
			previewLines = append(previewLines, line)
		}
		if bodyRunes < maxBodyExcerptRunes {
			if bodyBuf.Len() > 0 {
				bodyBuf.WriteByte('\n')
				bodyRunes++
			}
			bodyBuf.WriteString(line)
			bodyRunes += len([]rune(line))
		}
	}

	if meta.Title == "" {
		meta.Title = strings.TrimSuffix(filepath.Base(relSlash), filepath.Ext(relSlash))
	}
	meta.HeadingsText = truncateRunes(strings.Join(headings, " | "), 4096)
	meta.BodyExcerpt = truncateRunes(bodyBuf.String(), maxBodyExcerptRunes)
	meta.Snippet = truncateRunes(strings.Join(previewLines, " "), 200)
	if meta.Summary == "" {
		if meta.Snippet != "" {
			meta.Summary = meta.Snippet
		} else {
			meta.Summary = meta.Title
		}
	}
	return meta, hashHex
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

func (idx *Index) internalSkipAbs() []string {
	var out []string
	add := func(raw string) {
		if p := resolveAbsForExclusion(raw); p != "" {
			out = append(out, p)
		}
	}
	if idx.dbPath != "" {
		for _, suf := range []string{"", "-wal", "-shm", ".lock"} {
			add(idx.dbPath + suf)
		}
	}
	if idx.backups != nil && idx.backups.Dir != "" {
		add(idx.backups.Dir)
	}
	return out
}

const upsertTargetSQL = `
INSERT INTO knowledge_targets (
	target_id, target_key, root_id, rel_path, family_key, parent_skill_key,
	role, scope, title, summary, enriched_summary, headings_text, body_excerpt,
	tags_json, aliases_json, knowledge_kind, volatility, canonical_status, superseded_by,
	raw_canonical_status, raw_superseded_by,
	authority_weight, verified_at, content_hash, content_changed_at,
	file_mtime_ns, file_ctime_ns, file_inode, file_size, stat_checked_ns,
	inlink_count, status, last_indexed_at, updated_at
) VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 'active', ?, ?)
ON CONFLICT(root_id, rel_path) DO UPDATE SET
	target_id=excluded.target_id, target_key=excluded.target_key, family_key=excluded.family_key,
	role=excluded.role, scope=excluded.scope, title=excluded.title, summary=excluded.summary,
	headings_text=excluded.headings_text, body_excerpt=excluded.body_excerpt,
	tags_json=excluded.tags_json, aliases_json=excluded.aliases_json,
	knowledge_kind=excluded.knowledge_kind, volatility=excluded.volatility,
	canonical_status=excluded.canonical_status, superseded_by=excluded.superseded_by,
	raw_canonical_status=excluded.raw_canonical_status, raw_superseded_by=excluded.raw_superseded_by,
	authority_weight=excluded.authority_weight, verified_at=excluded.verified_at,
	content_hash=excluded.content_hash, content_changed_at=excluded.content_changed_at,
	file_mtime_ns=excluded.file_mtime_ns, file_ctime_ns=excluded.file_ctime_ns,
	file_inode=excluded.file_inode, file_size=excluded.file_size, stat_checked_ns=excluded.stat_checked_ns,
	status='active', last_indexed_at=excluded.last_indexed_at, updated_at=excluded.updated_at`

func (idx *Index) rebuildSchemaTx(ctx context.Context) error {
	if err := applySchemaTx(ctx, idx.rw, idx.canonHome, true); err != nil {
		return err
	}
	return idx.syncConfigRoots(ctx)
}

// Discover crawls all configured roots, captures changed file backups (unbounded by
// index depth), skips unchanged files on rescan (size+mtime+ctime+inode + newest backup sha16),
// updates SQLite targets + FTS5 indexes, and recomputes links/families whenever invalidated.
func (idx *Index) Discover(ctx context.Context, opts DiscoverOptions) (DiscoverResult, error) {
	unlock, err := idx.acquireDBLock(ctx)
	if err != nil {
		return DiscoverResult{}, err
	}
	defer func() { _ = unlock() }()

	res := DiscoverResult{Status: "ok"}
	if opts.Rebuild {
		if err := idx.rebuildSchemaTx(ctx); err != nil {
			return res, err
		}
		res.Rebuilt = true
	}

	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultMaxDepth
	}
	roots, err := idx.listRoots(ctx)
	if err != nil {
		return res, err
	}

	scanNow, skipAbs := idx.nowRFC3339(), idx.internalSkipAbs()
	backupEnabled := idx.backups != nil && strings.TrimSpace(idx.backups.Dir) != "" && idx.backups.Keep > 0
	maxReadBytes := int64(maxIndexedFileBytes)
	if backupEnabled && idx.backups.MaxFileBytes > maxReadBytes {
		maxReadBytes = idx.backups.MaxFileBytes
	}

	type existingRec struct {
		hash, changedAt string
		mtimeNs         int64
		ctimeNs         int64
		inode           uint64
		size            int64
		statCheckedNs   int64
	}
	type crawledFile struct {
		relSlash, hashHex, famKey string
		stat                      fsutil.FileStat
		statCheckedNs             int64
		meta                      parsedFileMeta
	}
	type statRefresh struct {
		relSlash      string
		stat          fsutil.FileStat
		statCheckedNs int64
	}

	scannedBytes := make(map[string][]byte)

	for _, root := range roots {
		if info, serr := os.Stat(root.AbsPath); serr != nil || !info.IsDir() {
			res.SkippedRoots = append(res.SkippedRoots, root.RootID)
			res.Warnings = append(res.Warnings, fmt.Sprintf("root %q (%s) unavailable or not a directory; skipped", root.RootID, root.AbsPath))
			continue
		}

		// Load existing targets for stat+backup fast-path before walking.
		existingMeta := make(map[string]existingRec)
		exRows, err := idx.ro.QueryContext(ctx, `SELECT rel_path, content_hash, content_changed_at, file_mtime_ns, file_ctime_ns, file_inode, file_size, stat_checked_ns FROM knowledge_targets WHERE root_id = ?`, root.RootID)
		if err != nil {
			return res, err
		}
		for exRows.Next() {
			var rp string
			var er existingRec
			var ino int64
			if exRows.Scan(&rp, &er.hash, &er.changedAt, &er.mtimeNs, &er.ctimeNs, &ino, &er.size, &er.statCheckedNs) == nil {
				er.inode = uint64(ino)
				existingMeta[cleanRelPath(rp)] = er
			}
		}
		exRows.Close()
		if err := exRows.Err(); err != nil {
			return res, err
		}

		var scannedMarker string
		wasFullScanned := idx.ro.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, rootFullScannedMetaPrefix+root.RootID).Scan(&scannedMarker) == nil && scannedMarker != ""

		exclPatterns := cleanExcludeList(root.Exclude)
		seenRelPaths := make(map[string]bool)
		var errPrefixes []string
		var batch []crawledFile
		var statUpdates []statRefresh

		walkErr := filepath.WalkDir(root.AbsPath, func(path string, d fs.DirEntry, werr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if werr != nil {
				if rel, rerr := filepath.Rel(root.AbsPath, path); rerr == nil {
					if cRel := cleanRelPath(rel); cRel != "" && cRel != "." {
						errPrefixes = append(errPrefixes, cRel)
						seenRelPaths[cRel] = true
					}
				}
				res.SkippedFiles++
				res.Warnings = append(res.Warnings, fmt.Sprintf("scan error under %s: %v", path, werr))
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if path == root.AbsPath {
				return nil
			}
			rel, rerr := filepath.Rel(root.AbsPath, path)
			if rerr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			relExact := fsutil.CleanRelPathExact(relSlash)
			cleanRel := cleanRelPath(relSlash)
			depth := strings.Count(cleanRel, "/") + 1

			if d.IsDir() {
				if skipDirNames[d.Name()] || strings.HasPrefix(d.Name(), ".") ||
					isPathExcluded(path, relSlash, true, exclPatterns, skipAbs) {
					return filepath.SkipDir
				}
				if !backupEnabled && depth > maxDepth {
					return filepath.SkipDir
				}
				return nil
			}
			if isPathExcluded(path, relSlash, false, exclPatterns, skipAbs) {
				return nil
			}

			wantIndex := depth <= maxDepth && !strings.HasPrefix(d.Name(), ".") && !skipFileNames[d.Name()] &&
				indexableExts[strings.ToLower(filepath.Ext(d.Name()))]

			fi, ierr := d.Info()
			if ierr != nil || !fi.Mode().IsRegular() {
				if wantIndex {
					seenRelPaths[cleanRel] = true
					res.SkippedFiles++
				}
				return nil
			}

			wantBackup := backupEnabled && (idx.backups.MaxFileBytes == 0 || fi.Size() <= idx.backups.MaxFileBytes)
			if wantIndex && fi.Size() > maxIndexedFileBytes {
				seenRelPaths[cleanRel] = true
				res.SkippedFiles++
				res.Warnings = append(res.Warnings, fmt.Sprintf("skipped oversized file %s:%s (%d bytes > %d limit)", root.RootID, cleanRel, fi.Size(), maxIndexedFileBytes))
				wantIndex = false
			}
			if !wantIndex && !wantBackup {
				return nil
			}

			confined, cerr := fsutil.ConfinedPath(root.AbsPath, rel, false)
			if cerr != nil {
				if wantIndex {
					seenRelPaths[cleanRel] = true
					res.SkippedFiles++
				}
				return nil
			}

			st := fsutil.StatIdentity(fi)
			prev, hasPrev := existingMeta[cleanRel]
			// Fast-path: skip reading only when size, mtime_ns, ctime_ns, and inode all match
			// (outside the coarse-ctime racy window) AND (backups disabled OR newest copy's
			// sha16 matches the cached content_hash prefix).
			if wantIndex && hasPrev && prev.mtimeNs != 0 &&
				prev.mtimeNs == st.MtimeNs && prev.ctimeNs == st.CtimeNs &&
				prev.inode == st.Inode && prev.size == st.Size &&
				prev.statCheckedNs != 0 && (prev.statCheckedNs-st.CtimeNs) >= int64(50*time.Millisecond) {
				backupOK := !wantBackup
				if wantBackup {
					if newestSHA, ok := idx.backups.NewestSHA16(root.RootID, relExact); ok && len(prev.hash) >= 16 && newestSHA == prev.hash[:16] {
						backupOK = true
					}
				}
				if backupOK {
					seenRelPaths[cleanRel] = true
					res.IndexedCount++
					return nil
				}
			}

			readLimit := maxReadBytes
			if !wantBackup {
				readLimit = maxIndexedFileBytes
			}
			data, rfi, rerr := fsutil.ReadRegularFile(confined, readLimit)
			if rerr != nil {
				if wantIndex {
					seenRelPaths[cleanRel] = true
					res.SkippedFiles++
					res.Warnings = append(res.Warnings, fmt.Sprintf("skipped unreadable file %s:%s: %v", root.RootID, cleanRel, rerr))
				}
				if wantBackup {
					res.BackupFailures++
					res.Warnings = append(res.Warnings, fmt.Sprintf("backup failed reading %s:%s: %v", root.RootID, relExact, rerr))
				}
				return nil
			}

			if wantBackup {
				captured, _, chmodWarn, berr := idx.backups.CaptureBytes(root.RootID, relExact, data, rfi.Mode().Perm())
				if chmodWarn != "" {
					res.Warnings = append(res.Warnings, fmt.Sprintf("backup chmod warning for %s:%s: %s", root.RootID, relExact, chmodWarn))
				}
				if berr != nil {
					res.BackupFailures++
					res.Warnings = append(res.Warnings, fmt.Sprintf("backup failed for %s:%s: %v", root.RootID, relExact, berr))
				} else if captured {
					res.BackupsCaptured++
				}
			}

			if wantIndex {
				seenRelPaths[cleanRel] = true
				rstat := fsutil.StatIdentity(rfi)
				checkedNs := time.Now().UnixNano()
				hashHex := sha256Hex(data)
				if hasPrev && prev.mtimeNs != 0 && prev.hash == hashHex {
					// Content unchanged (e.g. racy window, touch, or backup retry): refresh stat cache only.
					statUpdates = append(statUpdates, statRefresh{relSlash: cleanRel, stat: rstat, statCheckedNs: checkedNs})
					res.IndexedCount++
					return nil
				}
				meta, _ := extractFileMetadataFromBytes(data, rfi.ModTime().UTC().Format(time.RFC3339), relSlash, root)
				tkey := makeTargetKey(root.RootID, cleanRel)
				scannedBytes[tkey] = data
				batch = append(batch, crawledFile{
					relSlash: cleanRel, meta: meta, hashHex: hashHex,
					famKey: computeVersionFamily(relSlash).FamilyKey,
					stat:   rstat, statCheckedNs: checkedNs,
				})
			}
			return nil
		})
		if walkErr != nil {
			return res, fmt.Errorf("walk root %q: %w", root.RootID, walkErr)
		}

		underErrSubtree := func(rel string) bool {
			for _, ep := range errPrefixes {
				if rel == ep || strings.HasPrefix(rel, ep+"/") {
					return true
				}
			}
			return false
		}
		var toDeleteExcluded, toDeleteMissing []string
		prevWithinDepth := 0
		for rel := range existingMeta {
			if isPathExcluded(filepath.Join(root.AbsPath, filepath.FromSlash(rel)), rel, false, exclPatterns, skipAbs) {
				toDeleteExcluded = append(toDeleteExcluded, rel)
				continue
			}
			if strings.Count(rel, "/")+1 > maxDepth {
				continue
			}
			prevWithinDepth++
			if !seenRelPaths[rel] && !underErrSubtree(rel) {
				toDeleteMissing = append(toDeleteMissing, rel)
			}
		}
		deleteRels := toDeleteExcluded
		if len(toDeleteMissing) > 0 {
			if len(seenRelPaths) == 0 && prevWithinDepth > 0 && len(errPrefixes) == 0 && !opts.Rebuild {
				res.Warnings = append(res.Warnings, fmt.Sprintf("root %q yielded 0 indexable files (previously had %d); skipped removing stale entries (use --rebuild to force)", root.RootID, prevWithinDepth))
			} else {
				deleteRels = append(deleteRels, toDeleteMissing...)
			}
		}

		if len(batch) == 0 && len(deleteRels) == 0 && len(statUpdates) == 0 && wasFullScanned {
			continue
		}

		tx, err := idx.rw.BeginTx(ctx, nil)
		if err != nil {
			return res, fmt.Errorf("begin root tx %q: %w", root.RootID, err)
		}
		for _, su := range statUpdates {
			if _, err := tx.ExecContext(ctx, `UPDATE knowledge_targets SET file_mtime_ns=?, file_ctime_ns=?, file_inode=?, file_size=?, stat_checked_ns=? WHERE root_id=? AND rel_path=?`,
				su.stat.MtimeNs, su.stat.CtimeNs, int64(su.stat.Inode), su.stat.Size, su.statCheckedNs, root.RootID, su.relSlash,
			); err != nil {
				_ = tx.Rollback()
				return res, err
			}
		}
		for _, f := range batch {
			targetKey := makeTargetKey(root.RootID, f.relSlash)
			role := f.meta.Role
			if !validRoles[role] {
				role = root.DefaultRole
			}
			scope := f.meta.Scope
			if scope == "" {
				scope = deriveScope(root.RootID, f.relSlash)
			}
			rawCanon := f.meta.CanonicalStatus
			canonStatus := rawCanon
			if canonStatus == "" {
				canonStatus = "active"
			}
			vol := f.meta.Volatility
			if !validVolatilities[vol] || role == "rule" {
				vol = "evergreen"
			}
			contentChangedAt := scanNow
			if prev, ok := existingMeta[f.relSlash]; ok {
				if prev.hash == f.hashHex && prev.changedAt != "" {
					contentChangedAt = prev.changedAt
				}
			} else if f.meta.ModTime != "" {
				contentChangedAt = f.meta.ModTime
			}
			if _, err := tx.ExecContext(ctx, upsertTargetSQL,
				deterministicTargetID(targetKey), targetKey, root.RootID, f.relSlash, f.famKey,
				role, scope, f.meta.Title, f.meta.Summary, f.meta.HeadingsText, f.meta.BodyExcerpt,
				marshalJSONString(f.meta.Tags, "[]"), marshalJSONString(f.meta.Aliases, "[]"),
				f.meta.KnowledgeKind, vol, canonStatus, f.meta.SupersededBy,
				rawCanon, f.meta.SupersededBy,
				clampAuthorityWeight(f.meta.AuthorityWeight), f.meta.VerifiedAt, f.hashHex, contentChangedAt,
				f.stat.MtimeNs, f.stat.CtimeNs, int64(f.stat.Inode), f.stat.Size, f.statCheckedNs,
				scanNow, scanNow,
			); err != nil {
				_ = tx.Rollback()
				return res, fmt.Errorf("upsert target %s: %w", targetKey, err)
			}
			res.IndexedCount++
		}
		for _, rel := range deleteRels {
			if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_targets WHERE root_id = ? AND rel_path = ?`, root.RootID, rel); err != nil {
				_ = tx.Rollback()
				return res, err
			}
			res.RemovedCount++
		}
		// Durably invalidate links_computed inside the SAME transaction as any target mutation.
		if len(batch) > 0 || len(deleteRels) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, metaLinksKey); err != nil {
				_ = tx.Rollback()
				return res, err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sidera_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, rootFullScannedMetaPrefix+root.RootID, scanNow); err != nil {
			_ = tx.Rollback()
			return res, err
		}
		if err := tx.Commit(); err != nil {
			return res, fmt.Errorf("commit root tx %q: %w", root.RootID, err)
		}
	}

	if idx.beforeGraphHook != nil {
		idx.beforeGraphHook()
	}

	var linksMarker string
	linksComputed := idx.ro.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaLinksKey).Scan(&linksMarker) == nil && linksMarker != ""
	if !linksComputed {
		linksCount, err := idx.recomputeLinksAndFamilies(ctx, scannedBytes)
		if err != nil {
			return res, fmt.Errorf("recompute links and families: %w", err)
		}
		res.LinksIndexed = linksCount
	} else {
		_ = idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_links`).Scan(&res.LinksIndexed)
	}

	if res.BackupFailures > 0 {
		res.Status = "partial"
	}
	return res, nil
}

func (idx *Index) recomputeLinksAndFamilies(ctx context.Context, scannedBytes map[string][]byte) (int, error) {
	type targetRec struct {
		TargetID           string
		TargetKey          string
		RootID             string
		RootAbs            string
		RelPath            string
		FamilyKey          string
		ParentSkillKey     string
		RawCanonicalStatus string
		RawSupersededBy    string
		BodyExcerpt        string
	}

	rows, err := idx.ro.QueryContext(ctx, `
		SELECT t.target_id, t.target_key, t.root_id, r.abs_path, t.rel_path,
		       t.family_key, t.raw_canonical_status, t.raw_superseded_by, t.body_excerpt
		FROM knowledge_targets t
		JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active'`)
	if err != nil {
		return 0, err
	}
	var all []targetRec
	for rows.Next() {
		var r targetRec
		if err := rows.Scan(
			&r.TargetID, &r.TargetKey, &r.RootID, &r.RootAbs, &r.RelPath,
			&r.FamilyKey, &r.RawCanonicalStatus, &r.RawSupersededBy, &r.BodyExcerpt,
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

	byKey := make(map[string]bool, len(all))
	byRootRel := make(map[string]string, len(all))
	byBasename := make(map[string][]string)
	skillDirToKey := make(map[string]string)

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

	// 2. Extract internal links (markdown links, wiki links, unique filename mentions).
	edges := make(map[linkEdge]struct{})
	inlinks := make(map[string]map[string]struct{})
	for _, r := range all {
		content := r.BodyExcerpt
		if raw, ok := scannedBytes[r.TargetKey]; ok {
			content = string(raw)
		} else if confined, cerr := fsutil.ConfinedPath(r.RootAbs, r.RelPath, false); cerr == nil {
			if full, _, rerr := fsutil.ReadRegularFile(confined, maxIndexedFileBytes); rerr == nil {
				content = string(full)
			}
		}
		for _, edge := range extractTargetLinks(r.RootID, r.RelPath, r.TargetKey, content, byKey, byRootRel, byBasename) {
			if edge.dstKey == "" || edge.dstKey == edge.srcKey || !byKey[edge.dstKey] {
				continue
			}
			edges[edge] = struct{}{}
			if inlinks[edge.dstKey] == nil {
				inlinks[edge.dstKey] = make(map[string]struct{})
			}
			inlinks[edge.dstKey][edge.srcType+":"+edge.srcKey] = struct{}{}
		}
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

	heurStatus := make([]string, len(all))
	heurSuperseded := make([]string, len(all))
	for i := range all {
		heurStatus[i] = "active"
	}
	isExplicitlyDemoted := func(curStatus string) bool {
		return curStatus == "superseded" || curStatus == "archived"
	}

	for _, members := range families {
		if len(members) < 2 {
			continue
		}
		sort.Slice(members, func(a, b int) bool {
			da := isExplicitlyDemoted(all[members[a].idx].RawCanonicalStatus)
			db := isExplicitlyDemoted(all[members[b].idx].RawCanonicalStatus)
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
		if isExplicitlyDemoted(all[headIdx].RawCanonicalStatus) {
			continue
		}
		if members[0].info.IsMaster {
			heurStatus[headIdx] = "canonical"
		} else {
			heurStatus[headIdx] = "active"
		}
		heurSuperseded[headIdx] = ""
		for _, m := range members[1:] {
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

	tx, err := idx.rw.BeginTx(ctx, nil)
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
		effStatus := r.RawCanonicalStatus
		effSuperseded := r.RawSupersededBy
		if effStatus == "" || effStatus == "active" || effStatus == "superseded_heuristic" || (effStatus == "draft" && infos[i].IsDraft) {
			effStatus = heurStatus[i]
			effSuperseded = heurSuperseded[i]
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

	if _, err := tx.ExecContext(ctx, `INSERT INTO sidera_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, metaLinksKey, idx.nowRFC3339()); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(edges), nil
}

func (idx *Index) ensureRootsIndexed(ctx context.Context) error {
	roots, err := idx.listRoots(ctx)
	if err != nil {
		return err
	}
	for _, r := range roots {
		var val string
		if idx.ro.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, rootFullScannedMetaPrefix+r.RootID).Scan(&val) == nil && val != "" {
			continue
		}
		if fi, serr := os.Stat(r.AbsPath); serr == nil && fi.IsDir() {
			_, err := idx.Discover(ctx, DiscoverOptions{})
			return err
		}
	}
	// If graph was invalidated (e.g. root removal or interrupted scan), recompute before read.
	var linksMarker string
	if idx.ro.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaLinksKey).Scan(&linksMarker) != nil || linksMarker == "" {
		var cnt int
		if idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets WHERE status='active'`).Scan(&cnt) == nil && cnt > 0 {
			unlock, err := idx.acquireDBLock(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = unlock() }()
			_, err = idx.recomputeLinksAndFamilies(ctx, nil)
			return err
		}
	}
	return nil
}

// ParseTargetRef splits "<root>:<rel_path>" without trimming path whitespace, resolves its root,
// and verifies path confinement.
func (idx *Index) ParseTargetRef(ctx context.Context, targetRef string) (Root, string, string, error) {
	colon := strings.IndexByte(targetRef, ':')
	if colon <= 0 || colon >= len(targetRef)-1 {
		return Root{}, "", "", fmt.Errorf("%w: target %q must have format <root>:<path>", ErrInvalidInput, targetRef)
	}
	rootID, rel := targetRef[:colon], fsutil.CleanRelPathExact(targetRef[colon+1:])
	if !config.IsValidRootID(rootID) || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return Root{}, "", "", fmt.Errorf("%w: invalid target %q", ErrInvalidInput, targetRef)
	}
	roots, err := idx.listRoots(ctx)
	if err != nil {
		return Root{}, "", "", err
	}
	for _, r := range roots {
		if r.RootID == rootID {
			abs, cerr := fsutil.ConfinedPath(r.AbsPath, rel, true)
			if cerr != nil {
				return Root{}, "", "", fmt.Errorf("%w: %v", ErrInvalidInput, cerr)
			}
			return r, rel, abs, nil
		}
	}
	return Root{}, "", "", fmt.Errorf("%w: unknown root %q in %q", ErrNotFound, rootID, targetRef)
}

func (idx *Index) History(ctx context.Context, targetRef, show string) (HistoryResponse, error) {
	root, rel, _, err := idx.ParseTargetRef(ctx, targetRef)
	if err != nil {
		return HistoryResponse{}, err
	}
	tk := root.RootID + ":" + rel
	if strings.TrimSpace(show) != "" {
		data, ent, err := idx.backups.Show(root.RootID, rel, show)
		if err != nil {
			return HistoryResponse{}, mapBackupErr(err)
		}
		return HistoryResponse{TargetKey: tk, Showing: &ent, Content: string(data)}, nil
	}
	entries, err := idx.backups.History(root.RootID, rel)
	return HistoryResponse{TargetKey: tk, Entries: entries}, mapBackupErr(err)
}

func (idx *Index) Restore(ctx context.Context, targetRef, selector string) (backup.RestoreResult, error) {
	root, rel, dstAbs, err := idx.ParseTargetRef(ctx, targetRef)
	if err != nil {
		return backup.RestoreResult{}, err
	}
	res, err := idx.backups.Restore(root.RootID, rel, dstAbs, selector)
	return res, mapBackupErr(err)
}

func mapBackupErr(err error) error {
	switch {
	case errors.Is(err, backup.ErrNotFound):
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	case errors.Is(err, backup.ErrInvalidInput):
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	default:
		return err
	}
}

func (idx *Index) getTargetByKey(ctx context.Context, targetKey string) (Target, error) {
	t, err := scanTarget(idx.ro.QueryRowContext(ctx, `SELECT `+targetSelectCols+` FROM knowledge_targets t JOIN knowledge_roots r ON r.root_id = t.root_id WHERE t.target_key = ? AND r.status = 'active'`, targetKey))
	if errors.Is(err, sql.ErrNoRows) {
		return Target{}, ErrNotFound
	}
	return t, err
}
