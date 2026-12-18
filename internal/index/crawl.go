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
	"sync"
	"sync/atomic"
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
	backupSkipBinary          = "SKIP:binary"
)

var (
	slugRegex = regexp.MustCompile(`[^a-z0-9_-]+`)

	skipDirNames           = map[string]bool{".git": true, ".hg": true, ".svn": true, ".venv": true, "node_modules": true, "vendor": true, "dist": true, "build": true, "__pycache__": true, "target": true, ".idea": true, ".vscode": true}
	skipFileNames          = map[string]bool{"go.sum": true, "package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "Cargo.lock": true, "poetry.lock": true}
	indexableExts          = map[string]bool{".md": true, ".mdx": true, ".txt": true, ".rst": true, ".yaml": true, ".yml": true, ".toml": true, ".json": true}
	validRoles             = map[string]bool{"skill": true, "rule": true, "knowledge": true, "memory": true, "domain": true, "reference": true, "custom": true}
	validKnowledgeKinds    = map[string]bool{"": true, "fact_sheet": true, "ledger": true, "design": true, "note": true}
	validVolatilities      = map[string]bool{"evergreen": true, "stateful": true}
	validCanonicalStatuses = map[string]bool{"canonical": true, "active": true, "draft": true, "superseded_heuristic": true, "superseded": true, "archived": true}

	stemVersionSuffixRe = regexp.MustCompile(`(?i)(?:--?|_)(v(\d+)|master|draft|old|archive)$`)
	dirVersionSegRe     = regexp.MustCompile(`(?i)^v(\d+)$`)
	mdLinkRe            = regexp.MustCompile(`\[[^\]]+\]\(([^)#\s]+)(?:#[^)]*)?\)`)
	wikiLinkRe          = regexp.MustCompile(`\[\[([^\]|#]+)(?:#[^\]|]*)?(?:\|[^\]]*)?\]\]`)
	filenameTokenRe     = regexp.MustCompile(`(?i)[a-z0-9][a-z0-9._-]*\.(?:md|mdx|txt|rst|yaml|yml|toml|json)`)
)

func cleanRelPath(p string) string { return fsutil.CleanRelPath(p) }

func makeTargetKey(rootID, relPath string) string {
	return rootID + ":" + fsutil.CleanRelPathExact(relPath)
}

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
	if p != "" {
		return p
	}
	if err != nil {
		return filepath.Clean(raw)
	}
	return ""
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
	FamilyKey, BaseDir, ExplicitVersion string
	DirVersion, StemVersion, Rank       int
	IsMaster, IsDraft                   bool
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
	Title, Summary, HeadingsText, BodyExcerpt, Snippet string
	Tags, Aliases                                      []string
	Role, Scope, KnowledgeKind, Volatility             string
	CanonicalStatus, SupersededBy, VerifiedAt, ModTime string
	AuthorityWeight                                    float64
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

type linkEdge struct{ srcType, srcKey, dstKey, kind string }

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
	if idx.dbPath != "" {
		for _, suf := range []string{"", "-wal", "-shm", ".lock", ".scan.lock"} {
			if p := resolveAbsForExclusion(idx.dbPath + suf); p != "" {
				out = append(out, p)
			}
		}
	}
	if idx.backups != nil && idx.backups.Dir != "" {
		if p := resolveAbsForExclusion(idx.backups.Dir); p != "" {
			out = append(out, p)
		}
	}
	return out
}

const upsertTargetSQL = `INSERT INTO knowledge_targets (target_id, target_key, root_id, rel_path, family_key, parent_skill_key, role, scope, title, summary, enriched_summary, headings_text, body_excerpt, tags_json, aliases_json, knowledge_kind, volatility, canonical_status, superseded_by, raw_canonical_status, raw_superseded_by, authority_weight, verified_at, content_hash, content_changed_at, file_mtime_ns, file_ctime_ns, file_inode, file_size, stat_checked_ns, backup_sha16, inlink_count, status, last_indexed_at, updated_at)
VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 'active', ?, ?)
ON CONFLICT(root_id, rel_path) DO UPDATE SET target_id=excluded.target_id, target_key=excluded.target_key, family_key=excluded.family_key, role=excluded.role, scope=excluded.scope, title=excluded.title, summary=excluded.summary, headings_text=excluded.headings_text, body_excerpt=excluded.body_excerpt, tags_json=excluded.tags_json, aliases_json=excluded.aliases_json, knowledge_kind=excluded.knowledge_kind, volatility=excluded.volatility, canonical_status=excluded.canonical_status, superseded_by=excluded.superseded_by, raw_canonical_status=excluded.raw_canonical_status, raw_superseded_by=excluded.raw_superseded_by, authority_weight=excluded.authority_weight, verified_at=excluded.verified_at, content_hash=excluded.content_hash, content_changed_at=excluded.content_changed_at, file_mtime_ns=excluded.file_mtime_ns, file_ctime_ns=excluded.file_ctime_ns, file_inode=excluded.file_inode, file_size=excluded.file_size, stat_checked_ns=excluded.stat_checked_ns, backup_sha16=excluded.backup_sha16, status='active', last_indexed_at=excluded.last_indexed_at, updated_at=excluded.updated_at`

const upsertBackupStateSQL = `INSERT INTO backup_state (root_id, rel_path, file_mtime_ns, file_ctime_ns, file_inode, file_size, stat_checked_ns, backup_sha16) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(root_id, rel_path) DO UPDATE SET file_mtime_ns=excluded.file_mtime_ns, file_ctime_ns=excluded.file_ctime_ns, file_inode=excluded.file_inode, file_size=excluded.file_size, stat_checked_ns=excluded.stat_checked_ns, backup_sha16=excluded.backup_sha16`

func (idx *Index) rebuildSchemaLocked(ctx context.Context) error {
	dbUnlock, err := idx.acquireDBLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = dbUnlock() }()
	var uv int
	if err := idx.rw.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv); err == nil && uv > schemaVersion {
		return fmt.Errorf("database %q has newer schema version %d (this sidera binary supports %d); upgrade sidera or set database: to a distinct path", idx.dbPath, uv, schemaVersion)
	}
	if err := rebuildSchemaAndVerify(ctx, idx.rw, idx.dbPath, idx.canonHome, idx.configHome, true); err != nil {
		return err
	}
	return idx.syncConfigRoots(ctx)
}

func (idx *Index) scanWorkers() int {
	if idx.cfg.ScanWorkers > 0 {
		return idx.cfg.ScanWorkers
	}
	return config.DefaultScanWorkers
}

func (idx *Index) readMetaTime(ctx context.Context, key string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, readMetaStr(ctx, idx.ro, key))
	return t.UTC(), err == nil
}

func (idx *Index) TryStartScan(ctx context.Context) (func() (DiscoverResult, error), bool, error) {
	if idx.rw == nil {
		return nil, false, fmt.Errorf("%w: index opened read-only", ErrInvalidInput)
	}
	unlock, acquired, err := idx.tryAcquireScanLock()
	if err != nil || !acquired {
		return nil, false, err
	}
	return func() (DiscoverResult, error) {
		defer func() { _ = unlock() }()
		return idx.discoverLockedWithRetry(ctx, DiscoverOptions{})
	}, true, nil
}

func (idx *Index) StartupScanTick(ctx context.Context) (DiscoverResult, bool, error) {
	run, ok, err := idx.TryStartScan(ctx)
	if err != nil || !ok {
		return DiscoverResult{Status: "skipped"}, false, err
	}
	res, err := run()
	return res, true, err
}

func (idx *Index) AutoScanTick(ctx context.Context, interval time.Duration) (DiscoverResult, bool, error) {
	if idx.rw == nil {
		return DiscoverResult{Status: "skipped"}, false, fmt.Errorf("%w: index opened read-only", ErrInvalidInput)
	}
	tooRecent := func() bool {
		last, ok := idx.readMetaTime(ctx, metaLastScanKey)
		d := idx.now().Sub(last)
		return interval > 0 && ok && d >= 0 && d < interval/2
	}
	if tooRecent() {
		return DiscoverResult{Status: "skipped"}, false, nil
	}
	unlock, acquired, err := idx.tryAcquireScanLock()
	if err != nil || !acquired {
		return DiscoverResult{Status: "skipped"}, false, err
	}
	defer func() { _ = unlock() }()
	if tooRecent() {
		return DiscoverResult{Status: "skipped"}, false, nil
	}
	res, err := idx.discoverLockedWithRetry(ctx, DiscoverOptions{})
	return res, true, err
}

func (idx *Index) Discover(ctx context.Context, opts DiscoverOptions) (DiscoverResult, error) {
	if idx.rw == nil {
		return DiscoverResult{}, fmt.Errorf("%w: index opened read-only", ErrInvalidInput)
	}
	unlock, err := idx.acquireScanLock(ctx)
	if err != nil {
		return DiscoverResult{}, err
	}
	defer func() { _ = unlock() }()
	return idx.discoverLockedWithRetry(ctx, opts)
}

func (idx *Index) discoverLockedWithRetry(ctx context.Context, opts DiscoverOptions) (DiscoverResult, error) {
	res, err := idx.discoverLocked(ctx, opts)
	if err == nil && res.Status == "aborted" {
		retryOpts, rebuilt := opts, res.Rebuilt
		retryOpts.Rebuild = false
		res, err = idx.discoverLocked(ctx, retryOpts)
		res.Rebuilt = res.Rebuilt || rebuilt
	}
	return res, err
}

type walkCandidate struct {
	path, relSlash, relExact string
	wantIndex                bool
}

func parallelFor(ctx context.Context, n, workers int, fn func(i int)) {
	if n <= 0 {
		return
	}
	nw := min(workers, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < nw; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

func isIndexableFile(name string, depth, maxDepth int) bool {
	return depth <= maxDepth && !strings.HasPrefix(name, ".") && !skipFileNames[name] &&
		indexableExts[strings.ToLower(filepath.Ext(name))]
}

func statUnchanged(c fsutil.FileStat, checkedNs int64, st fsutil.FileStat) bool {
	return c.MtimeNs != 0 && c == st && checkedNs != 0 && (checkedNs-st.CtimeNs) >= int64(50*time.Millisecond)
}

func walkRootParallel(ctx context.Context, rootAbs string, maxDepth int, backupEnabled bool, exclPatterns, skipAbs []string, workers int) (cands []walkCandidate, nonRegSeen, errPrefixes, warnings []string, walkSkipped int, err error) {
	type dirJob struct {
		absDir, relDir string
		depth          int
	}
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	queue, active := []dirJob{{absDir: rootAbs}}, 1

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && active > 0 && ctx.Err() == nil {
					cond.Wait()
				}
				if ctx.Err() != nil || len(queue) == 0 {
					mu.Unlock()
					return
				}
				job := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				mu.Unlock()

				des, rerr := os.ReadDir(job.absDir)
				var subDirs []dirJob
				var lc []walkCandidate
				var lnr, le, lw []string
				ls := 0
				if rerr != nil {
					ls++
					lw = append(lw, fmt.Sprintf("scan error under %s: %v", job.absDir, rerr))
					if job.relDir == "" {
						le = append(le, ".")
					} else if cRel := fsutil.CleanRelPathExact(job.relDir); cRel != "" && cRel != "." {
						le = append(le, cRel)
					}
				} else {
					for _, de := range des {
						name, typ, depth := de.Name(), de.Type(), job.depth+1
						fullPath, relSlash := filepath.Join(job.absDir, name), name
						if job.relDir != "" {
							relSlash = job.relDir + "/" + name
						}
						relExact := fsutil.CleanRelPathExact(relSlash)
						if typ&fs.ModeSymlink != 0 {
							if isIndexableFile(name, depth, maxDepth) && !isPathExcluded(fullPath, relSlash, false, exclPatterns, skipAbs) {
								lnr, ls = append(lnr, relExact), ls+1
							}
							continue
						}
						if de.IsDir() {
							if !skipDirNames[name] && !strings.HasPrefix(name, ".") &&
								!isPathExcluded(fullPath, relSlash, true, exclPatterns, skipAbs) && (backupEnabled || depth <= maxDepth) {
								subDirs = append(subDirs, dirJob{fullPath, relSlash, depth})
							}
							continue
						}
						if isPathExcluded(fullPath, relSlash, false, exclPatterns, skipAbs) {
							continue
						}
						wantIdx := isIndexableFile(name, depth, maxDepth)
						if !typ.IsRegular() {
							if wantIdx {
								lnr, ls = append(lnr, relExact), ls+1
							}
							continue
						}
						if wantIdx || backupEnabled {
							lc = append(lc, walkCandidate{fullPath, relSlash, relExact, wantIdx})
						}
					}
				}

				mu.Lock()
				queue, active = append(queue, subDirs...), active+len(subDirs)-1
				cands, nonRegSeen, errPrefixes, warnings, walkSkipped = append(cands, lc...), append(nonRegSeen, lnr...), append(errPrefixes, le...), append(warnings, lw...), walkSkipped+ls
				if active == 0 || ctx.Err() != nil || len(subDirs) > 0 {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, nil, nil, nil, 0, ctx.Err()
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].relSlash < cands[j].relSlash })
	sort.Strings(errPrefixes)
	sort.Strings(warnings)
	return cands, nonRegSeen, errPrefixes, warnings, walkSkipped, nil
}

func (idx *Index) discoverLocked(ctx context.Context, opts DiscoverOptions) (DiscoverResult, error) {
	res := DiscoverResult{Status: "ok"}
	scanStart := idx.now()
	if opts.Rebuild {
		if err := idx.rebuildSchemaLocked(ctx); err != nil {
			return res, err
		}
		res.Rebuilt = true
	}

	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultMaxDepth
	}
	scanNow, skipAbs, workers := idx.nowRFC3339(), idx.internalSkipAbs(), idx.scanWorkers()
	backupEnabled := idx.backups != nil && strings.TrimSpace(idx.backups.Dir) != "" && idx.backups.Keep > 0
	maxReadBytes := int64(maxIndexedFileBytes)
	if backupEnabled && idx.backups.MaxFileBytes > maxReadBytes {
		maxReadBytes = idx.backups.MaxFileBytes
	}

	type cachedFile struct {
		fsutil.FileStat
		hash, changedAt, backupSHA16 string
		statCheckedNs                int64
	}
	type rootSnap struct{ absPath, cfgHash string }

	// Phase 1: Snapshot schema version, scan_generation, active roots (with config_hash),
	// and cached file metadata from ONE consistent RO WAL transaction before any FS work.
	var snapSchemaVer int
	var snapScanGen, snapAbortMsg string
	var roots []Root
	var snapRoots map[string]rootSnap
	var existingMetaByRoot, existingBackupByRoot map[string]map[string]cachedFile
	var fullVerifyDueByRoot map[string]bool
	loadSnapshot := func() error {
		snapRoots, existingMetaByRoot, existingBackupByRoot, fullVerifyDueByRoot, snapAbortMsg =
			make(map[string]rootSnap), make(map[string]map[string]cachedFile), make(map[string]map[string]cachedFile), make(map[string]bool), ""
		snapTx, err := idx.ro.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = snapTx.Rollback() }()
		if err := snapTx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&snapSchemaVer); err != nil {
			return err
		}
		if snapSchemaVer > schemaVersion {
			return fmt.Errorf("database %q has newer schema version %d (this sidera binary supports %d); upgrade sidera or set database: to a distinct path", idx.dbPath, snapSchemaVer, schemaVersion)
		}
		if snapSchemaVer != schemaVersion {
			snapAbortMsg = fmt.Sprintf("schema version changed on disk (got %d, expected %d); aborted scan, retry discover", snapSchemaVer, schemaVersion)
			return nil
		}
		snapScanGen = readMetaStr(ctx, snapTx, metaScanGenKey)
		if roots, err = listRootsQ(ctx, snapTx); err != nil {
			return err
		}
		for _, root := range roots {
			snapRoots[root.RootID] = rootSnap{absPath: root.Path, cfgHash: root.configHash}
			if opts.Rebuild {
				fullVerifyDueByRoot[root.RootID] = true
			} else if backupEnabled {
				lastVer, perr := time.Parse(time.RFC3339Nano, readMetaStr(ctx, snapTx, metaLastVerifyPrefix+root.RootID))
				fullVerifyDueByRoot[root.RootID] = perr != nil || idx.now().Sub(lastVer.UTC()) >= fullVerifyInterval
			}
		}
		loadAll := func(q string, isTarget bool, dst map[string]map[string]cachedFile) error {
			rows, err := snapTx.QueryContext(ctx, q)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var rid, rp string
				var rec cachedFile
				var ino int64
				if isTarget {
					err = rows.Scan(&rid, &rp, &rec.hash, &rec.changedAt, &rec.MtimeNs, &rec.CtimeNs, &ino, &rec.Size, &rec.statCheckedNs, &rec.backupSHA16)
				} else {
					err = rows.Scan(&rid, &rp, &rec.MtimeNs, &rec.CtimeNs, &ino, &rec.Size, &rec.statCheckedNs, &rec.backupSHA16)
				}
				if err == nil {
					rp, rec.Inode = fsutil.CleanRelPathExact(rp), uint64(ino)
					if dst[rid] == nil {
						dst[rid] = make(map[string]cachedFile)
					}
					dst[rid][rp] = rec
				}
			}
			return rows.Err()
		}
		if err := loadAll(`SELECT root_id, rel_path, content_hash, content_changed_at, file_mtime_ns, file_ctime_ns, file_inode, file_size, stat_checked_ns, backup_sha16 FROM knowledge_targets`, true, existingMetaByRoot); err != nil {
			return err
		}
		if backupEnabled {
			return loadAll(`SELECT root_id, rel_path, file_mtime_ns, file_ctime_ns, file_inode, file_size, stat_checked_ns, backup_sha16 FROM backup_state`, false, existingBackupByRoot)
		}
		return nil
	}
	if err := loadSnapshot(); err != nil {
		return res, err
	}
	if snapAbortMsg != "" && snapSchemaVer > 0 && snapSchemaVer < schemaVersion {
		if err := idx.rebuildSchemaLocked(ctx); err != nil {
			return res, err
		}
		res.Rebuilt = true
		if err := loadSnapshot(); err != nil {
			return res, err
		}
	}
	if snapAbortMsg != "" {
		res.Status = "aborted"
		res.Warnings = append(res.Warnings, snapAbortMsg)
		return res, nil
	}

	type crawledFile struct {
		relSlash, hashHex, famKey, backupSHA16 string
		stat                                   fsutil.FileStat
		statCheckedNs                          int64
		meta                                   parsedFileMeta
	}
	type statRefresh struct {
		rel, backupSHA16 string
		stat             fsutil.FileStat
		statCheckedNs    int64
	}
	type rootPlan struct {
		root                         Root
		existingMeta                 map[string]cachedFile
		batch                        []crawledFile
		statUpdates, backupUpserts   []statRefresh
		deleteRels, deleteBackupRels []string
		rootReadErr                  bool
		stampFullVerify              bool
	}

	// Phase 2: Execute ALL filesystem work outside DB write lock/tx.
	if idx.duringScanHook != nil {
		idx.duringScanHook()
	}

	scannedBytes := make(map[string][]byte)
	var plans []rootPlan

	for _, root := range roots {
		if info, serr := os.Stat(root.Path); serr != nil || !info.IsDir() {
			res.SkippedRoots = append(res.SkippedRoots, root.RootID)
			res.Warnings = append(res.Warnings, fmt.Sprintf("root %q (%s) unavailable or not a directory; skipped", root.RootID, root.Path))
			continue
		}

		existingMeta := existingMetaByRoot[root.RootID]
		existingBackup := existingBackupByRoot[root.RootID]
		rootVerifyDue := fullVerifyDueByRoot[root.RootID]

		exclPatterns := cleanExcludeList(root.Exclude)
		cands, nonRegSeen, errPrefixes, walkWarns, walkSkipped, werr := walkRootParallel(ctx, root.Path, maxDepth, backupEnabled, exclPatterns, skipAbs, workers)
		if werr != nil {
			return res, fmt.Errorf("walk root %q: %w", root.RootID, werr)
		}
		res.SkippedFiles += walkSkipped
		res.Warnings = append(res.Warnings, walkWarns...)

		type candOutcome struct {
			seen, indexed, backupSeen                bool
			skipped, backupsCaptured, backupFailures int
			warnings                                 []string
			crawled                                  *crawledFile
			scannedData                              []byte
			statUp, backupUp                         *statRefresh
		}
		outcomes := make([]candOutcome, len(cands))
		parallelFor(ctx, len(cands), workers, func(i int) {
			c := cands[i]
			var out candOutcome
			fi, lerr := idx.lstat(c.path)
			if lerr != nil || !fi.Mode().IsRegular() {
				if c.wantIndex {
					out.seen, out.skipped = true, 1
				}
				if backupEnabled && lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
					out.backupSeen = true
				}
				outcomes[i] = out
				return
			}
			st, wantIndex := fsutil.StatIdentity(fi), c.wantIndex
			wantBackup := backupEnabled && (idx.backups.MaxFileBytes == 0 || st.Size <= idx.backups.MaxFileBytes)
			if wantIndex && st.Size > maxIndexedFileBytes {
				out.seen, out.skipped = true, 1
				out.warnings = append(out.warnings, fmt.Sprintf("skipped oversized file %s (%d bytes > %d limit)", c.path, st.Size, maxIndexedFileBytes))
				wantIndex = false
			}
			if !wantIndex && !wantBackup {
				outcomes[i] = out
				return
			}

			if wantIndex {
				if prev, ok := existingMeta[c.relExact]; ok && statUnchanged(prev.FileStat, prev.statCheckedNs, st) {
					wantSHA := ""
					if len(prev.hash) >= 16 {
						wantSHA = prev.hash[:16]
					}
					backupOK, verifiedSHA := !wantBackup, prev.backupSHA16
					if wantBackup {
						if prev.backupSHA16 == backupSkipBinary || (!rootVerifyDue && prev.backupSHA16 != "" && prev.backupSHA16 == wantSHA) {
							backupOK = true
						} else if newestSHA, nok := idx.backups.NewestSHA16(root.RootID, c.relExact); nok && wantSHA != "" && newestSHA == wantSHA {
							backupOK, verifiedSHA = true, newestSHA
						}
					}
					if backupOK {
						out.seen, out.indexed = true, true
						if verifiedSHA != prev.backupSHA16 {
							out.statUp = &statRefresh{c.relExact, verifiedSHA, st, prev.statCheckedNs}
						}
						outcomes[i] = out
						return
					}
				}
			} else if wantBackup {
				if bprev, ok := existingBackup[c.relExact]; ok && bprev.backupSHA16 != "" && statUnchanged(bprev.FileStat, bprev.statCheckedNs, st) {
					if !rootVerifyDue || bprev.backupSHA16 == backupSkipBinary {
						out.backupSeen = true
						outcomes[i] = out
						return
					}
					if newestSHA, nok := idx.backups.NewestSHA16(root.RootID, c.relExact); nok && newestSHA == bprev.backupSHA16 {
						out.backupSeen = true
						outcomes[i] = out
						return
					}
				}
			}

			readLimit := maxReadBytes
			if !wantBackup {
				readLimit = maxIndexedFileBytes
			}
			data, rfi, rerr := fsutil.ReadRegularFile(c.path, readLimit)
			if rerr != nil {
				if wantIndex {
					out.seen, out.skipped = true, 1
					out.warnings = append(out.warnings, fmt.Sprintf("skipped unreadable file %s: %v", c.path, rerr))
				}
				if wantBackup {
					out.backupFailures = 1
					out.warnings = append(out.warnings, fmt.Sprintf("backup failed reading %s: %v", c.path, rerr))
				}
				outcomes[i] = out
				return
			}

			rstat, checkedNs, backupSHA := fsutil.StatIdentity(rfi), time.Now().UnixNano(), ""
			if wantBackup {
				if backup.IsBinary(data) {
					backupSHA = backupSkipBinary
				} else {
					captured, ent, chmodWarn, berr := idx.backups.CaptureBytes(root.RootID, c.relExact, data, rfi.Mode().Perm())
					if chmodWarn != "" {
						out.warnings = append(out.warnings, fmt.Sprintf("backup chmod warning for %s: %s", c.path, chmodWarn))
					}
					if berr != nil {
						out.backupFailures = 1
						out.warnings = append(out.warnings, fmt.Sprintf("backup failed for %s: %v", c.path, berr))
					} else {
						backupSHA = ent.SHA16
						if captured {
							out.backupsCaptured = 1
						}
					}
				}
			}

			if wantIndex {
				out.seen = true
				hashHex := sha256Hex(data)
				if prev, ok := existingMeta[c.relExact]; ok && prev.MtimeNs != 0 && prev.hash == hashHex {
					out.indexed = true
					out.statUp = &statRefresh{c.relExact, backupSHA, rstat, checkedNs}
				} else {
					meta, _ := extractFileMetadataFromBytes(data, rfi.ModTime().UTC().Format(time.RFC3339), c.relSlash, root)
					out.scannedData = data
					out.crawled = &crawledFile{c.relExact, hashHex, computeVersionFamily(c.relSlash).FamilyKey, backupSHA, rstat, checkedNs, meta}
				}
			} else if wantBackup {
				out.backupSeen = true
				if backupSHA != "" {
					out.backupUp = &statRefresh{c.relExact, backupSHA, rstat, checkedNs}
				}
			}
			outcomes[i] = out
		})
		if ctx.Err() != nil {
			return res, fmt.Errorf("walk root %q: %w", root.RootID, ctx.Err())
		}

		// Deterministic merge of parallel worker outcomes.
		seenRelPaths, seenBackupPaths := make(map[string]bool, len(cands)), make(map[string]bool)
		rootReadErr, rootBackupFailures := false, 0
		for _, nr := range nonRegSeen {
			seenRelPaths[nr] = true
		}
		for _, ep := range errPrefixes {
			rootReadErr = rootReadErr || ep == "."
			seenRelPaths[ep] = true
		}
		plan := rootPlan{root: root, existingMeta: existingMeta, rootReadErr: rootReadErr}
		for i, o := range outcomes {
			if o.seen {
				seenRelPaths[cands[i].relExact] = true
			}
			if o.backupSeen {
				seenBackupPaths[cands[i].relExact] = true
			}
			if o.indexed {
				res.IndexedCount++
			}
			res.SkippedFiles, res.BackupsCaptured, res.BackupFailures, rootBackupFailures =
				res.SkippedFiles+o.skipped, res.BackupsCaptured+o.backupsCaptured, res.BackupFailures+o.backupFailures, rootBackupFailures+o.backupFailures
			res.Warnings = append(res.Warnings, o.warnings...)
			if o.statUp != nil {
				plan.statUpdates = append(plan.statUpdates, *o.statUp)
			}
			if o.crawled != nil {
				scannedBytes[makeTargetKey(root.RootID, o.crawled.relSlash)] = o.scannedData
				plan.batch = append(plan.batch, *o.crawled)
			}
			if o.backupUp != nil {
				plan.backupUpserts = append(plan.backupUpserts, *o.backupUp)
			}
		}
		plan.stampFullVerify = rootVerifyDue && backupEnabled && len(errPrefixes) == 0 && rootBackupFailures == 0

		underErrSubtree := func(rel string) bool {
			for _, ep := range errPrefixes {
				if ep == "." || rel == ep || strings.HasPrefix(rel, ep+"/") {
					return true
				}
			}
			return false
		}
		var toDeleteExcluded, toDeleteMissing []string
		prevWithinDepth := 0
		for rel := range existingMeta {
			if isPathExcluded(filepath.Join(root.Path, filepath.FromSlash(rel)), rel, false, exclPatterns, skipAbs) {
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
		sort.Strings(deleteRels)
		plan.deleteRels = deleteRels

		for rel := range existingBackup {
			if !seenBackupPaths[rel] && !underErrSubtree(fsutil.CleanRelPathExact(rel)) {
				plan.deleteBackupRels = append(plan.deleteBackupRels, rel)
			}
		}
		sort.Strings(plan.deleteBackupRels)
		plans = append(plans, plan)
	}

	// Phase 3: Apply ALL root changes in ONE short local SQLite transaction under <db>.lock,
	// guarded by schema version, scan_generation, and per-root abs_path + config_hash.
	errCommitAborted := errors.New("discover commit aborted")
	var abortReason, postPhase3Gen string

	dbUnlock, err := idx.acquireDBLock(ctx)
	if err != nil {
		return res, err
	}
	tx, err := idx.rw.BeginTx(ctx, nil)
	if err != nil {
		_ = dbUnlock()
		return res, fmt.Errorf("begin discover apply tx: %w", err)
	}
	txErr := func() error {
		defer func() { _ = tx.Rollback() }()

		if reason, err := checkSchemaAndGen(ctx, tx, snapSchemaVer, snapScanGen, "during scan"); err != nil {
			return err
		} else if reason != "" {
			abortReason = reason
			return errCommitAborted
		}
		curRoots, err := listRootsQ(ctx, tx)
		if err != nil {
			return err
		}
		rootsChanged := len(curRoots) != len(snapRoots)
		for _, r := range curRoots {
			if snap, ok := snapRoots[r.RootID]; !ok || snap.absPath != r.Path || snap.cfgHash != r.configHash {
				rootsChanged = true
			}
		}
		if rootsChanged {
			abortReason = "root config changed during scan; aborted commit, retry discover"
			return errCommitAborted
		}

		anyGraphMutation := false
		for _, plan := range plans {
			root := plan.root
			for _, su := range plan.statUpdates {
				if _, err := tx.ExecContext(ctx, `UPDATE knowledge_targets SET file_mtime_ns=?, file_ctime_ns=?, file_inode=?, file_size=?, stat_checked_ns=?, backup_sha16=? WHERE root_id=? AND rel_path=?`,
					su.stat.MtimeNs, su.stat.CtimeNs, int64(su.stat.Inode), su.stat.Size, su.statCheckedNs, su.backupSHA16, root.RootID, su.rel,
				); err != nil {
					return err
				}
			}
			for _, f := range plan.batch {
				targetKey, role, scope := makeTargetKey(root.RootID, f.relSlash), f.meta.Role, f.meta.Scope
				if !validRoles[role] {
					role = root.DefaultRole
				}
				if scope == "" {
					scope = deriveScope(root.RootID, f.relSlash)
				}
				rawCanon, canonStatus, vol := f.meta.CanonicalStatus, f.meta.CanonicalStatus, f.meta.Volatility
				if canonStatus == "" {
					canonStatus = "active"
				}
				if !validVolatilities[vol] || role == "rule" {
					vol = "evergreen"
				}
				contentChangedAt := scanNow
				if prev, ok := plan.existingMeta[f.relSlash]; ok {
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
					f.meta.KnowledgeKind, vol, canonStatus, f.meta.SupersededBy, rawCanon, f.meta.SupersededBy,
					clampAuthorityWeight(f.meta.AuthorityWeight), f.meta.VerifiedAt, f.hashHex, contentChangedAt,
					f.stat.MtimeNs, f.stat.CtimeNs, int64(f.stat.Inode), f.stat.Size, f.statCheckedNs, f.backupSHA16,
					scanNow, scanNow,
				); err != nil {
					return fmt.Errorf("upsert target %s: %w", filepath.Join(root.Path, filepath.FromSlash(f.relSlash)), err)
				}
				res.IndexedCount++
			}
			for _, rel := range plan.deleteRels {
				if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_targets WHERE root_id = ? AND rel_path = ?`, root.RootID, rel); err != nil {
					return err
				}
				res.RemovedCount++
			}
			for _, bu := range plan.backupUpserts {
				if _, err := tx.ExecContext(ctx, upsertBackupStateSQL, root.RootID, bu.rel, bu.stat.MtimeNs, bu.stat.CtimeNs, int64(bu.stat.Inode), bu.stat.Size, bu.statCheckedNs, bu.backupSHA16); err != nil {
					return err
				}
			}
			for _, rel := range plan.deleteBackupRels {
				if _, err := tx.ExecContext(ctx, `DELETE FROM backup_state WHERE root_id = ? AND rel_path = ?`, root.RootID, rel); err != nil {
					return err
				}
			}
			if len(plan.batch) > 0 || len(plan.deleteRels) > 0 {
				anyGraphMutation = true
			}
			if !plan.rootReadErr {
				if err := upsertMetaTx(ctx, tx, rootFullScannedMetaPrefix+root.RootID, scanNow); err != nil {
					return err
				}
			}
			if plan.stampFullVerify {
				if err := upsertMetaTx(ctx, tx, metaLastVerifyPrefix+root.RootID, idx.now().Format(time.RFC3339Nano)); err != nil {
					return err
				}
			}
		}
		if anyGraphMutation {
			if err := invalidateGraphTx(ctx, tx); err != nil {
				return err
			}
		}
		if err := upsertMetaTx(ctx, tx, metaLastScanKey, scanStart.Format(time.RFC3339Nano)); err != nil {
			return err
		}
		postPhase3Gen = readMetaStr(ctx, tx, metaScanGenKey)
		return tx.Commit()
	}()
	_ = dbUnlock()
	if errors.Is(txErr, errCommitAborted) {
		res.Status, res.IndexedCount, res.RemovedCount, res.LinksIndexed = "aborted", 0, 0, 0
		res.Warnings = append(res.Warnings, abortReason)
		return res, nil
	}
	if txErr != nil {
		return res, txErr
	}
	if idx.beforeGraphHook != nil {
		idx.beforeGraphHook()
	}
	if readMetaStr(ctx, idx.ro, metaLinksKey) == "" {
		linksCount, graphAborted, graphAbortReason, err := idx.recomputeLinksAndFamilies(ctx, scannedBytes, snapSchemaVer, postPhase3Gen)
		if err != nil {
			return res, fmt.Errorf("recompute links and families: %w", err)
		}
		if graphAborted {
			res.Status, res.LinksIndexed = "aborted", 0
			res.Warnings = append(res.Warnings, graphAbortReason)
			return res, nil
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

func checkSchemaAndGen(ctx context.Context, q queryRower, expectSchemaVer int, expectGen, phase string) (string, error) {
	var curVer int
	if err := q.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&curVer); err != nil {
		return "", err
	}
	if curVer != expectSchemaVer || curVer != schemaVersion {
		return fmt.Sprintf("schema version changed %s (expected=%d current=%d); aborted commit, retry discover", phase, expectSchemaVer, curVer), nil
	}
	if curGen := readMetaStr(ctx, q, metaScanGenKey); curGen != expectGen {
		return fmt.Sprintf("scan generation changed %s (expected=%q current=%q); aborted commit, retry discover", phase, expectGen, curGen), nil
	}
	return "", nil
}

func (idx *Index) recomputeLinksAndFamilies(ctx context.Context, scannedBytes map[string][]byte, expectSchemaVer int, expectGen string) (int, bool, string, error) {
	type targetRec struct {
		TargetID, TargetKey, RootID, RootAbs, RelPath                               string
		FamilyKey, ParentSkillKey, RawCanonicalStatus, RawSupersededBy, BodyExcerpt string
	}

	// Read schema version, scan_generation, and active targets from one consistent WAL snapshot.
	rtx, err := idx.ro.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, false, "", err
	}
	if reason, cerr := checkSchemaAndGen(ctx, rtx, expectSchemaVer, expectGen, "before graph phase"); cerr != nil {
		_ = rtx.Rollback()
		return 0, false, "", cerr
	} else if reason != "" {
		_ = rtx.Rollback()
		return 0, true, reason, nil
	}
	rows, err := rtx.QueryContext(ctx, `
		SELECT t.target_id, t.target_key, t.root_id, r.abs_path, t.rel_path,
		       t.family_key, t.raw_canonical_status, t.raw_superseded_by, t.body_excerpt
		FROM knowledge_targets t JOIN knowledge_roots r ON r.root_id = t.root_id
		WHERE t.status = 'active' AND r.status = 'active'`)
	if err != nil {
		_ = rtx.Rollback()
		return 0, false, "", err
	}
	var all []targetRec
	for rows.Next() {
		var r targetRec
		if err := rows.Scan(&r.TargetID, &r.TargetKey, &r.RootID, &r.RootAbs, &r.RelPath, &r.FamilyKey, &r.RawCanonicalStatus, &r.RawSupersededBy, &r.BodyExcerpt); err != nil {
			rows.Close()
			_ = rtx.Rollback()
			return 0, false, "", err
		}
		all = append(all, r)
	}
	rows.Close()
	rerr := rows.Err()
	_ = rtx.Rollback()
	if rerr != nil {
		return 0, false, "", rerr
	}

	byKey := make(map[string]bool, len(all))
	byRootRel := make(map[string]string, len(all))
	byBasename := make(map[string][]string)
	skillDirToKey := make(map[string]string)

	for i := range all {
		r := &all[i]
		byKey[r.TargetKey] = true
		byRootRel[r.RootID+":"+strings.ToLower(r.RelPath)] = r.TargetKey
		if norm := strings.ToLower(cleanRelPath(r.RelPath)); norm != "" {
			if _, exists := byRootRel[r.RootID+":"+norm]; !exists {
				byRootRel[r.RootID+":"+norm] = r.TargetKey
			}
		}
		bn := strings.ToLower(filepath.Base(r.RelPath))
		if bn != "readme.md" && bn != "index.md" && bn != "skill.md" && bn != "00-index.md" && len(bn) >= 6 {
			byBasename[bn] = append(byBasename[bn], r.TargetKey)
		}
		if strings.EqualFold(filepath.Base(r.RelPath), "SKILL.md") {
			if skillDir := filepath.ToSlash(filepath.Dir(r.RelPath)); skillDir != "." && skillDir != "" {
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

	// 2. Extract internal links (parallel file reads for targets not already in scannedBytes).
	contents := make([]string, len(all))
	parallelFor(ctx, len(all), idx.scanWorkers(), func(i int) {
		r := all[i]
		if raw, ok := scannedBytes[r.TargetKey]; ok {
			contents[i] = string(raw)
			return
		}
		if confined, cerr := fsutil.ConfinedPath(r.RootAbs, r.RelPath, false); cerr == nil {
			if full, _, rerr := fsutil.ReadRegularFile(confined, maxIndexedFileBytes); rerr == nil {
				contents[i] = string(full)
				return
			}
		}
		contents[i] = r.BodyExcerpt
	})
	if ctx.Err() != nil {
		return 0, false, "", ctx.Err()
	}

	edges := make(map[linkEdge]struct{})
	inlinks := make(map[string]map[string]struct{})
	for i, r := range all {
		for _, edge := range extractTargetLinks(r.RootID, r.RelPath, r.TargetKey, contents[i], byKey, byRootRel, byBasename) {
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

	if idx.beforeGraphCommitHook != nil {
		idx.beforeGraphCommitHook()
	}
	dbUnlock, err := idx.acquireDBLock(ctx)
	if err != nil {
		return 0, false, "", err
	}
	defer func() { _ = dbUnlock() }()

	tx, err := idx.rw.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, "", err
	}
	defer func() { _ = tx.Rollback() }()
	// Guard against stale overwrites: verify both schema version and scan_generation inside write tx.
	if reason, cerr := checkSchemaAndGen(ctx, tx, expectSchemaVer, expectGen, "during graph phase"); cerr != nil {
		return 0, false, "", cerr
	} else if reason != "" {
		return 0, true, reason, nil
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_links`); err != nil {
		return 0, false, "", err
	}
	for edge := range edges {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO knowledge_links (src_type, src_key, dst_key, link_kind) VALUES (?, ?, ?, ?)`,
			edge.srcType, edge.srcKey, edge.dstKey, edge.kind,
		); err != nil {
			return 0, false, "", err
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
			return 0, false, "", err
		}
	}

	if err := upsertMetaTx(ctx, tx, metaLinksKey, idx.nowRFC3339()); err != nil {
		return 0, false, "", err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, "", err
	}
	return len(edges), false, "", nil
}

func (idx *Index) ensureRootsIndexed(ctx context.Context, nonBlocking bool) (bool, error) {
	if idx.rw == nil {
		return false, nil
	}
	if nonBlocking && idx.isScanActive() {
		return true, nil
	}
	roots, err := idx.listRoots(ctx)
	if err != nil {
		return false, err
	}
	need := false
	for _, r := range roots {
		if readMetaStr(ctx, idx.ro, rootFullScannedMetaPrefix+r.RootID) == "" && isReadableDir(r.Path) {
			need = true
			break
		}
	}
	if !need {
		return false, nil
	}
	if nonBlocking {
		unlock, acquired, lerr := idx.tryAcquireScanLock()
		if lerr != nil || !acquired {
			return !acquired && lerr == nil, lerr
		}
		defer func() { _ = unlock() }()
		_, err := idx.discoverLockedWithRetry(ctx, DiscoverOptions{})
		return false, err
	}
	res, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil {
		return false, err
	}
	if res.Status == "aborted" {
		return false, fmt.Errorf("%w: discover commit aborted after retry; re-run command", ErrAborted)
	}
	return false, nil
}

func validateAbsoluteInputPath(rawPath string, cfgRoots []config.RootConfig) (string, string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", "", fmt.Errorf("%w: file path is required", ErrInvalidInput)
	}
	if !filepath.IsAbs(rawPath) {
		if rid, rest, ok := strings.Cut(rawPath, ":"); ok && rest != "" && config.IsValidRootID(rid) {
			for _, r := range cfgRoots {
				if r.ID == rid {
					hint := filepath.Join(resolveConfiguredRoot(r).absPath, filepath.FromSlash(fsutil.CleanRelPathExact(rest)))
					return "", "", fmt.Errorf("%w: legacy root:path %q is no longer supported; pass the absolute path instead (e.g. %s)", ErrInvalidInput, rawPath, hint)
				}
			}
			return "", "", fmt.Errorf("%w: legacy root:path %q is no longer supported; pass an absolute filesystem path instead", ErrInvalidInput, rawPath)
		}
		return "", "", fmt.Errorf("%w: path %q must be an absolute filesystem path", ErrInvalidInput, rawPath)
	}
	nonNormErr := fmt.Errorf("%w: path %q must be a normalized absolute file path (no trailing slash, '//', '.', or '..' segments)", ErrInvalidInput, rawPath)
	if rawPath == "/" || strings.HasSuffix(rawPath, "/") || strings.Contains(rawPath, "//") || strings.IndexByte(rawPath, 0) >= 0 {
		return "", "", nonNormErr
	}
	for _, seg := range strings.Split(rawPath[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", nonNormErr
		}
	}
	if slash := strings.LastIndexByte(rawPath, '/'); slash == 0 {
		return "/", rawPath[1:], nil
	} else {
		return rawPath[:slash], rawPath[slash+1:], nil
	}
}

func evalExistingDir(p string) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	fi, serr := os.Stat(real)
	if serr != nil {
		return "", serr
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%q is not a directory", p)
	}
	return filepath.Clean(real), nil
}

// resolveDirStrict resolves dir strictly via the kernel (EvalSymlinks) with no lexical-clean
// fallback through unresolved symlinks. Only non-existent plain tail components (Lstat == ENOENT)
// under a fully kernel-resolved existing ancestor directory are permitted.
func resolveDirStrict(dir string) (string, error) {
	if real, err := evalExistingDir(dir); err == nil || !errors.Is(err, os.ErrNotExist) {
		return real, err
	}
	var missing []string
	cur := dir
	for cur != "/" && cur != "." {
		if _, lerr := os.Lstat(cur); lerr == nil {
			break
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return "", lerr
		}
		missing = append(missing, filepath.Base(cur))
		if next := filepath.Dir(cur); next == cur {
			break
		} else {
			cur = next
		}
	}
	out, err := evalExistingDir(cur)
	if err != nil {
		return "", err
	}
	for i := len(missing) - 1; i >= 0; i-- {
		out = filepath.Join(out, missing[i])
	}
	return out, nil
}

// ResolveConfigTargetPath maps a normalized absolute file path to (root, rel, dstAbs) using
// ONLY the current configured roots (resolved). Never consults DB-cached root paths.
func ResolveConfigTargetPath(cfgRoots []config.RootConfig, rawPath string) (Root, string, string, error) {
	return resolveTargetPath(cfgRoots, nil, rawPath, false)
}

func resolveTargetPath(cfgRoots []config.RootConfig, dbRoots map[string]string, rawPath string, allowHistorical bool) (Root, string, string, error) {
	parentRaw, leaf, err := validateAbsoluteInputPath(rawPath, cfgRoots)
	if err != nil {
		return Root{}, "", "", err
	}
	parentReal, perr := resolveDirStrict(parentRaw)
	if perr != nil && !allowHistorical {
		return Root{}, "", "", fmt.Errorf("resolve parent directory of %q: %w", rawPath, perr)
	}
	cand := rawPath
	if perr == nil {
		cand = filepath.Join(parentReal, leaf)
	}

	var bestRoot config.RootConfig
	var bestPrefix, bestCand string
	var bestLen int
	var firstRootErr error
	tryMatch := func(r config.RootConfig, pfx, c string, scoreLen int) {
		if pfx != "" && c != pfx && fsutil.IsUnderDir(pfx, c) && scoreLen > bestLen {
			bestRoot, bestPrefix, bestCand, bestLen = r, pfx, c, scoreLen
		}
	}
	for _, r := range cfgRoots {
		rootReal, rerr := resolveDirStrict(r.Path)
		if rerr != nil {
			if firstRootErr == nil && fsutil.IsUnderDir(filepath.Clean(r.Path), rawPath) {
				firstRootErr = fmt.Errorf("resolve configured root %q (%s): %w", r.ID, r.Path, rerr)
			}
			continue
		}
		if perr == nil {
			tryMatch(r, rootReal, cand, len(rootReal))
		}
	}
	if bestLen == 0 && allowHistorical {
		for _, r := range cfgRoots {
			cfgP, dbAbs := filepath.Clean(r.Path), dbRoots[r.ID]
			if _, rerr := resolveDirStrict(r.Path); rerr != nil && rawPath != cfgP && fsutil.IsUnderDir(cfgP, rawPath) {
				if rel, err := filepath.Rel(cfgP, rawPath); err == nil {
					useAbs := cfgP
					if dbAbs != "" {
						useAbs = dbAbs
					}
					tryMatch(r, useAbs, filepath.Join(useAbs, rel), len(cfgP))
				}
			}
			if dbAbs != "" {
				tryMatch(r, dbAbs, cand, len(dbAbs))
			}
		}
	}
	if bestLen == 0 {
		if firstRootErr != nil {
			return Root{}, "", "", firstRootErr
		}
		return Root{}, "", "", fmt.Errorf("%w: path %q is outside all configured roots", ErrInvalidInput, rawPath)
	}
	relRaw, err := filepath.Rel(bestPrefix, bestCand)
	rel := validRel(relRaw)
	if err != nil || rel == "" {
		return Root{}, "", "", fmt.Errorf("%w: invalid path %q", ErrInvalidInput, rawPath)
	}
	return Root{RootID: bestRoot.ID, Path: bestPrefix, DefaultRole: bestRoot.DefaultRole, Exclude: bestRoot.Exclude, RoleRules: bestRoot.RoleRules}, rel, bestCand, nil
}

func (idx *Index) ResolveTargetPath(_ context.Context, rawPath string) (Root, string, string, error) {
	return ResolveConfigTargetPath(idx.cfg.Roots, rawPath)
}

func runHistory(cfgRoots []config.RootConfig, dbRootsFn func() map[string]string, store *backup.Store, targetPath, show string) (HistoryResponse, error) {
	root, rel, liveAbs, err := ResolveConfigTargetPath(cfgRoots, targetPath)
	if err != nil {
		if _, _, verr := validateAbsoluteInputPath(targetPath, cfgRoots); verr != nil {
			return HistoryResponse{}, verr
		}
		var dbRoots map[string]string
		if dbRootsFn != nil {
			dbRoots = dbRootsFn()
		}
		if root, rel, liveAbs, err = resolveTargetPath(cfgRoots, dbRoots, targetPath, true); err != nil {
			return HistoryResponse{}, err
		}
	}
	if strings.TrimSpace(show) != "" {
		data, ent, warns, err := store.ShowForPath(root.RootID, rel, liveAbs, show)
		if err != nil {
			return HistoryResponse{}, mapBackupErr(err)
		}
		return HistoryResponse{Path: liveAbs, RootID: root.RootID, Showing: &ent, Content: string(data), Warnings: warns}, nil
	}
	entries, err := store.History(root.RootID, rel)
	return HistoryResponse{Path: liveAbs, RootID: root.RootID, Entries: entries}, mapBackupErr(err)
}

// HistoryFromConfig reads backup history directly from cfg without requiring a SQLite cache.
func HistoryFromConfig(ctx context.Context, cfg config.Config, targetPath, show string) (HistoryResponse, error) {
	p, err := prepareConfigPaths(cfg, false)
	if err != nil {
		return HistoryResponse{}, err
	}
	store := &backup.Store{Dir: p.bkpDir, Keep: p.cfg.Backup.Keep, MaxFileBytes: p.cfg.Backup.MaxFileBytes}
	return runHistory(p.cfg.Roots, func() map[string]string {
		if roIdx, roErr := OpenReadOnly(ctx, p.cfg); roErr == nil {
			defer roIdx.Close()
			return roIdx.activeRootAbsMap(ctx)
		}
		return nil
	}, store, targetPath, show)
}

func restoreReloaded(cfg config.Config, hooks *backup.Store, targetPath, selector string) (backup.RestoreResult, error) {
	if strings.TrimSpace(cfg.LoadedFrom) != "" {
		fresh, err := config.Load(config.LoadOptions{ConfigPath: cfg.LoadedFrom, HomeDir: cfg.HomeOverride})
		if err != nil {
			return backup.RestoreResult{}, fmt.Errorf("reload config %q for restore: %w", cfg.LoadedFrom, err)
		}
		cfg = fresh
	}
	p, err := prepareConfigPaths(cfg, false)
	if err != nil {
		return backup.RestoreResult{}, err
	}
	root, rel, dstAbs, err := ResolveConfigTargetPath(p.cfg.Roots, targetPath)
	if err != nil {
		return backup.RestoreResult{}, err
	}
	store := &backup.Store{Dir: p.bkpDir, Keep: p.cfg.Backup.Keep, MaxFileBytes: p.cfg.Backup.MaxFileBytes}
	if hooks != nil {
		store.Now, store.TouchFunc, store.ListHook, store.ReadCopyHook = hooks.Now, hooks.TouchFunc, hooks.ListHook, hooks.ReadCopyHook
	}
	res, err := store.Restore(root.RootID, rel, dstAbs, selector)
	return res, mapBackupErr(err)
}

// RestoreFromConfig reloads and validates cfg from disk (when file-backed) and restores a backup
// copy without requiring a SQLite cache, authorizing writes strictly against current resolved roots.
func RestoreFromConfig(_ context.Context, cfg config.Config, targetPath, selector string) (backup.RestoreResult, error) {
	return restoreReloaded(cfg, nil, targetPath, selector)
}

func (idx *Index) History(ctx context.Context, targetPath, show string) (HistoryResponse, error) {
	return runHistory(idx.cfg.Roots, func() map[string]string { return idx.activeRootAbsMap(ctx) }, idx.backups, targetPath, show)
}
func (idx *Index) Restore(_ context.Context, targetPath, selector string) (backup.RestoreResult, error) {
	return restoreReloaded(idx.cfg, idx.backups, targetPath, selector)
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
func (idx *Index) getTargetByKeyWithRoots(ctx context.Context, targetKey string, rootAbsByID map[string]string) (Target, error) {
	t, err := scanTarget(idx.ro.QueryRowContext(ctx, `SELECT `+targetSelectCols+` FROM knowledge_targets t JOIN knowledge_roots r ON r.root_id = t.root_id WHERE t.target_key = ? AND r.status = 'active'`, targetKey), rootAbsByID)
	if errors.Is(err, sql.ErrNoRows) {
		return Target{}, ErrNotFound
	}
	return t, err
}
func (idx *Index) getTargetByKey(ctx context.Context, targetKey string) (Target, error) {
	return idx.getTargetByKeyWithRoots(ctx, targetKey, idx.activeRootAbsMap(ctx))
}
