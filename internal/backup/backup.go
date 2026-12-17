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
	"strconv"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"golang.org/x/sys/unix"
)

var (
	ErrNotFound     = errors.New("backup not found")
	ErrInvalidInput = errors.New("invalid backup input")
)

type Store struct {
	Dir          string
	Keep         int
	MaxFileBytes int64
	Now          func() time.Time
	TouchFunc    func(path string) error // defaults to unix.UtimesNano(path, nil); injectable for tests
}

type Entry struct {
	Index    int         `json:"index"`
	SHA16    string      `json:"sha16"`
	ModTime  string      `json:"mtime"`
	Size     int64       `json:"size"`
	Mode     os.FileMode `json:"mode"`
	Filename string      `json:"filename"`
	Path     string      `json:"-"`
	modTime  time.Time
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

func (s *Store) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Store) touchNow(path string) error {
	if s != nil && s.TouchFunc != nil {
		return s.TouchFunc(path)
	}
	return unix.UtimesNano(path, nil)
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

func sha16Of(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func readCopy(e Entry) ([]byte, error) {
	data, _, err := fsutil.ReadRegularFile(e.Path, 0)
	if err != nil {
		return nil, fmt.Errorf("read backup copy %q: %w", e.Filename, err)
	}
	if got := sha16Of(data); got != e.SHA16 {
		return nil, fmt.Errorf("corrupted backup copy %q: sha256 prefix %s does not match filename %s", e.Filename, got, e.SHA16)
	}
	return data, nil
}

// listDesc returns content-addressed copies in bdir sorted newest-first by (mtime desc, name asc).
func (s *Store) listDesc(bdir string) ([]Entry, error) {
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
		if de.IsDir() || strings.HasPrefix(name, ".") || len(name) < 16 {
			continue
		}
		sha16, rest := name[:16], name[16:]
		if strings.Trim(sha16, "0123456789abcdef") != "" || (rest != "" && !strings.HasPrefix(rest, ".")) {
			continue
		}
		info, err := de.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		mt := info.ModTime().UTC()
		out = append(out, Entry{
			SHA16: sha16, ModTime: mt.Format(time.RFC3339Nano), Size: info.Size(),
			Mode: info.Mode().Perm(), Filename: name, Path: filepath.Join(bdir, name), modTime: mt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].modTime.Equal(out[j].modTime) {
			return out[i].modTime.After(out[j].modTime)
		}
		return out[i].Filename < out[j].Filename
	})
	for i := range out {
		out[i].Index = i + 1
	}
	return out, nil
}

// NewestSHA16 returns the sha16 of the newest backup copy for rootID:relPath, if any.
func (s *Store) NewestSHA16(rootID, relPath string) (string, bool) {
	if s == nil || strings.TrimSpace(s.Dir) == "" || s.Keep <= 0 {
		return "", false
	}
	bdir, err := s.targetDir(rootID, relPath)
	if err != nil {
		return "", false
	}
	entries, err := s.listDesc(bdir)
	if err != nil || len(entries) == 0 {
		return "", false
	}
	return entries[0].SHA16, true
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

func (s *Store) pruneDir(bdir string, keep int, retain map[string]bool) error {
	if keep <= 0 {
		return nil
	}
	entries, err := s.listDesc(bdir)
	if err != nil {
		return err
	}
	for i, remaining := len(entries)-1, len(entries); i >= 0 && remaining > keep; i-- {
		if retain[entries[i].Filename] {
			continue
		}
		if err := os.Remove(entries[i].Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("prune backup %q: %w", entries[i].Filename, err)
		}
		remaining--
	}
	return nil
}

// CaptureBytes publishes a content-addressed copy (<sha16><ext>) via temp+fsync+rename,
// performs zero writes when the newest copy already matches, bumps re-seen content without
// requiring file ownership, and prunes deterministically while retaining the current-content copy.
func (s *Store) CaptureBytes(rootID, relPath string, data []byte, mode os.FileMode) (bool, Entry, string, error) {
	if s == nil || strings.TrimSpace(s.Dir) == "" || s.Keep <= 0 || IsBinary(data) || (s.MaxFileBytes > 0 && int64(len(data)) > s.MaxFileBytes) {
		return false, Entry{}, "", nil
	}
	return s.captureInternal(rootID, relPath, data, mode, true)
}

func (s *Store) captureInternal(rootID, relPath string, data []byte, mode os.FileMode, doPrune bool) (bool, Entry, string, error) {
	bdir, err := s.targetDir(rootID, relPath)
	if err != nil {
		return false, Entry{}, "", err
	}
	rel := fsutil.CleanRelPathExact(relPath)
	sha16 := sha16Of(data)
	filename := sha16 + filepath.Ext(rel)
	final := filepath.Join(bdir, filename)
	perm := mode.Perm()
	if perm == 0 {
		perm = 0o644
	}

	existing, err := s.listDesc(bdir)
	if err != nil {
		return false, Entry{}, "", err
	}
	foundIdx := -1
	for i, e := range existing {
		if e.Filename == filename {
			foundIdx = i
			break
		}
	}

	var captured bool
	var chmodWarn string
	var finalMT time.Time
	needWrite := true

	// Check existing copy BEFORE creating any temp file (N8 zero-write fast-path + collision guard).
	if curBytes, curFI, rerr := fsutil.ReadRegularFile(final, 0); rerr == nil {
		if !bytes.Equal(curBytes, data) {
			return false, Entry{}, "", fmt.Errorf("backup hash collision for %s:%s (%s): existing content differs; refusing to overwrite", rootID, rel, filename)
		}
		if foundIdx == 0 {
			// Newest copy already matches data: zero temp writes, zero utimes!
			needWrite = false
			finalMT = curFI.ModTime().UTC()
		} else {
			// Matching copy exists but is not newest (A -> B -> A): bump without needing file ownership.
			if (s.Now == nil || s.TouchFunc != nil) && s.touchNow(final) == nil && s.Now == nil {
				if fi, serr := os.Stat(final); serr == nil && (len(existing) == 0 || fi.ModTime().After(existing[0].modTime)) {
					needWrite = false
					captured = true
					finalMT = fi.ModTime().UTC()
				}
			}
			// If touch failed (e.g. different owner / read-only file) or mtime didn't advance,
			// fall through to temp+fsync+rename (needs only dir write permission).
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return false, Entry{}, "", fmt.Errorf("verify existing backup %q: %w", filename, rerr)
	}

	if needWrite {
		var modTime time.Time
		now := s.now()
		if s.Now != nil || (len(existing) > 0 && !now.After(existing[0].modTime)) {
			if len(existing) > 0 && !now.After(existing[0].modTime) {
				now = existing[0].modTime.Add(time.Microsecond)
			}
			modTime = now
		}
		cw, werr := fsutil.AtomicWriteFileExactModeTime(final, data, perm, modTime)
		chmodWarn = cw
		if werr != nil {
			return false, Entry{}, chmodWarn, fmt.Errorf("write backup copy: %w", werr)
		}
		captured = true
		if !modTime.IsZero() {
			finalMT = modTime
		} else if fi, serr := os.Stat(final); serr == nil {
			finalMT = fi.ModTime().UTC()
		} else {
			finalMT = now
		}
	}

	ent := Entry{
		Index: 1, SHA16: sha16, ModTime: finalMT.Format(time.RFC3339Nano),
		Size: int64(len(data)), Mode: perm, Filename: filename, Path: final, modTime: finalMT,
	}
	if doPrune && s.Keep > 0 && (captured || len(existing) > s.Keep) {
		if perr := s.pruneDir(bdir, s.Keep, map[string]bool{filename: true}); perr != nil {
			return captured, ent, chmodWarn, perr
		}
	}
	return captured, ent, chmodWarn, nil
}

func (s *Store) History(rootID, relPath string) ([]Entry, error) {
	bdir, err := s.targetDir(rootID, relPath)
	if err != nil {
		return nil, err
	}
	return s.listDesc(bdir)
}

func selectEntry(entries []Entry, selector string) (Entry, []byte, error) {
	sel := strings.TrimSpace(selector)
	if strings.EqualFold(sel, "previous") {
		if len(entries) < 2 {
			return Entry{}, nil, fmt.Errorf("%w: no previous backup version", ErrNotFound)
		}
		data, err := readCopy(entries[1])
		return entries[1], data, err
	}
	if idx, err := strconv.Atoi(sel); err == nil && strconv.Itoa(idx) == sel && idx >= 1 && idx <= len(entries) {
		data, rerr := readCopy(entries[idx-1])
		return entries[idx-1], data, rerr
	}
	selL := strings.ToLower(sel)
	var matches []Entry
	for _, e := range entries {
		if e.Filename == sel || e.SHA16 == selL || (selL != "" && strings.HasPrefix(e.SHA16, selL)) {
			matches = append(matches, e)
		}
	}
	if len(matches) == 0 {
		return Entry{}, nil, fmt.Errorf("%w: no backup matching %q", ErrNotFound, selector)
	}
	if len(matches) > 1 {
		return Entry{}, nil, fmt.Errorf("%w: selector %q is ambiguous (%d versions match)", ErrInvalidInput, selector, len(matches))
	}
	data, err := readCopy(matches[0])
	return matches[0], data, err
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

// Restore reads and verifies the chosen copy first, unconditionally captures/bumps the current
// regular file, prunes with both {selected, current} retained, and atomically writes dstAbs.
func (s *Store) Restore(rootID, relPath, dstAbs, selector string) (RestoreResult, error) {
	rel := fsutil.CleanRelPathExact(relPath)
	bdir, err := s.targetDir(rootID, rel)
	if err != nil {
		return RestoreResult{}, err
	}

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

	entries, err := s.listDesc(bdir)
	if err != nil {
		return RestoreResult{}, err
	}
	if len(entries) == 0 {
		return RestoreResult{}, fmt.Errorf("%w: no backups for %s:%s", ErrNotFound, rootID, rel)
	}

	sel := strings.TrimSpace(selector)
	var chosen Entry
	var chosenBytes []byte
	if sel != "" && !strings.EqualFold(sel, "previous") {
		if chosen, chosenBytes, err = selectEntry(entries, sel); err != nil {
			return RestoreResult{}, err
		}
	} else if !hasCur {
		chosen = entries[0]
		if chosenBytes, err = readCopy(chosen); err != nil {
			return RestoreResult{}, err
		}
	} else {
		for _, e := range entries {
			eBytes, rerr := readCopy(e)
			if rerr != nil {
				return RestoreResult{}, rerr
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

	var captured *Entry
	var alreadyBackedUp bool
	var warnings []string
	retain := map[string]bool{chosen.Filename: true}
	if hasCur {
		ok, ent, chmodWarn, cerr := s.captureInternal(rootID, rel, curBytes, curMode, false)
		if chmodWarn != "" {
			warnings = append(warnings, chmodWarn)
		}
		if cerr != nil {
			return RestoreResult{}, fmt.Errorf("capture current file before restore (destination unchanged): %w", cerr)
		}
		retain[ent.Filename] = true
		if ok {
			captured = &ent
		} else {
			alreadyBackedUp = true
		}
	}
	if s.Keep > 0 {
		if perr := s.pruneDir(bdir, s.Keep, retain); perr != nil {
			return RestoreResult{}, fmt.Errorf("prune backups before restore (destination unchanged): %w", perr)
		}
	}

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
		TargetKey: rootID + ":" + rel, RestoredFrom: chosen,
		CapturedCurrent: captured, CurrentAlreadyBackedUp: alreadyBackedUp,
		Bytes: len(chosenBytes), Mode: fmt.Sprintf("%04o", perm), Warnings: warnings,
	}, nil
}
