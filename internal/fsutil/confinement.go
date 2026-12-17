package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// ResolveRootPath expands and symlink-resolves a path (even dangling symlinks or missing leaf).
func ResolveRootPath(raw string) (string, error) {
	exp, err := ExpandPath(raw)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(exp)
	if err != nil {
		return "", err
	}
	abs = ResolveSymlinksEvenDangling(abs)
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real), nil
	}
	if realParent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Clean(filepath.Join(realParent, filepath.Base(abs))), nil
	}
	return filepath.Clean(abs), nil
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
	cur := filepath.Clean(p)
	for hop := 0; hop < 16; hop++ {
		fi, err := os.Lstat(cur)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			break
		}
		link, err := os.Readlink(cur)
		if err != nil {
			break
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(cur), link)
		}
		cur = filepath.Clean(link)
	}
	return cur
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
			rootReal = filepath.Clean(rootAbs)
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
		cand := joined
		if fi, lerr := os.Lstat(joined); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			cand = ResolveSymlinksEvenDangling(joined)
		}
		if resolved, rerr := resolveDeepestExisting(cand); rerr == nil {
			targetReal = resolved
		} else {
			targetReal = cand
		}
	}
	if !IsUnderDir(rootReal, targetReal) {
		return "", fmt.Errorf("path %q escapes root %q", relPath, rootAbs)
	}
	return targetReal, nil
}

func resolveDeepestExisting(joined string) (string, error) {
	cur := filepath.Dir(joined)
	tail := []string{filepath.Base(joined)}
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
				tail[i], tail[j] = tail[j], tail[i]
			}
			return filepath.Clean(filepath.Join(append([]string{resolved}, tail...)...)), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("cannot resolve ancestor")
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
