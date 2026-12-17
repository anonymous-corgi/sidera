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
	TargetKey       string `json:"target_key"`
	RestoredFrom    Entry  `json:"restored_from"`
	CapturedCurrent *Entry `json:"captured_current,omitempty"`
	Bytes           int    `json:"bytes"`
	Mode            string `json:"mode"`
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
	rid, rel := strings.TrimSpace(rootID), fsutil.CleanRelPath(relPath)
	if rid == "" || strings.ContainsAny(rid, `/\`) || rid == "." || rid == ".." ||
		rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%w: invalid target %q:%q", ErrInvalidInput, rootID, relPath)
	}
	return fsutil.ConfinedPath(s.Dir, filepath.Join(rid, filepath.FromSlash(rel)), true)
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

func (s *Store) CaptureBytes(rootID, relPath string, data []byte, mode os.FileMode) (bool, Entry, error) {
	if s == nil || strings.TrimSpace(s.Dir) == "" || s.Keep <= 0 || IsBinary(data) || (s.MaxFileBytes > 0 && int64(len(data)) > s.MaxFileBytes) {
		return false, Entry{}, nil
	}
	bdir, err := s.targetDir(rootID, relPath)
	if err != nil {
		return false, Entry{}, err
	}
	sha8 := sha8Of(data)
	existing, err := s.listAsc(bdir)
	if err != nil {
		return false, Entry{}, err
	}
	prune := func() {
		if list, lerr := s.listAsc(bdir); lerr == nil && len(list) > s.Keep {
			for _, e := range list[:len(list)-s.Keep] {
				_ = os.Remove(e.Path)
			}
		}
	}
	if n := len(existing); n > 0 && existing[n-1].SHA8 == sha8 && existing[n-1].Size == int64(len(data)) {
		prune()
		return false, existing[n-1], nil
	}
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	if n := len(existing); n > 0 && !now.After(existing[n-1].parsedAt) {
		now = existing[n-1].parsedAt.Add(time.Microsecond)
	}
	ts := now.Format(tsLayout)
	filename := fmt.Sprintf("%s_%s%s", ts, sha8, filepath.Ext(fsutil.CleanRelPath(relPath)))
	dest, perm := filepath.Join(bdir, filename), mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	if err := fsutil.AtomicWriteFileExactMode(dest, data, perm); err != nil {
		return false, Entry{}, fmt.Errorf("write backup copy: %w", err)
	}
	prune()
	return true, Entry{Timestamp: ts, SHA8: sha8, Size: int64(len(data)), Mode: perm, Filename: filename, Path: dest, parsedAt: now}, nil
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

func selectEntry(entries []Entry, selector string) (Entry, error) {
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
		return Entry{}, fmt.Errorf("%w: no backup matching %q", ErrNotFound, selector)
	}
	for _, m := range matches[1:] {
		if m.SHA8 != matches[0].SHA8 {
			return Entry{}, fmt.Errorf("%w: selector %q is ambiguous", ErrInvalidInput, selector)
		}
	}
	return matches[0], nil
}

func (s *Store) Show(rootID, relPath, selector string) ([]byte, Entry, error) {
	if strings.TrimSpace(selector) == "" {
		return nil, Entry{}, fmt.Errorf("%w: version selector is required", ErrInvalidInput)
	}
	entries, err := s.History(rootID, relPath)
	if err != nil {
		return nil, Entry{}, err
	}
	chosen, err := selectEntry(entries, selector)
	if err != nil {
		return nil, Entry{}, err
	}
	data, err := os.ReadFile(chosen.Path)
	return data, chosen, err
}

func (s *Store) Restore(rootID, relPath, dstAbs, selector string) (RestoreResult, error) {
	var hasCur bool
	var curSHA8 string
	var captured *Entry
	if fi, err := os.Stat(dstAbs); err == nil && fi.Mode().IsRegular() {
		if data, rerr := os.ReadFile(dstAbs); rerr == nil {
			hasCur, curSHA8 = true, sha8Of(data)
			if ok, ent, cerr := s.CaptureBytes(rootID, relPath, data, fi.Mode().Perm()); cerr == nil && ok {
				captured = &ent
			}
		}
	}
	entries, err := s.History(rootID, relPath)
	if err != nil {
		return RestoreResult{}, err
	}
	if len(entries) == 0 {
		return RestoreResult{}, fmt.Errorf("%w: no backups for %s:%s", ErrNotFound, rootID, fsutil.CleanRelPath(relPath))
	}
	var chosen Entry
	switch {
	case strings.TrimSpace(selector) != "":
		if chosen, err = selectEntry(entries, selector); err != nil {
			return RestoreResult{}, err
		}
	case !hasCur:
		chosen = entries[0]
	default:
		for _, e := range entries {
			if e.SHA8 != curSHA8 {
				chosen = e
				break
			}
		}
		if chosen.Filename == "" {
			return RestoreResult{}, fmt.Errorf("%w: no previous distinct backup for %s:%s", ErrNotFound, rootID, fsutil.CleanRelPath(relPath))
		}
	}
	data, err := os.ReadFile(chosen.Path)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("read backup copy %q: %w", chosen.Filename, err)
	}
	perm := chosen.Mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	if err := fsutil.AtomicWriteFileExactMode(dstAbs, data, perm); err != nil {
		return RestoreResult{}, fmt.Errorf("restore %q: %w", dstAbs, err)
	}
	return RestoreResult{TargetKey: rootID + ":" + fsutil.CleanRelPath(relPath), RestoredFrom: chosen, CapturedCurrent: captured, Bytes: len(data), Mode: fmt.Sprintf("%04o", perm)}, nil
}
