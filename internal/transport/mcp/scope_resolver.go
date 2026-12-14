package mcp

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"praxis/internal/domain"
	"praxis/internal/infra/git"
)

func sessionIDFrom(ctx context.Context) string {
	if bm, ok := BridgeMetaFromContext(ctx); ok && bm.SessionID != "" {
		return bm.SessionID
	}
	if cs := server.ClientSessionFromContext(ctx); cs != nil && cs.SessionID() != "" && cs.SessionID() != "stdio" {
		return cs.SessionID()
	}
	return fmt.Sprintf("stdio-%d", os.Getpid())
}

type resolvedWorkspace struct {
	scope   string
	repoDir string
}

type ScopeResolver struct {
	srv   *server.MCPServer
	mu    sync.Mutex
	cache map[string][]resolvedWorkspace
}

func NewScopeResolver(srv *server.MCPServer) *ScopeResolver {
	return &ScopeResolver{
		srv:   srv,
		cache: make(map[string][]resolvedWorkspace),
	}
}

func hintScopeFor(hints map[string]string, keys ...string) string {
	if len(hints) == 0 {
		return ""
	}
	for _, k := range keys {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			continue
		}
		for _, cand := range []string{trimmed, strings.TrimRight(trimmed, "/\\")} {
			if sc, ok := hints[cand]; ok && strings.TrimSpace(sc) != "" {
				return domain.NormalizeScope(sc)
			}
		}
	}
	return ""
}

func resolveRootEntry(ctx context.Context, rawURI string, hints map[string]string, serverMode bool) (resolvedWorkspace, bool) {
	parsedScope, cleanPath := domain.ParseRootURI(rawURI)
	if sc := hintScopeFor(hints, rawURI, cleanPath); sc != "" {
		repoDir := ""
		if !serverMode && cleanPath != "" {
			repoDir = git.ResolveRoot(cleanPath)
		}
		return resolvedWorkspace{scope: sc, repoDir: repoDir}, true
	}
	if !serverMode && cleanPath != "" {
		if sc, root := git.CanonicalScope(ctx, cleanPath); sc != "" {
			return resolvedWorkspace{scope: sc, repoDir: root}, true
		}
	}
	if parsedScope == "" || (!serverMode && !domain.IsValidProjectDir(cleanPath)) {
		return resolvedWorkspace{}, false
	}
	repoDir := ""
	if !serverMode && cleanPath != "" {
		repoDir = git.ResolveRoot(cleanPath)
	}
	return resolvedWorkspace{scope: parsedScope, repoDir: repoDir}, true
}

func (r *ScopeResolver) sessionRoots(ctx context.Context) []resolvedWorkspace {
	serverMode := domain.IsServerMode(ctx)
	if bm, ok := BridgeMetaFromContext(ctx); ok && len(bm.Roots) > 0 {
		var roots []resolvedWorkspace
		seen := make(map[string]bool, len(bm.Roots))
		for _, uri := range bm.Roots {
			if ws, ok := resolveRootEntry(ctx, uri, bm.ScopeHints, serverMode); ok && !seen[ws.scope] {
				seen[ws.scope] = true
				roots = append(roots, ws)
			}
		}
		if len(roots) > 0 {
			return roots
		}
	}

	sid := domain.ScopedSessionID(ctx, sessionIDFrom(ctx))
	r.mu.Lock()
	cached, ok := r.cache[sid]
	r.mu.Unlock()
	if ok && len(cached) > 0 {
		return cached
	}

	if cs := server.ClientSessionFromContext(ctx); cs != nil && r.srv != nil {
		sci, hasInfo := cs.(server.SessionWithClientInfo)
		_, supportsRoots := cs.(server.SessionWithRoots)
		if hasInfo && supportsRoots && sci.GetClientCapabilities().Roots != nil {
			rctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			res, err := r.srv.RequestRoots(rctx, mcp.ListRootsRequest{})
			cancel()
			if err == nil && res != nil && len(res.Roots) > 0 {
				var hints map[string]string
				if bm, hasBM := BridgeMetaFromContext(ctx); hasBM {
					hints = bm.ScopeHints
				}
				var roots []resolvedWorkspace
				seen := make(map[string]bool, len(res.Roots))
				for _, root := range res.Roots {
					if ws, ok := resolveRootEntry(ctx, root.URI, hints, serverMode); ok && !seen[ws.scope] {
						seen[ws.scope] = true
						roots = append(roots, ws)
					}
				}
				if len(roots) > 0 {
					r.mu.Lock()
					if len(r.cache) >= 256 {
						clear(r.cache)
					}
					r.cache[sid] = roots
					r.mu.Unlock()
					return roots
				}
			}
		}
	}
	return nil
}

func effectiveWorkDir(ctx context.Context) string {
	if bm, ok := BridgeMetaFromContext(ctx); ok {
		return strings.TrimSpace(bm.Cwd)
	}
	if domain.IsServerMode(ctx) {
		return ""
	}
	wd, _ := os.Getwd()
	return wd
}

func (r *ScopeResolver) Resolve(ctx context.Context, explicitScope, explicitRepo string) (string, string) {
	serverMode := domain.IsServerMode(ctx)
	var hints map[string]string
	if bm, ok := BridgeMetaFromContext(ctx); ok {
		hints = bm.ScopeHints
	}
	wd := effectiveWorkDir(ctx)

	if s := strings.TrimSpace(explicitScope); s != "" {
		norm := domain.NormalizeScope(s)
		if serverMode {
			return norm, ""
		}
		repoDir := git.ResolveRoot(explicitRepo)
		if repoDir == "" && strings.HasPrefix(norm, "project:") {
			for _, ws := range r.sessionRoots(ctx) {
				if ws.scope == norm && ws.repoDir != "" {
					repoDir = ws.repoDir
					break
				}
			}
			if repoDir == "" && wd != "" {
				if sc, wdRoot := git.CanonicalScope(ctx, wd); sc == norm && wdRoot != "" {
					repoDir = wdRoot
				}
			}
		}
		return norm, repoDir
	}

	if explicitRepo := strings.TrimSpace(explicitRepo); explicitRepo != "" {
		if sc := hintScopeFor(hints, explicitRepo); sc != "" {
			if serverMode {
				return sc, ""
			}
			return sc, git.ResolveRoot(explicitRepo)
		}
		if serverMode {
			if base := strings.ToLower(domain.CanonicalPathBase(explicitRepo)); base != "" {
				return "project:" + base, ""
			}
		} else {
			if sc, repoDir := git.CanonicalScope(ctx, explicitRepo); sc != "" {
				return sc, repoDir
			}
			repoDir := git.ResolveRoot(explicitRepo)
			if repoDir != "" {
				if base := strings.ToLower(domain.CanonicalPathBase(repoDir)); base != "" {
					return "project:" + base, repoDir
				}
			}
		}
	}

	if roots := r.sessionRoots(ctx); len(roots) > 0 {
		if !serverMode && wd != "" {
			for _, rt := range roots {
				if rt.repoDir != "" && domain.RelPathWithinRoot(rt.repoDir, wd) != "" {
					if sc, wdRoot := git.CanonicalScope(ctx, wd); sc != "" && wdRoot != "" && wdRoot != rt.repoDir {
						return sc, wdRoot
					}
				}
			}
		}
		return roots[0].scope, roots[0].repoDir
	}
	if wd != "" {
		if sc := hintScopeFor(hints, wd); sc != "" {
			if serverMode {
				return sc, ""
			}
			return sc, git.ResolveRoot(wd)
		}
		if serverMode {
			if domain.IsValidProjectDir(wd) {
				if base := strings.ToLower(domain.CanonicalPathBase(wd)); base != "" {
					return "project:" + base, ""
				}
			}
		} else if os.Getenv("PRAXIS_SCOPE") == "" {
			if sc, repoDir := git.CanonicalScope(ctx, wd); sc != "" {
				return sc, repoDir
			}
			repoDir := git.ResolveRoot(wd)
			target := repoDir
			if target == "" && domain.IsValidProjectDir(wd) {
				target = wd
			}
			if target != "" {
				if base := strings.ToLower(domain.CanonicalPathBase(target)); base != "" {
					return "project:" + base, repoDir
				}
			}
		}
	}
	if _, hasBM := BridgeMetaFromContext(ctx); hasBM || serverMode {
		if env := strings.TrimSpace(os.Getenv("PRAXIS_DEFAULT_SCOPE")); env != "" {
			return domain.NormalizeScope(env), ""
		}
		return "personal", ""
	}
	return domain.DefaultScope(), ""
}

func (r *ScopeResolver) ResolveChain(ctx context.Context, explicitScope, explicitRepo string) ([]domain.ScopeLayer, string, string, map[string][]string, bool) {
	sc, repoDir := r.Resolve(ctx, explicitScope, explicitRepo)
	serverMode := domain.IsServerMode(ctx)
	if serverMode || !strings.HasPrefix(sc, "project:") {
		return []domain.ScopeLayer{{Scope: sc, Role: "target", RepoDir: repoDir}}, sc, repoDir, nil, false
	}

	wd := effectiveWorkDir(ctx)
	targetPath := strings.TrimSpace(explicitRepo)
	if targetPath == "" {
		targetPath = domain.FirstNonEmpty(wd, repoDir)
	}
	if strings.TrimSpace(explicitScope) != "" && strings.TrimSpace(explicitRepo) == "" {
		return nil, sc, repoDir, nil, false
	}

	nodes := git.CanonicalScopeChain(ctx, targetPath)
	if len(nodes) == 0 && repoDir != "" {
		nodes = git.CanonicalScopeChain(ctx, repoDir)
	}
	if len(nodes) == 0 {
		return []domain.ScopeLayer{{Scope: sc, Role: "target", RepoDir: repoDir}}, sc, repoDir, nil, false
	}

	layers := make([]domain.ScopeLayer, 0, len(nodes))
	activeRel := make(map[string][]string)
	hasSubPath := false
	for i, n := range nodes {
		rl := "ancestor"
		if i == 0 && len(nodes) > 1 {
			rl = "root"
		}
		if i == len(nodes)-1 {
			rl = "cwd"
			if strings.TrimSpace(explicitRepo) != "" {
				rl = "target"
			}
		}
		layers = append(layers, domain.ScopeLayer{Scope: n.Scope, Role: rl, RepoDir: n.Root})
		for _, cand := range []string{explicitRepo, wd, nodes[len(nodes)-1].Root} {
			if strings.TrimSpace(cand) == "" {
				continue
			}
			if rel := domain.RelPathWithinRoot(n.Root, cand); rel != "" {
				dup := false
				for _, prev := range activeRel[n.Scope] {
					if prev == rel {
						dup = true
						break
					}
				}
				if !dup {
					activeRel[n.Scope] = append(activeRel[n.Scope], rel)
					hasSubPath = true
				}
			}
		}
	}
	leaf := layers[len(layers)-1]
	return layers, leaf.Scope, leaf.RepoDir, activeRel, hasSubPath
}
