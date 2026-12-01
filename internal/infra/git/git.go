package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"praxis/internal/domain"
)

var BaselineManifests = []string{
	"CONSTRAINTS.md", "README.md",
	"go.mod", "package.json", "pyproject.toml", "Cargo.toml",
	"pom.xml", "build.gradle", "Makefile", "Dockerfile",
	".golangci.yml", "tsconfig.json", ".github/workflows",
}

func Run(parent context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func ResolveRoot(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	home, _ := os.UserHomeDir()
	home = filepath.Clean(home)

	for cur := filepath.Clean(abs); cur != "/" && cur != "."; {
		if cur == home {
			return ""
		}
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func RemoteOriginURL(ctx context.Context, repoRoot string) string {
	if strings.TrimSpace(repoRoot) == "" {
		return ""
	}
	out, err := Run(ctx, repoRoot, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CanonicalScope resolves the canonical "project:<slug>" and Git repository root for dir.
// When dir is a git repository or worktree, origin remote name (or common-dir name) takes precedence
// over arbitrary local clone/worktree folder names so teammates share one canonical scope.
func CanonicalScope(ctx context.Context, dir string) (string, string) {
	root := ResolveRoot(dir)
	if root == "" {
		return "", ""
	}
	if origin := RemoteOriginURL(ctx, root); origin != "" {
		if slug := domain.CanonicalProjectSlugFromRemote(origin); slug != "" {
			return "project:" + slug, root
		}
	}
	if common, err := Run(ctx, root, "rev-parse", "--git-common-dir"); err == nil && strings.TrimSpace(common) != "" {
		c := strings.TrimSpace(common)
		if !filepath.IsAbs(c) {
			c = filepath.Join(root, c)
		}
		c = filepath.Clean(c)
		if strings.EqualFold(filepath.Base(c), ".git") {
			if base := strings.ToLower(strings.TrimSpace(filepath.Base(filepath.Dir(c)))); base != "" && base != "." && base != "/" {
				return "project:" + base, root
			}
		}
	}
	base := strings.ToLower(strings.TrimSpace(filepath.Base(root)))
	if base != "" && base != "." && base != "/" {
		return "project:" + base, root
	}
	return "", root
}

func FastHead(ctx context.Context, root string) string {
	raw, err := os.ReadFile(filepath.Join(root, ".git", "HEAD"))
	if err == nil {
		s := strings.TrimSpace(string(raw))
		if strings.HasPrefix(s, "ref:") {
			ref := strings.TrimSpace(strings.TrimPrefix(s, "ref:"))
			if refBytes, err := os.ReadFile(filepath.Join(root, ".git", filepath.FromSlash(ref))); err == nil {
				if h := strings.TrimSpace(string(refBytes)); len(h) >= 12 {
					return h[:12]
				}
			}
		} else if len(s) >= 12 {
			return s[:12]
		}
	}
	return RevParse(ctx, root, "HEAD")
}

func RevParse(ctx context.Context, root, rev string) string {
	sha, err := Run(ctx, root, "rev-parse", "--verify", "--short=12", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return sha
}

func DetectHeadLayout(root string) string {
	var found []string
	for _, rel := range BaselineManifests {
		if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
			found = append(found, rel)
		}
	}
	entries, _ := os.ReadDir(root)
	var dirs []string
	for _, ent := range entries {
		name := ent.Name()
		if !ent.IsDir() || strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "dist" || name == "build" || name == "target" {
			continue
		}
		dirs = append(dirs, name+"/")
		if len(dirs) >= 12 {
			break
		}
	}
	var parts []string
	if len(found) > 0 {
		parts = append(parts, "Manifests/Docs: "+strings.Join(found, ", "))
	}
	if len(dirs) > 0 {
		parts = append(parts, "Top Directories: "+strings.Join(dirs, ", "))
	}
	if len(parts) == 0 {
		return "(standard manifests not detected; inspect root files at HEAD)"
	}
	return strings.Join(parts, "\n")
}

func CollectPendingCommits(ctx context.Context, repoRoot, lastCommit string, maxInitial int, existingSHAs map[string]bool) (string, []domain.GitCommitBrief) {
	if repoRoot == "" {
		return "", nil
	}
	head := FastHead(ctx, repoRoot)
	if head == "" {
		return "", nil
	}

	var args []string
	if lastCommit != "" {
		if lastCommit == head || RevParse(ctx, repoRoot, lastCommit) == head {
			return head, nil
		}
		if _, err := Run(ctx, repoRoot, "merge-base", "--is-ancestor", lastCommit, "HEAD"); err == nil {
			args = []string{"log", "--reverse", "-n", "40", "--format=COMMIT\t%h\t%cs\t%s", "--name-only", lastCommit + "..HEAD"}
		} else {
			args = []string{"log", "--reverse", "-n", strconv.Itoa(maxInitial), "--format=COMMIT\t%h\t%cs\t%s", "--name-only"}
		}
	} else {
		args = []string{"log", "--reverse", "-n", strconv.Itoa(maxInitial), "--format=COMMIT\t%h\t%cs\t%s", "--name-only"}
	}

	out, err := Run(ctx, repoRoot, args...)
	if err != nil || strings.TrimSpace(out) == "" {
		return head, nil
	}

	var commits []domain.GitCommitBrief
	var cur *domain.GitCommitBrief
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "COMMIT\t") {
			if cur != nil {
				if len(cur.SHA) < 7 || !existingSHAs[cur.SHA[:7]] {
					commits = append(commits, *cur)
				}
			}
			parts := strings.SplitN(line, "\t", 4)
			if len(parts) >= 4 {
				cur = &domain.GitCommitBrief{
					SHA:     strings.TrimSpace(parts[1]),
					Date:    strings.TrimSpace(parts[2]),
					Subject: strings.TrimSpace(parts[3]),
				}
			} else {
				cur = nil
			}
			continue
		}
		if cur != nil && len(cur.Files) < 8 {
			cur.Files = append(cur.Files, line)
		}
	}
	if cur != nil && (len(cur.SHA) < 7 || !existingSHAs[cur.SHA[:7]]) {
		commits = append(commits, *cur)
	}
	return head, commits
}

func DirtyPaths(parent context.Context, repoDir string) ([]string, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "-c", "core.quotePath=false", "status", "--porcelain=v1", "-z", "-uall")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	raw, err := cmd.Output()
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	tokens := strings.Split(string(raw), "\x00")
	seen := make(map[string]bool, len(tokens))
	var out []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 || tok[2] != ' ' {
			continue
		}
		statusX := tok[0]
		add(tok[3:])
		if (statusX == 'R' || statusX == 'C') && i+1 < len(tokens) {
			i++
			add(tokens[i])
		}
	}
	return out, nil
}

func DiffFile(ctx context.Context, repoDir, filePath string) string {
	if strings.TrimSpace(repoDir) == "" || strings.TrimSpace(filePath) == "" {
		return ""
	}
	target := filePath
	if filepath.IsAbs(filePath) {
		if rel, err := filepath.Rel(repoDir, filePath); err == nil && !strings.HasPrefix(rel, "..") {
			target = rel
		}
	}
	if out, err := Run(ctx, repoDir, "-c", "core.quotePath=false", "diff", "HEAD", "--unified=0", "--no-color", "--no-ext-diff", "--", target); err == nil {
		return out
	}
	if out, err := Run(ctx, repoDir, "-c", "core.quotePath=false", "diff", "--unified=0", "--no-color", "--no-ext-diff", "--", target); err == nil {
		return out
	}
	return ""
}

type StagedFileDiff struct {
	Path   string
	Body   string
	Binary bool
}

func runWithTimeout(parent context.Context, timeout time.Duration, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func extractDiffSectionPath(section string) string {
	var headerLine, plusPath, minusPath, renameTo string
	for _, raw := range strings.Split(strings.ReplaceAll(section, "\r\n", "\n"), "\n") {
		switch {
		case headerLine == "" && strings.HasPrefix(raw, "diff --git "):
			headerLine = raw
		case strings.HasPrefix(raw, "+++ b/"):
			plusPath = strings.TrimSpace(strings.TrimPrefix(raw, "+++ b/"))
		case strings.HasPrefix(raw, "--- a/"):
			minusPath = strings.TrimSpace(strings.TrimPrefix(raw, "--- a/"))
		case strings.HasPrefix(raw, "rename to "):
			renameTo = strings.TrimSpace(strings.TrimPrefix(raw, "rename to "))
		case strings.HasPrefix(raw, "@@ "):
			goto done
		}
	}
done:
	if plusPath != "" {
		return plusPath
	}
	if renameTo != "" {
		return renameTo
	}
	if minusPath != "" {
		return minusPath
	}
	if idx := strings.LastIndex(headerLine, " b/"); idx >= 0 {
		return strings.TrimSpace(headerLine[idx+3:])
	}
	return ""
}

func StagedDiffFiles(ctx context.Context, repoDir string) ([]StagedFileDiff, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, nil
	}
	raw, err := runWithTimeout(ctx, 5*time.Second, repoDir,
		"-c", "core.quotePath=false", "diff", "--cached", "--unified=0", "--no-color", "--no-ext-diff")
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, err
	}
	return ParseUnifiedDiffFiles(raw), nil
}

func ParseUnifiedDiffFiles(raw string) []StagedFileDiff {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	var sections []string
	var cur []string
	for _, l := range lines {
		if strings.HasPrefix(l, "diff --git ") {
			if len(cur) > 0 {
				sections = append(sections, strings.Join(cur, "\n"))
			}
			cur = []string{l}
			continue
		}
		if len(cur) > 0 {
			cur = append(cur, l)
		}
	}
	if len(cur) > 0 {
		sections = append(sections, strings.Join(cur, "\n"))
	}

	out := make([]StagedFileDiff, 0, len(sections))
	for _, sec := range sections {
		path := extractDiffSectionPath(sec)
		if path == "" {
			continue
		}
		isBin := strings.Contains(sec, "\nBinary files ") || strings.Contains(sec, "\nGIT binary patch\n") || strings.HasSuffix(sec, "\nGIT binary patch")
		if isBin {
			out = append(out, StagedFileDiff{
				Path:   path,
				Body:   "(binary file staged)",
				Binary: true,
			})
			continue
		}
		body, _ := domain.CompactUnifiedDiffBody(sec)
		if body == "" {
			continue
		}
		out = append(out, StagedFileDiff{
			Path: path,
			Body: body,
		})
	}
	return out
}

func CleanCommitSubject(subject string) string {
	s := strings.TrimSpace(subject)
	if idx := strings.Index(s, ":"); idx > 0 && idx < 28 {
		if body := strings.TrimSpace(s[idx+1:]); len(body) >= 4 {
			return body
		}
	}
	return s
}
