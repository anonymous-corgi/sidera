package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// CleanRelPath normalizes a slash-separated relative path (trimming whitespace and leading "./").
func CleanRelPath(p string) string {
	return CleanRelPathExact(strings.TrimSpace(p))
}

// CleanRelPathExact normalizes slashes and leading "./" WITHOUT trimming filename whitespace.
func CleanRelPathExact(p string) string {
	if p == "" {
		return ""
	}
	s := filepath.ToSlash(p)
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	return filepath.ToSlash(filepath.Clean(s))
}

// ExpandPath expands leading "~/".
func ExpandPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if s == "~" || strings.HasPrefix(s, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
		s = filepath.Join(home, strings.TrimPrefix(s, "~"))
	}
	return filepath.Clean(s), nil
}

// ResolveRootPath expands and symlink-resolves a path component-by-component.
// Missing trailing components (ENOENT) and dangling symlinks resolve cleanly with err == nil.
// On non-ENOENT FS errors (e.g. EACCES, EIO, ENOTCONN, ELOOP), it returns the best-effort
// resolved path along with the non-nil error so callers know resolution is incomplete.
func ResolveRootPath(raw string) (string, error) {
	exp, err := ExpandPath(raw)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(exp)
	if err != nil {
		return "", err
	}
	return ResolvePathExact(abs)
}

// ResolvePathExact resolves symlinks on an absolute path without trimming whitespace.
// Returns (resolved, nil) when all existing components resolve (including missing tails
// under ENOENT), or (bestEffort, err) when a non-ENOENT FS error or symlink loop occurs.
func ResolvePathExact(abs string) (string, error) {
	if !filepath.IsAbs(abs) {
		var err error
		if abs, err = filepath.Abs(abs); err != nil {
			return "", err
		}
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real), nil
	}
	sep := string(os.PathSeparator)
	splitSegs := func(p string) []string { return strings.Split(strings.TrimPrefix(p, sep), sep) }
	cur, rem := sep, splitSegs(abs)
	for hops := 0; len(rem) > 0; {
		seg := rem[0]
		rem = rem[1:]
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, seg)
		fi, lerr := os.Lstat(next)
		if lerr != nil {
			best := filepath.Clean(filepath.Join(append([]string{next}, rem...)...))
			if errors.Is(lerr, os.ErrNotExist) {
				return best, nil
			}
			return best, lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > 40 {
				return "", syscall.ELOOP
			}
			link, rerr := os.Readlink(next)
			if rerr != nil {
				return filepath.Clean(filepath.Join(append([]string{next}, rem...)...)), rerr
			}
			if filepath.IsAbs(link) {
				cur = sep
			}
			rem = append(splitSegs(link), rem...)
			continue
		}
		cur = next
	}
	return filepath.Clean(cur), nil
}

// IsUnderDir reports whether target equals parent or lies beneath parent.
func IsUnderDir(parent, target string) bool {
	if strings.TrimSpace(parent) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(target))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// ResolveSymlinksEvenDangling follows symlink hops even if the leaf does not exist.
func ResolveSymlinksEvenDangling(p string) string {
	if rp, _ := ResolvePathExact(p); rp != "" {
		return rp
	}
	return filepath.Clean(p)
}

// ConfinedPath ensures relPath stays inside rootAbs after resolving symlinks.
// Preserves exact filename whitespace in relPath.
func ConfinedPath(rootAbs, relPath string, allowMissing bool) (string, error) {
	if relPath == "" || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("invalid rel_path %q", relPath)
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path traversal rejected: %q", relPath)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			rootReal, err = ResolvePathExact(rootAbs)
			if err != nil {
				return "", fmt.Errorf("resolve root %q: %w", rootAbs, err)
			}
		} else {
			return "", fmt.Errorf("resolve root %q: %w", rootAbs, err)
		}
	}
	rootReal = filepath.Clean(rootReal)
	joined := filepath.Join(rootReal, cleaned)

	targetReal, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if !allowMissing || !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		targetReal, err = ResolvePathExact(joined)
		if err != nil {
			return "", err
		}
	}
	if !IsUnderDir(rootReal, targetReal) {
		return "", fmt.Errorf("path %q escapes root %q", relPath, rootAbs)
	}
	return targetReal, nil
}
