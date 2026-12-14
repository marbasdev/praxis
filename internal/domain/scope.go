package domain

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

type ChangeEvent struct {
	Seq    uint64
	Domain string
}

func MergeEventDomains(a, b string) string {
	da := strings.TrimSpace(a)
	db := strings.TrimSpace(b)
	if da == "" || da == "live" {
		return db
	}
	if db == "" || db == "live" || da == db {
		return da
	}
	return "all"
}

func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func Clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func FormatInt64IDList(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	seen := make(map[int64]bool, len(ids))
	var uniq []int64
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	sort.Slice(uniq, func(i, j int) bool { return uniq[i] < uniq[j] })
	parts := make([]string, len(uniq))
	for i, id := range uniq {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, " ")
}

func ParseInt64IDList(raw string) []int64 {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := make(map[int64]bool)
	var out []int64
	for _, tok := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ' ' || r == ',' || r == '#' || r == ';' || r == '\t'
	}) {
		if id, err := strconv.ParseInt(strings.TrimSpace(tok), 10, 64); err == nil && id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func hasWindowsDrivePrefix(p string) bool {
	return len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (len(p) == 2 || p[2] == '/' || p[2] == '\\')
}

func ParseRootURI(rawURI string) (scope, cleanPath string) {
	s := strings.TrimSpace(rawURI)
	if s == "" {
		return "", ""
	}
	u, err := url.Parse(s)
	p := s
	if err == nil && (u.Scheme == "file" || u.Scheme == "") && u.Path != "" {
		p = u.Path
	}
	if len(p) >= 3 && p[0] == '/' && hasWindowsDrivePrefix(p[1:]) {
		p = p[1:]
	}
	cleanPath = strings.TrimRight(p, "/\\")
	normPath := strings.ReplaceAll(cleanPath, "\\", "/")
	if len(normPath) == 2 && hasWindowsDrivePrefix(normPath) {
		return "", ""
	}
	base := strings.ToLower(strings.TrimSpace(path.Base(normPath)))
	if base == "" || base == "." || base == "/" {
		return "", ""
	}
	return "project:" + base, cleanPath
}

const DefaultPresetCategoriesJSON = `{"architecture":["engine","build","api","schema","workflow"],"convention":["style","naming","workflow"],"database":["schema","query","migration"],"diet":["allergy","food"],"preference":["documentation","communication","ui"],"security":["auth","oauth2","guard"],"testing":["unit","e2e"]}`

type presetCategoriesCtxKey struct{}

func WithPresetCategories(ctx context.Context, rawJSON string) context.Context {
	return context.WithValue(ctx, presetCategoriesCtxKey{}, rawJSON)
}

func PresetCategoriesFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(presetCategoriesCtxKey{}).(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return DefaultPresetCategoriesJSON
}

type accountCtxKey struct{}

func WithAccount(ctx context.Context, account string) context.Context {
	acc := NormalizeAccount(account)
	if acc == "" {
		return ctx
	}
	return context.WithValue(ctx, accountCtxKey{}, acc)
}

func AccountFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(accountCtxKey{}).(string); ok && strings.TrimSpace(v) != "" {
			return NormalizeAccount(v)
		}
	}
	return ""
}

type adminBypassCtxKey struct{}

func WithAdminBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, adminBypassCtxKey{}, true)
}

func IsAdminContext(ctx context.Context) bool {
	if ctx != nil {
		if v, ok := ctx.Value(adminBypassCtxKey{}).(bool); ok {
			return v
		}
	}
	return false
}

type progressSessionCtxKey struct{}

func WithSessionID(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, progressSessionCtxKey{}, strings.TrimSpace(sessionID))
}

func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(progressSessionCtxKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

type verifySourceCtxKey struct{}

func WithVerifySource(ctx context.Context, src string) context.Context {
	return context.WithValue(ctx, verifySourceCtxKey{}, strings.TrimSpace(src))
}

func VerifySourceFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(verifySourceCtxKey{}).(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return "mcp:verify_plan"
}

func NormalizeAccount(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "_")
	return s
}

func DefaultAccount() string {
	for _, k := range []string{"PRAXIS_ACCOUNT", "AGY_ACCOUNT", "USER", "USERNAME"} {
		if v := NormalizeAccount(os.Getenv(k)); v != "" {
			return v
		}
	}
	if u, err := user.Current(); err == nil && u != nil {
		if v := NormalizeAccount(u.Username); v != "" {
			return v
		}
	}
	return "default"
}

func SafeCwdScope() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	wd = filepath.Clean(wd)
	if wd == "/" || wd == "." {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.Clean(home) == wd {
		return ""
	}
	base := strings.ToLower(strings.TrimSpace(filepath.Base(wd)))
	if base == "" {
		return ""
	}
	return "project:" + base
}

func DefaultScope() string {
	if env := strings.TrimSpace(os.Getenv("PRAXIS_DEFAULT_SCOPE")); env != "" {
		return NormalizeScope(env)
	}
	if cwdScope := SafeCwdScope(); cwdScope != "" {
		return cwdScope
	}
	return "personal"
}

func NormalizeScope(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "":
		return DefaultScope()
	case "personal", "me", "private", "개인":
		return "personal"
	case "global", "common", "shared", "전역":
		return "global"
	}
	if strings.HasPrefix(s, "project:") {
		name := strings.TrimSpace(strings.TrimPrefix(s, "project:"))
		if name == "" {
			return DefaultScope()
		}
		return "project:" + name
	}
	return "project:" + s
}

func NormalizeCategoryForScope(scope, raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.Index(k, "/"); idx > 0 {
		k = strings.TrimSpace(k[:idx])
	}
	k = strings.ReplaceAll(k, " ", "_")
	if k != "" {
		return k
	}
	if NormalizeScope(scope) == "personal" {
		return "preference"
	}
	return "general"
}

func NormalizeSubCategory(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	k = strings.Trim(k, "/")
	k = strings.ReplaceAll(k, " ", "_")
	return k
}

func SplitCategoryAndSub(scope, rawCat, rawSub string) (string, string) {
	c := strings.TrimSpace(rawCat)
	sub := strings.TrimSpace(rawSub)
	if idx := strings.Index(c, "/"); idx > 0 {
		if sub == "" {
			sub = c[idx+1:]
		}
		c = c[:idx]
	}
	return NormalizeCategoryForScope(scope, c), NormalizeSubCategory(sub)
}

func NormalizeTags(_ string, raw []string) []string {
	seen := make(map[string]bool, len(raw))
	var out []string
	for _, t := range raw {
		k := strings.ToLower(strings.TrimSpace(t))
		k = strings.ReplaceAll(k, " ", "_")
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func IsCJKRune(r rune) bool {
	return unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Han, r)
}

func ContainsCJKRune(s string) bool {
	for _, r := range s {
		if IsCJKRune(r) {
			return true
		}
	}
	return false
}

func CanonicalPathBase(rawPath string) string {
	s := strings.TrimSpace(strings.ReplaceAll(rawPath, "\\", "/"))
	s = strings.TrimRight(s, "/")
	if s == "" || (len(s) == 2 && s[1] == ':') {
		return ""
	}
	b := path.Base(s)
	if b == "" || b == "." || b == "/" {
		return ""
	}
	return b
}

func CanonicalProjectSlugFromRemote(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ""
	}
	u = strings.TrimRight(u, "/")
	if !strings.Contains(u, "://") {
		if idx := strings.LastIndex(u, ":"); idx >= 0 && idx+1 < len(u) {
			u = u[idx+1:]
		}
	}
	base := CanonicalPathBase(u)
	base = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(base)), ".git")
	base = strings.ReplaceAll(base, " ", "-")
	return base
}

func sameCleanPath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func hasPathPrefix(target, dir string) bool {
	prefix := dir + string(filepath.Separator)
	if runtime.GOOS == "windows" {
		return len(target) >= len(prefix) && strings.EqualFold(target[:len(prefix)], prefix)
	}
	return strings.HasPrefix(target, prefix)
}

func isOutsideRel(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func IsValidProjectDir(dir string) bool {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return false
	}
	clean := filepath.Clean(trimmed)
	home, _ := os.UserHomeDir()
	return clean != "." && clean != filepath.Dir(clean) && filepath.VolumeName(clean) != clean && !sameCleanPath(clean, filepath.Clean(home))
}

func InferSiblingProjectRoot(targetAbs string, refRoots []string) (scope, rootDir string) {
	if targetAbs == "" {
		return "", ""
	}
	for _, ref := range refRoots {
		if !IsValidProjectDir(ref) {
			continue
		}
		cleanRef := filepath.Clean(strings.TrimSpace(ref))
		parent := filepath.Dir(cleanRef)
		if parent == "." || parent == cleanRef || parent == filepath.Dir(parent) || filepath.VolumeName(parent) == parent {
			continue
		}
		rel, err := filepath.Rel(parent, targetAbs)
		if err != nil || rel == "." || isOutsideRel(rel) {
			continue
		}
		slashed := filepath.ToSlash(rel)
		if !strings.Contains(slashed, "/") {
			continue
		}
		seg := strings.SplitN(slashed, "/", 2)[0]
		if base := strings.ToLower(CanonicalPathBase(seg)); base != "" {
			return "project:" + base, filepath.Join(parent, seg)
		}
	}
	return "", ""
}

func FormatScopedRelPath(filePath, rootDir, fallbackCwd string, forceRepoPrefix bool) string {
	if rootDir != "" && filepath.IsAbs(filePath) {
		cleanRoot := filepath.Clean(strings.TrimSpace(rootDir))
		if rel, err := filepath.Rel(cleanRoot, filePath); err == nil && rel != "." && !isOutsideRel(rel) {
			slashed := filepath.ToSlash(rel)
			needPrefix := forceRepoPrefix
			if !needPrefix && strings.TrimSpace(fallbackCwd) != "" {
				cleanCwd := filepath.Clean(strings.TrimSpace(fallbackCwd))
				if !sameCleanPath(cleanCwd, cleanRoot) && !hasPathPrefix(cleanCwd, cleanRoot) {
					needPrefix = true
				}
			}
			if needPrefix {
				if base := filepath.Base(cleanRoot); base != "" && base != "." && base != string(filepath.Separator) {
					return base + "/" + slashed
				}
			}
			return slashed
		}
	}
	if IsValidProjectDir(fallbackCwd) && filepath.IsAbs(filePath) {
		if rel, err := filepath.Rel(filepath.Clean(strings.TrimSpace(fallbackCwd)), filePath); err == nil && rel != "." && !isOutsideRel(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(filePath)
}

func EffectiveHookSessionKey(sessionID, agentID, transcriptPath string) string {
	sid := strings.TrimSpace(sessionID)
	aid := strings.TrimSpace(agentID)
	if aid == "" && strings.TrimSpace(transcriptPath) != "" {
		base := filepath.Base(strings.TrimSpace(transcriptPath))
		if strings.HasPrefix(base, "agent-") && strings.HasSuffix(base, ".jsonl") {
			aid = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(base, "agent-"), ".jsonl"))
		}
	}
	if aid == "" {
		return sid
	}
	if sid == "" {
		return "agent:" + aid
	}
	return sid + "#agent:" + aid
}

func sanitizeDeclaredProjectSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "project:")
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." || s == "global" || s == "personal" || s == "me" || s == "private" || s == "common" || s == "shared" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('-')
		default:
			return ""
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return ""
	}
	return "project:" + out
}

func ParseDeclaredProjectScope(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var cfg struct {
			Scope   string `json:"scope"`
			Project string `json:"project"`
		}
		if json.Unmarshal([]byte(trimmed), &cfg) != nil {
			return ""
		}
		return sanitizeDeclaredProjectSlug(FirstNonEmpty(cfg.Scope, cfg.Project))
	}
	return sanitizeDeclaredProjectSlug(trimmed)
}

func NormalizePathGlobs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	var out []string
	addOne := func(item string) {
		g := strings.TrimSpace(strings.ReplaceAll(item, "\\", "/"))
		for strings.HasPrefix(g, "./") {
			g = strings.TrimPrefix(g, "./")
		}
		g = strings.TrimLeft(g, "/")
		if strings.HasSuffix(g, "/") {
			g = strings.TrimRight(g, "/") + "/**"
		}
		if g == "" || g == "." {
			return
		}
		for _, seg := range strings.Split(g, "/") {
			if seg == ".." || seg == "" {
				return
			}
		}
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	for _, entry := range raw {
		for _, part := range strings.FieldsFunc(entry, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' }) {
			addOne(part)
		}
	}
	return out
}

func EncodePathGlobs(raw []string) string {
	norm := NormalizePathGlobs(raw)
	if len(norm) == 0 {
		return ""
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	return string(b)
}

func DecodePathGlobs(encoded string) []string {
	s := strings.TrimSpace(encoded)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "[") {
		var arr []string
		if json.Unmarshal([]byte(s), &arr) == nil {
			return NormalizePathGlobs(arr)
		}
	}
	return NormalizePathGlobs([]string{s})
}

func RelPathWithinRoot(rootDir, targetPath string) string {
	if !IsValidProjectDir(rootDir) || strings.TrimSpace(targetPath) == "" {
		return ""
	}
	cleanRoot := filepath.Clean(strings.TrimSpace(rootDir))
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == "." || isOutsideRel(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
}

func MatchPathGlobs(globs []string, activeRelPaths []string) bool {
	normGlobs := NormalizePathGlobs(globs)
	if len(normGlobs) == 0 {
		return true
	}
	var cleanPaths []string
	for _, raw := range activeRelPaths {
		p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		for strings.HasPrefix(p, "./") {
			p = strings.TrimPrefix(p, "./")
		}
		p = strings.Trim(p, "/")
		if p == "" || p == "." || strings.HasPrefix(p, "../") || p == ".." {
			continue
		}
		cleanPaths = append(cleanPaths, p)
	}
	if len(cleanPaths) == 0 {
		return false
	}
	for _, g := range normGlobs {
		hasWild := strings.ContainsAny(g, "*?[")
		patSegs := strings.Split(g, "/")
		for _, p := range cleanPaths {
			if !hasWild && (p == g || strings.HasPrefix(p, g+"/")) {
				return true
			}
			if matchGlobSegments(patSegs, strings.Split(p, "/")) {
				return true
			}
		}
	}
	return false
}

func matchGlobSegments(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchGlobSegments(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], segs[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		segs = segs[1:]
	}
	return len(segs) == 0
}
