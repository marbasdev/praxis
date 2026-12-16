package memory

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"praxis/internal/domain"
	"praxis/internal/infra/git"
	"praxis/internal/infra/sqlite"
)

type ChainLoadOptions struct {
	Layers          []domain.ScopeLayer
	Category        string
	IncludeGlobal   bool
	IncludePersonal bool
	FilterPaths     bool
	ActiveRelPaths  map[string][]string
}

type CommitOptions struct {
	SubCategory  string
	RawTags      string
	Paths        []string
	UserApproved bool
}

type multiScopeExtraFactsProvider interface {
	LoadExtraFactsForScopes(ctx context.Context, scopes []string, category string) ([]domain.Fact, error)
}

func (s *Service) AliasScope(ctx context.Context, rawAlias, rawCanonical string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("memory service is unavailable")
	}
	alias := domain.NormalizeScope(rawAlias)
	canon := domain.NormalizeScope(rawCanonical)
	if !strings.HasPrefix(alias, "project:") || !strings.HasPrefix(canon, "project:") {
		return fmt.Errorf("scope aliases require project:<name> scopes (got %q -> %q)", alias, canon)
	}
	if alias == canon {
		return fmt.Errorf("alias_scope and canonical_scope must differ (%q)", alias)
	}
	if err := domain.CanModifyScope(ctx, alias); err != nil {
		return err
	}
	if err := domain.CanModifyScope(ctx, canon); err != nil {
		return err
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return upsertScopeAliasTx(ctx, tx, alias, canon)
	})
}

func upsertScopeAliasTx(ctx context.Context, tx *sql.Tx, alias, canon string) error {
	if alias == "" || canon == "" || alias == canon {
		return nil
	}
	var resolvedCanon string
	if err := tx.QueryRowContext(ctx, `SELECT canonical_scope FROM scope_aliases WHERE alias_scope = ?`, canon).Scan(&resolvedCanon); err == nil && strings.TrimSpace(resolvedCanon) != "" {
		canon = domain.NormalizeScope(resolvedCanon)
	}
	if alias == canon {
		_, _ = tx.ExecContext(ctx, `DELETE FROM scope_aliases WHERE alias_scope = ?`, alias)
		return nil
	}
	_, _ = tx.ExecContext(ctx, `DELETE FROM scope_aliases WHERE alias_scope = ? AND canonical_scope = ?`, canon, alias)
	_, _ = tx.ExecContext(ctx, `UPDATE scope_aliases SET canonical_scope = ? WHERE canonical_scope = ? AND alias_scope <> ?`, canon, alias, canon)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO scope_aliases (alias_scope, canonical_scope, created_at)
		VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(alias_scope) DO UPDATE SET canonical_scope = excluded.canonical_scope
	`, alias, canon)
	return err
}

func (s *Service) autoLinkRepoPathAliases(ctx context.Context, currentScope, resolvedRoot string) {
	if s == nil || s.db == nil || domain.IsServerMode(ctx) {
		return
	}
	cleanRoot := filepath.Clean(strings.TrimSpace(resolvedRoot))
	if !strings.HasPrefix(currentScope, "project:") || cleanRoot == "" || cleanRoot == "." {
		return
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT scope, COALESCE(repo_path, '')
		FROM repo_sync
		WHERE scope LIKE 'project:%' AND scope <> ? AND COALESCE(repo_path, '') <> ''
	`, currentScope)
	if err != nil {
		return
	}
	var oldScopes []string
	for rows.Next() {
		var sc, rp string
		if rows.Scan(&sc, &rp) == nil && filepath.Clean(strings.TrimSpace(rp)) == cleanRoot {
			oldScopes = append(oldScopes, domain.NormalizeScope(sc))
		}
	}
	rows.Close()
	if len(oldScopes) == 0 {
		return
	}
	for _, oldSc := range oldScopes {
		if oldSc == "" || oldSc == currentScope {
			continue
		}
		var hasData int
		_ = s.db.QueryRowContext(ctx, `
			SELECT 1 WHERE EXISTS (SELECT 1 FROM memories WHERE scope = ?)
			            OR EXISTS (SELECT 1 FROM team_rule_states WHERE scope = ?)
		`, oldSc, oldSc).Scan(&hasData)
		if hasData == 1 {
			_ = s.withTx(ctx, func(tx *sql.Tx) error {
				return upsertScopeAliasTx(ctx, tx, oldSc, currentScope)
			})
		}
	}
}

func (s *Service) ExpandScopesWithAliases(ctx context.Context, orderedScopes []string) ([]string, map[string]string) {
	aliasToBase := make(map[string]string, len(orderedScopes))
	seen := make(map[string]bool, len(orderedScopes))
	var base []string
	for _, raw := range orderedScopes {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		sc := domain.NormalizeScope(raw)
		if !seen[sc] {
			seen[sc] = true
			base = append(base, sc)
			aliasToBase[sc] = sc
		}
	}
	if s == nil || s.db == nil || len(base) == 0 {
		return base, aliasToBase
	}
	rows, err := s.db.QueryContext(ctx, `SELECT alias_scope, canonical_scope FROM scope_aliases`)
	if err != nil {
		return base, aliasToBase
	}
	adj := make(map[string][]string)
	for rows.Next() {
		var a, c string
		if rows.Scan(&a, &c) == nil {
			na := domain.NormalizeScope(a)
			nc := domain.NormalizeScope(c)
			if na != "" && nc != "" && na != nc {
				adj[na] = append(adj[na], nc)
				adj[nc] = append(adj[nc], na)
			}
		}
	}
	rows.Close()
	if len(adj) == 0 {
		return base, aliasToBase
	}

	expanded := make([]string, 0, len(base)+len(adj))
	for _, b := range base {
		expanded = append(expanded, b)
		queue := []string{b}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, next := range adj[cur] {
				if !seen[next] {
					seen[next] = true
					aliasToBase[next] = b
					expanded = append(expanded, next)
					queue = append(queue, next)
				}
			}
		}
	}
	return expanded, aliasToBase
}

func (s *Service) ExpandProjectScopeChain(ctx context.Context, rawScope, explicitRepo string) []domain.ScopeLayer {
	sc := domain.NormalizeScope(rawScope)
	if !strings.HasPrefix(sc, "project:") || domain.IsServerMode(ctx) {
		return []domain.ScopeLayer{{Scope: sc, Role: "target"}}
	}
	repoDir := git.ResolveRoot(explicitRepo)
	if repoDir == "" && s != nil && s.db != nil {
		if stored := sqlite.GetStoredRepoPath(ctx, s.db, sc); stored != "" {
			repoDir = git.ResolveRoot(stored)
		}
	}
	if repoDir == "" {
		return []domain.ScopeLayer{{Scope: sc, Role: "target"}}
	}
	nodes := git.CanonicalScopeChain(ctx, repoDir)
	if len(nodes) == 0 {
		return []domain.ScopeLayer{{Scope: sc, Role: "target", RepoDir: repoDir}}
	}
	cleanRepo := filepath.Clean(repoDir)
	layers := make([]domain.ScopeLayer, 0, len(nodes))
	seen := make(map[string]bool, len(nodes)+1)
	for i, n := range nodes {
		layerScope := n.Scope
		role := "ancestor"
		if i == 0 && len(nodes) > 1 {
			role = "root"
		}
		if filepath.Clean(n.Root) == cleanRepo || i == len(nodes)-1 {
			layerScope = sc
			role = "target"
		}
		if !seen[layerScope] {
			seen[layerScope] = true
			layers = append(layers, domain.ScopeLayer{Scope: layerScope, Role: role, RepoDir: n.Root})
		}
	}
	if !seen[sc] {
		layers = append(layers, domain.ScopeLayer{Scope: sc, Role: "target", RepoDir: cleanRepo})
	}
	return layers
}

func (s *Service) RecordSessionWorkspaceLayers(ctx context.Context, sessionID string, layers []domain.ScopeLayer, resetAnchor bool) []string {
	sessionID = domain.ScopedSessionID(ctx, sessionID)
	if s == nil || s.db == nil || sessionID == "" || len(layers) == 0 {
		return nil
	}
	existing := make(map[string]string)
	if resetAnchor {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM session_workspaces WHERE session_id = ?`, sessionID)
	} else {
		rows, err := s.db.QueryContext(ctx, `SELECT scope, role FROM session_workspaces WHERE session_id = ?`, sessionID)
		if err == nil {
			for rows.Next() {
				var sc, rl string
				if rows.Scan(&sc, &rl) == nil {
					existing[domain.NormalizeScope(sc)] = rl
				}
			}
			rows.Close()
		}
	}

	var maxSeq int
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM session_workspaces WHERE session_id = ?`, sessionID).Scan(&maxSeq)

	now := time.Now().Unix()
	var newlyAdded []string
	for _, l := range layers {
		sc := domain.NormalizeScope(l.Scope)
		if !strings.HasPrefix(sc, "project:") {
			continue
		}
		role := strings.TrimSpace(l.Role)
		if resetAnchor {
			role = "anchor"
		} else if role == "" {
			role = "cwd"
		}
		prevRole, existed := existing[sc]
		if !existed {
			maxSeq++
			newlyAdded = append(newlyAdded, sc)
			_, _ = s.db.ExecContext(ctx, `
				INSERT INTO session_workspaces (session_id, scope, role, repo_path, seq, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(session_id, scope) DO UPDATE SET
					role = CASE WHEN session_workspaces.role = 'anchor' THEN 'anchor' ELSE excluded.role END,
					repo_path = CASE WHEN excluded.repo_path <> '' THEN excluded.repo_path ELSE session_workspaces.repo_path END,
					updated_at = excluded.updated_at
			`, sessionID, sc, role, strings.TrimSpace(l.RepoDir), maxSeq, now)
			existing[sc] = role
		} else {
			keepRole := role
			if prevRole == "anchor" {
				keepRole = "anchor"
			}
			_, _ = s.db.ExecContext(ctx, `
				UPDATE session_workspaces
				SET role = ?,
				    repo_path = CASE WHEN ? <> '' THEN ? ELSE repo_path END,
				    updated_at = ?
				WHERE session_id = ? AND scope = ?
			`, keepRole, strings.TrimSpace(l.RepoDir), strings.TrimSpace(l.RepoDir), now, sessionID, sc)
		}
	}
	return newlyAdded
}

func (s *Service) LoadSessionWorkspaceLayers(ctx context.Context, sessionID string) []domain.ScopeLayer {
	sessionID = domain.ScopedSessionID(ctx, sessionID)
	if s == nil || s.db == nil || sessionID == "" {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT scope, role, COALESCE(repo_path, '')
		FROM session_workspaces
		WHERE session_id = ?
		ORDER BY seq ASC, rowid ASC
	`, sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []domain.ScopeLayer
	for rows.Next() {
		var l domain.ScopeLayer
		if rows.Scan(&l.Scope, &l.Role, &l.RepoDir) == nil && strings.TrimSpace(l.Scope) != "" {
			l.Scope = domain.NormalizeScope(l.Scope)
			out = append(out, l)
		}
	}
	return out
}

const maxSessionActivePathsPerScope = 64

func cleanSessionRelPaths(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		p := strings.TrimSpace(strings.ReplaceAll(item, "\\", "/"))
		for strings.HasPrefix(p, "./") {
			p = strings.TrimPrefix(p, "./")
		}
		p = strings.Trim(p, "/")
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.Contains(p, "/../") {
			continue
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func (s *Service) RecordSessionActivePaths(ctx context.Context, sessionID string, relPathsByScope map[string][]string) bool {
	sessionID = domain.ScopedSessionID(ctx, sessionID)
	if s == nil || s.db == nil || sessionID == "" || len(relPathsByScope) == 0 {
		return false
	}
	now := time.Now().Unix()
	addedAny := false

	for rawScope, rawPaths := range relPathsByScope {
		sc := domain.NormalizeScope(rawScope)
		if !strings.HasPrefix(sc, "project:") {
			continue
		}
		incoming := cleanSessionRelPaths(rawPaths)
		if len(incoming) == 0 {
			continue
		}
		var encodedExisting string
		var existed bool
		if err := s.db.QueryRowContext(ctx,
			`SELECT COALESCE(active_paths, '') FROM session_workspaces WHERE session_id = ? AND scope = ?`,
			sessionID, sc).Scan(&encodedExisting); err == nil {
			existed = true
		}
		merged := cleanSessionRelPaths(domain.DecodePathGlobs(encodedExisting))
		seen := make(map[string]bool, len(merged)+len(incoming))
		for _, p := range merged {
			seen[p] = true
		}
		addedScope := false
		for _, p := range incoming {
			if !seen[p] {
				seen[p] = true
				merged = append(merged, p)
				addedScope = true
			}
		}
		if !addedScope && existed {
			continue
		}
		if len(merged) > maxSessionActivePathsPerScope {
			merged = merged[len(merged)-maxSessionActivePathsPerScope:]
		}
		encoded := domain.EncodePathGlobs(merged)
		if existed {
			_, _ = s.db.ExecContext(ctx,
				`UPDATE session_workspaces SET active_paths = ?, updated_at = ? WHERE session_id = ? AND scope = ?`,
				encoded, now, sessionID, sc)
		} else {
			var maxSeq int
			_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM session_workspaces WHERE session_id = ?`, sessionID).Scan(&maxSeq)
			_, _ = s.db.ExecContext(ctx, `
				INSERT INTO session_workspaces (session_id, scope, role, repo_path, active_paths, seq, updated_at)
				VALUES (?, ?, 'touched', '', ?, ?, ?)
				ON CONFLICT(session_id, scope) DO UPDATE SET
					active_paths = excluded.active_paths,
					updated_at = excluded.updated_at
			`, sessionID, sc, encoded, maxSeq+1, now)
		}
		if addedScope {
			addedAny = true
		}
	}
	return addedAny
}

func (s *Service) LoadSessionActivePaths(ctx context.Context, sessionID string) map[string][]string {
	sessionID = domain.ScopedSessionID(ctx, sessionID)
	if s == nil || s.db == nil || sessionID == "" {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT scope, COALESCE(active_paths, '')
		FROM session_workspaces
		WHERE session_id = ? AND COALESCE(active_paths, '') <> ''
	`, sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out map[string][]string
	for rows.Next() {
		var sc, enc string
		if rows.Scan(&sc, &enc) == nil {
			paths := cleanSessionRelPaths(domain.DecodePathGlobs(enc))
			if len(paths) > 0 {
				if out == nil {
					out = make(map[string][]string)
				}
				out[domain.NormalizeScope(sc)] = paths
			}
		}
	}
	return out
}

func (s *Service) RenameScope(ctx context.Context, rawFromScope, rawToScope string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("memory service is unavailable")
	}
	from := domain.NormalizeScope(rawFromScope)
	to := domain.NormalizeScope(rawToScope)
	if !strings.HasPrefix(from, "project:") || !strings.HasPrefix(to, "project:") {
		return 0, fmt.Errorf("rename_scope only supports project:<name> scopes (got %q -> %q)", from, to)
	}
	if from == to {
		return 0, fmt.Errorf("source and target scopes are identical (%q)", from)
	}
	if err := domain.CanModifyScope(ctx, from); err != nil {
		return 0, err
	}
	if err := domain.CanModifyScope(ctx, to); err != nil {
		return 0, err
	}

	var movedMemories int64
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE memories SET scope = ? WHERE scope = ?`, to, from)
		if err != nil {
			return err
		}
		movedMemories, _ = res.RowsAffected()

		_, _ = tx.ExecContext(ctx, `UPDATE project_progress SET scope = ? WHERE scope = ?`, to, from)
		_, _ = tx.ExecContext(ctx, `UPDATE guardrail_logs SET scope = ? WHERE scope = ?`, to, from)

		_, _ = tx.ExecContext(ctx, `DELETE FROM repo_sync WHERE scope = ? AND EXISTS (SELECT 1 FROM repo_sync WHERE scope = ?)`, from, to)
		_, _ = tx.ExecContext(ctx, `UPDATE repo_sync SET scope = ? WHERE scope = ?`, to, from)

		_, _ = tx.ExecContext(ctx, `DELETE FROM user_repo_sync WHERE scope = ? AND EXISTS (SELECT 1 FROM user_repo_sync u2 WHERE u2.scope = ? AND u2.account = user_repo_sync.account)`, from, to)
		_, _ = tx.ExecContext(ctx, `UPDATE user_repo_sync SET scope = ? WHERE scope = ?`, to, from)

		_, _ = tx.ExecContext(ctx, `DELETE FROM team_rule_states WHERE scope = ? AND EXISTS (SELECT 1 FROM team_rule_states t2 WHERE t2.scope = ? AND t2.rule_key = team_rule_states.rule_key)`, from, to)
		_, _ = tx.ExecContext(ctx, `UPDATE team_rule_states SET scope = ? WHERE scope = ?`, to, from)

		_, _ = tx.ExecContext(ctx, `DELETE FROM team_rule_sync WHERE scope = ? AND EXISTS (SELECT 1 FROM team_rule_sync WHERE scope = ?)`, from, to)
		_, _ = tx.ExecContext(ctx, `UPDATE team_rule_sync SET scope = ? WHERE scope = ?`, to, from)

		_, _ = tx.ExecContext(ctx, `DELETE FROM session_sent_rules WHERE scope = ?`, from)
		_, _ = tx.ExecContext(ctx, `DELETE FROM turn_state WHERE scope = ?`, from)
		_, _ = tx.ExecContext(ctx, `DELETE FROM turn_pending_edits WHERE scope = ?`, from)

		_, _ = tx.ExecContext(ctx, `DELETE FROM session_workspaces WHERE scope = ? AND EXISTS (SELECT 1 FROM session_workspaces sw2 WHERE sw2.scope = ? AND sw2.session_id = session_workspaces.session_id)`, from, to)
		_, _ = tx.ExecContext(ctx, `UPDATE session_workspaces SET scope = ? WHERE scope = ?`, to, from)

		_, _ = tx.ExecContext(ctx, `DELETE FROM scope_aliases WHERE alias_scope = ?`, to)
		return upsertScopeAliasTx(ctx, tx, from, to)
	}); err != nil {
		return 0, err
	}

	s.mu.Lock()
	clear(s.sent)
	clear(s.sentTouch)
	clear(s.relCache)
	clear(s.relTouch)
	s.mu.Unlock()
	s.MarkAllTurnsMutatedCtx(ctx)
	s.bus.Publish("memories")
	s.bus.Publish("progress")
	return movedMemories, nil
}

func (s *Service) MoveMemories(ctx context.Context, ids []int64, rawTargetScope string) (int, error) {
	if len(ids) == 0 {
		return 0, fmt.Errorf("provide id or ids to move")
	}
	targetScope := domain.NormalizeScope(rawTargetScope)
	if err := domain.CanModifyScope(ctx, targetScope); err != nil {
		return 0, err
	}
	moved := 0
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if err := s.UpdateMemoryFull(ctx, id, targetScope, "", nil, "", nil); err != nil {
			return moved, err
		}
		moved++
	}
	return moved, nil
}

func (s *Service) CopyMemories(ctx context.Context, ids []int64, rawTargetScope string) ([]int64, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("provide id or ids to copy")
	}
	targetScope := domain.NormalizeScope(rawTargetScope)
	if err := domain.CanModifyScope(ctx, targetScope); err != nil {
		return nil, err
	}
	acc := s.CurrentAccount(ctx)
	var newIDs []int64

	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if id <= 0 {
				continue
			}
			var curScope, curAcc, cat, sub, tags, paths, content string
			var conf float64
			var pin int
			err := tx.QueryRowContext(ctx, `
				SELECT scope, COALESCE(account, ''), category, COALESCE(sub_category, ''), COALESCE(tags, ''), COALESCE(paths, ''), content, confidence, pinned
				FROM memories WHERE id = ?
			`, id).Scan(&curScope, &curAcc, &cat, &sub, &tags, &paths, &content, &conf, &pin)
			if err != nil {
				return fmt.Errorf("memory #%d not found", id)
			}
			if err := s.checkPersonalOwnership(ctx, id, curScope, curAcc); err != nil {
				return err
			}
			if domain.IsServerMode(ctx) && !domain.IsUserPrivateScope(ctx, curScope) && domain.IsUserPrivateScope(ctx, targetScope) {
				return fmt.Errorf("permission denied: cannot copy shared %s memory #%d into %s scope in server mode", curScope, id, targetScope)
			}
			normCat, normSub := domain.SplitCategoryAndSub(targetScope, cat, sub)
			res, err := tx.ExecContext(ctx, `
				INSERT INTO memories (scope, account, category, sub_category, tags, paths, content, confidence, pinned, active)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
			`, targetScope, acc, normCat, normSub, tags, paths, content, conf, pin)
			if err != nil {
				return err
			}
			nid, _ := res.LastInsertId()
			newIDs = append(newIDs, nid)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.RecordTurnScopeMutatedIDsCtx(ctx, targetScope, newIDs...)
	s.bus.Publish("memories")
	return newIDs, nil
}

func (s *Service) ListMemoriesFormatted(ctx context.Context, layers []domain.ScopeLayer, category string, pinnedOnly, includeGlobal bool) (string, error) {
	facts, orderedScopes, err := s.LoadActiveFactsForChain(ctx, ChainLoadOptions{
		Layers:          layers,
		Category:        category,
		IncludeGlobal:   includeGlobal,
		IncludePersonal: false,
		FilterPaths:     false,
	})
	if err != nil {
		return "", err
	}
	headerScopes := strings.Join(orderedScopes, " -> ")
	if len(facts) == 0 {
		return fmt.Sprintf("No active memories found for [%s].", headerScopes), nil
	}
	var sb strings.Builder
	count := 0
	for _, f := range facts {
		if pinnedOnly && !f.Pinned {
			continue
		}
		count++
		suf := ""
		if f.Pinned && !f.IsTeam() {
			suf = " *(Core Rule)*"
		}
		sb.WriteString(formatFactLine(f, suf, false))
	}
	if count == 0 {
		return fmt.Sprintf("No pinned active memories found for [%s].", headerScopes), nil
	}
	return fmt.Sprintf("Active memories (%d) for [%s]:\n%s", count, headerScopes, strings.TrimRight(sb.String(), "\n")), nil
}
