package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// ErrNeedsRebase indicates that a unified diff could not be cleanly applied
// because the target file diverged and hunk context could not be matched uniquely.
var ErrNeedsRebase = errors.New("patch does not apply cleanly; needs rebase")

// ParsedDiff represents a single-file unified diff.
type ParsedDiff struct {
	OldPath      string
	NewPath      string
	IsAdd        bool
	IsDelete     bool
	Hunks        []DiffHunk
	DiffLines    int // total count of '+' and '-' content lines (excluding headers)
	AddedLines   int // count of '+' content lines
	RemovedLines int // count of '-' content lines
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
	sawDiffGit := false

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
			if strings.HasPrefix(line, "diff --git ") {
				if sawDiffGit || pd.OldPath != "" || pd.NewPath != "" || len(pd.Hunks) > 0 {
					return nil, fmt.Errorf("multi-file git diff is not supported; submit one file per proposal")
				}
				sawDiffGit = true
				continue
			}
			if strings.HasPrefix(line, "--- ") {
				if pd.OldPath != "" || len(pd.Hunks) > 0 {
					return nil, fmt.Errorf("multi-file diff detected: multiple --- file headers are not supported")
				}
				pd.OldPath = strings.TrimSpace(strings.TrimPrefix(line, "--- "))
				if pd.OldPath == "/dev/null" {
					pd.IsAdd = true
				}
				continue
			}
			if strings.HasPrefix(line, "+++ ") {
				if pd.NewPath != "" || len(pd.Hunks) > 0 {
					return nil, fmt.Errorf("multi-file diff detected: multiple +++ file headers are not supported")
				}
				pd.NewPath = strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
				if pd.NewPath == "/dev/null" {
					pd.IsDelete = true
				}
				continue
			}
		} else if hunkComplete(*curHunk) {
			if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
				return nil, fmt.Errorf("multi-file diff detected: submit one file per proposal")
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
			switch lastOp {
			case '-':
				curHunk.OldNoNewline = true
			case '+':
				curHunk.NewNoNewline = true
			case ' ':
				curHunk.OldNoNewline = true
				curHunk.NewNoNewline = true
			default:
				return nil, fmt.Errorf("unexpected %q before any hunk line", line)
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
			if op == '+' {
				pd.DiffLines++
				pd.AddedLines++
			} else if op == '-' {
				pd.DiffLines++
				pd.RemovedLines++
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

// FormatUnifiedDiff serializes a ParsedDiff into canonical git unified diff
// text with explicit leading prefixes (' ', '+', '-') on every hunk line so
// empty context lines and EOF newline markers round-trip losslessly.
func FormatUnifiedDiff(pd *ParsedDiff) string {
	if pd == nil {
		return ""
	}
	var b strings.Builder
	if pd.OldPath != "" {
		b.WriteString("--- " + pd.OldPath + "\n")
	}
	if pd.NewPath != "" {
		b.WriteString("+++ " + pd.NewPath + "\n")
	}
	for _, h := range pd.Hunks {
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldCount, h.NewStart, h.NewCount)
		lastOldIdx := -1
		lastNewIdx := -1
		for i, l := range h.Lines {
			if l.Op == '-' || l.Op == ' ' {
				lastOldIdx = i
			}
			if l.Op == '+' || l.Op == ' ' {
				lastNewIdx = i
			}
		}
		for i, l := range h.Lines {
			b.WriteByte(l.Op)
			b.WriteString(l.Text)
			b.WriteByte('\n')
			if h.OldNoNewline && h.NewNoNewline && l.Op == ' ' && i == lastOldIdx && i == lastNewIdx {
				b.WriteString(`\ No newline at end of file` + "\n")
			} else {
				if h.OldNoNewline && l.Op == '-' && i == lastOldIdx {
					b.WriteString(`\ No newline at end of file` + "\n")
				}
				if h.NewNoNewline && l.Op == '+' && i == lastNewIdx {
					b.WriteString(`\ No newline at end of file` + "\n")
				}
			}
		}
	}
	return b.String()
}

func headerMatchesTarget(raw, gitPrefix, normTarget string) (display string, ok bool) {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '\t'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" || s == "/dev/null" {
		return s, false
	}
	s = filepath.ToSlash(s)
	rawNorm := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(s, "./")))
	if rawNorm == normTarget {
		return rawNorm, true
	}
	if gitPrefix != "" && strings.HasPrefix(s, gitPrefix) {
		stripped := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(strings.TrimPrefix(s, gitPrefix), "./")))
		if stripped == normTarget {
			return stripped, true
		}
		return stripped, false
	}
	return rawNorm, false
}

// EffectiveChangeKind derives the actual file change kind ("add", "modify", or
// "delete") from a parsed unified diff and validates that any explicitly declared
// change_kind matches it (preventing a +++ /dev/null delete from masquerading as
// a modify to bypass delete policy floors).
func EffectiveChangeKind(pd *ParsedDiff, declared string) (string, error) {
	decl := strings.ToLower(strings.TrimSpace(declared))
	if pd == nil {
		return decl, nil
	}
	derived := "modify"
	if pd.IsDelete {
		derived = "delete"
	} else if pd.IsAdd {
		derived = "add"
	}
	if decl != "" && decl != derived {
		return derived, fmt.Errorf("%w: change_kind_mismatch: declared change_kind %q does not match unified diff (%s)", memory.ErrInvalidInput, decl, derived)
	}
	return derived, nil
}

// countFileLines returns the logical line count of b (0 for empty content).
func countFileLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	norm := strings.ReplaceAll(string(b), "\r\n", "\n")
	trimmed := strings.TrimSuffix(norm, "\n")
	if trimmed == "" {
		return 1
	}
	return strings.Count(trimmed, "\n") + 1
}

// ValidateDiffTargetPath verifies that the unified diff's ---/+++ headers match
// targetRelPath so a patch written for another file cannot be applied by mistake.
func ValidateDiffTargetPath(pd *ParsedDiff, targetRelPath string) error {
	if pd == nil {
		return fmt.Errorf("%w: nil parsed diff", memory.ErrInvalidInput)
	}
	normTarget := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(strings.TrimSpace(targetRelPath), "./")))
	if normTarget == "" || normTarget == "." {
		return fmt.Errorf("%w: path_mismatch: empty target relative path", memory.ErrInvalidInput)
	}
	switch {
	case pd.IsAdd:
		if strings.TrimSpace(pd.NewPath) == "" || strings.TrimSpace(pd.NewPath) == "/dev/null" {
			return fmt.Errorf("%w: path_mismatch: add diff missing +++ target path", memory.ErrInvalidInput)
		}
		if got, ok := headerMatchesTarget(pd.NewPath, "b/", normTarget); !ok {
			return fmt.Errorf("%w: path_mismatch: diff header +++ %q does not match target %q", memory.ErrInvalidInput, got, normTarget)
		}
	case pd.IsDelete:
		if strings.TrimSpace(pd.OldPath) == "" || strings.TrimSpace(pd.OldPath) == "/dev/null" {
			return fmt.Errorf("%w: path_mismatch: delete diff missing --- target path", memory.ErrInvalidInput)
		}
		if got, ok := headerMatchesTarget(pd.OldPath, "a/", normTarget); !ok {
			return fmt.Errorf("%w: path_mismatch: diff header --- %q does not match target %q", memory.ErrInvalidInput, got, normTarget)
		}
	default:
		if strings.TrimSpace(pd.OldPath) == "" || strings.TrimSpace(pd.NewPath) == "" {
			return fmt.Errorf("%w: path_mismatch: modify diff must include both --- and +++ headers matching %q", memory.ErrInvalidInput, normTarget)
		}
		if got, ok := headerMatchesTarget(pd.OldPath, "a/", normTarget); !ok {
			return fmt.Errorf("%w: path_mismatch: diff header --- %q does not match target %q", memory.ErrInvalidInput, got, normTarget)
		}
		if got, ok := headerMatchesTarget(pd.NewPath, "b/", normTarget); !ok {
			return fmt.Errorf("%w: path_mismatch: diff header +++ %q does not match target %q", memory.ErrInvalidInput, got, normTarget)
		}
	}
	return nil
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
			return nil, false, false, fmt.Errorf("%w: target file does not exist for delete", ErrNeedsRebase)
		}
		if strings.TrimSpace(baseSHA) == "" {
			return nil, false, false, fmt.Errorf("%w: delete requires base_sha to prevent deleting unreviewed content", ErrNeedsRebase)
		}
		shaDiverged := sha256Hex(currentBytes) != baseSHA
		if shaDiverged && len(pd.Hunks) == 0 {
			return nil, false, false, fmt.Errorf("%w: base_sha mismatch on delete without hunks", ErrNeedsRebase)
		}
		if len(pd.Hunks) > 0 {
			rem, usedFuzzy, err := applyHunks(currentBytes, pd.Hunks, shaDiverged)
			if err != nil {
				return nil, false, false, err
			}
			if len(rem) != 0 {
				return nil, false, false, fmt.Errorf("%w: delete patch does not cover entire current file (%d bytes remain)", ErrNeedsRebase, len(rem))
			}
			return nil, true, usedFuzzy || shaDiverged, nil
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
	// Treat an empty base_sha as potentially diverged for zero-context (-U0)
	// hunks so pure insertions without context can never splice blindly at a
	// stale line number, while normal context hunks (-U3) still match by context.
	requireContextForZeroCtx := strings.TrimSpace(baseSHA) == "" || shaDiverged
	out, usedFuzzy, err := applyHunks(currentBytes, pd.Hunks, requireContextForZeroCtx)
	if err != nil {
		return nil, false, false, err
	}
	return out, false, usedFuzzy || shaDiverged, nil
}

func detectDominantEOL(b []byte) string {
	crlf, lfOnly := 0, 0
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			if i > 0 && b[i-1] == '\r' {
				crlf++
			} else {
				lfOnly++
			}
		}
	}
	if crlf > lfOnly {
		return "\r\n"
	}
	return "\n"
}

type docLine struct {
	text string
	eol  string
}

func splitDocLines(b []byte) []docLine {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	var out []docLine
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i > start && s[i-1] == '\r' {
				out = append(out, docLine{text: s[start : i-1], eol: "\r\n"})
			} else {
				out = append(out, docLine{text: s[start:i], eol: "\n"})
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, docLine{text: s[start:], eol: ""})
	}
	return out
}

func applyHunks(currentBytes []byte, hunks []DiffHunk, allowFuzzy bool) ([]byte, bool, error) {
	domEOL := detectDominantEOL(currentBytes)
	doc := splitDocLines(currentBytes)

	offset := 0
	minSearchIdx := 0
	usedFuzzy := false

	for hi, h := range hunks {
		var oldSeg []string
		for _, l := range h.Lines {
			if l.Op == ' ' || l.Op == '-' {
				oldSeg = append(oldSeg, l.Text)
			}
		}

		var matchIdx int
		if len(oldSeg) == 0 {
			// Zero-context insertion (-U0): unified diff OldStart is the 1-based
			// line immediately preceding the insertion point (0 = top of file).
			if allowFuzzy {
				return nil, false, fmt.Errorf("%w: hunk #%d has no context lines for fuzzy apply", ErrNeedsRebase, hi+1)
			}
			expectedIdx := h.OldStart + offset
			if expectedIdx < minSearchIdx || expectedIdx > len(doc) {
				return nil, false, fmt.Errorf("%w: hunk #%d zero-context insert index %d out of bounds [min=%d, len=%d]",
					ErrNeedsRebase, hi+1, expectedIdx, minSearchIdx, len(doc))
			}
			matchIdx = expectedIdx
		} else {
			expectedIdx := h.OldStart - 1 + offset
			if expectedIdx >= minSearchIdx && docMatchesAt(doc, oldSeg, expectedIdx) {
				matchIdx = expectedIdx
			} else {
				// Context-based offset search starting after the previous hunk's
				// inserted lines so later hunks cannot match newly added text.
				var matches []int
				for pos := minSearchIdx; pos <= len(doc)-len(oldSeg); pos++ {
					if docMatchesAt(doc, oldSeg, pos) {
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
			}
		}

		atEOF := matchIdx+len(oldSeg) == len(doc)

		// #54: Build replacement slice while preserving each untouched context
		// line's original EOL byte-for-byte, using dominant EOL only for newly
		// inserted lines.
		var newSeg []docLine
		oldCursor := matchIdx
		var lastOp byte
		for _, l := range h.Lines {
			lastOp = l.Op
			switch l.Op {
			case ' ':
				origEOL := doc[oldCursor].eol
				oldCursor++
				newSeg = append(newSeg, docLine{text: l.Text, eol: origEOL})
			case '-':
				oldCursor++
			case '+':
				newSeg = append(newSeg, docLine{text: l.Text, eol: domEOL})
			}
		}

		// Ensure internal lines before an insertion/continuation at EOF have a
		// terminator (e.g. inserting lines after an EOF line that had no newline).
		if len(newSeg) > 0 {
			for i := 0; i < len(newSeg)-1; i++ {
				if newSeg[i].eol == "" {
					newSeg[i].eol = domEOL
				}
			}
		}
		if matchIdx > 0 && len(newSeg) > 0 && doc[matchIdx-1].eol == "" {
			doc[matchIdx-1].eol = domEOL
		}

		// Update EOF trailing-newline state only when this hunk touches EOF.
		if atEOF && len(newSeg) > 0 {
			last := &newSeg[len(newSeg)-1]
			if h.NewNoNewline {
				last.eol = ""
			} else if h.OldNoNewline {
				if last.eol == "" {
					last.eol = domEOL
				}
			} else if lastOp == '+' {
				if last.eol == "" {
					last.eol = domEOL
				}
			}
		} else if !atEOF && len(newSeg) > 0 && newSeg[len(newSeg)-1].eol == "" {
			newSeg[len(newSeg)-1].eol = domEOL
		}

		updated := make([]docLine, 0, len(doc)-len(oldSeg)+len(newSeg))
		updated = append(updated, doc[:matchIdx]...)
		updated = append(updated, newSeg...)
		updated = append(updated, doc[matchIdx+len(oldSeg):]...)
		doc = updated

		minSearchIdx = matchIdx + len(newSeg)
		if len(oldSeg) == 0 {
			offset = matchIdx - h.OldStart + len(newSeg)
		} else {
			offset = matchIdx - (h.OldStart - 1) + (len(newSeg) - len(oldSeg))
		}
	}

	var b strings.Builder
	for _, dl := range doc {
		b.WriteString(dl.text)
		b.WriteString(dl.eol)
	}
	return []byte(b.String()), usedFuzzy, nil
}

func docMatchesAt(doc []docLine, seg []string, idx int) bool {
	if idx < 0 || idx+len(seg) > len(doc) {
		return false
	}
	for i := range seg {
		if doc[idx+i].text != seg[i] {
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
	return LintPatchWithLimits(pd, rawPatch, maxDiffLines, 0, 0)
}

// LintPatchWithLimits runs deterministic checks on added lines plus total,
// added, and removed diff-line ceilings.
func LintPatchWithLimits(pd *ParsedDiff, rawPatch string, maxDiffLines, maxAddedLines, maxRemovedLines int) []string {
	var issues []string
	if pd != nil && maxDiffLines > 0 && pd.DiffLines > maxDiffLines {
		issues = append(issues, fmt.Sprintf("diff_size: %d changed lines exceeds max_diff_lines (%d)", pd.DiffLines, maxDiffLines))
	}
	if pd != nil && maxAddedLines > 0 && pd.AddedLines > maxAddedLines {
		issues = append(issues, fmt.Sprintf("diff_size: %d added lines exceeds max_added_lines (%d)", pd.AddedLines, maxAddedLines))
	}
	if pd != nil && maxRemovedLines > 0 && pd.RemovedLines > maxRemovedLines {
		issues = append(issues, fmt.Sprintf("diff_size: %d removed lines exceeds max_removed_lines (%d)", pd.RemovedLines, maxRemovedLines))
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
	if len(digits) == 0 {
		return false
	}
	// #61: Reject all-identical-digit sequences (such as all-zero UUID
	// 00000000-0000-0000-0000-000000000000) which trivially sum to 0 mod 10.
	allSame := true
	for i := 1; i < len(digits); i++ {
		if digits[i] != digits[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return false
	}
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

// GenerateUnifiedDiff constructs a canonical single-file unified diff that
// transforms oldBytes (when oldExisted is true) into newBytes and round-trips
// losslessly through ParseUnifiedDiff + ApplyUnifiedDiff.
func GenerateUnifiedDiff(relPath string, oldBytes, newBytes []byte, oldExisted bool) string {
	clean := cleanRelPath(relPath)
	oldText := strings.ReplaceAll(string(oldBytes), "\r\n", "\n")
	newText := strings.ReplaceAll(string(newBytes), "\r\n", "\n")

	splitExact := func(s string) ([]string, bool) {
		if s == "" {
			return nil, false
		}
		hasNL := strings.HasSuffix(s, "\n")
		trimmed := strings.TrimSuffix(s, "\n")
		return strings.Split(trimmed, "\n"), !hasNL
	}

	newLines, newNoNL := splitExact(newText)
	var b strings.Builder

	if !oldExisted {
		fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n", clean)
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(newLines))
		for _, l := range newLines {
			b.WriteString("+" + l + "\n")
		}
		if newNoNL && len(newLines) > 0 {
			b.WriteString("\\ No newline at end of file\n")
		}
		return b.String()
	}

	oldLines, oldNoNL := splitExact(oldText)
	// Trim common prefix and suffix to emit a minimal single hunk with up to 3 lines of context.
	pref := 0
	for pref < len(oldLines) && pref < len(newLines) && oldLines[pref] == newLines[pref] {
		pref++
	}
	// If the only difference is adding or removing a trailing newline on the
	// final line, keep that final line inside the changed region so the hunk
	// emits -/+ lines with the corresponding `\ No newline at end of file` marker
	// (Arch P2 #1).
	if pref == len(oldLines) && pref == len(newLines) && oldNoNL != newNoNL && len(oldLines) > 0 {
		pref--
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > pref && newEnd > pref && oldLines[oldEnd-1] == newLines[newEnd-1] {
		// If trailing newline status changed on the very last line, keep that last line inside the change region!
		if oldEnd == len(oldLines) && newEnd == len(newLines) && oldNoNL != newNoNL {
			break
		}
		oldEnd--
		newEnd--
	}

	ctxStart := max(0, pref-3)
	ctxOldEnd := min(len(oldLines), oldEnd+3)
	ctxNewEnd := min(len(newLines), newEnd+3)

	oldCount := ctxOldEnd - ctxStart
	newCount := ctxNewEnd - ctxStart
	oldStart := ctxStart + 1
	if oldCount == 0 {
		oldStart = ctxStart
	}
	newStart := ctxStart + 1
	if newCount == 0 {
		newStart = ctxStart
	}

	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", clean, clean)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	for i := ctxStart; i < pref; i++ {
		b.WriteString(" " + oldLines[i] + "\n")
	}
	for i := pref; i < oldEnd; i++ {
		b.WriteString("-" + oldLines[i] + "\n")
	}
	if oldNoNL && oldEnd == len(oldLines) && oldEnd > pref {
		b.WriteString("\\ No newline at end of file\n")
	}
	for i := pref; i < newEnd; i++ {
		b.WriteString("+" + newLines[i] + "\n")
	}
	if newNoNL && newEnd == len(newLines) && newEnd > pref {
		b.WriteString("\\ No newline at end of file\n")
	}
	for i := oldEnd; i < ctxOldEnd; i++ {
		b.WriteString(" " + oldLines[i] + "\n")
	}
	if oldNoNL && newNoNL && ctxOldEnd == len(oldLines) && oldEnd < ctxOldEnd {
		b.WriteString("\\ No newline at end of file\n")
	}
	return b.String()
}
