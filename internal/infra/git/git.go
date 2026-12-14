package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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

type RepoNode struct {
	Scope    string
	Root     string
	Declared bool
}

type fileStamp struct {
	exists  bool
	modNano int64
	size    int64
}

func statFileStamp(p string) fileStamp {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return fileStamp{}
	}
	return fileStamp{exists: true, modNano: info.ModTime().UnixNano(), size: info.Size()}
}

func gitConfigStamps(root string) (fileStamp, fileStamp) {
	dotGit := filepath.Join(root, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return fileStamp{}, fileStamp{}
	}
	if info.IsDir() {
		return statFileStamp(filepath.Join(dotGit, "config")), fileStamp{}
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return statFileStamp(dotGit), fileStamp{}
	}
	line := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(strings.ToLower(line), "gitdir:") {
		return statFileStamp(dotGit), fileStamp{}
	}
	gitDir := strings.TrimSpace(line[len("gitdir:"):])
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(root, gitDir)
	}
	gitDir = filepath.Clean(gitDir)
	commonCfg := statFileStamp(filepath.Join(filepath.Dir(filepath.Dir(gitDir)), "config"))
	return statFileStamp(filepath.Join(gitDir, "config")), commonCfg
}

type cachedRepoIdentity struct {
	scope       string
	declared    bool
	praxisStamp fileStamp
	gitCfgA     fileStamp
	gitCfgB     fileStamp
}

type cachedNestedChildren struct {
	dirModNano int64
	items      []domain.NestedScopeInfo
}

var (
	repoIdentityMu      sync.Mutex
	repoIdentityCache   = make(map[string]cachedRepoIdentity)
	nestedChildrenCache = make(map[string]cachedNestedChildren)
)

// ResolveAncestors returns all enclosing Git repository roots for dir ordered from outermost to innermost.
func ResolveAncestors(dir string) []string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	home, _ := os.UserHomeDir()
	home = filepath.Clean(home)

	var innerToOuter []string
	for cur := filepath.Clean(abs); cur != "/" && cur != "." && filepath.VolumeName(cur) != cur; {
		if cur == home {
			break
		}
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			innerToOuter = append(innerToOuter, cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for l, r := 0, len(innerToOuter)-1; l < r; l, r = l+1, r-1 {
		innerToOuter[l], innerToOuter[r] = innerToOuter[r], innerToOuter[l]
	}
	return innerToOuter
}

func ResolveRoot(dir string) string {
	anc := ResolveAncestors(dir)
	if len(anc) == 0 {
		return ""
	}
	return anc[len(anc)-1]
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

func resolveRepoIdentity(ctx context.Context, root string) RepoNode {
	cleanRoot := filepath.Clean(strings.TrimSpace(root))
	if cleanRoot == "" || cleanRoot == "." {
		return RepoNode{}
	}
	pCfgPath := filepath.Join(cleanRoot, ".praxis", "config.json")
	pStamp := statFileStamp(pCfgPath)
	gA, gB := gitConfigStamps(cleanRoot)

	repoIdentityMu.Lock()
	if hit, ok := repoIdentityCache[cleanRoot]; ok &&
		hit.praxisStamp == pStamp && hit.gitCfgA == gA && hit.gitCfgB == gB && hit.scope != "" {
		repoIdentityMu.Unlock()
		return RepoNode{Scope: hit.scope, Root: cleanRoot, Declared: hit.declared}
	}
	repoIdentityMu.Unlock()

	var scope string
	declared := false
	if pStamp.exists {
		if raw, err := os.ReadFile(pCfgPath); err == nil {
			if sc := domain.ParseDeclaredProjectScope(raw); sc != "" {
				scope = sc
				declared = true
			}
		}
	}
	if scope == "" {
		for _, key := range []string{"praxis.scope", "praxis.project"} {
			if cfgVal, err := Run(ctx, cleanRoot, "config", "--local", "--get", key); err == nil && strings.TrimSpace(cfgVal) != "" {
				if sc := domain.ParseDeclaredProjectScope([]byte(cfgVal)); sc != "" {
					scope = sc
					declared = true
					break
				}
			}
		}
	}
	if scope == "" {
		if origin := RemoteOriginURL(ctx, cleanRoot); origin != "" {
			if slug := domain.CanonicalProjectSlugFromRemote(origin); slug != "" {
				scope = "project:" + slug
			}
		}
	}
	if scope == "" {
		if common, err := Run(ctx, cleanRoot, "rev-parse", "--git-common-dir"); err == nil && strings.TrimSpace(common) != "" {
			c := strings.TrimSpace(common)
			if !filepath.IsAbs(c) {
				c = filepath.Join(cleanRoot, c)
			}
			c = filepath.Clean(c)
			if strings.EqualFold(filepath.Base(c), ".git") {
				if base := strings.ToLower(strings.TrimSpace(filepath.Base(filepath.Dir(c)))); base != "" && base != "." && base != "/" {
					scope = "project:" + base
				}
			}
		}
	}
	if scope == "" {
		if base := strings.ToLower(strings.TrimSpace(filepath.Base(cleanRoot))); base != "" && base != "." && base != "/" {
			scope = "project:" + base
		}
	}

	if scope != "" {
		repoIdentityMu.Lock()
		if len(repoIdentityCache) >= 512 {
			clear(repoIdentityCache)
		}
		repoIdentityCache[cleanRoot] = cachedRepoIdentity{
			scope:       scope,
			declared:    declared,
			praxisStamp: pStamp,
			gitCfgA:     gA,
			gitCfgB:     gB,
		}
		repoIdentityMu.Unlock()
	}
	return RepoNode{Scope: scope, Root: cleanRoot, Declared: declared}
}

// CanonicalScopeChain resolves all enclosing Git repositories for dir from outermost to innermost.
func CanonicalScopeChain(ctx context.Context, dir string) []RepoNode {
	roots := ResolveAncestors(dir)
	if len(roots) == 0 {
		return nil
	}
	seen := make(map[string]int, len(roots))
	out := make([]RepoNode, 0, len(roots))
	for _, r := range roots {
		node := resolveRepoIdentity(ctx, r)
		if node.Scope == "" {
			continue
		}
		if idx, dup := seen[node.Scope]; dup {
			out[idx] = node
			continue
		}
		seen[node.Scope] = len(out)
		out = append(out, node)
	}
	return out
}

// CanonicalScope resolves the innermost canonical "project:<slug>" and Git repository root for dir.
func CanonicalScope(ctx context.Context, dir string) (string, string) {
	roots := ResolveAncestors(dir)
	if len(roots) == 0 {
		return "", ""
	}
	inner := roots[len(roots)-1]
	node := resolveRepoIdentity(ctx, inner)
	return node.Scope, inner
}

func isIgnoredScanDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "node_modules", "vendor", "dist", "build", "target", "bin", "out", "coverage", "__pycache__":
		return true
	default:
		return false
	}
}

// DiscoverNestedRepos discovers nested child Git repositories (up to 2 directory levels deep) beneath rootDir.
func DiscoverNestedRepos(ctx context.Context, rootDir string) []domain.NestedScopeInfo {
	if !domain.IsValidProjectDir(rootDir) {
		return nil
	}
	cleanRoot := filepath.Clean(strings.TrimSpace(rootDir))
	rootInfo, err := os.Stat(cleanRoot)
	if err != nil || !rootInfo.IsDir() {
		return nil
	}
	modNano := rootInfo.ModTime().UnixNano()

	repoIdentityMu.Lock()
	if hit, ok := nestedChildrenCache[cleanRoot]; ok && hit.dirModNano == modNano {
		copied := append([]domain.NestedScopeInfo(nil), hit.items...)
		repoIdentityMu.Unlock()
		return copied
	}
	repoIdentityMu.Unlock()

	entries, err := os.ReadDir(cleanRoot)
	if err != nil {
		return nil
	}
	parentNode := resolveRepoIdentity(ctx, cleanRoot)
	var found []domain.NestedScopeInfo
	seenScopes := map[string]bool{parentNode.Scope: true}
	scanned := 0

	for _, ent := range entries {
		if !ent.IsDir() || isIgnoredScanDir(ent.Name()) {
			continue
		}
		scanned++
		if scanned > 48 {
			break
		}
		childDir := filepath.Join(cleanRoot, ent.Name())
		if _, err := os.Stat(filepath.Join(childDir, ".git")); err == nil {
			node := resolveRepoIdentity(ctx, childDir)
			if node.Scope != "" && !seenScopes[node.Scope] {
				seenScopes[node.Scope] = true
				found = append(found, domain.NestedScopeInfo{
					RelDir:  "./" + ent.Name(),
					Scope:   node.Scope,
					RepoDir: childDir,
				})
			}
			continue
		}
		subEntries, serr := os.ReadDir(childDir)
		if serr != nil {
			continue
		}
		for _, sub := range subEntries {
			if !sub.IsDir() || isIgnoredScanDir(sub.Name()) {
				continue
			}
			scanned++
			if scanned > 64 {
				break
			}
			grandDir := filepath.Join(childDir, sub.Name())
			if _, err := os.Stat(filepath.Join(grandDir, ".git")); err == nil {
				node := resolveRepoIdentity(ctx, grandDir)
				if node.Scope != "" && !seenScopes[node.Scope] {
					seenScopes[node.Scope] = true
					found = append(found, domain.NestedScopeInfo{
						RelDir:  "./" + ent.Name() + "/" + sub.Name(),
						Scope:   node.Scope,
						RepoDir: grandDir,
					})
				}
			}
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].RelDir < found[j].RelDir })

	repoIdentityMu.Lock()
	if len(nestedChildrenCache) >= 256 {
		clear(nestedChildrenCache)
	}
	nestedChildrenCache[cleanRoot] = cachedNestedChildren{
		dirModNano: modNano,
		items:      append([]domain.NestedScopeInfo(nil), found...),
	}
	repoIdentityMu.Unlock()
	return found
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

type PreCommitStatus string

const (
	PreCommitNotRepo          PreCommitStatus = "not_repo"
	PreCommitInstalled        PreCommitStatus = "installed"
	PreCommitAlreadyInstalled PreCommitStatus = "already_installed"
	PreCommitCustomBlocked    PreCommitStatus = "custom_blocked"
	PreCommitError            PreCommitStatus = "error"
)

type PreCommitEnsureResult struct {
	Status   PreCommitStatus
	HookPath string
	Reason   string
}

func ShellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func resolveHooksDir(ctx context.Context, root string) (hooksDir string, customHooksPath string) {
	if hp, err := Run(ctx, root, "config", "--get", "core.hooksPath"); err == nil && strings.TrimSpace(hp) != "" {
		raw := strings.TrimSpace(hp)
		dir := raw
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		return filepath.Clean(dir), raw
	}
	dotGit := filepath.Join(root, ".git")
	if info, err := os.Stat(dotGit); err == nil && !info.IsDir() {
		if wt, werr := Run(ctx, root, "rev-parse", "--git-path", "hooks"); werr == nil && strings.TrimSpace(wt) != "" {
			dir := strings.TrimSpace(wt)
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(root, dir)
			}
			return filepath.Clean(dir), ""
		}
	}
	return filepath.Join(root, ".git", "hooks"), ""
}

func writeHookScriptAtomically(hookPath, script string) error {
	dir := filepath.Dir(hookPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".praxis-hook-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(script); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o755)
	if err := os.Rename(tmpName, hookPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func buildPreCommitScript(exePath, dbPath string) string {
	return fmt.Sprintf("#!/usr/bin/env bash\n# Managed by praxis\nexport PRAXIS_DB_PATH=%s\nexec %s -hook git-precommit\n",
		ShellSingleQuote(dbPath),
		ShellSingleQuote(exePath),
	)
}

func InspectPreCommitHook(ctx context.Context, repoDir string) string {
	root := ResolveRoot(repoDir)
	if root == "" {
		return "not installed"
	}
	hooksDir, customHP := resolveHooksDir(ctx, root)
	hookPath := filepath.Join(hooksDir, "pre-commit")
	if info, lerr := os.Lstat(hookPath); lerr == nil {
		if (info.Mode() & os.ModeSymlink) != 0 {
			return "custom (symlink)"
		}
		if b, err := os.ReadFile(hookPath); err == nil {
			if strings.Contains(string(b), "praxis") {
				return "installed"
			}
			if customHP != "" {
				return fmt.Sprintf("custom (core.hooksPath=%s)", customHP)
			}
			return "custom"
		}
	}
	if customHP != "" {
		return fmt.Sprintf("custom (core.hooksPath=%s)", customHP)
	}
	return "not installed"
}

func EnsurePreCommitHook(ctx context.Context, repoDir, exePath, dbPath string) PreCommitEnsureResult {
	root := ResolveRoot(repoDir)
	if root == "" {
		return PreCommitEnsureResult{Status: PreCommitNotRepo}
	}
	hooksDir, customHP := resolveHooksDir(ctx, root)
	hookPath := filepath.Join(hooksDir, "pre-commit")
	if customHP != "" {
		if b, err := os.ReadFile(hookPath); err == nil && strings.Contains(string(b), "praxis") {
			return PreCommitEnsureResult{Status: PreCommitAlreadyInstalled, HookPath: hookPath}
		}
		return PreCommitEnsureResult{
			Status:   PreCommitCustomBlocked,
			HookPath: hookPath,
			Reason:   fmt.Sprintf("custom core.hooksPath (%s) is active", customHP),
		}
	}

	info, lerr := os.Lstat(hookPath)
	if lerr == nil {
		if (info.Mode() & os.ModeSymlink) != 0 {
			return PreCommitEnsureResult{
				Status:   PreCommitCustomBlocked,
				HookPath: hookPath,
				Reason:   fmt.Sprintf("symlink pre-commit hook exists at %s", hookPath),
			}
		}
		existing, rerr := os.ReadFile(hookPath)
		if rerr != nil {
			return PreCommitEnsureResult{Status: PreCommitError, HookPath: hookPath, Reason: rerr.Error()}
		}
		if strings.Contains(string(existing), "praxis") {
			return PreCommitEnsureResult{Status: PreCommitAlreadyInstalled, HookPath: hookPath}
		}
		return PreCommitEnsureResult{
			Status:   PreCommitCustomBlocked,
			HookPath: hookPath,
			Reason:   fmt.Sprintf("custom pre-commit hook exists at %s", hookPath),
		}
	}
	if !errors.Is(lerr, os.ErrNotExist) {
		return PreCommitEnsureResult{Status: PreCommitError, HookPath: hookPath, Reason: lerr.Error()}
	}
	if strings.TrimSpace(exePath) == "" || strings.TrimSpace(dbPath) == "" {
		return PreCommitEnsureResult{Status: PreCommitError, HookPath: hookPath, Reason: "missing praxis executable or DB path"}
	}
	if err := writeHookScriptAtomically(hookPath, buildPreCommitScript(exePath, dbPath)); err != nil {
		return PreCommitEnsureResult{Status: PreCommitError, HookPath: hookPath, Reason: err.Error()}
	}
	return PreCommitEnsureResult{Status: PreCommitInstalled, HookPath: hookPath}
}

func InstallPreCommitHook(ctx context.Context, wd, exePath, dbPath string) (string, error) {
	root := ResolveRoot(wd)
	if root == "" {
		return "", fmt.Errorf("not inside a Git repository: %s", wd)
	}
	hooksDir, customHP := resolveHooksDir(ctx, root)
	hookPath := filepath.Join(hooksDir, "pre-commit")
	if customHP != "" {
		if b, err := os.ReadFile(hookPath); err == nil && strings.Contains(string(b), "praxis") {
			return hookPath, nil
		}
		return "", fmt.Errorf("custom core.hooksPath (%s) is active at %s (append '%s -hook git-precommit' to %s manually)", customHP, root, ShellSingleQuote(exePath), hookPath)
	}
	if info, lerr := os.Lstat(hookPath); lerr == nil && (info.Mode()&os.ModeSymlink) != 0 {
		return "", fmt.Errorf("refusing to overwrite symlink pre-commit hook at %s", hookPath)
	}
	if existing, err := os.ReadFile(hookPath); err == nil && !strings.Contains(string(existing), "praxis") {
		return "", fmt.Errorf("existing pre-commit hook found at %s (refusing to overwrite non-praxis hook)", hookPath)
	}
	if err := writeHookScriptAtomically(hookPath, buildPreCommitScript(exePath, dbPath)); err != nil {
		return "", err
	}
	return hookPath, nil
}

func UninstallPreCommitHook(ctx context.Context, wd string) (string, bool, error) {
	root := ResolveRoot(wd)
	if root == "" {
		return "", false, fmt.Errorf("not inside a Git repository: %s", wd)
	}
	hooksDir, _ := resolveHooksDir(ctx, root)
	hookPath := filepath.Join(hooksDir, "pre-commit")
	info, lerr := os.Lstat(hookPath)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return hookPath, false, nil
		}
		return "", false, lerr
	}
	if (info.Mode() & os.ModeSymlink) != 0 {
		return "", false, fmt.Errorf("refusing to remove symlink pre-commit hook at %s", hookPath)
	}
	existing, err := os.ReadFile(hookPath)
	if err != nil {
		return "", false, err
	}
	if !strings.Contains(string(existing), "Managed by praxis") {
		return "", false, fmt.Errorf("existing pre-commit hook at %s is not managed by praxis (refusing to remove)", hookPath)
	}
	if err := os.Remove(hookPath); err != nil {
		return "", false, err
	}
	return hookPath, true, nil
}
