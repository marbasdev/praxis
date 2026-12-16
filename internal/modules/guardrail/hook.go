package guardrail

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"praxis/internal/domain"
	"praxis/internal/infra/git"
	"praxis/internal/modules/memory"
)

type hookWorkspaceTarget struct {
	Scope          string
	RepoDir        string
	RootDir        string
	Layers         []domain.ScopeLayer
	ActiveRelPaths map[string][]string
	NestedChildren []domain.NestedScopeInfo
}

func chainLayersFromPath(ctx context.Context, rawPath, leafRole string) ([]domain.ScopeLayer, string, string) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return nil, "", ""
	}
	dir := p
	if info, err := os.Stat(p); err == nil && !info.IsDir() {
		dir = filepath.Dir(p)
	}
	nodes := git.CanonicalScopeChain(ctx, dir)
	if len(nodes) > 0 {
		layers := make([]domain.ScopeLayer, 0, len(nodes))
		for i, n := range nodes {
			rl := "ancestor"
			if i == 0 && len(nodes) > 1 {
				rl = "root"
			}
			if i == len(nodes)-1 {
				rl = leafRole
			}
			layers = append(layers, domain.ScopeLayer{Scope: n.Scope, Role: rl, RepoDir: n.Root})
		}
		leaf := nodes[len(nodes)-1]
		return layers, leaf.Scope, leaf.Root
	}
	if domain.IsValidProjectDir(dir) {
		base := strings.ToLower(domain.CanonicalPathBase(dir))
		if base != "" {
			sc := "project:" + base
			clean := filepath.Clean(dir)
			return []domain.ScopeLayer{{Scope: sc, Role: leafRole, RepoDir: ""}}, sc, clean
		}
	}
	return nil, "", ""
}

func scopeAndRepoFromPath(rawPath string) (string, string) {
	_, sc, repo := chainLayersFromPath(context.Background(), rawPath, "cwd")
	if sc != "" && git.ResolveRoot(repo) == "" {
		return sc, ""
	}
	return sc, repo
}

func computeActiveRelPaths(layers []domain.ScopeLayer, cwd string, targetPaths []string, fallbackBase string) map[string][]string {
	out := make(map[string][]string)
	addRel := func(sc, rootDir, cand string) {
		if rootDir == "" || strings.TrimSpace(cand) == "" {
			return
		}
		abs := cand
		if !filepath.IsAbs(abs) {
			base := domain.FirstNonEmpty(cwd, fallbackBase, rootDir)
			if base != "" {
				abs = filepath.Join(base, abs)
			}
		}
		rel := domain.RelPathWithinRoot(rootDir, abs)
		if rel == "" {
			return
		}
		for _, existing := range out[sc] {
			if existing == rel {
				return
			}
		}
		out[sc] = append(out[sc], rel)
	}

	for _, l := range layers {
		if l.RepoDir == "" {
			continue
		}
		sc := domain.NormalizeScope(l.Scope)
		addRel(sc, l.RepoDir, cwd)
		for _, tp := range targetPaths {
			addRel(sc, l.RepoDir, tp)
		}
		for _, other := range layers {
			if other.RepoDir != "" && other.RepoDir != l.RepoDir {
				addRel(sc, l.RepoDir, other.RepoDir)
			}
		}
	}
	return out
}

func mergeActiveRelPaths(base, extra map[string][]string) map[string][]string {
	if len(extra) == 0 {
		return base
	}
	out := make(map[string][]string, len(base)+len(extra))
	seenByScope := make(map[string]map[string]bool, len(base)+len(extra))
	addAll := func(src map[string][]string) {
		for rawSc, list := range src {
			sc := domain.NormalizeScope(rawSc)
			if seenByScope[sc] == nil {
				seenByScope[sc] = make(map[string]bool, len(list))
			}
			for _, p := range list {
				if p != "" && !seenByScope[sc][p] {
					seenByScope[sc][p] = true
					out[sc] = append(out[sc], p)
				}
			}
		}
	}
	addAll(base)
	addAll(extra)
	return out
}

func mergeSessionAndCurrentLayers(stored, current []domain.ScopeLayer) []domain.ScopeLayer {
	if len(stored) == 0 {
		return current
	}
	if len(current) == 0 {
		return stored
	}
	curByScope := make(map[string]domain.ScopeLayer, len(current))
	for _, c := range current {
		curByScope[domain.NormalizeScope(c.Scope)] = c
	}

	seen := make(map[string]bool, len(stored)+len(current))
	var anchors, mid, tail []domain.ScopeLayer

	for _, st := range stored {
		sc := domain.NormalizeScope(st.Scope)
		if cur, inCur := curByScope[sc]; inCur {
			seen[sc] = true
			rl := cur.Role
			if st.Role == "anchor" && len(current) > 1 && sc == domain.NormalizeScope(current[0].Scope) {
				rl = "root"
			}
			anchors = append(anchors, domain.ScopeLayer{
				Scope:   sc,
				Role:    rl,
				RepoDir: domain.FirstNonEmpty(cur.RepoDir, st.RepoDir),
			})
			continue
		}
		if st.Role == "anchor" {
			seen[sc] = true
			anchors = append(anchors, domain.ScopeLayer{Scope: sc, Role: "root", RepoDir: st.RepoDir})
		} else {
			tail = append(tail, domain.ScopeLayer{Scope: sc, Role: "touched", RepoDir: st.RepoDir})
		}
	}
	for _, cur := range current {
		sc := domain.NormalizeScope(cur.Scope)
		if !seen[sc] {
			seen[sc] = true
			mid = append(mid, cur)
		}
	}
	out := make([]domain.ScopeLayer, 0, len(anchors)+len(mid)+len(tail))
	out = append(out, anchors...)
	out = append(out, mid...)
	for _, tl := range tail {
		sc := domain.NormalizeScope(tl.Scope)
		if !seen[sc] {
			seen[sc] = true
			out = append(out, tl)
		}
	}
	return out
}

func resolveHookSessionID(ctx context.Context, ev NormalizedHookEvent, primaryScope string) string {
	raw := ev.SessionID
	if raw == "" {
		raw = "hook-session:" + primaryScope
	}
	return domain.ScopedSessionID(ctx, raw)
}

func (s *Service) resolveHookWorkspaces(ctx context.Context, ev NormalizedHookEvent, fallbackCwd string) ([]hookWorkspaceTarget, string) {
	cwd := domain.FirstNonEmpty(ev.Cwd, fallbackCwd)
	if cwd == "" && !domain.IsServerMode(ctx) {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	if ev.ClientCtx != nil && (len(ev.ClientCtx.ScopeLayers) > 0 || len(ev.ClientCtx.CanonicalScopes) > 0) {
		var targets []hookWorkspaceTarget
		if len(ev.ClientCtx.ScopeLayers) > 0 {
			var curChain []domain.ScopeLayer
			seen := make(map[string]bool)
			for _, l := range ev.ClientCtx.ScopeLayers {
				sc := domain.NormalizeScope(l.Scope)
				if sc == "" || seen[sc] {
					continue
				}
				seen[sc] = true
				curChain = append(curChain, domain.ScopeLayer{Scope: sc, Role: l.Role, RepoDir: l.RepoDir})
				if l.Role == "cwd" || l.Role == "workspace" || l.Role == "target" {
					targets = append(targets, hookWorkspaceTarget{
						Scope:          sc,
						Layers:         curChain,
						ActiveRelPaths: ev.ClientCtx.ActiveRelPaths,
						NestedChildren: ev.ClientCtx.NestedSubScopes,
					})
					curChain = nil
				}
			}
			if len(curChain) > 0 {
				leaf := curChain[len(curChain)-1]
				targets = append(targets, hookWorkspaceTarget{
					Scope:          leaf.Scope,
					Layers:         curChain,
					ActiveRelPaths: ev.ClientCtx.ActiveRelPaths,
					NestedChildren: ev.ClientCtx.NestedSubScopes,
				})
			}
		} else {
			seen := make(map[string]bool)
			defRole := "cwd"
			if len(ev.ClientCtx.CanonicalScopes) > 1 {
				defRole = "workspace"
			}
			for _, raw := range ev.ClientCtx.CanonicalScopes {
				sc := domain.NormalizeScope(raw)
				if sc != "" && !seen[sc] {
					seen[sc] = true
					targets = append(targets, hookWorkspaceTarget{
						Scope:  sc,
						Layers: []domain.ScopeLayer{{Scope: sc, Role: defRole}},
					})
				}
			}
		}
		if len(targets) > 0 {
			return targets, resolveHookSessionID(ctx, ev, targets[0].Scope)
		}
	}

	if ev.Scope != "" {
		sc := domain.NormalizeScope(ev.Scope)
		if len(ev.Raw.WorkspacePaths) > 0 {
			for _, wp := range ev.Raw.WorkspacePaths {
				layers, wsc, wroot := chainLayersFromPath(ctx, wp, "workspace")
				if wsc == sc {
					repo := git.ResolveRoot(wroot)
					sid := resolveHookSessionID(ctx, ev, sc)
					relPaths := computeActiveRelPaths(layers, cwd, ev.TargetPaths, wroot)
					if s != nil && s.mem != nil && ev.SessionID != "" && !domain.IsServerMode(ctx) &&
						!(ev.Phase == domain.HookPhaseSessionStart && !strings.EqualFold(strings.TrimSpace(ev.Source), "compact")) {
						relPaths = mergeActiveRelPaths(relPaths, s.mem.LoadSessionActivePaths(ctx, ev.SessionID))
					}
					return []hookWorkspaceTarget{{
						Scope:          sc,
						RepoDir:        repo,
						RootDir:        domain.FirstNonEmpty(repo, filepath.Clean(wp)),
						Layers:         layers,
						ActiveRelPaths: relPaths,
					}}, sid
				}
			}
			if cwd == "" {
				cwd = ev.Raw.WorkspacePaths[0]
			}
		}
		repo := git.ResolveRoot(cwd)
		root := repo
		if root == "" && cwd != "" && domain.IsValidProjectDir(cwd) {
			root = filepath.Clean(cwd)
		}
		var layers []domain.ScopeLayer
		if s != nil && s.mem != nil && strings.HasPrefix(sc, "project:") {
			layers = s.mem.ExpandProjectScopeChain(ctx, sc, repo)
		} else {
			layers = []domain.ScopeLayer{{Scope: sc, Role: "target", RepoDir: repo}}
		}
		sid := resolveHookSessionID(ctx, ev, sc)
		relPaths := computeActiveRelPaths(layers, cwd, ev.TargetPaths, root)
		if s != nil && s.mem != nil && ev.SessionID != "" && !domain.IsServerMode(ctx) &&
			!(ev.Phase == domain.HookPhaseSessionStart && !strings.EqualFold(strings.TrimSpace(ev.Source), "compact")) {
			relPaths = mergeActiveRelPaths(relPaths, s.mem.LoadSessionActivePaths(ctx, ev.SessionID))
		}
		return []hookWorkspaceTarget{{
			Scope:          sc,
			RepoDir:        repo,
			RootDir:        root,
			Layers:         layers,
			ActiveRelPaths: relPaths,
		}}, sid
	}

	var targets []hookWorkspaceTarget
	seenTree := make(map[string]int)
	addWorkspacePath := func(raw string, leafRole string) {
		layers, leafScope, leafRoot := chainLayersFromPath(ctx, raw, leafRole)
		if leafScope == "" || len(layers) == 0 {
			return
		}
		outerKey := layers[0].Scope
		if layers[0].RepoDir != "" {
			outerKey = filepath.Clean(layers[0].RepoDir)
		}
		repo := git.ResolveRoot(leafRoot)
		if idx, exists := seenTree[outerKey]; exists {
			merged := mergeSessionAndCurrentLayers(targets[idx].Layers, layers)
			targets[idx].Layers = merged
			targets[idx].Scope = leafScope
			if repo != "" {
				targets[idx].RepoDir = repo
			}
			if leafRoot != "" {
				targets[idx].RootDir = leafRoot
			}
			return
		}
		seenTree[outerKey] = len(targets)
		targets = append(targets, hookWorkspaceTarget{
			Scope:   leafScope,
			RepoDir: repo,
			RootDir: leafRoot,
			Layers:  layers,
		})
	}

	for _, wp := range ev.Raw.WorkspacePaths {
		addWorkspacePath(wp, "workspace")
	}
	if cwd != "" {
		if len(targets) == 0 {
			addWorkspacePath(cwd, "cwd")
		} else {
			cwdLayers, cwdLeaf, cwdRoot := chainLayersFromPath(ctx, cwd, "cwd")
			if len(cwdLayers) > 0 {
				outerKey := cwdLayers[0].Scope
				if cwdLayers[0].RepoDir != "" {
					outerKey = filepath.Clean(cwdLayers[0].RepoDir)
				}
				if idx, exists := seenTree[outerKey]; exists {
					targets[idx].Layers = mergeSessionAndCurrentLayers(targets[idx].Layers, cwdLayers)
					targets[idx].Scope = cwdLeaf
					if r := git.ResolveRoot(cwdRoot); r != "" {
						targets[idx].RepoDir = r
						targets[idx].RootDir = r
					}
				}
			}
		}
	}
	if len(targets) == 0 {
		def := domain.DefaultScope()
		targets = append(targets, hookWorkspaceTarget{
			Scope:  def,
			Layers: []domain.ScopeLayer{{Scope: def}},
		})
	}

	sid := resolveHookSessionID(ctx, ev, targets[0].Scope)

	if s != nil && s.mem != nil && ev.SessionID != "" && len(targets) == 1 && !domain.IsServerMode(ctx) {
		isFreshStart := ev.Phase == domain.HookPhaseSessionStart && !strings.EqualFold(strings.TrimSpace(ev.Source), "compact")
		if isFreshStart {
			s.mem.RecordSessionWorkspaceLayers(ctx, ev.SessionID, targets[0].Layers, true)
			if len(targets[0].Layers) == 1 && targets[0].Layers[0].RepoDir != "" {
				if children := git.DiscoverNestedRepos(ctx, targets[0].Layers[0].RepoDir); len(children) > 0 {
					targets[0].Layers[0].Role = "root"
					targets[0].NestedChildren = children
				}
			}
		} else {
			if ev.Phase == domain.HookPhaseSubagentStart && ev.ParentSessionID != "" && ev.ParentSessionID != ev.SessionID {
				parentLayers := s.mem.LoadSessionWorkspaceLayers(ctx, ev.ParentSessionID)
				var parentAnchors []domain.ScopeLayer
				for _, pl := range parentLayers {
					if pl.Role == "anchor" {
						parentAnchors = append(parentAnchors, pl)
					}
				}
				if len(parentAnchors) > 0 {
					s.mem.RecordSessionWorkspaceLayers(ctx, ev.SessionID, parentAnchors, true)
				}
			}
			stored := s.mem.LoadSessionWorkspaceLayers(ctx, ev.SessionID)
			if len(stored) > 0 {
				targets[0].Layers = mergeSessionAndCurrentLayers(stored, targets[0].Layers)
			}
			if ev.Phase == domain.HookPhaseTurn || ev.Phase == domain.HookPhaseSessionStart || ev.Phase == domain.HookPhaseSubagentStart {
				s.mem.RecordSessionWorkspaceLayers(ctx, ev.SessionID, targets[0].Layers, false)
			}
			if len(targets[0].Layers) > 0 && targets[0].Layers[0].RepoDir != "" {
				if children := git.DiscoverNestedRepos(ctx, targets[0].Layers[0].RepoDir); len(children) > 0 {
					if len(targets[0].Layers) == 1 {
						targets[0].Layers[0].Role = "root"
					}
					targets[0].NestedChildren = children
				}
			}
		}
	}

	var storedActivePaths map[string][]string
	if s != nil && s.mem != nil && ev.SessionID != "" && !domain.IsServerMode(ctx) &&
		!(ev.Phase == domain.HookPhaseSessionStart && !strings.EqualFold(strings.TrimSpace(ev.Source), "compact")) {
		storedActivePaths = s.mem.LoadSessionActivePaths(ctx, ev.SessionID)
	}
	for i := range targets {
		targets[i].ActiveRelPaths = mergeActiveRelPaths(
			computeActiveRelPaths(targets[i].Layers, cwd, ev.TargetPaths, targets[i].RootDir),
			storedActivePaths,
		)
	}
	return targets, sid
}

func (s *Service) resolveGuardrailTarget(ctx context.Context, ev NormalizedHookEvent, targets []hookWorkspaceTarget, fallbackCwd string) hookWorkspaceTarget {
	if ev.ClientCtx != nil && strings.TrimSpace(ev.ClientCtx.TargetScope) != "" {
		sc := domain.NormalizeScope(ev.ClientCtx.TargetScope)
		layers := ev.ClientCtx.TargetScopeLayers
		if len(layers) == 0 {
			layers = []domain.ScopeLayer{{Scope: sc, Role: "target"}}
		}
		return hookWorkspaceTarget{
			Scope:          sc,
			Layers:         layers,
			ActiveRelPaths: ev.ClientCtx.ActiveRelPaths,
		}
	}
	fallback := targets[0]
	cwd := domain.FirstNonEmpty(ev.Cwd, fallbackCwd)
	cleanTool := resolveCanonicalToolPath(ev.TargetPath, domain.FirstNonEmpty(fallback.RootDir, fallback.RepoDir), cwd)
	if cleanTool == "" {
		return fallback
	}
	allPaths := append([]string{cleanTool}, ev.TargetPaths...)
	if ev.Scope != "" {
		fbRoot := domain.FirstNonEmpty(fallback.RootDir, fallback.RepoDir)
		if fbRoot == "" {
			return fallback
		}
		cleanFB := filepath.Clean(fbRoot)
		if cleanTool == cleanFB || strings.HasPrefix(cleanTool, cleanFB+string(filepath.Separator)) {
			fallback.ActiveRelPaths = computeActiveRelPaths(fallback.Layers, cwd, allPaths, fbRoot)
			return fallback
		}
	}
	if layers, sc, repo := chainLayersFromPath(ctx, filepath.Dir(cleanTool), "target"); sc != "" && git.ResolveRoot(repo) != "" {
		return hookWorkspaceTarget{
			Scope:          sc,
			RepoDir:        repo,
			RootDir:        repo,
			Layers:         layers,
			ActiveRelPaths: computeActiveRelPaths(layers, cwd, allPaths, repo),
		}
	}

	type refEntry struct {
		dir    string
		preset *hookWorkspaceTarget
	}
	var refRoots []refEntry
	var refDirs []string
	seenRef := make(map[string]bool)
	addRef := func(raw string, preset *hookWorkspaceTarget) {
		if !domain.IsValidProjectDir(raw) {
			return
		}
		c := filepath.Clean(strings.TrimSpace(raw))
		if !seenRef[c] {
			seenRef[c] = true
			refRoots = append(refRoots, refEntry{dir: c, preset: preset})
			refDirs = append(refDirs, c)
		}
	}
	for i := range targets {
		t := targets[i]
		addRef(domain.FirstNonEmpty(t.RootDir, t.RepoDir), &t)
	}
	for _, wp := range ev.Raw.WorkspacePaths {
		addRef(wp, nil)
	}
	addRef(cwd, nil)

	for _, entry := range refRoots {
		cleanWP := entry.dir
		if cleanTool == cleanWP || strings.HasPrefix(cleanTool, cleanWP+string(filepath.Separator)) {
			if entry.preset != nil && entry.preset.Scope != "" {
				cp := *entry.preset
				cp.ActiveRelPaths = computeActiveRelPaths(cp.Layers, cwd, allPaths, cleanWP)
				return cp
			}
			if layers, sc, root := chainLayersFromPath(ctx, cleanWP, "target"); sc != "" {
				repo := git.ResolveRoot(root)
				return hookWorkspaceTarget{
					Scope:          sc,
					RepoDir:        repo,
					RootDir:        domain.FirstNonEmpty(repo, cleanWP),
					Layers:         layers,
					ActiveRelPaths: computeActiveRelPaths(layers, cwd, allPaths, cleanWP),
				}
			}
		}
	}

	if sibScope, sibRoot := domain.InferSiblingProjectRoot(cleanTool, refDirs); sibScope != "" {
		layers := []domain.ScopeLayer{{Scope: sibScope, Role: "target", RepoDir: git.ResolveRoot(sibRoot)}}
		return hookWorkspaceTarget{
			Scope:          sibScope,
			RootDir:        sibRoot,
			Layers:         layers,
			ActiveRelPaths: computeActiveRelPaths(layers, cwd, allPaths, sibRoot),
		}
	}
	fallback.ActiveRelPaths = computeActiveRelPaths(fallback.Layers, cwd, allPaths, fallback.RootDir)
	return fallback
}

type teamRuleDocIngester interface {
	IngestTeamRuleDoc(ctx context.Context, rawScope, rawMarkdown string) error
}

func (s *Service) ExecuteHook(ctx context.Context, mode string, rawStdin []byte, fallbackCwd string) (string, int, error) {
	ev := decodeHookEvent(mode, rawStdin)
	if !ev.Valid {
		return "{}", 0, nil
	}
	if ev.ClientCtx == nil {
		if cc, ok := domain.ClientHookContextFromContext(ctx); ok {
			ev.ClientCtx = cc
		}
	}
	if ev.Account != "" && !domain.IsServerMode(ctx) {
		ctx = domain.WithAccount(ctx, ev.Account)
	}
	if ev.ClientCtx != nil && len(ev.ClientCtx.TeamRuleDocs) > 0 && s.rp != nil {
		if ing, ok := s.rp.(teamRuleDocIngester); ok {
			for sc, md := range ev.ClientCtx.TeamRuleDocs {
				_ = ing.IngestTeamRuleDoc(ctx, sc, md)
			}
		}
	}
	targets, sid := s.resolveHookWorkspaces(ctx, ev, fallbackCwd)
	codec := codecForAgent(ev.Agent)

	switch ev.Phase {
	case domain.HookPhaseSessionStart, domain.HookPhaseSubagentStart, domain.HookPhaseTurn:
		return s.runContextHook(ctx, ev, codec, targets, sid)
	case domain.HookPhasePreTool, domain.HookPhasePreCommit:
		target := s.resolveGuardrailTarget(ctx, ev, targets, fallbackCwd)
		return s.runGuardrailHook(ctx, ev, codec, target, sid)
	case domain.HookPhaseStop, domain.HookPhaseSubagentStop:
		return s.runStopHook(ctx, ev, codec, sid, fallbackCwd)
	case domain.HookPhaseSessionEnd:
		return codec.FormatEmpty()
	case domain.HookPhaseCompact:
		if ev.SessionID != "" {
			s.mem.RecordPostCompact(ctx, ev.SessionID, ev.Raw.CompactSummary, ev.Transcript)
		}
		return codec.FormatEmpty()
	default:
		return "{}", 0, nil
	}
}

func buildTargetsStateSig(targets []hookWorkspaceTarget, includePaths bool) string {
	var sb strings.Builder
	for i, t := range targets {
		if i > 0 {
			sb.WriteByte('|')
		}
		layers := t.Layers
		if len(layers) == 0 {
			layers = []domain.ScopeLayer{{Scope: t.Scope, RepoDir: t.RepoDir}}
		}
		for j, l := range layers {
			if j > 0 {
				sb.WriteByte('>')
			}
			sb.WriteString(l.Scope)
			if l.RepoDir != "" {
				if info, err := os.Stat(filepath.Join(l.RepoDir, ".praxis", "TEAM_RULES.md")); err == nil {
					fmt.Fprintf(&sb, "@%d:%d", info.ModTime().UnixNano(), info.Size())
				} else {
					sb.WriteString("@none")
				}
			}
			if includePaths {
				if rels := t.ActiveRelPaths[domain.NormalizeScope(l.Scope)]; len(rels) > 0 {
					cp := append([]string(nil), rels...)
					sort.Strings(cp)
					sb.WriteByte('[')
					sb.WriteString(strings.Join(cp, ","))
					sb.WriteByte(']')
				}
			}
		}
	}
	return sb.String()
}

func (s *Service) hasAnyUnsentPathScopedFacts(ctx context.Context, sid string, targets []hookWorkspaceTarget) bool {
	if s == nil || s.mem == nil {
		return false
	}
	for _, t := range targets {
		layers := t.Layers
		if len(layers) == 0 {
			layers = []domain.ScopeLayer{{Scope: t.Scope, RepoDir: t.RepoDir}}
		}
		hasProject := false
		for _, l := range layers {
			if strings.HasPrefix(domain.NormalizeScope(l.Scope), "project:") {
				hasProject = true
				break
			}
		}
		if s.mem.HasUnsentPathScopedFacts(ctx, sid, memory.ChainLoadOptions{
			Layers:         layers,
			IncludeGlobal:  hasProject,
			FilterPaths:    true,
			ActiveRelPaths: t.ActiveRelPaths,
		}) {
			return true
		}
	}
	return false
}

func (s *Service) runContextHook(ctx context.Context, ev NormalizedHookEvent, codec AgentCodec, targets []hookWorkspaceTarget, sid string) (string, int, error) {
	isStart := ev.Phase == domain.HookPhaseSessionStart || ev.Phase == domain.HookPhaseSubagentStart
	if ev.Phase == domain.HookPhaseSessionStart {
		s.MaybeRunAutoRetention(ctx)
	}

	ctx, combinedTask, compacted := s.prepareContextTurn(ctx, ev, sid, isStart)
	stateSig := buildTargetsStateSig(targets, true)
	baseSig := buildTargetsStateSig(targets, false)
	if !isStart && !compacted && ev.Raw.InvocationNum > 0 && !s.mem.IsAutoGitSyncEnabled() {
		if s.mem.CanSkipMidTurnContext(ctx, sid, ev.Prompt, stateSig) {
			return codec.FormatEmpty()
		}
		if s.mem.CanSkipMidTurnBaseContext(ctx, sid, ev.Prompt, baseSig) && !s.hasAnyUnsentPathScopedFacts(ctx, sid, targets) {
			s.mem.RecordMidTurnContextStamp(ctx, sid, ev.Prompt, stateSig, baseSig)
			return codec.FormatEmpty()
		}
	}
	refreshSession := isStart || compacted
	if isStart {
		s.clearPendingTurnEdits(ctx, sid)
		s.mem.ClearTurnStopRetries(ctx, sid)
	} else if strings.TrimSpace(ev.Prompt) != "" {
		s.clearPreviousTurnEdits(ctx, sid, ev.Prompt)
	}

	engineReady, readinessReason := s.CheckEngineReadiness(ctx)
	setupMsg := ""
	if !engineReady {
		setupMsg = s.ConsumeEngineSetupOffer(ctx, sid, readinessReason)
	}

	var bodyParts []string
	anyNewFacts := false
	anySyncMsg := false
	allTargetsOK := true

	for idx, t := range targets {
		parts, hasNew, hasSync, ok := s.collectTargetContext(ctx, sid, idx, len(targets), t, ev.SessionID, ev.Prompt, combinedTask, isStart, engineReady, refreshSession, ev.ClientCtx)
		if !ok {
			allTargetsOK = false
		}
		if hasNew {
			anyNewFacts = true
		}
		if hasSync {
			anySyncMsg = true
		}
		bodyParts = append(bodyParts, parts...)
	}
	if setupMsg != "" {
		anySyncMsg = true
		bodyParts = append(bodyParts, setupMsg)
	}
	if !isStart && engineReady && allTargetsOK && strings.TrimSpace(ev.Prompt) != "" {
		s.mem.RecordMidTurnContextStamp(ctx, sid, ev.Prompt, stateSig, baseSig)
	}

	if !isStart && !anyNewFacts && !anySyncMsg {
		return codec.FormatEmpty()
	}
	return codec.FormatContext(formatContextBody(isStart, compacted, targets, bodyParts))
}

func (s *Service) prepareContextTurn(ctx context.Context, ev NormalizedHookEvent, sid string, isStart bool) (context.Context, string, bool) {
	if ev.SessionID != "" {
		ctx = domain.WithSessionID(ctx, ev.SessionID)
	}
	compacted, compactSummary := s.mem.InspectCompactionForHook(ctx, sid, ev.Transcript, ev.Source, isStart)
	combinedTask := ev.Prompt
	if compacted && compactSummary != "" {
		if combinedTask != "" {
			combinedTask = compactSummary + "\n\nCurrent turn: " + combinedTask
		} else {
			combinedTask = compactSummary
		}
	}
	return ctx, combinedTask, compacted
}

func formatNestedSubScopesLine(children []domain.NestedScopeInfo) string {
	if len(children) == 0 {
		return ""
	}
	parts := make([]string, 0, len(children))
	for _, c := range children {
		parts = append(parts, fmt.Sprintf("%s (%s)", c.RelDir, c.Scope))
	}
	return "[Nested sub-scopes: " + strings.Join(parts, ", ") + "]"
}

func (s *Service) collectTargetContext(
	ctx context.Context,
	sid string,
	targetIdx, totalTargets int,
	t hookWorkspaceTarget,
	explicitSID, rawUserPrompt, combinedTask string,
	isStart, engineReady, refreshSession bool,
	clientCtx *domain.ClientHookContext,
) ([]string, bool, bool, bool) {
	layers := t.Layers
	if len(layers) == 0 {
		layers = []domain.ScopeLayer{{Scope: t.Scope, RepoDir: t.RepoDir}}
	}

	localCtx, localCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	for _, l := range layers {
		s.rememberRepo(localCtx, l.Scope, l.RepoDir)
		if explicitSID != "" {
			if !isStart && rawUserPrompt != "" {
				s.mem.RecordTurnState(localCtx, explicitSID, l.Scope, rawUserPrompt)
			} else {
				s.mem.TouchTurnSession(localCtx, explicitSID, l.Scope)
			}
		}
	}
	localCancel()

	autoGitSync := s.mem.IsAutoGitSyncEnabled()
	qTask := ""
	if engineReady {
		qTask = combinedTask
	}

	var auxNotices []string
	hasProjectLayer := false
	for _, l := range layers {
		lScope := domain.NormalizeScope(l.Scope)
		if strings.HasPrefix(lScope, "project:") {
			hasProjectLayer = true
		}
		if s.rp != nil && strings.HasPrefix(lScope, "project:") {
			if rpMsg, _ := s.rp.SyncTurnNotice(ctx, lScope, l.RepoDir); strings.TrimSpace(rpMsg) != "" {
				auxNotices = append(auxNotices, strings.TrimSpace(rpMsg))
			}
		}
		if hm := s.EnsureRepoPreCommitHook(ctx, sid, lScope, l.RepoDir, true); hm != "" {
			auxNotices = append(auxNotices, hm)
		}
		if !autoGitSync && s.prog != nil {
			if clientCtx != nil && len(clientCtx.GitCommitsByScope[lScope]) > 0 {
				_ = s.prog.AutoSyncProgressCommitsFromPayload(ctx, lScope, clientCtx.GitHeadByScope[lScope], clientCtx.GitCommitsByScope[lScope])
			} else if l.RepoDir != "" {
				_ = s.prog.AutoSyncProgressCommits(ctx, lScope, l.RepoDir)
			}
		}
		if engineReady && autoGitSync {
			sm := strings.TrimSpace(s.mem.AutoSyncRepo(ctx, sid, lScope, l.RepoDir, isStart))
			if !isStart && strings.Contains(sm, "(0 rule changes)") {
				sm = ""
			}
			if sm != "" {
				auxNotices = append(auxNotices, sm)
			}
		}
	}

	qRefresh := refreshSession && targetIdx == 0
	qOut, err := s.mem.QuerySessionMemoryChain(ctx, sid, qTask, "", memory.ChainLoadOptions{
		Layers:         layers,
		IncludeGlobal:  hasProjectLayer,
		FilterPaths:    true,
		ActiveRelPaths: t.ActiveRelPaths,
	}, qRefresh)

	for _, l := range layers {
		lScope := domain.NormalizeScope(l.Scope)
		if !isStart {
			if pm := strings.TrimSpace(s.mem.ConsumeTurnPartialNotice(ctx, sid, lScope)); pm != "" {
				auxNotices = append(auxNotices, pm)
			}
		}
	}
	if engineReady {
		if om := s.ConsumeOnboardingOffer(ctx, sid, t.Scope); om != "" {
			auxNotices = append(auxNotices, om)
		}
	}
	if refreshSession && len(t.NestedChildren) > 0 {
		if nm := formatNestedSubScopesLine(t.NestedChildren); nm != "" {
			auxNotices = append(auxNotices, nm)
		}
	}

	if err != nil {
		if len(auxNotices) > 0 {
			return auxNotices, false, true, false
		}
		return nil, false, false, false
	}

	qOut = strings.TrimSpace(qOut)
	hasNew := !strings.HasPrefix(qOut, "No new memories") &&
		!strings.HasPrefix(qOut, "No active") &&
		!strings.HasPrefix(qOut, "No relevant memories")
	hasSync := len(auxNotices) > 0

	var parts []string
	if hasNew || (isStart && totalTargets == 1) {
		parts = append(parts, qOut)
	} else if isStart && totalTargets > 1 && !strings.HasPrefix(qOut, "No active memories") {
		parts = append(parts, fmt.Sprintf("### Scope `%s`\n%s", t.Scope, qOut))
	}
	parts = append(parts, auxNotices...)
	return parts, hasNew, hasSync, true
}

func (s *Service) checkTurnPreMutateGate(ctx context.Context, ev NormalizedHookEvent, scope string) (string, []int64) {
	if ev.Phase != domain.HookPhasePreTool || ev.SessionID == "" {
		return "", nil
	}
	cand := s.mem.ConsumeTurnPreMutateCandidate(ctx, ev.SessionID, scope, ev.Prompt)
	if cand != "" {
		s.clearStalePendingTurnEdits(ctx, ev.SessionID, cand)
	}
	runes := []rune(cand)
	if len(runes) < 6 || len(runes) > 1200 {
		return "", nil
	}
	targetScope := domain.NormalizeScope(scope)
	existing, err := s.mem.LoadActiveFacts(ctx, targetScope, targetScope, "")
	if err != nil {
		s.mem.ResetTurnGateChecked(ctx, ev.SessionID, targetScope)
		return "", nil
	}
	evalCtx := domain.WithPresetCategories(ctx, s.mem.EffectiveTaxonomyJSON(ctx))
	e := s.router.EvalForTask(ctx, domain.TaskMutation)
	if e == nil {
		s.mem.ResetTurnGateChecked(ctx, ev.SessionID, targetScope)
		return "", nil
	}
	evalStart := time.Now()
	dec, err := e.EvaluateMutation(evalCtx, targetScope, cand, existing)
	s.router.RecordTelemetry(ctx, domain.TaskMutation, e, evalStart, len(existing), err)
	if err != nil {
		s.mem.ResetTurnGateChecked(ctx, ev.SessionID, targetScope)
		return "", nil
	}
	domain.ApplyDecisionSemantics(&dec)
	th := s.mem.GetThresholds(ctx)
	if dec.Action == "IGNORE" || dec.IsPermanent < th.MinPermanent || dec.Confidence < th.MinConfidence {
		return "", nil
	}
	if s.mem.IsTurnMutated(ctx, ev.SessionID, targetScope) {
		return "", nil
	}
	targetIDs := dec.ConflictFactIDs
	if len(targetIDs) == 0 && dec.ConflictFactID > 0 {
		targetIDs = []int64{dec.ConflictFactID}
	}
	if dec.Action == "OVERWRITE" && len(targetIDs) > 0 {
		return fmt.Sprintf("[PRAXIS PRE-MUTATE GATE] Current user input updates existing memory %v. Call manage_memory(action=\"update\") or commit_memory(candidate_facts=[...]) FIRST before editing files or running commands.", targetIDs), targetIDs
	}
	return "[PRAXIS PRE-MUTATE GATE] Current user input defines a new durable rule/decision. Call commit_memory(candidate_facts=[...]) FIRST before editing files or running commands.", nil
}
