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

// hasBareCR reports whether b contains any '\r' byte not immediately followed by '\n'.
func hasBareCR(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] == '\r' && (i+1 >= len(b) || b[i+1] != '\n') {
			return true
		}
	}
	return false
}

// countEOLs counts CRLF ("\r\n") and bare LF ("\n" not preceded by '\r') occurrences.
func countEOLs(b []byte) (crlf, lfOnly int) {
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			if i > 0 && b[i-1] == '\r' {
				crlf++
			} else {
				lfOnly++
			}
		}
	}
	return crlf, lfOnly
}

func hasCRLF(b []byte) bool {
	crlf, _ := countEOLs(b)
	return crlf > 0
}

func hasMixedEOL(b []byte) bool {
	crlf, lfOnly := countEOLs(b)
	return crlf > 0 && lfOnly > 0
}

func isUniformEOL(b []byte) bool {
	return !hasBareCR(b) && !hasMixedEOL(b)
}

func mergeAdvisoryNotes(baseNotes, extraNotes []string) []string {
	if len(baseNotes) == 0 && len(extraNotes) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(baseNotes)+len(extraNotes))
	out := make([]string, 0, len(baseNotes)+len(extraNotes))
	for _, list := range [][]string{baseNotes, extraNotes} {
		for _, n := range list {
			n = strings.TrimSpace(n)
			if n == "" || seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func eolLabel(eol string) string {
	if eol == "\r\n" {
		return "CRLF"
	}
	return "LF"
}

type diffAtom struct {
	text  string
	hasNL bool
	eol   string // only populated in EOL-aware diff mode
}

type diffEditOp struct {
	op     byte // ' ', '-', '+'
	oldIdx int
	newIdx int
}

func splitDiffAtoms(s string) []diffAtom {
	if s == "" {
		return nil
	}
	hasFinalNL := strings.HasSuffix(s, "\n")
	trimmed := strings.TrimSuffix(s, "\n")
	parts := strings.Split(trimmed, "\n")
	atoms := make([]diffAtom, len(parts))
	for i, p := range parts {
		atoms[i] = diffAtom{
			text:  p,
			hasNL: i < len(parts)-1 || hasFinalNL,
		}
	}
	return atoms
}

func splitDiffAtomsWithEOL(b []byte) []diffAtom {
	lines := splitDocLines(b)
	if len(lines) == 0 {
		return nil
	}
	atoms := make([]diffAtom, len(lines))
	for i, dl := range lines {
		atoms[i] = diffAtom{
			text:  dl.text,
			hasNL: dl.eol != "",
			eol:   dl.eol,
		}
	}
	return atoms
}

// myersDiffAtoms computes a minimal line edit script between a and b using the
// Myers O(ND) algorithm with a bounded edit-distance cap so huge rewrites stay
// fast and memory-bounded (#218).
func myersDiffAtoms(a, b []diffAtom) []diffEditOp {
	n, m := len(a), len(b)
	pref := 0
	for pref < n && pref < m && a[pref] == b[pref] {
		pref++
	}
	suff := 0
	for suff < n-pref && suff < m-pref && a[n-1-suff] == b[m-1-suff] {
		suff++
	}

	midA := a[pref : n-suff]
	midB := b[pref : m-suff]
	mn, mm := len(midA), len(midB)

	ops := make([]diffEditOp, 0, n+m)
	for i := 0; i < pref; i++ {
		ops = append(ops, diffEditOp{op: ' ', oldIdx: i, newIdx: i})
	}

	var midOps []diffEditOp
	switch {
	case mn == 0 && mm == 0:
		// Identical.
	case mn == 0:
		for j := 0; j < mm; j++ {
			midOps = append(midOps, diffEditOp{op: '+', oldIdx: -1, newIdx: pref + j})
		}
	case mm == 0:
		for i := 0; i < mn; i++ {
			midOps = append(midOps, diffEditOp{op: '-', oldIdx: pref + i, newIdx: -1})
		}
	default:
		const maxEditDist = 2048
		limit := mn + mm
		if limit > maxEditDist {
			limit = maxEditDist
		}
		offset := limit
		v := make([]int, 2*limit+1)
		// trace[d] stores the relevant slice of v BEFORE step d (diagonals [-(d-1), d-1]).
		trace := make([][]int, 0, limit+1)
		foundD := -1
		for d := 0; d <= limit; d++ {
			if d == 0 {
				trace = append(trace, nil)
			} else {
				prevLen := 2*(d-1) + 1
				snap := make([]int, prevLen)
				copy(snap, v[offset-(d-1):offset+(d-1)+1])
				trace = append(trace, snap)
			}
			for k := -d; k <= d; k += 2 {
				var x int
				if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
					x = v[offset+k+1]
				} else {
					x = v[offset+k-1] + 1
				}
				y := x - k
				for x < mn && y < mm && midA[x] == midB[y] {
					x++
					y++
				}
				v[offset+k] = x
				if x >= mn && y >= mm {
					foundD = d
					break
				}
			}
			if foundD >= 0 {
				break
			}
		}

		if foundD < 0 {
			// Exceeded maxEditDist: fall back to a clean single delete+insert block.
			for i := 0; i < mn; i++ {
				midOps = append(midOps, diffEditOp{op: '-', oldIdx: pref + i, newIdx: -1})
			}
			for j := 0; j < mm; j++ {
				midOps = append(midOps, diffEditOp{op: '+', oldIdx: -1, newIdx: pref + j})
			}
		} else {
			rev := make([]diffEditOp, 0, mn+mm)
			x, y := mn, mm
			for d := foundD; d > 0; d-- {
				prevV := trace[d]
				prevOff := d - 1
				k := x - y
				var prevK int
				if k == -d || (k != d && prevV[k-1+prevOff] < prevV[k+1+prevOff]) {
					prevK = k + 1
				} else {
					prevK = k - 1
				}
				prevX := prevV[prevK+prevOff]
				prevY := prevX - prevK
				for x > prevX && y > prevY {
					rev = append(rev, diffEditOp{op: ' ', oldIdx: pref + x - 1, newIdx: pref + y - 1})
					x--
					y--
				}
				if x == prevX {
					rev = append(rev, diffEditOp{op: '+', oldIdx: -1, newIdx: pref + y - 1})
					y--
				} else {
					rev = append(rev, diffEditOp{op: '-', oldIdx: pref + x - 1, newIdx: -1})
					x--
				}
			}
			for x > 0 && y > 0 {
				rev = append(rev, diffEditOp{op: ' ', oldIdx: pref + x - 1, newIdx: pref + y - 1})
				x--
				y--
			}
			// Reverse rev into forward order.
			midOps = make([]diffEditOp, len(rev))
			for i := range rev {
				midOps[i] = rev[len(rev)-1-i]
			}
		}
	}

	// Canonicalize each contiguous change run so deletions precede additions.
	for i := 0; i < len(midOps); {
		if midOps[i].op == ' ' {
			ops = append(ops, midOps[i])
			i++
			continue
		}
		j := i
		for j < len(midOps) && midOps[j].op != ' ' {
			j++
		}
		for k := i; k < j; k++ {
			if midOps[k].op == '-' {
				ops = append(ops, midOps[k])
			}
		}
		for k := i; k < j; k++ {
			if midOps[k].op == '+' {
				ops = append(ops, midOps[k])
			}
		}
		i = j
	}

	for i := 0; i < suff; i++ {
		ops = append(ops, diffEditOp{op: ' ', oldIdx: n - suff + i, newIdx: m - suff + i})
	}
	return ops
}

func buildUnifiedDiffFromAtoms(clean string, oldAtoms, newAtoms []diffAtom) string {
	ops := myersDiffAtoms(oldAtoms, newAtoms)
	const ctxLines = 3

	type opRange struct {
		start int
		end   int // inclusive
	}
	var ranges []opRange
	for i, op := range ops {
		if op.op == ' ' {
			continue
		}
		s := max(0, i-ctxLines)
		e := min(len(ops)-1, i+ctxLines)
		if len(ranges) > 0 && s <= ranges[len(ranges)-1].end+1 {
			if e > ranges[len(ranges)-1].end {
				ranges[len(ranges)-1].end = e
			}
		} else {
			ranges = append(ranges, opRange{start: s, end: e})
		}
	}
	if len(ranges) == 0 {
		return ""
	}

	// Precompute cumulative old/new line counts before each op index so zero-line
	// hunk headers (@@ -N,0 +M,K @@ or @@ -N,K +M,0 @@) carry exact positions.
	oldBefore := make([]int, len(ops)+1)
	newBefore := make([]int, len(ops)+1)
	for i, op := range ops {
		oldBefore[i+1] = oldBefore[i]
		newBefore[i+1] = newBefore[i]
		if op.op == ' ' || op.op == '-' {
			oldBefore[i+1]++
		}
		if op.op == ' ' || op.op == '+' {
			newBefore[i+1]++
		}
	}

	pd := &ParsedDiff{
		OldPath: "a/" + clean,
		NewPath: "b/" + clean,
	}
	for _, r := range ranges {
		h := DiffHunk{}
		firstOld := -1
		firstNew := -1
		lastOld := -1
		lastNew := -1
		for i := r.start; i <= r.end; i++ {
			op := ops[i]
			switch op.op {
			case ' ':
				if firstOld < 0 {
					firstOld = op.oldIdx
				}
				if firstNew < 0 {
					firstNew = op.newIdx
				}
				lastOld = op.oldIdx
				lastNew = op.newIdx
				h.OldCount++
				h.NewCount++
				h.Lines = append(h.Lines, DiffLine{Op: ' ', Text: oldAtoms[op.oldIdx].text})
			case '-':
				if firstOld < 0 {
					firstOld = op.oldIdx
				}
				lastOld = op.oldIdx
				h.OldCount++
				h.Lines = append(h.Lines, DiffLine{Op: '-', Text: oldAtoms[op.oldIdx].text})
			case '+':
				if firstNew < 0 {
					firstNew = op.newIdx
				}
				lastNew = op.newIdx
				h.NewCount++
				h.Lines = append(h.Lines, DiffLine{Op: '+', Text: newAtoms[op.newIdx].text})
			}
		}
		if h.OldCount > 0 {
			h.OldStart = firstOld + 1
		} else {
			h.OldStart = oldBefore[r.start]
		}
		if h.NewCount > 0 {
			h.NewStart = firstNew + 1
		} else {
			h.NewStart = newBefore[r.start]
		}
		if lastOld == len(oldAtoms)-1 && len(oldAtoms) > 0 && !oldAtoms[lastOld].hasNL {
			h.OldNoNewline = true
		}
		if lastNew == len(newAtoms)-1 && len(newAtoms) > 0 && !newAtoms[lastNew].hasNL {
			h.NewNoNewline = true
		}
		pd.Hunks = append(pd.Hunks, h)
	}
	return FormatUnifiedDiff(pd)
}

// GenerateUnifiedDiff constructs a canonical single-file unified diff with
// separate hunks (Myers O(ND) line diff over (line, hasNL) atoms) that
// transforms oldBytes (when oldExisted is true) into newBytes and round-trips
// losslessly through ParseUnifiedDiff + ApplyUnifiedDiff (#218).
func GenerateUnifiedDiff(relPath string, oldBytes, newBytes []byte, oldExisted bool) string {
	clean := cleanRelPath(relPath)
	oldText := strings.ReplaceAll(string(oldBytes), "\r\n", "\n")
	newText := strings.ReplaceAll(string(newBytes), "\r\n", "\n")

	newAtoms := splitDiffAtoms(newText)
	if !oldExisted {
		var b strings.Builder
		fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n", clean)
		if len(newAtoms) == 0 {
			b.WriteString("@@ -0,0 +0,0 @@\n")
			return b.String()
		}
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(newAtoms))
		for _, a := range newAtoms {
			b.WriteString("+" + a.text + "\n")
		}
		if !newAtoms[len(newAtoms)-1].hasNL {
			b.WriteString("\\ No newline at end of file\n")
		}
		return b.String()
	}

	oldAtoms := splitDiffAtoms(oldText)
	return buildUnifiedDiffFromAtoms(clean, oldAtoms, newAtoms)
}

// GenerateUnifiedDiffWithEOL constructs a unified diff treating per-line EOL
// differences as changed lines so EOL-changing, mixed-EOL, CRLF-new, or bare-CR
// edits produce a valid non-empty display diff alongside exact-byte storage (#218, #250).
func GenerateUnifiedDiffWithEOL(relPath string, oldBytes, newBytes []byte, oldExisted bool) string {
	if !oldExisted {
		return GenerateUnifiedDiff(relPath, nil, newBytes, false)
	}
	clean := cleanRelPath(relPath)
	return buildUnifiedDiffFromAtoms(clean, splitDiffAtomsWithEOL(oldBytes), splitDiffAtomsWithEOL(newBytes))
}

// GenerateDeleteUnifiedDiff constructs a canonical single-file unified diff
// deleting an existing file (`+++ /dev/null`) with all removed lines included
// so removed_lines/diff_lines counts and ApplyUnifiedDiff match faithfully (#238).
func GenerateDeleteUnifiedDiff(relPath string, oldBytes []byte) string {
	clean := cleanRelPath(relPath)
	oldText := strings.ReplaceAll(string(oldBytes), "\r\n", "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ /dev/null\n", clean)
	if oldText == "" {
		return b.String()
	}
	hasNL := strings.HasSuffix(oldText, "\n")
	trimmed := strings.TrimSuffix(oldText, "\n")
	lines := strings.Split(trimmed, "\n")
	fmt.Fprintf(&b, "@@ -1,%d +0,0 @@\n", len(lines))
	for _, l := range lines {
		b.WriteString("-" + l + "\n")
	}
	if !hasNL && len(lines) > 0 {
		b.WriteString("\\ No newline at end of file\n")
	}
	return b.String()
}
