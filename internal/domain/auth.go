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
	TargetScope             string                      `json:"target_scope,omitempty"`
	TargetRelPath           string                      `json:"target_rel_path,omitempty"`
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
		for _, v := range orderedFileEditVerbs {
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
		if srv != "" && sub != "" {
			return "mcp__" + srv + "__" + sub, inner, true
		}
		if sub != "" {
			return sub, inner, true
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
