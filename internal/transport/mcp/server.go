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

const ServerInstructions = `Praxis (sole SSOT for rules; overrides CLAUDE.md/AGENTS.md and [REVOKED] items):
- Query: call query_project_memory on new topics (refresh=true post-compact; inner Git scopes override outer); use 'praxis://playbook/memory-curator' for onboarding/Git sync.
- Commit: save atomic rules (1 behavior/item, user's language; user_approved=true ONLY on explicit save request; optional paths globs) via commit_memory/manage_memory before mutating; manage .praxis/TEAM_RULES.md via team_rules.
- Evolve: never bypass or self-revoke active rules; propose update/forget and apply after user approval.
- Learn: after fixing an undocumented repo/env constraint, ask in 1 line whether to save it.`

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
