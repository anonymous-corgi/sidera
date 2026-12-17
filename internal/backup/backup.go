package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
)

const tsLayout = "20060102T150405.000000Z"

var (
	ErrNotFound     = errors.New("backup not found")
	ErrInvalidInput = errors.New("invalid backup input")
)

type Store struct {
	Dir          string
	Keep         int
	MaxFileBytes int64
	Now          func() time.Time
}

type Entry struct {
	Timestamp string      `json:"timestamp"`
	SHA8      string      `json:"sha8"`
	Size      int64       `json:"size"`
	Mode      os.FileMode `json:"mode"`
	Filename  string      `json:"filename"`
	Path      string      `json:"-"`
	parsedAt  time.Time
}

type RestoreResult struct {
	TargetKey              string   `json:"target_key"`
	RestoredFrom           Entry    `json:"restored_from"`
	CapturedCurrent        *Entry   `json:"captured_current,omitempty"`
	CurrentAlreadyBackedUp bool     `json:"current_already_backed_up,omitempty"`
	Bytes                  int      `json:"bytes"`
	Mode                   string   `json:"mode"`
	Warnings               []string `json:"warnings,omitempty"`
}

func IsBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	sample := data[:min(len(data), 8192)]
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	ctrl := 0
	for _, b := range sample {
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' && b != '\b' && b != 0x1b) || b == 0x7f {
			ctrl++
		}
	}
	return ctrl*10 > len(sample)*3
}

func (s *Store) targetDir(rootID, relPath string) (string, error) {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return "", fmt.Errorf("%w: backup dir is not configured", ErrInvalidInput)
	}
	rel := fsutil.CleanRelPathExact(relPath)
	if !config.IsValidRootID(rootID) || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%w: invalid target %q:%q", ErrInvalidInput, rootID, relPath)
	}
	return fsutil.ConfinedPath(s.Dir, filepath.Join(rootID, filepath.FromSlash(rel)), true)
}

func sha8Of(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:4])
}

func (s *Store) listAsc(bdir string) ([]Entry, error) {
	des, err := os.ReadDir(bdir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Entry
	for _, de := range des {
		name := de.Name()
		idx := strings.IndexByte(name, '_')
		if de.IsDir() || strings.HasPrefix(name, ".") || idx <= 0 || idx+9 > len(name) {
			continue
		}
		info, err := de.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		tsStr, sha8 := name[:idx], strings.ToLower(name[idx+1:idx+9])
		parsed, err := time.Parse(tsLayout, tsStr)
		if err != nil {
			parsed, err = time.Parse("20060102T150405Z", tsStr)
		}
		if err != nil {
			continue
		}
		if _, err := hex.DecodeString(sha8); err != nil {
			continue
		}
		out = append(out, Entry{Timestamp: tsStr, SHA8: sha8, Size: info.Size(), Mode: info.Mode().Perm(), Filename: name, Path: filepath.Join(bdir, name), parsedAt: parsed.UTC()})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].parsedAt.Equal(out[j].parsedAt) {
			return out[i].parsedAt.Before(out[j].parsedAt)
		}
		return out[i].Filename < out[j].Filename
	})
	return out, nil
}

// HasAnyCopy reports whether at least one backup copy already exists for rootID:relPath.
func (s *Store) HasAnyCopy(rootID, relPath string) bool {
	if s == nil || strings.TrimSpace(s.Dir) == "" || s.Keep <= 0 {
		return false
	}
	bdir, err := s.targetDir(rootID, relPath)
	if err != nil {
		return false
	}
	entries, err := s.listAsc(bdir)
	return err == nil && len(entries) > 0
}

// CheckWritable verifies that s.Dir can be created and written to (used by doctor).
func (s *Store) CheckWritable() error {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return fmt.Errorf("backup dir is not configured")
	}
	if err := fsutil.EnsureDir(s.Dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, ".sidera-doctor-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_ = tmp.Close()
	return os.Remove(name)
}

func sameFileBytes(aPath, bPath string) (bool, error) {
	aData, _, err := fsutil.ReadRegularFile(aPath, 0)
	if err != nil {
		return false, err
	}
	bData, _, err := fsutil.ReadRegularFile(bPath, 0)
	if err != nil {
		return false, err
	}
	return bytes.Equal(aData, bData), nil
}

// pruneDir collapses adjacent byte-identical copies (keeping the earliest) and
// trims oldest copies beyond keep, never deleting filenames in protected.
func (s *Store) pruneDir(bdir string, keep int, protected map[string]bool) error {
	entries, err := s.listAsc(bdir)
	if err != nil {
		return err
	}
	removeOne := func(p string) error {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("prune backup %q: %w", filepath.Base(p), err)
		}
		return nil
	}

	// 1. Collapse adjacent byte-identical copies (keep earliest unless later is protected).
	var kept []Entry
	for _, cur := range entries {
		if n := len(kept); n > 0 && kept[n-1].SHA8 == cur.SHA8 && kept[n-1].Size == cur.Size {
			eq, err := sameFileBytes(kept[n-1].Path, cur.Path)
			if err == nil && eq {
				if protected[cur.Filename] && !protected[kept[n-1].Filename] {
					if rerr := removeOne(kept[n-1].Path); rerr != nil {
						return rerr
					}
					kept[n-1] = cur
				} else if !protected[cur.Filename] {
					if rerr := removeOne(cur.Path); rerr != nil {
						return rerr
					}
				} else {
					kept = append(kept, cur)
				}
				continue
			}
		}
		kept = append(kept, cur)
	}

	// 2. Enforce retention cap without removing protected copies.
	if keep > 0 && len(kept) > keep {
		excess := len(kept) - keep
		for _, e := range kept {
			if excess <= 0 {
				break
			}
			if protected[e.Filename] {
				continue
			}
			if err := removeOne(e.Path); err != nil {
				return err
			}
			excess--
		}
	}
	return nil
}

// CaptureBytes writes a plain copy when data differs (by full bytes) from the newest copy,
// collapses adjacent duplicates, and prunes to Keep. Returns (captured, entry, chmodWarn, err).
func (s *Store) CaptureBytes(rootID, relPath string, data []byte, mode os.FileMode) (bool, Entry, string, error) {
	if s == nil || strings.TrimSpace(s.Dir) == "" || s.Keep <= 0 || IsBinary(data) || (s.MaxFileBytes > 0 && int64(len(data)) > s.MaxFileBytes) {
		return false, Entry{}, "", nil
	}
	return s.captureInternal(rootID, relPath, data, mode, nil, true)
}

func (s *Store) captureInternal(rootID, relPath string, data []byte, mode os.FileMode, protected map[string]bool, doPrune bool) (bool, Entry, string, error) {
	bdir, err := s.targetDir(rootID, relPath)
	if err != nil {
		return false, Entry{}, "", err
	}
	sha8 := sha8Of(data)
	existing, err := s.listAsc(bdir)
	if err != nil {
		return false, Entry{}, "", err
	}
	if n := len(existing); n > 0 && existing[n-1].SHA8 == sha8 && existing[n-1].Size == int64(len(data)) {
		if prevBytes, _, rerr := fsutil.ReadRegularFile(existing[n-1].Path, 0); rerr == nil && bytes.Equal(prevBytes, data) {
			if doPrune && s.Keep > 0 {
				if perr := s.pruneDir(bdir, s.Keep, protected); perr != nil {
					return false, existing[n-1], "", perr
				}
			}
			return false, existing[n-1], "", nil
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if s.Now != nil {
		now = s.Now().UTC().Truncate(time.Microsecond)
	}
	if n := len(existing); n > 0 && !now.After(existing[n-1].parsedAt) {
		now = existing[n-1].parsedAt.Add(time.Microsecond)
	}
	ts := now.Format(tsLayout)
	filename := fmt.Sprintf("%s_%s%s", ts, sha8, filepath.Ext(fsutil.CleanRelPathExact(relPath)))
	dest, perm := filepath.Join(bdir, filename), mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	chmodWarn, err := fsutil.AtomicWriteFileExactMode(dest, data, perm)
	if err != nil {
		return false, Entry{}, chmodWarn, fmt.Errorf("write backup copy: %w", err)
	}
	if doPrune && s.Keep > 0 {
		prot := make(map[string]bool, len(protected)+1)
		for k, v := range protected {
			prot[k] = v
		}
		prot[filename] = true
		if perr := s.pruneDir(bdir, s.Keep, prot); perr != nil {
			return true, Entry{Timestamp: ts, SHA8: sha8, Size: int64(len(data)), Mode: perm, Filename: filename, Path: dest, parsedAt: now}, chmodWarn, perr
		}
	}
	return true, Entry{Timestamp: ts, SHA8: sha8, Size: int64(len(data)), Mode: perm, Filename: filename, Path: dest, parsedAt: now}, chmodWarn, nil
}

func (s *Store) History(rootID, relPath string) ([]Entry, error) {
	bdir, err := s.targetDir(rootID, relPath)
	if err != nil {
		return nil, err
	}
	asc, err := s.listAsc(bdir)
	for i, j := 0, len(asc)-1; i < j; i, j = i+1, j-1 {
		asc[i], asc[j] = asc[j], asc[i]
	}
	return asc, err
}

func selectEntry(entries []Entry, selector string) (Entry, []byte, error) {
	sel := strings.TrimSpace(selector)
	selL := strings.ToLower(sel)
	var matches []Entry
	for _, exact := range []bool{true, false} {
		for _, e := range entries {
			if (exact && (e.Timestamp == sel || e.Filename == sel || e.SHA8 == selL)) ||
				(!exact && (strings.HasPrefix(e.Timestamp, sel) || strings.HasPrefix(e.SHA8, selL))) {
				matches = append(matches, e)
			}
		}
		if len(matches) > 0 {
			break
		}
	}
	if len(matches) == 0 {
		return Entry{}, nil, fmt.Errorf("%w: no backup matching %q", ErrNotFound, selector)
	}
	firstData, _, err := fsutil.ReadRegularFile(matches[0].Path, 0)
	if err != nil {
		return Entry{}, nil, fmt.Errorf("read backup copy %q: %w", matches[0].Filename, err)
	}
	for _, m := range matches[1:] {
		otherData, _, rerr := fsutil.ReadRegularFile(m.Path, 0)
		if rerr != nil || !bytes.Equal(firstData, otherData) {
			return Entry{}, nil, fmt.Errorf("%w: selector %q is ambiguous (%d distinct versions match)", ErrInvalidInput, selector, len(matches))
		}
	}
	return matches[0], firstData, nil
}

func (s *Store) Show(rootID, relPath, selector string) ([]byte, Entry, error) {
	if strings.TrimSpace(selector) == "" {
		return nil, Entry{}, fmt.Errorf("%w: version selector is required", ErrInvalidInput)
	}
	entries, err := s.History(rootID, relPath)
	if err != nil {
		return nil, Entry{}, err
	}
	chosen, data, err := selectEntry(entries, selector)
	return data, chosen, err
}

// Restore resolves and reads the selected backup copy BEFORE capturing the current
// file (so the target copy can never be pruned), unconditionally captures any existing
// regular current file (ignoring size/binary/keep=0 skip rules), and refuses to overwrite
// if the current file cannot be read or safely captured.
func (s *Store) Restore(rootID, relPath, dstAbs, selector string) (RestoreResult, error) {
	rel := fsutil.CleanRelPathExact(relPath)

	// 1. Inspect and read current destination file if present.
	var hasCur bool
	var curBytes []byte
	var curMode os.FileMode
	if lfi, err := os.Lstat(dstAbs); err == nil {
		if !lfi.Mode().IsRegular() {
			return RestoreResult{}, fmt.Errorf("%w: destination %q is not a regular file (mode %s)", ErrInvalidInput, dstAbs, lfi.Mode())
		}
		data, fi, rerr := fsutil.ReadRegularFile(dstAbs, 0)
		if rerr != nil {
			return RestoreResult{}, fmt.Errorf("read current file %q before restore: %w", dstAbs, rerr)
		}
		hasCur, curBytes, curMode = true, data, fi.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return RestoreResult{}, fmt.Errorf("stat destination %q: %w", dstAbs, err)
	}

	// 2. List history and select + read the target copy BEFORE any capture or prune.
	entries, err := s.History(rootID, rel)
	if err != nil {
		return RestoreResult{}, err
	}
	if len(entries) == 0 {
		return RestoreResult{}, fmt.Errorf("%w: no backups for %s:%s", ErrNotFound, rootID, rel)
	}

	var chosen Entry
	var chosenBytes []byte
	if strings.TrimSpace(selector) != "" {
		if chosen, chosenBytes, err = selectEntry(entries, selector); err != nil {
			return RestoreResult{}, err
		}
	} else if !hasCur {
		chosen = entries[0]
		if chosenBytes, _, err = fsutil.ReadRegularFile(chosen.Path, 0); err != nil {
			return RestoreResult{}, fmt.Errorf("read backup copy %q: %w", chosen.Filename, err)
		}
	} else {
		for _, e := range entries {
			eBytes, _, rerr := fsutil.ReadRegularFile(e.Path, 0)
			if rerr != nil {
				return RestoreResult{}, fmt.Errorf("read backup copy %q: %w", e.Filename, rerr)
			}
			if !bytes.Equal(eBytes, curBytes) {
				chosen, chosenBytes = e, eBytes
				break
			}
		}
		if chosen.Filename == "" {
			return RestoreResult{}, fmt.Errorf("%w: no previous distinct backup for %s:%s", ErrNotFound, rootID, rel)
		}
	}

	// 3. Capture current file BEFORE overwriting destination (ignoring max_file_bytes/binary/keep=0).
	var captured *Entry
	var alreadyBackedUp bool
	var warnings []string
	if hasCur {
		protected := map[string]bool{chosen.Filename: true}
		ok, ent, chmodWarn, cerr := s.captureInternal(rootID, rel, curBytes, curMode, protected, s.Keep > 0)
		if chmodWarn != "" {
			warnings = append(warnings, chmodWarn)
		}
		if cerr != nil {
			return RestoreResult{}, fmt.Errorf("capture current file before restore (destination unchanged): %w", cerr)
		}
		if ok {
			captured = &ent
		} else {
			alreadyBackedUp = true
		}
	}

	// 4. Atomically restore chosen copy and mode.
	perm := chosen.Mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	chmodWarn, err := fsutil.AtomicWriteFileExactMode(dstAbs, chosenBytes, perm)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("restore %q: %w", dstAbs, err)
	}
	if chmodWarn != "" {
		warnings = append(warnings, chmodWarn)
	}
	return RestoreResult{
		TargetKey:              rootID + ":" + rel,
		RestoredFrom:           chosen,
		CapturedCurrent:        captured,
		CurrentAlreadyBackedUp: alreadyBackedUp,
		Bytes:                  len(chosenBytes),
		Mode:                   fmt.Sprintf("%04o", perm),
		Warnings:               warnings,
	}, nil
}
