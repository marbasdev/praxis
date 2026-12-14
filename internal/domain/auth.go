package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	RoleAdmin  = "admin"
	RoleMember = "member"

	DefaultServeAddr          = "0.0.0.0:18095"
	SessionCookieName         = "praxis_session"
	AccountsCookieName        = "praxis_accounts"
	MaxSwitcherAccounts       = 10
	DefaultSessionTTL         = 7 * 24 * time.Hour
	LangCookieName            = "praxis_lang"
	LangCookieMaxAge          = 365 * 24 * time.Hour
	AuthTokenPrefix           = "prx_"
	MaxRemoteRulePackDocBytes = 256 * 1024
)

type AuthPrincipal struct {
	Account       string
	Role          string
	TokenHint     string
	ServerMode    bool
	Authenticated bool
}

type authPrincipalCtxKey struct{}

func WithAuthPrincipal(ctx context.Context, p AuthPrincipal) context.Context {
	p.Account = NormalizeAccount(p.Account)
	if p.Role != "" {
		p.Role = NormalizeRole(p.Role)
	}
	return context.WithValue(ctx, authPrincipalCtxKey{}, p)
}

func AuthPrincipalFromContext(ctx context.Context) (AuthPrincipal, bool) {
	if ctx != nil {
		if v, ok := ctx.Value(authPrincipalCtxKey{}).(AuthPrincipal); ok {
			return v, true
		}
	}
	return AuthPrincipal{}, false
}

func IsServerMode(ctx context.Context) bool {
	p, ok := AuthPrincipalFromContext(ctx)
	return ok && p.ServerMode
}

func CanAccessAdminFeatures(ctx context.Context) bool {
	p, ok := AuthPrincipalFromContext(ctx)
	if !ok || !p.ServerMode {
		return true
	}
	return p.Authenticated && p.Role == RoleAdmin
}

// EffectivePrincipalAccount returns the verified account slug when running in authenticated server mode, or empty string otherwise.
func EffectivePrincipalAccount(ctx context.Context) string {
	p, ok := AuthPrincipalFromContext(ctx)
	if !ok || !p.ServerMode || !p.Authenticated {
		return ""
	}
	return p.Account
}

func IsUserPrivateScope(ctx context.Context, rawScope string) bool {
	norm := NormalizeScope(rawScope)
	return norm == "personal" || (IsServerMode(ctx) && norm == "global")
}

func CanModifyScope(ctx context.Context, rawScope string) error {
	p, ok := AuthPrincipalFromContext(ctx)
	if !ok || !p.ServerMode {
		return nil
	}
	if !p.Authenticated || p.Account == "" {
		return errors.New("authentication required")
	}
	return nil
}

func RequireAdmin(ctx context.Context) error {
	if CanAccessAdminFeatures(ctx) {
		return nil
	}
	p, ok := AuthPrincipalFromContext(ctx)
	if !ok || !p.Authenticated {
		return errors.New("authentication required")
	}
	return errors.New("permission denied: admin role required")
}

// ScopedSessionID namespaces rawSID by authenticated account in server mode so session caches,
// session_sent deltas, and turn_state rows cannot collide across teammates.
func ScopedSessionID(ctx context.Context, rawSID string) string {
	sid := strings.TrimSpace(rawSID)
	if sid == "" {
		return ""
	}
	p, ok := AuthPrincipalFromContext(ctx)
	if !ok || !p.ServerMode || p.Account == "" {
		return sid
	}
	prefix := "u:" + p.Account + ":"
	if strings.HasPrefix(sid, prefix) {
		return sid
	}
	return prefix + sid
}

func NormalizeRole(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), RoleAdmin) {
		return RoleAdmin
	}
	return RoleMember
}

func ValidateAccountName(raw string) (string, error) {
	acc := NormalizeAccount(raw)
	if acc == "" || len(acc) > 48 {
		return "", fmt.Errorf("account name must be 1..48 characters")
	}
	for i := 0; i < len(acc); i++ {
		c := acc[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isSep := c == '.' || c == '_' || c == '-'
		if !isLower && !isDigit && !isSep {
			return "", fmt.Errorf("invalid account character %q (allowed: a-z, 0-9, ., _, -)", c)
		}
		if i == 0 && isSep {
			return "", fmt.Errorf("account name must start with a letter or digit")
		}
	}
	return acc, nil
}

type UserAccount struct {
	Account    string `json:"account"`
	Role       string `json:"role"`
	TokenHint  string `json:"token_hint"`
	Active     bool   `json:"active"`
	CreatedAt  string `json:"created_at"`
	LastSeenAt string `json:"last_seen_at,omitempty"`
}

type UserTokenIssue struct {
	User       UserAccount `json:"user"`
	PlainToken string      `json:"token"`
}

type RemoteTargetConfig struct {
	URL     string `json:"url"`
	Token   string `json:"token"`
	Account string `json:"account,omitempty"`
	Role    string `json:"role,omitempty"`
}

type HookDiffSection struct {
	Scope string `json:"scope,omitempty"`
	Label string `json:"label"`
	Body  string `json:"body"`
}

// ClientHookContext carries client-resolved repository metadata, diffs, and local docs so remote servers
// never need filesystem access to the client's machine.
type ClientHookContext struct {
	CanonicalScopes         []string                    `json:"canonical_scopes,omitempty"`
	ScopeLayers             []ScopeLayer                `json:"scope_layers,omitempty"`
	TargetScope             string                      `json:"target_scope,omitempty"`
	TargetScopeLayers       []ScopeLayer                `json:"target_scope_layers,omitempty"`
	TargetRelPath           string                      `json:"target_rel_path,omitempty"`
	NestedSubScopes         []NestedScopeInfo           `json:"nested_sub_scopes,omitempty"`
	ActiveRelPaths          map[string][]string         `json:"active_rel_paths,omitempty"`
	RemoteManagedEdit       bool                        `json:"remote_managed_edit,omitempty"`
	TranscriptAssistantTail string                      `json:"transcript_assistant_tail,omitempty"`
	DiffSections            []HookDiffSection           `json:"diff_sections,omitempty"`
	StagedDiffs             []HookDiffSection           `json:"staged_diffs,omitempty"`
	GitHeadByScope          map[string]string           `json:"git_head_by_scope,omitempty"`
	GitCommitsByScope       map[string][]GitCommitBrief `json:"git_commits_by_scope,omitempty"`
	TeamRuleDocs            map[string]string           `json:"team_rule_docs,omitempty"`
}

type clientHookCtxKey struct{}

func WithClientHookContext(ctx context.Context, cc *ClientHookContext) context.Context {
	if cc == nil {
		return ctx
	}
	return context.WithValue(ctx, clientHookCtxKey{}, cc)
}

func ClientHookContextFromContext(ctx context.Context) (*ClientHookContext, bool) {
	if ctx != nil {
		if cc, ok := ctx.Value(clientHookCtxKey{}).(*ClientHookContext); ok && cc != nil {
			return cc, true
		}
	}
	return nil, false
}

// Ordered longest-first so suffix matching on flattened `mcp_<server>_<verb>` names
// resolves `batch_edit` before `edit` and `go_rename` before `rename` deterministically.
var orderedFileEditVerbs = []string{
	"multi_replace_file_content",
	"replace_file_content",
	"safe_delete_symbol",
	"apply_code_action",
	"fix_all_in_file",
	"rename_symbol",
	"inline_symbol",
	"write_to_file",
	"notebookedit",
	"edit_symbol",
	"move_symbol",
	"write_file",
	"batch_edit",
	"edit_file",
	"multiedit",
	"go_rename",
	"refactor",
	"rename",
	"write",
	"edit",
}

var canonicalFileEditVerbs = func() map[string]bool {
	m := make(map[string]bool, len(orderedFileEditVerbs))
	for _, v := range orderedFileEditVerbs {
		m[v] = true
	}
	return m
}()

var multiFileRefactorVerbs = map[string]bool{
	"refactor":           true,
	"rename":             true,
	"go_rename":          true,
	"batch_edit":         true,
	"edit_symbol":        true,
	"rename_symbol":      true,
	"move_symbol":        true,
	"safe_delete_symbol": true,
	"inline_symbol":      true,
	"apply_code_action":  true,
	"fix_all_in_file":    true,
}

var orderedExternalMCPVerbs = append([]string{
	"rename_memory",
	"store_memory",
	"edit_memory",
	"remember",
}, orderedFileEditVerbs...)

func isPraxisMCPTool(lower string) bool {
	return strings.HasPrefix(lower, "mcp__praxis__") ||
		strings.HasPrefix(lower, "mcp__praxis_mcp__") ||
		strings.HasPrefix(lower, "mcp__plugin_praxis_") ||
		strings.HasPrefix(lower, "mcp_praxis_")
}

func resolveToolVerb(name string) (verb string, isMCP bool) {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return "", false
	}
	if strings.HasPrefix(lower, "mcp__") {
		if idx := strings.LastIndex(lower, "__"); idx >= 5 && idx+2 < len(lower) {
			return lower[idx+2:], true
		}
		return lower, true
	}
	if strings.HasPrefix(lower, "mcp_") {
		for _, v := range orderedExternalMCPVerbs {
			if strings.HasSuffix(lower, "_"+v) && len(lower) > len("mcp__")+len(v) {
				return v, true
			}
		}
		return lower, true
	}
	return lower, false
}

func UnwrapToolCall(rawName string, rawArgs map[string]any) (toolName string, toolArgs map[string]any, isMCP bool) {
	trimmed := strings.TrimSpace(rawName)
	lower := strings.ToLower(trimmed)
	if lower == "call_mcp_tool" {
		srv := mapStrArg(rawArgs, "ServerName", "server_name", "serverName")
		sub := mapStrArg(rawArgs, "ToolName", "tool_name", "toolName")
		inner := mapObjArg(rawArgs, "Arguments", "arguments")
		if inner == nil {
			inner = rawArgs
		}
		if srv == "" {
			srv = "external"
		}
		if sub != "" {
			return "mcp__" + srv + "__" + sub, inner, true
		}
		return trimmed, inner, true
	}
	_, mcpPrefixed := resolveToolVerb(trimmed)
	return trimmed, rawArgs, mcpPrefixed
}

func IsFileEditTool(name string) bool {
	verb, _ := resolveToolVerb(name)
	return canonicalFileEditVerbs[verb]
}

func IsMultiFileRefactorTool(name string, toolIn map[string]any) bool {
	verb, isMCP := resolveToolVerb(name)
	if multiFileRefactorVerbs[verb] {
		return true
	}
	if isMCP && verb == "edit" {
		switch strings.ToLower(mapStrArg(toolIn, "operation")) {
		case "batch", "symbol", "apply_overlay", "scaffold", "docs", "wiki":
			return true
		}
	}
	return false
}

var allowedExternalSessionRememberOps = map[string]bool{
	"note":             true,
	"notebook":         true,
	"notebook_used":    true,
	"risk_ack":         true,
	"suppress_finding": true,
}

func IsExternalDurableMemoryWrite(name string, toolIn map[string]any) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if isPraxisMCPTool(lower) {
		return false
	}
	verb, isMCP := resolveToolVerb(lower)
	if !isMCP {
		return false
	}
	switch verb {
	case "store_memory", "edit_memory", "rename_memory":
		return true
	case "remember":
		op := strings.ToLower(mapStrArg(toolIn, "operation", "Operation"))
		if op == "" {
			if inner := mapObjArg(toolIn, "arguments", "Arguments"); inner != nil {
				op = strings.ToLower(mapStrArg(inner, "operation", "Operation"))
			}
		}
		return !allowedExternalSessionRememberOps[op]
	}
	return false
}

var readOnlyGortexFacades = map[string]bool{
	"explore":      true,
	"search":       true,
	"read":         true,
	"relations":    true,
	"trace":        true,
	"analyze":      true,
	"change":       true,
	"recall":       true,
	"workspace":    true,
	"response":     true,
	"capabilities": true,
}

func baseExecName(raw string) string {
	s := strings.Trim(strings.TrimSpace(raw), `"'( `)
	if idx := strings.LastIndexAny(s, `/\`); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.TrimSuffix(strings.ToLower(s), ".exe")
}

var gortexValueFlags = map[string]bool{
	"-o": true, "--out": true, "--output": true,
	"--arg": true, "--repo": true, "--project": true, "--config": true, "--format": true,
}

func ClassifyExternalGraphCLI(bin string, fields []string) (isReadOnly, isRepoMutate, isDurableMemWrite bool) {
	if baseExecName(bin) != "gortex" || len(fields) < 2 {
		return false, false, false
	}
	hasOutFlag := false
	hasDryFlag := false
	rememberOp := ""
	var pos []string
	for i := 1; i < len(fields); i++ {
		a := strings.Trim(fields[i], `"'`)
		if a == "" {
			continue
		}
		if a == "-o" || a == "--out" || a == "--output" ||
			strings.HasPrefix(a, "-o=") || strings.HasPrefix(a, "--out=") || strings.HasPrefix(a, "--output=") {
			hasOutFlag = true
		}
		if a == "--dry" || a == "--dry-run" {
			hasDryFlag = true
		}
		var argKV string
		if (a == "--arg") && i+1 < len(fields) {
			i++
			argKV = strings.Trim(fields[i], `"'`)
		} else if strings.HasPrefix(a, "--arg=") {
			argKV = strings.Trim(strings.TrimPrefix(a, "--arg="), `"'`)
		}
		if argKV != "" {
			if k, v, ok := strings.Cut(argKV, "="); ok {
				kl := strings.ToLower(strings.TrimSpace(k))
				vl := strings.ToLower(strings.Trim(strings.TrimSpace(v), `"'`))
				if kl == "dry_run" && vl == "true" {
					hasDryFlag = true
				}
				if kl == "operation" {
					rememberOp = vl
				}
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			if gortexValueFlags[a] && i+1 < len(fields) {
				i++
			}
			continue
		}
		pos = append(pos, strings.ToLower(strings.TrimSpace(a)))
	}
	if len(pos) == 0 {
		return false, false, false
	}
	sub := pos[0]
	switch sub {
	case "version", "savings", "doctor", "status":
		return !hasOutFlag, false, false
	case "daemon":
		if len(pos) >= 2 && pos[1] == "status" {
			return !hasOutFlag, false, false
		}
	case "memory":
		if len(pos) >= 2 {
			switch pos[1] {
			case "query", "surface":
				return !hasOutFlag, false, false
			case "store":
				return false, false, true
			}
		}
	case "call":
		if len(pos) < 2 {
			return false, false, false
		}
		opTool := pos[1]
		if readOnlyGortexFacades[opTool] {
			return !hasOutFlag, false, false
		}
		if canonicalFileEditVerbs[opTool] {
			return false, !hasDryFlag, false
		}
		switch opTool {
		case "store_memory", "edit_memory", "rename_memory":
			return false, false, true
		case "remember":
			return false, false, !allowedExternalSessionRememberOps[rememberOp]
		}
	}
	return false, false, false
}

func splitShellCommandSegments(raw string) [][]string {
	var segs [][]string
	var curTok strings.Builder
	var curSeg []string
	var quote byte
	escaped := false

	flushTok := func() {
		if curTok.Len() > 0 {
			curSeg = append(curSeg, curTok.String())
			curTok.Reset()
		}
	}
	flushSeg := func() {
		flushTok()
		if len(curSeg) > 0 {
			segs = append(segs, curSeg)
			curSeg = nil
		}
	}

	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if escaped {
			curTok.WriteByte(c)
			escaped = false
			continue
		}
		if quote != 0 {
			if c == '\\' && quote == '"' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			curTok.WriteByte(c)
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '\'', '"':
			quote = c
		case ' ', '\t', '\r':
			flushTok()
		case ';', '\n', '(', ')':
			flushSeg()
		case '&', '|':
			flushSeg()
			if i+1 < len(raw) && raw[i+1] == c {
				i++
			}
		default:
			curTok.WriteByte(c)
		}
	}
	flushSeg()
	return segs
}

func scanShellGraphSegments(toolIn map[string]any) (anyMutate, anyMemWrite bool) {
	raw := mapStrArg(toolIn, "command", "CommandLine")
	if raw == "" {
		return false, false
	}
	for _, fields := range splitShellCommandSegments(raw) {
		for len(fields) > 0 && (strings.Contains(fields[0], "=") || baseExecName(fields[0]) == "env") {
			fields = fields[1:]
		}
		if len(fields) == 0 {
			continue
		}
		_, isMut, isMem := ClassifyExternalGraphCLI(fields[0], fields)
		if isMut {
			anyMutate = true
		}
		if isMem {
			anyMemWrite = true
		}
	}
	return anyMutate, anyMemWrite
}

func HasShellRepoMutation(toolIn map[string]any) bool {
	mut, _ := scanShellGraphSegments(toolIn)
	return mut
}

func HasShellDurableMemoryWrite(toolIn map[string]any) bool {
	_, mem := scanShellGraphSegments(toolIn)
	return mem
}

func mapStrArg(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			s := strings.TrimSpace(v)
			if len(s) >= 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
				s = strings.TrimSpace(strings.Trim(s, `"`))
			}
			if s != "" {
				return s
			}
		}
	}
	return ""
}

func mapObjArg(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		switch v := m[k].(type) {
		case map[string]any:
			return v
		case string:
			var parsed map[string]any
			if json.Unmarshal([]byte(v), &parsed) == nil && parsed != nil {
				return parsed
			}
		}
	}
	return nil
}

func hasLowerFileExt(path string) bool {
	dot := strings.LastIndexByte(path, '.')
	if dot <= 0 || dot+1 >= len(path) {
		return false
	}
	ext := path[dot+1:]
	if len(ext) > 10 || strings.ContainsAny(ext, `/\`) {
		return false
	}
	return ext == strings.ToLower(ext)
}

func extractFileFromSymbolAnchor(raw string) string {
	idx := strings.Index(raw, "::")
	if idx <= 0 {
		return ""
	}
	prefix := strings.TrimSpace(raw[:idx])
	if prefix == "" || strings.ContainsAny(prefix, "\t\r\n") {
		return ""
	}
	if strings.ContainsAny(prefix, `/\`) || hasLowerFileExt(prefix) {
		return prefix
	}
	return ""
}

func collectTargetPaths(m map[string]any, out *[]string, seen map[string]bool) {
	const maxPaths = 32
	if len(m) == 0 || len(*out) >= maxPaths {
		return
	}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] || len(*out) >= maxPaths {
			return
		}
		seen[p] = true
		*out = append(*out, p)
	}
	for _, k := range []string{"file_path", "Path", "path", "file", "TargetFile", "target_file", "notebook_path"} {
		if s := mapStrArg(m, k); s != "" {
			add(s)
		}
	}
	for _, k := range []string{"symbol", "id"} {
		if anchor := extractFileFromSymbolAnchor(mapStrArg(m, k)); anchor != "" {
			add(anchor)
		}
	}
	for _, k := range []string{"symbols", "ids"} {
		if items, ok := m[k].([]any); ok {
			for _, it := range items {
				if s, ok := it.(string); ok {
					if anchor := extractFileFromSymbolAnchor(s); anchor != "" {
						add(anchor)
					}
				}
			}
		}
	}
	if target, ok := m["target"].(map[string]any); ok {
		collectTargetPaths(target, out, seen)
	}
	for _, k := range []string{"changes", "edits"} {
		if items, ok := m[k].([]any); ok {
			for _, it := range items {
				if child, ok := it.(map[string]any); ok {
					collectTargetPaths(child, out, seen)
				}
			}
		}
	}
}

func ExtractTargetFilePaths(toolIn map[string]any) []string {
	var out []string
	collectTargetPaths(toolIn, &out, make(map[string]bool))
	return out
}

func FormatTokenHint(plain string) string {
	p := strings.TrimSpace(plain)
	if len(p) <= 12 {
		if len(p) <= 4 {
			return "****"
		}
		return p[:4] + "..."
	}
	return p[:8] + "..." + p[len(p)-4:]
}
