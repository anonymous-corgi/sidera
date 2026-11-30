package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/config"
	"gopkg.in/yaml.v3"
)

// QuorumPolicy is a host-agnostic, declarative policy loaded from YAML or
// Markdown YAML frontmatter (e.g. a user-configured CONSTITUTION.md).
type QuorumPolicy struct {
	RollingWindowDays    int                 `yaml:"rolling_window_days"`
	ObjectionTimeoutDays int                 `yaml:"objection_timeout_days"`
	MaxDiffLinesDefault  int                 `yaml:"max_diff_lines_default"`
	RiskClasses          map[string]RiskRule `yaml:"risk_classes"`
	PathRules            []PathRule          `yaml:"path_rules"`
}

// RiskRule defines quorum and safety thresholds for a risk class.
type RiskRule struct {
	Quorum          int  `yaml:"quorum"`
	RequireVerified *int `yaml:"require_verified,omitempty"`
	CooldownDays    int  `yaml:"cooldown_days,omitempty"`
	MaxDiffLines    int  `yaml:"max_diff_lines,omitempty"`
	HumanOnly       bool `yaml:"human_only,omitempty"`
}

// PathRule maps a relative path glob to a risk class or marks it protected.
type PathRule struct {
	Glob      string `yaml:"glob"`
	RiskClass string `yaml:"risk_class,omitempty"`
	Protected bool   `yaml:"protected,omitempty"`
}

// EffectiveRule is the resolved rule for a concrete target path + risk class.
type EffectiveRule struct {
	RiskClass       string
	Quorum          int
	RequireVerified int
	CooldownDays    int
	MaxDiffLines    int
	HumanOnly       bool
	Protected       bool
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

// LoadQuorumPolicy loads a QuorumPolicy from either a standalone YAML file or
// the YAML frontmatter block (`--- ... ---`) at the top of a Markdown file.
func LoadQuorumPolicy(rootAbs, policyPath string) (QuorumPolicy, error) {
	if strings.TrimSpace(policyPath) == "" {
		return DefaultQuorumPolicy(), nil
	}

	var absPath string
	if filepath.IsAbs(policyPath) || strings.HasPrefix(policyPath, "~/") {
		p, err := config.ExpandPath(policyPath)
		if err != nil {
			return QuorumPolicy{}, fmt.Errorf("expand policy_file: %w", err)
		}
		absPath = p
	} else {
		p, err := confinedPath(rootAbs, policyPath, false)
		if err != nil {
			return QuorumPolicy{}, fmt.Errorf("resolve policy_file %q under root: %w", policyPath, err)
		}
		absPath = p
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return QuorumPolicy{}, fmt.Errorf("read policy_file %q: %w", absPath, err)
	}

	yamlBytes := extractYAMLOrFrontmatter(raw)
	var pol QuorumPolicy
	if err := yaml.Unmarshal(yamlBytes, &pol); err != nil {
		return QuorumPolicy{}, fmt.Errorf("parse policy_file %q: %w", absPath, err)
	}
	normalizePolicy(&pol)
	return pol, nil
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
}

// ResolveRule computes the strictest effective rule for relPath and declaredClass.
func (p QuorumPolicy) ResolveRule(relPath, declaredClass string) (EffectiveRule, error) {
	normPath := filepath.ToSlash(filepath.Clean(relPath))
	effClass := strings.TrimSpace(declaredClass)
	protected := false

	for _, pr := range p.PathRules {
		if !matchGlob(pr.Glob, normPath) {
			continue
		}
		if pr.Protected {
			protected = true
		}
		if pr.RiskClass != "" {
			if effClass == "" {
				effClass = pr.RiskClass
			} else {
				// Pick whichever class is stricter (human_only or higher quorum/cooldown).
				curRule, curOK := p.RiskClasses[effClass]
				pathRule, pathOK := p.RiskClasses[pr.RiskClass]
				if pathOK && (!curOK || isStricterRule(pathRule, curRule)) {
					effClass = pr.RiskClass
				}
			}
		}
	}

	if protected {
		return EffectiveRule{
			RiskClass: effClass,
			HumanOnly: true,
			Protected: true,
		}, nil
	}

	if effClass == "" {
		return EffectiveRule{}, fmt.Errorf("proposal has no risk_class and no matching path_rule for %q", normPath)
	}

	rule, ok := p.RiskClasses[effClass]
	if !ok {
		return EffectiveRule{}, fmt.Errorf("unknown risk_class %q in quorum policy", effClass)
	}

	reqVer := 1
	if rule.RequireVerified != nil {
		reqVer = *rule.RequireVerified
	}
	if rule.HumanOnly {
		reqVer = 0
	}
	maxDiff := rule.MaxDiffLines
	if maxDiff <= 0 {
		maxDiff = p.MaxDiffLinesDefault
	}

	return EffectiveRule{
		RiskClass:       effClass,
		Quorum:          rule.Quorum,
		RequireVerified: reqVer,
		CooldownDays:    rule.CooldownDays,
		MaxDiffLines:    maxDiff,
		HumanOnly:       rule.HumanOnly,
		Protected:       false,
	}, nil
}

func isStricterRule(a, b RiskRule) bool {
	if a.HumanOnly != b.HumanOnly {
		return a.HumanOnly
	}
	if a.Quorum != b.Quorum {
		return a.Quorum > b.Quorum
	}
	return a.CooldownDays > b.CooldownDays
}

// matchGlob matches slash-separated paths against patterns supporting "**".
func matchGlob(pattern, target string) bool {
	patSegs := strings.Split(filepath.ToSlash(strings.TrimSpace(pattern)), "/")
	pathSegs := strings.Split(filepath.ToSlash(strings.TrimPrefix(target, "./")), "/")
	return matchSegments(patSegs, pathSegs)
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
