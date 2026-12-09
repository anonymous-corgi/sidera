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
	AllowActors          []string // intersection across all matched review-requiring rules/classes
	AllowDeclaredReasons []string // intersection across all matched review-requiring rules/classes
}

// AllowsActor reports whether actor is allowed to bypass RequireReview on this rule.
func (r EffectiveRule) AllowsActor(actor string) bool {
	a := strings.ToLower(strings.TrimSpace(actor))
	if a == "" || isAdapterDefaultActor(a) || isGuardianActor(a) {
		return false
	}
	for _, pat := range r.AllowActors {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "" {
			continue
		}
		if p == "*" || p == a {
			return true
		}
		if ok, err := filepath.Match(p, a); err == nil && ok {
			return true
		}
	}
	return false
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
// specify an explicit policy_file.
func DefaultPolicy() GovernancePolicy {
	return GovernancePolicy{
		MaxDiffLinesDefault: 200,
		RiskClasses: map[string]RiskRule{
			"fact_fix": {MaxDiffLines: 120},
			"pitfall":  {MaxDiffLines: 150},
			"skill":    {MaxDiffLines: 200},
			"delete":   {HumanOnly: true},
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
	if p.RiskClasses == nil {
		p.RiskClasses = DefaultPolicy().RiskClasses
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
		merged.AllowActors = intersectStringListsFold(lexRule.AllowActors, resRule.AllowActors)
		merged.AllowDeclaredReasons = intersectStringListsFold(lexRule.AllowDeclaredReasons, resRule.AllowDeclaredReasons)
	} else if resRule.RequireReview {
		merged.RequireReview = true
		merged.AllowActors = append([]string(nil), resRule.AllowActors...)
		merged.AllowDeclaredReasons = append([]string(nil), resRule.AllowDeclaredReasons...)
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
	applyReviewGate := func(actors, reasons []string) {
		if !hasReviewGate {
			hasReviewGate = true
			merged.RequireReview = true
			merged.AllowActors = append([]string(nil), actors...)
			merged.AllowDeclaredReasons = append([]string(nil), reasons...)
		} else {
			merged.AllowActors = intersectStringListsFold(merged.AllowActors, actors)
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
			applyReviewGate(pr.AllowActors, pr.AllowDeclaredReasons)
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
			applyReviewGate(rule.AllowActors, rule.AllowDeclaredReasons)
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
	merged.RiskClass = primaryClass
	// #103: On guardian roots, file deletions are hard-blocked as human-only in
	// code unless the policy file explicitly sets allow_guardian_delete: true.
	if guardianRoot && ck == "delete" && !p.AllowGuardianDelete {
		merged.HumanOnly = true
		if merged.RiskClass == "" {
			merged.RiskClass = "delete"
		}
	}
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
