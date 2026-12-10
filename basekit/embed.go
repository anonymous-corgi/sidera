package basekit

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
)

//go:embed all:files
var Files embed.FS

// InstallParams holds placeholder substitutions for installing Sidera's base
// rules, skills, policy template, and wiring snippets.
type InstallParams struct {
	OutDir           string
	RootDir          string
	RootID           string
	SideraBin        string
	ConfigFile       string
	PolicyFile       string
	WorkerActor      string
	MaintenanceActor string
	HumanActor       string
	HashesFile       string
	Version          string
	Commit           string
	DryRun           bool
	Force            bool
}

// InstallResult summarizes files rendered by Install.
type InstallResult struct {
	OutDir  string   `json:"out_dir"`
	Version string   `json:"version"`
	Commit  string   `json:"commit"`
	DryRun  bool     `json:"dry_run,omitempty"`
	Files   []string `json:"files"`
}

func jsonStringContent(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-1])
}

func resolvePathForContainment(p string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval), nil
	}
	// Resolve deepest existing ancestor symlink for paths not created yet.
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{eval}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
	return abs, nil
}

func pathIsInsideOrEqual(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// Render replaces all placeholders in raw and stamps version/commit headers
// on non-JSON files so upgrades remain traceable without manual merges.
// JSON files receive JSON-escaped values so quotes/backslashes never break JSON (#227).
func Render(relPath string, raw []byte, p InstallParams) []byte {
	workerSkillPath := filepath.Join(p.OutDir, "skills", "sidera-worker", "SKILL.md")
	maintSkillPath := filepath.Join(p.OutDir, "skills", "sidera-maintenance", "SKILL.md")
	policyFile := strings.TrimSpace(p.PolicyFile)
	if policyFile == "" {
		// #227: Default to the policy file actually installed by install-base.
		policyFile = filepath.Join(p.OutDir, "policies", "guardian-policy.yaml")
	}
	hashesFile := strings.TrimSpace(p.HashesFile)
	if hashesFile == "" {
		hashesFile = filepath.Join(p.OutDir, "sidera.sha256")
	}
	maintActor := strings.TrimSpace(p.MaintenanceActor)
	if maintActor == "" {
		maintActor = "guardian-agent"
	}
	humanActor := strings.TrimSpace(p.HumanActor)
	if humanActor == "" {
		humanActor = "human-admin"
	}
	workerActor := strings.TrimSpace(p.WorkerActor)
	if workerActor == "" {
		workerActor = "worker-1"
	}
	sideraBin := strings.TrimSpace(p.SideraBin)
	if sideraBin == "" {
		sideraBin = "sidera"
	}
	rootID := strings.TrimSpace(p.RootID)
	if rootID == "" {
		rootID = "kb"
	}
	ver := strings.TrimSpace(p.Version)
	if ver == "" {
		ver = "0.4.0"
	}
	commit := strings.TrimSpace(p.Commit)
	if commit == "" {
		commit = "unknown"
	}

	ext := strings.ToLower(filepath.Ext(relPath))
	encode := func(v string) string {
		if ext == ".json" {
			return jsonStringContent(v)
		}
		return v
	}

	replacer := strings.NewReplacer(
		"{{ROOT_DIR}}", encode(p.RootDir),
		"{{ROOT_ID}}", encode(rootID),
		"{{SIDERA_BIN}}", encode(sideraBin),
		"{{CONFIG_FILE}}", encode(p.ConfigFile),
		"{{POLICY_FILE}}", encode(policyFile),
		"{{WORKER_ACTOR}}", encode(workerActor),
		"{{MAINTENANCE_ACTOR}}", encode(maintActor),
		"{{HUMAN_ACTOR}}", encode(humanActor),
		"{{HASHES_FILE}}", encode(hashesFile),
		"{{WORKER_SKILL_PATH}}", encode(workerSkillPath),
		"{{MAINTENANCE_SKILL_PATH}}", encode(maintSkillPath),
		"{{SIDERA_VERSION}}", encode(ver),
		"{{SIDERA_COMMIT}}", encode(commit),
	)
	content := replacer.Replace(string(raw))

	// Stamp version + commit on installed text files (keep JSON strictly valid).
	switch ext {
	case ".md":
		if strings.HasPrefix(content, "---\n") {
			// Inject inside YAML frontmatter right after opening "---\n".
			stamp := fmt.Sprintf("sidera_version: %s\nsidera_commit: %s\n", ver, commit)
			content = "---\n" + stamp + strings.TrimPrefix(content, "---\n")
		} else {
			stamp := fmt.Sprintf("<!-- sidera_base version=%s commit=%s -->\n\n", ver, commit)
			content = stamp + content
		}
	case ".yaml", ".yml":
		stamp := fmt.Sprintf("# sidera_base version=%s commit=%s\n", ver, commit)
		content = stamp + content
	case ".sh":
		stamp := fmt.Sprintf("# sidera_base version=%s commit=%s\n", ver, commit)
		if strings.HasPrefix(content, "#!") {
			if idx := strings.IndexByte(content, '\n'); idx >= 0 {
				content = content[:idx+1] + stamp + content[idx+1:]
			}
		} else {
			content = stamp + content
		}
	}
	return []byte(content)
}

// Install renders all embedded base files into p.OutDir (or previews on DryRun).
// Refuses --out inside --root-dir and refuses overwriting existing modified
// files unless p.Force is true (#227).
func Install(p InstallParams) (InstallResult, error) {
	if strings.TrimSpace(p.OutDir) == "" {
		return InstallResult{}, fmt.Errorf("out directory (--out) is required")
	}
	if strings.TrimSpace(p.RootDir) == "" {
		return InstallResult{}, fmt.Errorf("root directory (--root-dir) is required")
	}
	if strings.TrimSpace(p.ConfigFile) == "" {
		return InstallResult{}, fmt.Errorf("config file (--config-file) is required")
	}

	outResolved, err := resolvePathForContainment(p.OutDir)
	if err != nil {
		return InstallResult{}, fmt.Errorf("resolve out directory: %w", err)
	}
	rootResolved, err := resolvePathForContainment(p.RootDir)
	if err != nil {
		return InstallResult{}, fmt.Errorf("resolve root directory: %w", err)
	}
	if pathIsInsideOrEqual(rootResolved, outResolved) {
		return InstallResult{}, fmt.Errorf("--out (%s) must not be inside or equal to --root-dir (%s); installing kit files inside the knowledge root causes Sidera to index them as documents and drift", p.OutDir, p.RootDir)
	}

	var relPaths []string
	err = fs.WalkDir(Files, "files", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, "files/")
		relPaths = append(relPaths, rel)
		return nil
	})
	if err != nil {
		return InstallResult{}, err
	}
	sort.Strings(relPaths)

	type renderedFile struct {
		rel  string
		dest string
		data []byte
	}
	items := make([]renderedFile, 0, len(relPaths))
	var conflicts []string
	for _, rel := range relPaths {
		raw, err := Files.ReadFile("files/" + rel)
		if err != nil {
			return InstallResult{}, err
		}
		rendered := Render(rel, raw, p)
		dest := filepath.Join(p.OutDir, filepath.FromSlash(rel))
		if !p.DryRun && !p.Force {
			if existing, rerr := os.ReadFile(dest); rerr == nil {
				if !bytes.Equal(existing, rendered) {
					conflicts = append(conflicts, dest)
				}
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return InstallResult{}, fmt.Errorf("read existing %q: %w", dest, rerr)
			}
		}
		items = append(items, renderedFile{rel: rel, dest: dest, data: rendered})
	}
	if len(conflicts) > 0 {
		return InstallResult{}, fmt.Errorf("refusing to overwrite %d existing modified file(s) without --force: %s", len(conflicts), strings.Join(conflicts, ", "))
	}

	res := InstallResult{
		OutDir:  p.OutDir,
		Version: p.Version,
		Commit:  p.Commit,
		DryRun:  p.DryRun,
	}
	for _, item := range items {
		if !p.DryRun {
			perm := os.FileMode(0o644)
			if strings.HasSuffix(item.rel, ".sh") {
				perm = 0o755
			}
			if err := fsutil.EnsureDir(filepath.Dir(item.dest), 0o755); err != nil {
				return res, err
			}
			if err := fsutil.AtomicWriteFile(item.dest, item.data, perm); err != nil {
				return res, err
			}
		}
		res.Files = append(res.Files, item.dest)
	}
	return res, nil
}
