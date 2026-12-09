package basekit

import (
	"embed"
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
}

// InstallResult summarizes files rendered by Install.
type InstallResult struct {
	OutDir  string   `json:"out_dir"`
	Version string   `json:"version"`
	Commit  string   `json:"commit"`
	DryRun  bool     `json:"dry_run,omitempty"`
	Files   []string `json:"files"`
}

// Render replaces all placeholders in raw and stamps version/commit headers
// on non-JSON files so upgrades remain traceable without manual merges.
func Render(relPath string, raw []byte, p InstallParams) []byte {
	workerSkillPath := filepath.Join(p.OutDir, "skills", "sidera-worker", "SKILL.md")
	maintSkillPath := filepath.Join(p.OutDir, "skills", "sidera-maintenance", "SKILL.md")
	policyFile := p.PolicyFile
	if strings.TrimSpace(policyFile) == "" {
		policyFile = filepath.Join(p.RootDir, "policy.yaml")
	}
	hashesFile := p.HashesFile
	if strings.TrimSpace(hashesFile) == "" {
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

	replacer := strings.NewReplacer(
		"{{ROOT_DIR}}", p.RootDir,
		"{{ROOT_ID}}", rootID,
		"{{SIDERA_BIN}}", sideraBin,
		"{{CONFIG_FILE}}", p.ConfigFile,
		"{{POLICY_FILE}}", policyFile,
		"{{WORKER_ACTOR}}", workerActor,
		"{{MAINTENANCE_ACTOR}}", maintActor,
		"{{HUMAN_ACTOR}}", humanActor,
		"{{HASHES_FILE}}", hashesFile,
		"{{WORKER_SKILL_PATH}}", workerSkillPath,
		"{{MAINTENANCE_SKILL_PATH}}", maintSkillPath,
		"{{SIDERA_VERSION}}", ver,
		"{{SIDERA_COMMIT}}", commit,
	)
	content := replacer.Replace(string(raw))

	// Stamp version + commit on installed text files (keep JSON strictly valid).
	ext := strings.ToLower(filepath.Ext(relPath))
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
func Install(p InstallParams) (InstallResult, error) {
	if strings.TrimSpace(p.OutDir) == "" {
		return InstallResult{}, fmt.Errorf("out directory is required")
	}
	if strings.TrimSpace(p.RootDir) == "" {
		return InstallResult{}, fmt.Errorf("root directory (--root-dir) is required")
	}
	if strings.TrimSpace(p.ConfigFile) == "" {
		return InstallResult{}, fmt.Errorf("config file (--config-file) is required")
	}

	var relPaths []string
	err := fs.WalkDir(Files, "files", func(path string, d fs.DirEntry, walkErr error) error {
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

	res := InstallResult{
		OutDir:  p.OutDir,
		Version: p.Version,
		Commit:  p.Commit,
		DryRun:  p.DryRun,
	}
	for _, rel := range relPaths {
		raw, err := Files.ReadFile("files/" + rel)
		if err != nil {
			return res, err
		}
		rendered := Render(rel, raw, p)
		dest := filepath.Join(p.OutDir, filepath.FromSlash(rel))
		if !p.DryRun {
			perm := os.FileMode(0o644)
			if strings.HasSuffix(rel, ".sh") {
				perm = 0o755
			}
			if err := fsutil.EnsureDir(filepath.Dir(dest), 0o755); err != nil {
				return res, err
			}
			if err := fsutil.AtomicWriteFile(dest, rendered, perm); err != nil {
				return res, err
			}
		}
		res.Files = append(res.Files, dest)
	}
	return res, nil
}
