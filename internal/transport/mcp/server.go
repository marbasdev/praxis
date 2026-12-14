package mcp

import (
	"context"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/server"

	"praxis/internal/modules/guardrail"
	"praxis/internal/modules/memory"
	"praxis/internal/modules/progress"
	"praxis/internal/modules/rulepack"
)

const ServerInstructions = `Praxis (sole SSOT for durable rules; supersedes static CLAUDE.md/AGENTS.md and [REVOKED] items):
- Query & Hierarchy: call query_project_memory on new topics (refresh=true after compaction; enclosing Git scopes load outer->inner and inner overrides outer on conflict); follow 'praxis://playbook/memory-curator' on onboarding/Git sync.
- Commit Atomically: save user decisions/approvals (1 behavior per candidate_facts item, user's language; set user_approved=true ONLY when user explicitly asked to save, optional paths globs) via commit_memory or manage_memory(list/update/move/rename_scope) before mutating; use team_rules instead of hand-editing .praxis/TEAM_RULES.md.
- Rule Evolution: never silently bypass or self-revoke active rules; if a #ID or team rule limits a better design, propose updating/forgetting it and apply after approval.
- Trial-and-Error: only after verifying a fix for an undocumented repo/env constraint (not typos), ask in 1 line at reply end whether to save it.`

type BridgeReqMeta struct {
	SessionID  string
	Cwd        string
	Roots      []string
	ScopeHints map[string]string
}

type bridgeMetaCtxKey struct{}

func WithBridgeMeta(ctx context.Context, m BridgeReqMeta) context.Context {
	return context.WithValue(ctx, bridgeMetaCtxKey{}, m)
}

func BridgeMetaFromContext(ctx context.Context) (BridgeReqMeta, bool) {
	if ctx != nil {
		if v, ok := ctx.Value(bridgeMetaCtxKey{}).(BridgeReqMeta); ok {
			return v, true
		}
	}
	return BridgeReqMeta{}, false
}

type Deps struct {
	Memory    *memory.Service
	Progress  *progress.Service
	Guardrail *guardrail.Service
	RulePack  *rulepack.Service
	Version   string
}

func NewServer(deps Deps) *server.MCPServer {
	ver := deps.Version
	if ver == "" {
		ver = "1.5.0"
	}
	if deps.Memory != nil && deps.RulePack == nil {
		deps.RulePack = rulepack.New(deps.Memory)
	}
	srv := server.NewMCPServer("praxis", ver,
		server.WithToolCapabilities(false),
		server.WithResourceCapabilities(false, false),
		server.WithPromptCapabilities(false),
		server.WithRoots(),
		server.WithInstructions(ServerInstructions),
	)
	resolver := NewScopeResolver(srv)
	RegisterResourcesAndPrompts(srv)
	RegisterTools(srv, deps, resolver)
	return srv
}

type bridgeSessionEntry struct {
	sess     *server.InProcessSession
	lastSeen time.Time
}

const (
	maxBridgeSessions = 256
	bridgeIdleTTL     = 6 * time.Hour
)

type SessionPool struct {
	srv      *server.MCPServer
	mu       sync.Mutex
	sessions map[string]*bridgeSessionEntry
}

func NewSessionPool(srv *server.MCPServer) *SessionPool {
	return &SessionPool{
		srv:      srv,
		sessions: make(map[string]*bridgeSessionEntry),
	}
}

func (p *SessionPool) GetOrCreate(sid string) *server.InProcessSession {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.sessions[sid]; ok {
		entry.lastSeen = now
		return entry.sess
	}
	if len(p.sessions) >= maxBridgeSessions {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range p.sessions {
			if now.Sub(v.lastSeen) > bridgeIdleTTL {
				p.srv.UnregisterSession(context.Background(), k)
				delete(p.sessions, k)
				continue
			}
			if oldestKey == "" || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
			}
		}
		if len(p.sessions) >= maxBridgeSessions && oldestKey != "" {
			p.srv.UnregisterSession(context.Background(), oldestKey)
			delete(p.sessions, oldestKey)
		}
	}
	s := server.NewInProcessSession(sid, nil)
	s.Initialize()
	_ = p.srv.RegisterSession(context.Background(), s)
	p.sessions[sid] = &bridgeSessionEntry{sess: s, lastSeen: now}
	return s
}

func ServeStdio(srv *server.MCPServer) error {
	return server.ServeStdio(srv)
}
