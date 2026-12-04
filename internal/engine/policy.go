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

// QuorumPolicy is a host-agnostic, declarative policy loaded from YAML or
// Markdown YAML frontmatter (e.g. a user-configured policy file).
type QuorumPolicy struct {
	RollingWindowDays    int                 `yaml:"rolling_window_days"`
	ObjectionTimeoutDays int                 `yaml:"objection_timeout_days"`
	MaxDiffLinesDefault  int                 `yaml:"max_diff_lines_default"`
	AllowGuardianDelete  bool                `yaml:"allow_guardian_delete,omitempty"`
	RiskClasses          map[string]RiskRule `yaml:"risk_classes"`
	PathRules            []PathRule          `yaml:"path_rules"`
	ChangeKindFloors     map[string]string   `yaml:"change_kind_floors,omitempty"`
}

// RiskRule defines quorum and safety thresholds for a risk class.
type RiskRule struct {
	Quorum               int  `yaml:"quorum"`
	RequireVerified      *int `yaml:"require_verified,omitempty"`
	CooldownDays         int  `yaml:"cooldown_days,omitempty"`
	MaxDiffLines         int  `yaml:"max_diff_lines,omitempty"`
	MaxAddedLines        int  `yaml:"max_added_lines,omitempty"`
	MaxRemovedLines      int  `yaml:"max_removed_lines,omitempty"`
	MinDistinctTaskTypes int  `yaml:"min_distinct_task_types,omitempty"`
	HumanOnly            bool `yaml:"human_only,omitempty"`
}

// PathRule maps a relative path glob to a risk class or marks it protected.
type PathRule struct {
	Glob      string `yaml:"glob"`
	RiskClass string `yaml:"risk_class,omitempty"`
	Protected bool   `yaml:"protected,omitempty"`
}

// EffectiveRule is the component-wise merged rule for a concrete target path,
// declared risk class, and change_kind.
type EffectiveRule struct {
	RiskClass            string
	Quorum               int
	RequireVerified      int
	CooldownDays         int
	MaxDiffLines         int
	MaxAddedLines        int
	MaxRemovedLines      int
	MinDistinctTaskTypes int
	HumanOnly            bool
	Protected            bool
}

// DefaultQuorumPolicy provides conservative built-in defaults if a quorum root
// does not specify an explicit policy_file.
func DefaultQuorumPolicy() QuorumPolicy {
	one := 1
	return QuorumPolicy{
		RollingWindowDays:    30,
		ObjectionTimeoutDays: 14,
		MaxDiffLinesDefault:  200,
		RiskClasses: map[string]RiskRule{
			"fact_fix": {Quorum: 1, RequireVerified: &one},
			"pitfall":  {Quorum: 2, RequireVerified: &one},
			"skill":    {Quorum: 3, RequireVerified: &one},
			"delete":   {Quorum: 4, RequireVerified: &one},
		},
	}
}

// LoadQuorumPolicy loads and strictly validates a QuorumPolicy from either a
// standalone YAML file or the YAML frontmatter block (`--- ... ---`) at the top
// of a Markdown file. Unknown YAML keys are rejected to prevent silent typos.
func LoadQuorumPolicy(rootAbs, policyPath string) (QuorumPolicy, error) {
	if strings.TrimSpace(policyPath) == "" {
		return DefaultQuorumPolicy(), nil
	}

	var absPath string
	if filepath.IsAbs(policyPath) || strings.HasPrefix(policyPath, "~/") {
		p, err := config.ExpandPath(policyPath)
		if err != nil {
			return QuorumPolicy{}, fmt.Errorf("%w: expand policy_file: %v", memory.ErrInvalidInput, err)
		}
		absPath = p
	} else {
		p, err := confinedPath(rootAbs, policyPath, false)
		if err != nil {
			return QuorumPolicy{}, fmt.Errorf("%w: resolve policy_file %q under root: %v", memory.ErrInvalidInput, policyPath, err)
		}
		absPath = p
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return QuorumPolicy{}, fmt.Errorf("%w: read policy_file %q: %v", memory.ErrInvalidInput, absPath, err)
	}

	yamlBytes := extractYAMLOrFrontmatter(raw)
	var pol QuorumPolicy
	if len(bytes.TrimSpace(yamlBytes)) > 0 {
		// #93: Reject case-insensitive duplicate keys in change_kind_floors (e.g. "Delete:" and "delete:")
		// before normalizePolicy lowercases keys.
		if dupErr := checkPolicyDuplicateKeys(yamlBytes); dupErr != nil {
			return QuorumPolicy{}, fmt.Errorf("%w: invalid policy_file %q: %v", memory.ErrInvalidInput, absPath, dupErr)
		}
		dec := yaml.NewDecoder(bytes.NewReader(yamlBytes))
		dec.KnownFields(true)
		if err := dec.Decode(&pol); err != nil && !errors.Is(err, io.EOF) {
			return QuorumPolicy{}, fmt.Errorf("%w: parse policy_file %q: %v", memory.ErrInvalidInput, absPath, err)
		}
	}
	normalizePolicy(&pol)
	if err := validatePolicy(pol); err != nil {
		return QuorumPolicy{}, fmt.Errorf("%w: invalid policy_file %q: %v", memory.ErrInvalidInput, absPath, err)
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

func normalizePolicy(p *QuorumPolicy) {
	if p.RollingWindowDays <= 0 {
		p.RollingWindowDays = 30
	}
	if p.ObjectionTimeoutDays <= 0 {
		p.ObjectionTimeoutDays = 14
	}
	if p.MaxDiffLinesDefault <= 0 {
		p.MaxDiffLinesDefault = 200
	}
	if p.RiskClasses == nil {
		p.RiskClasses = DefaultQuorumPolicy().RiskClasses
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

func validatePolicy(p QuorumPolicy) error {
	for name, rule := range p.RiskClasses {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("risk_classes contains an empty class name")
		}
		if !rule.HumanOnly && rule.Quorum < 1 {
			return fmt.Errorf("risk_class %q must have quorum >= 1 unless human_only is true", name)
		}
		if rule.RequireVerified != nil && *rule.RequireVerified < 0 {
			return fmt.Errorf("risk_class %q require_verified must be >= 0", name)
		}
		if rule.CooldownDays < 0 || rule.MaxDiffLines < 0 || rule.MaxAddedLines < 0 || rule.MaxRemovedLines < 0 || rule.MinDistinctTaskTypes < 0 {
			return fmt.Errorf("risk_class %q contains negative threshold", name)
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
		if pr.RiskClass != "" {
			if _, ok := p.RiskClasses[pr.RiskClass]; !ok {
				return fmt.Errorf("path_rules[%d] glob %q references unknown risk_class %q", i, g, pr.RiskClass)
			}
		}
		if !pr.Protected && pr.RiskClass == "" {
			return fmt.Errorf("path_rules[%d] glob %q must specify protected: true or a risk_class", i, g)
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
func (p QuorumPolicy) ResolveRule(relPath, declaredClass string) (EffectiveRule, error) {
	return p.ResolveRuleForChange(relPath, declaredClass, "")
}

// ResolveRuleForChange computes the component-wise strictest effective rule
// across declaredClass, all matching path_rules, and any change_kind floor
// (including an implicit "delete" floor when a "delete" risk_class is defined).
func (p QuorumPolicy) ResolveRuleForChange(relPath, declaredClass, changeKind string) (EffectiveRule, error) {
	return p.ResolveRuleForChangeStrict(relPath, declaredClass, changeKind, false)
}

// ResolveRuleForDualPaths evaluates policy rules against BOTH lexicalRel and
// symlink-resolved resolvedRel, returning an error if EITHER is denied and
// merging component-wise strictest limits if both match (if either is
// Protected/HumanOnly, the merged rule is Protected/HumanOnly).
func (p QuorumPolicy) ResolveRuleForDualPaths(lexicalRel, resolvedRel, declaredClass, changeKind string, defaultDeny bool) (EffectiveRule, error) {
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
	if resRule.Quorum > merged.Quorum {
		merged.Quorum = resRule.Quorum
	}
	if resRule.RequireVerified > merged.RequireVerified {
		merged.RequireVerified = resRule.RequireVerified
	}
	if resRule.CooldownDays > merged.CooldownDays {
		merged.CooldownDays = resRule.CooldownDays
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
	if resRule.MinDistinctTaskTypes > merged.MinDistinctTaskTypes {
		merged.MinDistinctTaskTypes = resRule.MinDistinctTaskTypes
	}
	return merged, nil
}

// ResolveRuleForChangeStrict evaluates policy rules with optional default-deny
// enforcement (used on promotion_policy: guardian roots). When defaultDeny is
// true, relPath MUST match at least one path_rule; a proposer-declared
// risk_class can only tighten matched limits and can never grant access to an
// unmatched path.
func (p QuorumPolicy) ResolveRuleForChangeStrict(relPath, declaredClass, changeKind string, defaultDeny bool) (EffectiveRule, error) {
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

	protected := false
	matchedAnyPathRule := false
	for _, pr := range p.PathRules {
		if !matchGlob(pr.Glob, normPath) {
			continue
		}
		matchedAnyPathRule = true
		if pr.Protected {
			protected = true
		}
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

	if defaultDeny && !matchedAnyPathRule {
		return EffectiveRule{}, fmt.Errorf("default-deny policy: path %q matches no path_rule (proposer risk_class %q cannot grant access)", normPath, declared)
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

	if len(matchedClasses) == 0 {
		return EffectiveRule{}, fmt.Errorf("proposal has no risk_class and no matching path_rule for %q", normPath)
	}

	// Merge component-wise across matched classes; fall back to MaxDiffLinesDefault
	// ONLY when none of the matched classes specifies an explicit max_diff_lines.
	merged := EffectiveRule{}
	primaryClass := ""
	primaryQuorum := -1
	primaryHumanOnly := false

	for _, cname := range matchedClasses {
		rule, ok := p.RiskClasses[cname]
		if !ok {
			return EffectiveRule{}, fmt.Errorf("unknown risk_class %q in quorum policy", cname)
		}

		reqVer := 1
		if rule.RequireVerified != nil {
			reqVer = *rule.RequireVerified
		}
		if rule.HumanOnly {
			reqVer = 0
		}

		// Merge component-wise (strictest value on every dimension).
		merged.HumanOnly = merged.HumanOnly || rule.HumanOnly
		if rule.Quorum > merged.Quorum {
			merged.Quorum = rule.Quorum
		}
		if reqVer > merged.RequireVerified {
			merged.RequireVerified = reqVer
		}
		if rule.CooldownDays > merged.CooldownDays {
			merged.CooldownDays = rule.CooldownDays
		}
		if rule.MaxDiffLines > 0 && (merged.MaxDiffLines == 0 || rule.MaxDiffLines < merged.MaxDiffLines) {
			merged.MaxDiffLines = rule.MaxDiffLines
		}
		if rule.MaxAddedLines > 0 && (merged.MaxAddedLines == 0 || rule.MaxAddedLines < merged.MaxAddedLines) {
			merged.MaxAddedLines = rule.MaxAddedLines
		}
		if rule.MaxRemovedLines > 0 && (merged.MaxRemovedLines == 0 || rule.MaxRemovedLines < merged.MaxRemovedLines) {
			merged.MaxRemovedLines = rule.MaxRemovedLines
		}
		if rule.MinDistinctTaskTypes > merged.MinDistinctTaskTypes {
			merged.MinDistinctTaskTypes = rule.MinDistinctTaskTypes
		}

		if primaryClass == "" || (rule.HumanOnly && !primaryHumanOnly) || (rule.HumanOnly == primaryHumanOnly && rule.Quorum > primaryQuorum) {
			primaryClass = cname
			primaryQuorum = rule.Quorum
			primaryHumanOnly = rule.HumanOnly
		}
	}

	if merged.MaxDiffLines == 0 {
		merged.MaxDiffLines = p.MaxDiffLinesDefault
	}
	merged.RiskClass = primaryClass
	// #103: On guardian (default-deny) roots, file deletions are hard-blocked
	// as human-only in code unless the policy file explicitly sets allow_guardian_delete: true.
	if defaultDeny && ck == "delete" && !p.AllowGuardianDelete {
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
