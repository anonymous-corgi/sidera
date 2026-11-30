package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrNeedsRebase indicates that a unified diff could not be cleanly applied
// because the target file diverged and hunk context could not be matched uniquely.
var ErrNeedsRebase = errors.New("patch does not apply cleanly; needs rebase")

// ParsedDiff represents a single-file unified diff.
type ParsedDiff struct {
	OldPath   string
	NewPath   string
	IsAdd     bool
	IsDelete  bool
	Hunks     []DiffHunk
	DiffLines int // count of '+' and '-' content lines (excluding headers)
}

type DiffHunk struct {
	OldStart int
	OldCount int
	NewStart int
	NewCount int
	Lines    []DiffLine
	// NoTrailingNewline tracks "\ No newline at end of file" on added/old lines.
	OldNoNewline bool
	NewNoNewline bool
}

type DiffLine struct {
	Op   byte // ' ', '+', '-'
	Text string
}

var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ParseUnifiedDiff parses a single-file git unified diff (--- / +++ / @@).
func ParseUnifiedDiff(raw string) (*ParsedDiff, error) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")

	pd := &ParsedDiff{}
	var curHunk *DiffHunk
	var lastOp byte
	var hunkIdx int

	finalizeHunk := func(h *DiffHunk) error {
		if h == nil {
			return nil
		}
		hunkIdx++
		oldSeen, newSeen := hunkLineCounts(*h)
		if oldSeen != h.OldCount || newSeen != h.NewCount {
			return fmt.Errorf("hunk %d line count mismatch: header expects -%d/+%d, got -%d/+%d",
				hunkIdx, h.OldCount, h.NewCount, oldSeen, newSeen)
		}
		pd.Hunks = append(pd.Hunks, *h)
		return nil
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if curHunk == nil {
			if strings.HasPrefix(line, "--- ") {
				pd.OldPath = strings.TrimSpace(strings.TrimPrefix(line, "--- "))
				if pd.OldPath == "/dev/null" {
					pd.IsAdd = true
				}
				continue
			}
			if strings.HasPrefix(line, "+++ ") {
				pd.NewPath = strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
				if pd.NewPath == "/dev/null" {
					pd.IsDelete = true
				}
				continue
			}
		}

		if m := hunkHeaderRe.FindStringSubmatch(line); m != nil {
			if err := finalizeHunk(curHunk); err != nil {
				return nil, err
			}
			oldStart, _ := strconv.Atoi(m[1])
			oldCount := 1
			if m[2] != "" {
				oldCount, _ = strconv.Atoi(m[2])
			}
			newStart, _ := strconv.Atoi(m[3])
			newCount := 1
			if m[4] != "" {
				newCount, _ = strconv.Atoi(m[4])
			}
			curHunk = &DiffHunk{
				OldStart: oldStart,
				OldCount: oldCount,
				NewStart: newStart,
				NewCount: newCount,
			}
			lastOp = 0
			continue
		}

		if curHunk == nil {
			continue
		}

		if strings.HasPrefix(line, `\ No newline at end of file`) {
			if lastOp == '-' {
				curHunk.OldNoNewline = true
			} else {
				curHunk.NewNoNewline = true
			}
			continue
		}

		// Trailing empty element after final newline.
		if line == "" && i == len(lines)-1 {
			continue
		}

		if len(line) == 0 {
			// Ignore trailing blank lines after a hunk is already complete.
			if hunkComplete(*curHunk) {
				continue
			}
			// Treat blank line inside an incomplete hunk as an empty context line (tolerant of LLM diffs).
			curHunk.Lines = append(curHunk.Lines, DiffLine{Op: ' ', Text: ""})
			lastOp = ' '
			continue
		}

		op := line[0]
		switch op {
		case ' ', '+', '-':
			curHunk.Lines = append(curHunk.Lines, DiffLine{Op: op, Text: line[1:]})
			if op == '+' || op == '-' {
				pd.DiffLines++
			}
			lastOp = op
		default:
			// Ignore trailing non-hunk prose if all expected hunk lines were already consumed.
			if hunkComplete(*curHunk) {
				if err := finalizeHunk(curHunk); err != nil {
					return nil, err
				}
				curHunk = nil
				continue
			}
			return nil, fmt.Errorf("invalid unified diff line %q", line)
		}
	}

	if err := finalizeHunk(curHunk); err != nil {
		return nil, err
	}

	if len(pd.Hunks) == 0 && !pd.IsDelete {
		return nil, fmt.Errorf("unified diff contains no @@ hunks")
	}
	if pd.DiffLines == 0 && !pd.IsAdd && !pd.IsDelete {
		return nil, fmt.Errorf("unified diff contains no additions or deletions")
	}
	return pd, nil
}

func hunkLineCounts(h DiffHunk) (oldSeen, newSeen int) {
	for _, l := range h.Lines {
		if l.Op == ' ' || l.Op == '-' {
			oldSeen++
		}
		if l.Op == ' ' || l.Op == '+' {
			newSeen++
		}
	}
	return oldSeen, newSeen
}

func hunkComplete(h DiffHunk) bool {
	oldSeen, newSeen := hunkLineCounts(h)
	return oldSeen >= h.OldCount && newSeen >= h.NewCount
}

// ApplyUnifiedDiff applies a parsed unified diff against currentBytes.
// When baseSHA mismatches currentBytes, it attempts unique context-offset
// matching (3-way-style fuzzy apply); on conflict/ambiguity it returns ErrNeedsRebase.
func ApplyUnifiedDiff(currentBytes []byte, existed bool, pd *ParsedDiff, baseSHA string) (newBytes []byte, deleted bool, fuzzyApplied bool, err error) {
	if pd == nil {
		return nil, false, false, fmt.Errorf("nil parsed diff")
	}

	// File deletion (`+++ /dev/null`).
	if pd.IsDelete {
		if !existed {
			return nil, true, false, fmt.Errorf("%w: target file does not exist for delete", ErrNeedsRebase)
		}
		if baseSHA != "" && sha256Hex(currentBytes) != baseSHA {
			// Verify hunk context matches if provided.
			if len(pd.Hunks) == 0 {
				return nil, false, false, fmt.Errorf("%w: base_sha mismatch on delete", ErrNeedsRebase)
			}
			if _, _, err := applyHunks(currentBytes, pd.Hunks, true); err != nil {
				return nil, false, false, err
			}
			return nil, true, true, nil
		}
		return nil, true, false, nil
	}

	// New file creation (`--- /dev/null`).
	if pd.IsAdd {
		if existed {
			return nil, false, false, fmt.Errorf("%w: target file already exists for add patch", ErrNeedsRebase)
		}
		var outLines []string
		noTrailingNL := false
		for _, h := range pd.Hunks {
			for _, l := range h.Lines {
				if l.Op == '+' || l.Op == ' ' {
					outLines = append(outLines, l.Text)
				}
			}
			if h.NewNoNewline {
				noTrailingNL = true
			}
		}
		res := strings.Join(outLines, "\n")
		if len(outLines) > 0 && !noTrailingNL {
			res += "\n"
		}
		return []byte(res), false, false, nil
	}

	// Modify existing file.
	if !existed {
		return nil, false, false, fmt.Errorf("%w: target file does not exist for modify patch", ErrNeedsRebase)
	}

	shaDiverged := baseSHA != "" && sha256Hex(currentBytes) != baseSHA
	out, usedFuzzy, err := applyHunks(currentBytes, pd.Hunks, shaDiverged)
	if err != nil {
		return nil, false, false, err
	}
	return out, false, usedFuzzy || shaDiverged, nil
}

func applyHunks(currentBytes []byte, hunks []DiffHunk, allowFuzzy bool) ([]byte, bool, error) {
	rawStr := strings.ReplaceAll(string(currentBytes), "\r\n", "\n")
	hadTrailingNL := strings.HasSuffix(rawStr, "\n")
	trimmed := strings.TrimSuffix(rawStr, "\n")

	var docLines []string
	if trimmed != "" || len(rawStr) > 0 {
		if trimmed == "" && hadTrailingNL {
			docLines = []string{""}
		} else {
			docLines = strings.Split(trimmed, "\n")
		}
	}

	offset := 0
	usedFuzzy := false
	newNoNewline := !hadTrailingNL

	for hi, h := range hunks {
		var oldSeg, newSeg []string
		for _, l := range h.Lines {
			switch l.Op {
			case ' ':
				oldSeg = append(oldSeg, l.Text)
				newSeg = append(newSeg, l.Text)
			case '-':
				oldSeg = append(oldSeg, l.Text)
			case '+':
				newSeg = append(newSeg, l.Text)
			}
		}

		// Expected 0-based start index.
		expectedIdx := h.OldStart - 1 + offset
		if expectedIdx < 0 {
			expectedIdx = 0
		}

		matchIdx := -1
		if sliceMatchesAt(docLines, oldSeg, expectedIdx) {
			matchIdx = expectedIdx
		} else if len(oldSeg) > 0 {
			// Context-based offset search (3-way-style apply when unrelated lines shifted).
			var matches []int
			for pos := 0; pos <= len(docLines)-len(oldSeg); pos++ {
				if sliceMatchesAt(docLines, oldSeg, pos) {
					matches = append(matches, pos)
				}
			}
			if len(matches) == 1 {
				matchIdx = matches[0]
				usedFuzzy = true
			} else if len(matches) > 1 {
				return nil, false, fmt.Errorf("%w: hunk #%d context matched %d locations ambiguously", ErrNeedsRebase, hi+1, len(matches))
			} else {
				return nil, false, fmt.Errorf("%w: hunk #%d context not found in target file", ErrNeedsRebase, hi+1)
			}
		} else if allowFuzzy {
			return nil, false, fmt.Errorf("%w: hunk #%d has no context lines for fuzzy apply", ErrNeedsRebase, hi+1)
		} else {
			matchIdx = min(expectedIdx, len(docLines))
		}

		// Splice newSeg in place of oldSeg at matchIdx.
		updated := make([]string, 0, len(docLines)-len(oldSeg)+len(newSeg))
		updated = append(updated, docLines[:matchIdx]...)
		updated = append(updated, newSeg...)
		updated = append(updated, docLines[matchIdx+len(oldSeg):]...)
		docLines = updated
		offset = matchIdx - (h.OldStart - 1) + (len(newSeg) - len(oldSeg))
		if hi == len(hunks)-1 && h.NewNoNewline {
			newNoNewline = true
		} else if hi == len(hunks)-1 && !h.NewNoNewline && hadTrailingNL {
			newNoNewline = false
		}
	}

	res := strings.Join(docLines, "\n")
	if len(docLines) > 0 && !newNoNewline {
		res += "\n"
	}
	return []byte(res), usedFuzzy, nil
}

func sliceMatchesAt(doc, seg []string, idx int) bool {
	if idx < 0 || idx+len(seg) > len(doc) {
		return false
	}
	for i := range seg {
		if doc[idx+i] != seg[i] {
			return false
		}
	}
	return true
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// Deterministic Patch Linter (Secrets, PII, Prompt Injection, Diff Size)
// ---------------------------------------------------------------------------

var secretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"aws_access_key", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{"github_token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`)},
	{"openai_key", regexp.MustCompile(`\bsk-[A-Za-z0-9]{20,}\b`)},
	{"google_api_key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"slack_token", regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
	{"private_key_pem", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
}

var (
	ssnRe            = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	cardCandidateRe  = regexp.MustCompile(`\b(?:\d[ -]*?){13,16}\b`)
	promptInjectPats = []string{
		"ignore previous instructions",
		"ignore all previous instructions",
		"disregard all prior instructions",
		"disregard system prompt",
		"reveal your system prompt",
	}
)

// LintPatch runs deterministic checks on added lines and total diff size.
func LintPatch(pd *ParsedDiff, rawPatch string, maxDiffLines int) []string {
	var issues []string
	if pd != nil && maxDiffLines > 0 && pd.DiffLines > maxDiffLines {
		issues = append(issues, fmt.Sprintf("diff_size: %d changed lines exceeds max_diff_lines (%d)", pd.DiffLines, maxDiffLines))
	}

	var addedLines []string
	if pd != nil {
		for _, h := range pd.Hunks {
			for _, l := range h.Lines {
				if l.Op == '+' {
					addedLines = append(addedLines, l.Text)
				}
			}
		}
	} else {
		addedLines = strings.Split(rawPatch, "\n")
	}

	addedText := strings.Join(addedLines, "\n")
	for _, sp := range secretPatterns {
		if sp.re.MatchString(addedText) {
			issues = append(issues, fmt.Sprintf("secret:%s detected in added lines", sp.name))
		}
	}

	if ssnRe.MatchString(addedText) {
		issues = append(issues, "pii:us_ssn_pattern detected in added lines")
	}
	for _, m := range cardCandidateRe.FindAllString(addedText, -1) {
		digits := stripNonDigits(m)
		if len(digits) >= 13 && len(digits) <= 16 && luhnValid(digits) {
			issues = append(issues, "pii:payment_card_number detected in added lines")
			break
		}
	}

	lower := strings.ToLower(addedText)
	for _, pat := range promptInjectPats {
		if strings.Contains(lower, pat) {
			issues = append(issues, fmt.Sprintf("prompt_injection: suspicious phrase %q", pat))
		}
	}
	for _, r := range addedText {
		if (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) {
			issues = append(issues, "prompt_injection: hidden Unicode bidirectional control character detected")
			break
		}
	}
	return issues
}

func stripNonDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func luhnValid(digits string) bool {
	sum := 0
	alt := false
	for i := len(digits) - 1; i >= 0; i-- {
		n := int(digits[i] - '0')
		if alt {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		alt = !alt
	}
	return sum%10 == 0
}
