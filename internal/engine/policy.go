package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"gopkg.in/yaml.v3"
)

// GovernancePolicy is a host-agnostic, declarative policy loaded from YAML or
// Markdown YAML frontmatter (e.g. a user-configured policy file).
// Simplified blocklist-first model: unmatched paths under a root are open for
// direct apply within diff caps; list only exceptions (deny, protected,
// require_review, or stricter caps) in path_rules.
type GovernancePolicy struct {
	MaxDiffLinesDefault    int                 `yaml:"max_diff_lines_default"`
	MaxRemovedLinesDefault int                 `yaml:"max_removed_lines_default,omitempty"`
	AllowGuardianDelete    bool                `yaml:"allow_guardian_delete,omitempty"`
	RiskClasses            map[string]RiskRule `yaml:"risk_classes,omitempty"`
	PathRules              []PathRule          `yaml:"path_rules,omitempty"`
	ChangeKindFloors       map[string]string   `yaml:"change_kind_floors,omitempty"`
}

// RiskRule defines diff-size bounds, human-only protection, and optional
// pre-review gating for a risk class.
type RiskRule struct {
	MaxDiffLines         int      `yaml:"max_diff_lines,omitempty"`
	MaxAddedLines        int      `yaml:"max_added_lines,omitempty"`
	MaxRemovedLines      int      `yaml:"max_removed_lines,omitempty"`
	HumanOnly            bool     `yaml:"human_only,omitempty"`
	RequireReview        bool     `yaml:"require_review,omitempty"`
	AllowActors          []string `yaml:"allow_actors,omitempty"`
	AllowDeclaredReasons []string `yaml:"allow_declared_reasons,omitempty"`
}

// PathRule maps a relative path glob to deny/protected/require_review/caps or a risk_class.
type PathRule struct {
	Glob                 string   `yaml:"glob"`
	RiskClass            string   `yaml:"risk_class,omitempty"`
	Deny                 bool     `yaml:"deny,omitempty"`
	Protected            bool     `yaml:"protected,omitempty"`
	RequireReview        bool     `yaml:"require_review,omitempty"`
	AllowActors          []string `yaml:"allow_actors,omitempty"`
	AllowDeclaredReasons []string `yaml:"allow_declared_reasons,omitempty"`
	MaxDiffLines         int      `yaml:"max_diff_lines,omitempty"`
	MaxAddedLines        int      `yaml:"max_added_lines,omitempty"`
	MaxRemovedLines      int      `yaml:"max_removed_lines,omitempty"`
}

// EffectiveRule is the component-wise strictest merged rule for a concrete target path,
// declared risk class, and change_kind.
type EffectiveRule struct {
	RiskClass            string
	MaxDiffLines         int
	MaxAddedLines        int
	MaxRemovedLines      int
	HumanOnly            bool
	Protected            bool
	RequireReview        bool
	AllowActors          []string   // narrowed pattern list for display
	AllowActorSets       [][]string // #230: every matched review-requiring rule's allow_actors set (actor must match ALL)
	AllowDeclaredReasons []string   // intersection across all matched review-requiring rules/classes
	CancellationNotes    []string   // #230: explanatory notes when one matching rule cancelled another's allow list
}

func actorMatchesPatternList(actorLower string, patterns []string) bool {
	for _, pat := range patterns {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "" {
			continue
		}
		if p == "*" || p == actorLower {
			return true
		}
		if ok, err := filepath.Match(p, actorLower); err == nil && ok {
			return true
		}
	}
	return false
}

// AllowsActor reports whether actor is allowed to bypass RequireReview on this rule.
// #230: When multiple review-requiring rules matched, actor must satisfy EVERY
// rule's allow_actors pattern list (evaluating glob patterns semantically rather
// than by string equality).
func (r EffectiveRule) AllowsActor(actor string) bool {
	a := strings.ToLower(strings.TrimSpace(actor))
	if a == "" || isAdapterDefaultActor(a) || isGuardianActor(a) {
		return false
	}
	if len(r.AllowActorSets) > 0 {
		for _, set := range r.AllowActorSets {
			if !actorMatchesPatternList(a, set) {
				return false
			}
		}
		return true
	}
	return actorMatchesPatternList(a, r.AllowActors)
}

// AllowsDeclaredReason reports whether reason ("human_approved" or "high_confidence")
// is accepted to bypass RequireReview on this rule.
func (r EffectiveRule) AllowsDeclaredReason(reason string) bool {
	norm := strings.ToLower(strings.TrimSpace(reason))
	if norm == "" {
		return false
	}
	for _, allowed := range r.AllowDeclaredReasons {
		if strings.EqualFold(strings.TrimSpace(allowed), norm) {
			return true
		}
	}
	return false
}

func isValidDeclaredReason(r string) bool {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "human_approved", "high_confidence":
		return true
	default:
		return false
	}
}

// DefaultPolicy provides conservative built-in defaults if a root does not
// specify an explicit policy_file. Under Decision 9 (#238), no built-in class
// makes deletes human-only; deployments opt into human-only deletes explicitly
// in their policy_file if desired.
func DefaultPolicy() GovernancePolicy {
	return GovernancePolicy{
		MaxDiffLinesDefault: 200,
		RiskClasses: map[string]RiskRule{
			"fact_fix": {MaxDiffLines: 120},
			"pitfall":  {MaxDiffLines: 150},
			"skill":    {MaxDiffLines: 200},
		},
	}
}

// LoadPolicy loads and strictly validates a GovernancePolicy from either a
// standalone YAML file or the YAML frontmatter block (`--- ... ---`) at the top
// of a Markdown file. Unknown YAML keys are rejected to prevent silent typos.
func LoadPolicy(rootAbs, policyPath string) (GovernancePolicy, error) {
	if strings.TrimSpace(policyPath) == "" {
		return DefaultPolicy(), nil
	}

	var absPath string
	if filepath.IsAbs(policyPath) || strings.HasPrefix(policyPath, "~/") {
		p, err := config.ExpandPath(policyPath)
		if err != nil {
			return GovernancePolicy{}, fmt.Errorf("%w: expand policy_file: %v", memory.ErrInvalidInput, err)
		}
		absPath = p
	} else {
		p, err := confinedPath(rootAbs, policyPath, false)
		if err != nil {
			return GovernancePolicy{}, fmt.Errorf("%w: resolve policy_file %q under root: %v", memory.ErrInvalidInput, policyPath, err)
		}
		absPath = p
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return GovernancePolicy{}, fmt.Errorf("%w: read policy_file %q: %v", memory.ErrInvalidInput, absPath, err)
	}

	yamlBytes := extractYAMLOrFrontmatter(raw)
	var pol GovernancePolicy
	if len(bytes.TrimSpace(yamlBytes)) > 0 {
		// #93: Reject case-insensitive duplicate keys in change_kind_floors (e.g. "Delete:" and "delete:")
		// before normalizePolicy lowercases keys.
		if dupErr := checkPolicyDuplicateKeys(yamlBytes); dupErr != nil {
			return GovernancePolicy{}, fmt.Errorf("%w: invalid policy_file %q: %v", memory.ErrInvalidInput, absPath, dupErr)
		}
		dec := yaml.NewDecoder(bytes.NewReader(yamlBytes))
		dec.KnownFields(true)
		if err := dec.Decode(&pol); err != nil && !errors.Is(err, io.EOF) {
			return GovernancePolicy{}, fmt.Errorf("%w: parse policy_file %q: %v", memory.ErrInvalidInput, absPath, err)
		}
	}
	normalizePolicy(&pol)
	if err := validatePolicy(pol); err != nil {
		return GovernancePolicy{}, fmt.Errorf("%w: invalid policy_file %q: %v", memory.ErrInvalidInput, absPath, err)
	}
	return pol, nil
}

func checkPolicyDuplicateKeys(yamlBytes []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(yamlBytes, &doc); err != nil {
		return nil // let strict decoder report syntax errors
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "change_kind_floors" && root.Content[i+1].Kind == yaml.MappingNode {
			seen := make(map[string]string)
			m := root.Content[i+1]
			for j := 0; j+1 < len(m.Content); j += 2 {
				rawKey := m.Content[j].Value
				normKey := strings.ToLower(strings.TrimSpace(rawKey))
				if prev, exists := seen[normKey]; exists {
					return fmt.Errorf("duplicate change_kind_floors key %q (case-insensitive collision with %q at line %d)", rawKey, prev, m.Content[j].Line)
				}
				seen[normKey] = rawKey
			}
		}
	}
	return nil
}

func extractYAMLOrFrontmatter(raw []byte) []byte {
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if strings.HasPrefix(s, "---\n") {
		rest := strings.TrimPrefix(s, "---\n")
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			return []byte(rest[:idx])
		}
	}
	return raw
}

func normalizePolicy(p *GovernancePolicy) {
	if p.MaxDiffLinesDefault <= 0 {
		p.MaxDiffLinesDefault = 200
	}
	// #249: When a policy file omits risk_classes altogether, preserve the
	// built-in non-delete risk classes (fact_fix, pitfall, skill) so existing
	// policy files referencing them continue to load. Never add a built-in
	// "delete" class (#238).
	if p.RiskClasses == nil {
		p.RiskClasses = map[string]RiskRule{
			"fact_fix": {MaxDiffLines: 120},
			"pitfall":  {MaxDiffLines: 150},
			"skill":    {MaxDiffLines: 200},
		}
	}
	// #57: Normalize change_kind_floors keys to lowercase so "Add:" / "DELETE:"
	// match ResolveRuleForChange lookups consistently.
	if len(p.ChangeKindFloors) > 0 {
		norm := make(map[string]string, len(p.ChangeKindFloors))
		for k, v := range p.ChangeKindFloors {
			norm[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
		p.ChangeKindFloors = norm
	}
}

func validatePolicy(p GovernancePolicy) error {
	if p.MaxRemovedLinesDefault < 0 {
		return fmt.Errorf("max_removed_lines_default cannot be negative")
	}
	for name, rule := range p.RiskClasses {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("risk_classes contains an empty class name")
		}
		if rule.MaxDiffLines < 0 || rule.MaxAddedLines < 0 || rule.MaxRemovedLines < 0 {
			return fmt.Errorf("risk_class %q contains negative threshold", name)
		}
		for _, r := range rule.AllowDeclaredReasons {
			if !isValidDeclaredReason(r) {
				return fmt.Errorf("risk_class %q has unsupported allow_declared_reasons value %q (expected human_approved or high_confidence)", name, r)
			}
		}
	}

	for i, pr := range p.PathRules {
		g := strings.TrimSpace(pr.Glob)
		if g == "" {
			return fmt.Errorf("path_rules[%d] has empty glob", i)
		}
		if err := validateGlobPattern(g); err != nil {
			return fmt.Errorf("path_rules[%d] glob %q: %w", i, g, err)
		}
		if pr.MaxDiffLines < 0 || pr.MaxAddedLines < 0 || pr.MaxRemovedLines < 0 {
			return fmt.Errorf("path_rules[%d] glob %q contains negative threshold", i, g)
		}
		if pr.RiskClass != "" {
			if _, ok := p.RiskClasses[pr.RiskClass]; !ok {
				return fmt.Errorf("path_rules[%d] glob %q references unknown risk_class %q", i, g, pr.RiskClass)
			}
		}
		for _, r := range pr.AllowDeclaredReasons {
			if !isValidDeclaredReason(r) {
				return fmt.Errorf("path_rules[%d] glob %q has unsupported allow_declared_reasons value %q (expected human_approved or high_confidence)", i, g, r)
			}
		}
		if !pr.Deny && !pr.Protected && !pr.RequireReview && pr.RiskClass == "" &&
			pr.MaxDiffLines == 0 && pr.MaxAddedLines == 0 && pr.MaxRemovedLines == 0 {
			return fmt.Errorf("path_rules[%d] glob %q must specify deny, protected, require_review, risk_class, or a line cap", i, g)
		}
	}

	for ck, rc := range p.ChangeKindFloors {
		switch strings.ToLower(strings.TrimSpace(ck)) {
		case "add", "modify", "delete":
		default:
			return fmt.Errorf("change_kind_floors contains unsupported change_kind %q (expected add, modify, or delete)", ck)
		}
		if strings.TrimSpace(rc) != "" {
			if _, ok := p.RiskClasses[rc]; !ok {
				return fmt.Errorf("change_kind_floors[%q] references unknown risk_class %q", ck, rc)
			}
		}
	}
	return nil
}

func validateGlobPattern(pattern string) error {
	norm := cleanGlobPattern(pattern)
	for _, seg := range strings.Split(norm, "/") {
		if seg == "**" {
			continue
		}
		if _, err := filepath.Match(seg, ""); err != nil {
			return fmt.Errorf("invalid glob segment %q: %w", seg, err)
		}
	}
	return nil
}

// ResolveRule computes the component-wise strictest effective rule for relPath
// and declaredClass.
func (p GovernancePolicy) ResolveRule(relPath, declaredClass string) (EffectiveRule, error) {
	return p.ResolveRuleForChange(relPath, declaredClass, "")
}

// ResolveRuleForChange computes the component-wise strictest effective rule
// across declaredClass, all matching path_rules, and any change_kind floor
// (including an implicit "delete" floor when a "delete" risk_class is defined).
func (p GovernancePolicy) ResolveRuleForChange(relPath, declaredClass, changeKind string) (EffectiveRule, error) {
	return p.ResolveRuleForChangeStrict(relPath, declaredClass, changeKind, false)
}

// ResolveRuleForDualPaths evaluates policy rules against BOTH lexicalRel and
// symlink-resolved resolvedRel, returning an error if EITHER is denied and
// merging component-wise strictest limits if both match (if either is
// Protected/HumanOnly, the merged rule is Protected/HumanOnly).
func (p GovernancePolicy) ResolveRuleForDualPaths(lexicalRel, resolvedRel, declaredClass, changeKind string, defaultDeny bool) (EffectiveRule, error) {
	lexRule, err := p.ResolveRuleForChangeStrict(lexicalRel, declaredClass, changeKind, defaultDeny)
	if err != nil {
		return EffectiveRule{}, err
	}
	resNorm := cleanRelPath(resolvedRel)
	lexNorm := cleanRelPath(lexicalRel)
	if resNorm == "" || resNorm == "." || resNorm == lexNorm {
		return lexRule, nil
	}
	resRule, err := p.ResolveRuleForChangeStrict(resNorm, declaredClass, changeKind, defaultDeny)
	if err != nil {
		return EffectiveRule{}, fmt.Errorf("resolved path %q: %w", resNorm, err)
	}
	if lexRule.Protected || resRule.Protected {
		return EffectiveRule{
			RiskClass: declaredClass,
			HumanOnly: true,
			Protected: true,
		}, nil
	}
	merged := lexRule
	merged.HumanOnly = merged.HumanOnly || resRule.HumanOnly
	if lexRule.RequireReview && resRule.RequireReview {
		merged.RequireReview = true
		merged.AllowActors = intersectActorPatterns(lexRule.AllowActors, resRule.AllowActors)
		merged.AllowActorSets = append(append([][]string(nil), lexRule.AllowActorSets...), resRule.AllowActorSets...)
		merged.AllowDeclaredReasons = intersectStringListsFold(lexRule.AllowDeclaredReasons, resRule.AllowDeclaredReasons)
		merged.CancellationNotes = append(append([]string(nil), lexRule.CancellationNotes...), resRule.CancellationNotes...)
	} else if resRule.RequireReview {
		merged.RequireReview = true
		merged.AllowActors = append([]string(nil), resRule.AllowActors...)
		merged.AllowActorSets = append([][]string(nil), resRule.AllowActorSets...)
		merged.AllowDeclaredReasons = append([]string(nil), resRule.AllowDeclaredReasons...)
		merged.CancellationNotes = append([]string(nil), resRule.CancellationNotes...)
	}
	if resRule.MaxDiffLines > 0 && (merged.MaxDiffLines == 0 || resRule.MaxDiffLines < merged.MaxDiffLines) {
		merged.MaxDiffLines = resRule.MaxDiffLines
	}
	if resRule.MaxAddedLines > 0 && (merged.MaxAddedLines == 0 || resRule.MaxAddedLines < merged.MaxAddedLines) {
		merged.MaxAddedLines = resRule.MaxAddedLines
	}
	if resRule.MaxRemovedLines > 0 && (merged.MaxRemovedLines == 0 || resRule.MaxRemovedLines < merged.MaxRemovedLines) {
		merged.MaxRemovedLines = resRule.MaxRemovedLines
	}
	return merged, nil
}

// intersectActorPatterns computes a narrowed list of actor patterns for display
// and static overlap analysis (#230): a pattern from a is kept if any pattern
// in b matches it (e.g. "corpagent-pm" matched by "corpagent-*"), and vice versa.
func intersectActorPatterns(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		t := strings.TrimSpace(s)
		k := strings.ToLower(t)
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, t)
		}
	}
	hasWildcard := func(list []string) bool {
		for _, s := range list {
			if strings.TrimSpace(s) == "*" {
				return true
			}
		}
		return false
	}
	if hasWildcard(a) {
		for _, s := range b {
			add(s)
		}
		return out
	}
	if hasWildcard(b) {
		for _, s := range a {
			add(s)
		}
		return out
	}
	for _, pa := range a {
		la := strings.ToLower(strings.TrimSpace(pa))
		if la == "" {
			continue
		}
		if actorMatchesPatternList(la, b) {
			add(pa)
		}
	}
	for _, pb := range b {
		lb := strings.ToLower(strings.TrimSpace(pb))
		if lb == "" {
			continue
		}
		if actorMatchesPatternList(lb, a) {
			add(pb)
		}
	}
	return out
}

// actorGlobsCanOverlap reports whether two lowercased actor glob patterns can
// match at least one common actor name (#251). Checks literal prefixes before
// the first wildcard and literal suffixes after the last wildcard so disjoint
// globs like "team-a-*" vs "team-b-*" or "*-eng" vs "*-ops" are detected.
func actorGlobsCanOverlap(p1, p2 string) bool {
	a := strings.ToLower(strings.TrimSpace(p1))
	b := strings.ToLower(strings.TrimSpace(p2))
	if a == "" || b == "" {
		return false
	}
	if a == "*" || b == "*" || a == b {
		return true
	}
	litPrefix := func(s string) string {
		if idx := strings.IndexAny(s, "*?["); idx >= 0 {
			return s[:idx]
		}
		return s
	}
	litSuffix := func(s string) string {
		if idx := strings.LastIndexAny(s, "*?]"); idx >= 0 {
			return s[idx+1:]
		}
		return s
	}
	preA, preB := litPrefix(a), litPrefix(b)
	if preA != "" && preB != "" && !strings.HasPrefix(preA, preB) && !strings.HasPrefix(preB, preA) {
		return false
	}
	sufA, sufB := litSuffix(a), litSuffix(b)
	if sufA != "" && sufB != "" && !strings.HasSuffix(sufA, sufB) && !strings.HasSuffix(sufB, sufA) {
		return false
	}
	return true
}

// actorPatternListsCanOverlap reports whether two non-empty actor pattern lists
// can match at least one common actor name (including two glob patterns like
// "corpagent-*" and "*-pm", while detecting provably disjoint globs like
// "team-a-*" vs "team-b-*" — #251).
func actorPatternListsCanOverlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(intersectActorPatterns(a, b)) > 0 {
		return true
	}
	isGlob := func(s string) bool {
		return strings.ContainsAny(s, "*?[")
	}
	for _, pa := range a {
		for _, pb := range b {
			if isGlob(pa) && isGlob(pb) && actorGlobsCanOverlap(pa, pb) {
				return true
			}
		}
	}
	return false
}

// globsMayOverlap reports conservatively whether two path_rule globs can match
// a common file path (for static PolicyWarnings in doctor — #230).
func globsMayOverlap(g1, g2 string) bool {
	p1 := cleanGlobPattern(g1)
	p2 := cleanGlobPattern(g2)
	if p1 == "" || p2 == "" {
		return false
	}
	if p1 == p2 || p1 == "**" || p2 == "**" {
		return true
	}
	// Direct prefix/sample containment check.
	sample := func(g string) string {
		s := strings.ReplaceAll(g, "**", "sub/file.md")
		s = strings.ReplaceAll(s, "*", "x")
		s = strings.ReplaceAll(s, "?", "x")
		return cleanRelPath(s)
	}
	if matchGlob(p1, sample(p2)) || matchGlob(p2, sample(p1)) {
		return true
	}
	// Prefix directory check for "**" patterns (e.g. "roles/**" vs "roles/pm/*.md").
	if strings.HasSuffix(p1, "/**") {
		pref := strings.TrimSuffix(p1, "/**")
		if p2 == pref || strings.HasPrefix(p2, pref+"/") {
			return true
		}
	}
	if strings.HasSuffix(p2, "/**") {
		pref := strings.TrimSuffix(p2, "/**")
		if p1 == pref || strings.HasPrefix(p1, pref+"/") {
			return true
		}
	}
	return false
}

// PolicyWarnings inspects p for common misconfigurations that silently drop
// allow_actors or allow_declared_reasons (#230):
//  1. allow_actors / allow_declared_reasons on a path_rule or risk_class without require_review: true.
//  2. Overlapping review-requiring path_rules or a path_rule + its risk_class whose
//     allow_actors / allow_declared_reasons cancel another rule's non-empty list to empty.
func PolicyWarnings(p GovernancePolicy) []string {
	var warns []string
	seen := make(map[string]bool)
	addWarn := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			warns = append(warns, msg)
		}
	}

	for name, rc := range p.RiskClasses {
		if !rc.RequireReview && (len(rc.AllowActors) > 0 || len(rc.AllowDeclaredReasons) > 0) {
			addWarn(fmt.Sprintf("risk_class %q sets allow_actors/allow_declared_reasons without require_review: true (lists have no effect)", name))
		}
	}

	type ruleReviewGate struct {
		label   string
		actors  []string
		reasons []string
	}
	gatesForPathRule := func(pr PathRule) []ruleReviewGate {
		var gates []ruleReviewGate
		if pr.RequireReview {
			gates = append(gates, ruleReviewGate{
				label:   fmt.Sprintf("path_rule %q", pr.Glob),
				actors:  pr.AllowActors,
				reasons: pr.AllowDeclaredReasons,
			})
		}
		if pr.RiskClass != "" {
			if rc, ok := p.RiskClasses[pr.RiskClass]; ok && rc.RequireReview {
				gates = append(gates, ruleReviewGate{
					label:   fmt.Sprintf("path_rule %q (via risk_class %q)", pr.Glob, pr.RiskClass),
					actors:  rc.AllowActors,
					reasons: rc.AllowDeclaredReasons,
				})
			}
		}
		return gates
	}

	for i, pr := range p.PathRules {
		if !pr.RequireReview && (len(pr.AllowActors) > 0 || len(pr.AllowDeclaredReasons) > 0) {
			addWarn(fmt.Sprintf("path_rule %q sets allow_actors/allow_declared_reasons without require_review: true (lists are ignored; set require_review: true on the rule or move the lists to the review-requiring risk_class)", pr.Glob))
		}
		if pr.RequireReview && pr.RiskClass != "" {
			if rc, ok := p.RiskClasses[pr.RiskClass]; ok && rc.RequireReview {
				if (len(pr.AllowActors) > 0 || len(rc.AllowActors) > 0) && !actorPatternListsCanOverlap(pr.AllowActors, rc.AllowActors) {
					addWarn(fmt.Sprintf("path_rule %q and risk_class %q both set require_review: true with incompatible allow_actors (%v vs %v), cancelling allow_actors to empty", pr.Glob, pr.RiskClass, pr.AllowActors, rc.AllowActors))
				}
				if (len(pr.AllowDeclaredReasons) > 0 || len(rc.AllowDeclaredReasons) > 0) && len(intersectStringListsFold(pr.AllowDeclaredReasons, rc.AllowDeclaredReasons)) == 0 {
					addWarn(fmt.Sprintf("path_rule %q and risk_class %q both set require_review: true with incompatible allow_declared_reasons (%v vs %v), cancelling allow_declared_reasons to empty", pr.Glob, pr.RiskClass, pr.AllowDeclaredReasons, rc.AllowDeclaredReasons))
				}
			}
		}
		gates1 := gatesForPathRule(pr)
		if len(gates1) == 0 {
			continue
		}
		for j := i + 1; j < len(p.PathRules); j++ {
			pr2 := p.PathRules[j]
			if !globsMayOverlap(pr.Glob, pr2.Glob) {
				continue
			}
			gates2 := gatesForPathRule(pr2)
			if len(gates2) == 0 {
				continue
			}
			for _, g1 := range gates1 {
				for _, g2 := range gates2 {
					if (len(g1.actors) > 0 || len(g2.actors) > 0) && !actorPatternListsCanOverlap(g1.actors, g2.actors) {
						addWarn(fmt.Sprintf("overlapping require_review rules %s and %s have incompatible allow_actors (%v vs %v), cancelling allow_actors to empty on paths matching both", g1.label, g2.label, g1.actors, g2.actors))
					}
					if (len(g1.reasons) > 0 || len(g2.reasons) > 0) && len(intersectStringListsFold(g1.reasons, g2.reasons)) == 0 {
						addWarn(fmt.Sprintf("overlapping require_review rules %s and %s have incompatible allow_declared_reasons (%v vs %v), cancelling allow_declared_reasons to empty on paths matching both", g1.label, g2.label, g1.reasons, g2.reasons))
					}
				}
			}
		}
	}
	return warns
}

func intersectStringListsFold(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	hasWildcard := func(list []string) bool {
		for _, s := range list {
			if strings.TrimSpace(s) == "*" {
				return true
			}
		}
		return false
	}
	if hasWildcard(a) {
		return append([]string(nil), b...)
	}
	if hasWildcard(b) {
		return append([]string(nil), a...)
	}
	setB := make(map[string]bool, len(b))
	for _, s := range b {
		if k := strings.ToLower(strings.TrimSpace(s)); k != "" {
			setB[k] = true
		}
	}
	var out []string
	seen := make(map[string]bool)
	for _, s := range a {
		k := strings.ToLower(strings.TrimSpace(s))
		if k != "" && setB[k] && !seen[k] {
			seen[k] = true
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

// ResolveRuleForChangeStrict evaluates policy rules under Sidera's simplified
// blocklist-first model: strictest matching rule wins across path_rules,
// risk_classes, and change_kind_floors. Any matching deny:true rule refuses the
// path; protected:true or human_only:true routes to human; require_review:true
// gates to Guardian review (unless exempted by allow_actors or
// allow_declared_reasons on EVERY matched review-requiring rule); unmatched
// paths default to open direct-apply within default line caps.
func (p GovernancePolicy) ResolveRuleForChangeStrict(relPath, declaredClass, changeKind string, guardianRoot bool) (EffectiveRule, error) {
	normPath := cleanRelPath(relPath)
	declared := strings.TrimSpace(declaredClass)
	ck := strings.ToLower(strings.TrimSpace(changeKind))

	var matchedClasses []string
	seenClass := make(map[string]bool)
	addClass := func(c string) {
		c = strings.TrimSpace(c)
		if c == "" || seenClass[c] {
			return
		}
		seenClass[c] = true
		matchedClasses = append(matchedClasses, c)
	}

	merged := EffectiveRule{}
	hasReviewGate := false
	type reviewGateSource struct {
		label   string
		actors  []string
		reasons []string
	}
	var reviewSources []reviewGateSource
	applyReviewGate := func(label string, actors, reasons []string) {
		setCopy := append([]string(nil), actors...)
		reviewSources = append(reviewSources, reviewGateSource{
			label:   label,
			actors:  setCopy,
			reasons: append([]string(nil), reasons...),
		})
		merged.AllowActorSets = append(merged.AllowActorSets, setCopy)
		if !hasReviewGate {
			hasReviewGate = true
			merged.RequireReview = true
			merged.AllowActors = append([]string(nil), actors...)
			merged.AllowDeclaredReasons = append([]string(nil), reasons...)
		} else {
			merged.AllowActors = intersectActorPatterns(merged.AllowActors, actors)
			merged.AllowDeclaredReasons = intersectStringListsFold(merged.AllowDeclaredReasons, reasons)
		}
	}
	applyCap := func(maxDiff, maxAdd, maxRem int) {
		if maxDiff > 0 && (merged.MaxDiffLines == 0 || maxDiff < merged.MaxDiffLines) {
			merged.MaxDiffLines = maxDiff
		}
		if maxAdd > 0 && (merged.MaxAddedLines == 0 || maxAdd < merged.MaxAddedLines) {
			merged.MaxAddedLines = maxAdd
		}
		if maxRem > 0 && (merged.MaxRemovedLines == 0 || maxRem < merged.MaxRemovedLines) {
			merged.MaxRemovedLines = maxRem
		}
	}

	protected := false
	for _, pr := range p.PathRules {
		if !matchGlob(pr.Glob, normPath) {
			continue
		}
		if pr.Deny {
			return EffectiveRule{}, fmt.Errorf("policy deny: path %q is denied by path_rule %q", normPath, pr.Glob)
		}
		if pr.Protected {
			protected = true
		}
		if pr.RequireReview {
			applyReviewGate(fmt.Sprintf("path_rule %q", pr.Glob), pr.AllowActors, pr.AllowDeclaredReasons)
		}
		applyCap(pr.MaxDiffLines, pr.MaxAddedLines, pr.MaxRemovedLines)
		if pr.RiskClass != "" {
			addClass(pr.RiskClass)
		}
	}

	if protected {
		return EffectiveRule{
			RiskClass: declared,
			HumanOnly: true,
			Protected: true,
		}, nil
	}

	if declared != "" {
		addClass(declared)
	}

	// Apply change_kind floor: explicit ChangeKindFloors takes precedence;
	// otherwise change_kind=="delete" automatically floors at risk_classes["delete"] if defined.
	if ck != "" {
		if floorClass, explicit := p.ChangeKindFloors[ck]; explicit {
			if strings.TrimSpace(floorClass) != "" {
				addClass(floorClass)
			}
		} else if ck == "delete" {
			if _, hasDel := p.RiskClasses["delete"]; hasDel {
				addClass("delete")
			}
		}
	}

	// Merge component-wise across matched classes; unmatched paths default to
	// open direct-apply within default caps (blocklist-first).
	primaryClass := ""
	primaryMaxDiff := 0
	primaryHumanOnly := false

	for _, cname := range matchedClasses {
		rule, ok := p.RiskClasses[cname]
		if !ok {
			return EffectiveRule{}, fmt.Errorf("unknown risk_class %q in policy", cname)
		}

		// Merge component-wise (strictest value on every dimension).
		merged.HumanOnly = merged.HumanOnly || rule.HumanOnly
		if rule.RequireReview {
			applyReviewGate(fmt.Sprintf("risk_class %q", cname), rule.AllowActors, rule.AllowDeclaredReasons)
		}
		applyCap(rule.MaxDiffLines, rule.MaxAddedLines, rule.MaxRemovedLines)

		stricterLimit := rule.MaxDiffLines > 0 && (primaryMaxDiff == 0 || rule.MaxDiffLines < primaryMaxDiff)
		if primaryClass == "" || (rule.HumanOnly && !primaryHumanOnly) || (rule.HumanOnly == primaryHumanOnly && stricterLimit) {
			primaryClass = cname
			primaryMaxDiff = rule.MaxDiffLines
			primaryHumanOnly = rule.HumanOnly
		}
	}

	if merged.MaxDiffLines == 0 {
		merged.MaxDiffLines = p.MaxDiffLinesDefault
	}
	if merged.MaxRemovedLines == 0 && p.MaxRemovedLinesDefault > 0 {
		merged.MaxRemovedLines = p.MaxRemovedLinesDefault
	}
	// #230 & #251: Record cancellation diagnostics when one matched
	// review-requiring rule had a non-empty allow list that another matched rule
	// cancelled out (either because the other rule omitted the list, or because
	// two non-empty lists / glob patterns are provably disjoint).
	if len(reviewSources) > 1 {
		var hadActors, hadReasons []string
		var emptyActors, emptyReasons []string
		for _, src := range reviewSources {
			if len(src.actors) > 0 {
				hadActors = append(hadActors, src.label)
			} else {
				emptyActors = append(emptyActors, src.label)
			}
			if len(src.reasons) > 0 {
				hadReasons = append(hadReasons, src.label)
			} else {
				emptyReasons = append(emptyReasons, src.label)
			}
		}
		if len(hadActors) > 0 && len(emptyActors) > 0 {
			merged.CancellationNotes = append(merged.CancellationNotes,
				fmt.Sprintf("allow_actors from %s cancelled to empty by %s (which sets require_review without allow_actors)",
					strings.Join(hadActors, ", "), strings.Join(emptyActors, ", ")))
		} else if len(hadActors) > 1 {
			for i := 0; i < len(reviewSources); i++ {
				for j := i + 1; j < len(reviewSources); j++ {
					if len(reviewSources[i].actors) > 0 && len(reviewSources[j].actors) > 0 &&
						!actorPatternListsCanOverlap(reviewSources[i].actors, reviewSources[j].actors) {
						merged.CancellationNotes = append(merged.CancellationNotes,
							fmt.Sprintf("allow_actors from %s (%v) and %s (%v) are disjoint and cancel to empty",
								reviewSources[i].label, reviewSources[i].actors, reviewSources[j].label, reviewSources[j].actors))
					}
				}
			}
		}
		if len(hadReasons) > 0 && len(emptyReasons) > 0 {
			merged.CancellationNotes = append(merged.CancellationNotes,
				fmt.Sprintf("allow_declared_reasons from %s cancelled to empty by %s (which sets require_review without allow_declared_reasons)",
					strings.Join(hadReasons, ", "), strings.Join(emptyReasons, ", ")))
		} else if len(hadReasons) > 1 && len(merged.AllowDeclaredReasons) == 0 {
			for i := 0; i < len(reviewSources); i++ {
				for j := i + 1; j < len(reviewSources); j++ {
					if len(reviewSources[i].reasons) > 0 && len(reviewSources[j].reasons) > 0 &&
						len(intersectStringListsFold(reviewSources[i].reasons, reviewSources[j].reasons)) == 0 {
						merged.CancellationNotes = append(merged.CancellationNotes,
							fmt.Sprintf("allow_declared_reasons from %s (%v) and %s (%v) are disjoint and cancel to empty",
								reviewSources[i].label, reviewSources[i].reasons, reviewSources[j].label, reviewSources[j].reasons))
					}
				}
			}
		}
	}
	merged.RiskClass = primaryClass
	return merged, nil
}

func cleanRelPath(p string) string {
	s := filepath.ToSlash(strings.TrimSpace(p))
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	return filepath.ToSlash(filepath.Clean(s))
}

func cleanGlobPattern(pattern string) string {
	s := filepath.ToSlash(strings.TrimSpace(pattern))
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	// Clean redundant interior "./" segments without altering "**".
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

// matchGlob matches slash-separated paths against patterns supporting "**".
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
		// "**" matches zero or more path segments.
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
