package memory

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"praxis/internal/domain"
	"praxis/internal/infra/config"
)

type matchedItem struct {
	fact   domain.Fact
	suffix string
}

func (s *Service) filterTurnUncheckedCandidates(sessionID, category, taskSig string, candidates []domain.Fact) []domain.Fact {
	if sessionID == "" || taskSig == "" || len(candidates) == 0 {
		return candidates
	}
	key := sessionID + "\x00" + category
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.relCache[key]
	if entry == nil || entry.taskSig != taskSig {
		return candidates
	}
	touchBoundedMapLocked(s.relCache, &s.relTouch, key, time.Now())
	var pending []domain.Fact
	for _, f := range candidates {
		if prevContent, ok := entry.checked[f.ID]; !ok || prevContent != f.Content {
			pending = append(pending, f)
		}
	}
	return pending
}

func (s *Service) recordTurnCheckedCandidates(sessionID, category, taskSig string, evaluated []domain.Fact) {
	if sessionID == "" || taskSig == "" || len(evaluated) == 0 {
		return
	}
	key := sessionID + "\x00" + category
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.relCache == nil {
		s.relCache = make(map[string]*relEvalCacheEntry)
	}
	entry := s.relCache[key]
	if entry == nil || entry.taskSig != taskSig {
		entry = &relEvalCacheEntry{
			taskSig: taskSig,
			checked: make(map[int64]string, len(evaluated)),
		}
		s.relCache[key] = entry
	}
	for _, f := range evaluated {
		entry.checked[f.ID] = f.Content
	}
	touchBoundedMapLocked(s.relCache, &s.relTouch, key, now)
}

func (s *Service) snapshotSessionSeen(ctx context.Context, sessionID string, refresh bool) map[int64]bool {
	if sessionID == "" {
		return nil
	}
	s.maybeSweepTransientTables(ctx)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if refresh {
		s.sent[sessionID] = make(map[int64]bool)
		delete(s.turnCache, sessionID)
		delete(s.turnTouch, sessionID)
		prefix := sessionID + "\x00"
		for k := range s.relCache {
			if strings.HasPrefix(k, prefix) {
				delete(s.relCache, k)
				delete(s.relTouch, k)
			}
		}
		_, _ = s.db.ExecContext(ctx, `DELETE FROM session_sent WHERE session_id = ?`, sessionID)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM session_updates WHERE session_id = ?`, sessionID)
	} else if s.sent[sessionID] == nil {
		s.sent[sessionID] = make(map[int64]bool)
		if rows, err := s.db.QueryContext(ctx, `SELECT memory_id FROM session_sent WHERE session_id = ?`, sessionID); err == nil {
			for rows.Next() {
				var mid int64
				if rows.Scan(&mid) == nil {
					s.sent[sessionID][mid] = true
				}
			}
			rows.Close()
		}
	}
	touchBoundedMapLocked(s.sent, &s.sentTouch, sessionID, now)
	cp := make(map[int64]bool, len(s.sent[sessionID]))
	for k, v := range s.sent[sessionID] {
		if v {
			cp[k] = true
		}
	}
	return cp
}

func (s *Service) recordSessionItems(ctx context.Context, sessionID string, matched []matchedItem) (string, int) {
	var sb strings.Builder
	if sessionID == "" {
		for _, m := range matched {
			sb.WriteString(formatFactLine(m.fact, m.suffix, false))
		}
		return sb.String(), len(matched)
	}

	var newlySent []int64
	deliveredCount := 0
	now := time.Now()

	s.mu.Lock()
	if s.sent[sessionID] == nil {
		s.sent[sessionID] = make(map[int64]bool)
	}
	seen := s.sent[sessionID]
	for _, m := range matched {
		if seen[m.fact.ID] {
			continue
		}
		seen[m.fact.ID] = true
		newlySent = append(newlySent, m.fact.ID)
		sb.WriteString(formatFactLine(m.fact, m.suffix, true))
		deliveredCount++
	}
	touchBoundedMapLocked(s.sent, &s.sentTouch, sessionID, now)
	s.mu.Unlock()

	for _, mid := range newlySent {
		_, _ = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO session_sent (session_id, memory_id) VALUES (?, ?)`, sessionID, mid)
	}
	return sb.String(), deliveredCount
}

func (s *Service) collectRevokedSessionItems(ctx context.Context, sessionID string, refresh bool) string {
	if sessionID == "" || refresh {
		return ""
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.scope, m.category, COALESCE(m.sub_category, ''), m.content
		FROM session_sent ss
		JOIN memories m ON m.id = ss.memory_id
		WHERE ss.session_id = ? AND m.active = 0 AND m.superseded_by IS NULL
		ORDER BY m.id ASC`, sessionID)
	if err != nil {
		return ""
	}
	defer rows.Close()

	var sb strings.Builder
	var revokedIDs []int64
	for rows.Next() {
		var id int64
		var sc, cat, sub, content string
		if rows.Scan(&id, &sc, &cat, &sub, &content) == nil {
			revokedIDs = append(revokedIDs, id)
			catLabel := cat
			if sub != "" {
				catLabel = cat + "/" + sub
			}
			fmt.Fprintf(&sb, "- **[REVOKED %s / %s #%d]** ~~%s~~ *(ignore earlier)*\n", sc, catLabel, id, content)
		}
	}
	if len(revokedIDs) > 0 {
		s.mu.Lock()
		if seen := s.sent[sessionID]; seen != nil {
			for _, id := range revokedIDs {
				delete(seen, id)
			}
		}
		s.mu.Unlock()
		for _, id := range revokedIDs {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM session_sent WHERE session_id = ? AND memory_id = ?`, sessionID, id)
		}
	}
	return sb.String()
}

func (s *Service) resolveSupersededRoot(ctx context.Context, startID int64) int64 {
	cur := startID
	for range 8 {
		var act int
		var next sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT active, superseded_by FROM memories WHERE id = ?`, cur).Scan(&act, &next); err != nil {
			return cur
		}
		if act == 1 || !next.Valid || next.Int64 <= 0 || next.Int64 == cur {
			return cur
		}
		cur = next.Int64
	}
	return cur
}

func (s *Service) applySessionSuperseded(ctx context.Context, sessionID string, refresh bool, matched []matchedItem) string {
	for i := range matched {
		matched[i].fact.Superseded = nil
	}
	if sessionID == "" || refresh {
		return ""
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.scope, m.category, COALESCE(m.sub_category, ''), m.content, m.superseded_by
		FROM session_sent ss
		JOIN memories m ON m.id = ss.memory_id
		WHERE ss.session_id = ? AND m.active = 0 AND m.superseded_by IS NOT NULL
		ORDER BY m.id ASC`, sessionID)
	if err != nil {
		return ""
	}
	defer rows.Close()

	idxByID := make(map[int64]int, len(matched))
	for i, m := range matched {
		idxByID[m.fact.ID] = i
	}

	type oldItem struct {
		id      int64
		sc      string
		cat     string
		sub     string
		content string
		parent  int64
	}
	var items []oldItem
	for rows.Next() {
		var it oldItem
		if rows.Scan(&it.id, &it.sc, &it.cat, &it.sub, &it.content, &it.parent) == nil {
			items = append(items, it)
		}
	}
	rows.Close()
	if len(items) == 0 {
		return ""
	}

	var fallback strings.Builder
	var consumed []int64
	for _, it := range items {
		rootID := s.resolveSupersededRoot(ctx, it.parent)
		if idx, ok := idxByID[rootID]; ok {
			dup := false
			for _, ex := range matched[idx].fact.Superseded {
				if ex == it.content {
					dup = true
					break
				}
			}
			if !dup {
				matched[idx].fact.Superseded = append(matched[idx].fact.Superseded, it.content)
			}
		} else {
			catLabel := it.cat
			if it.sub != "" {
				catLabel = it.cat + "/" + it.sub
			}
			fmt.Fprintf(&fallback, "- **[REVOKED %s / %s #%d]** ~~%s~~ *(Superseded by #%d)*\n",
				it.sc, catLabel, it.id, it.content, rootID)
		}
		consumed = append(consumed, it.id)
	}

	s.mu.Lock()
	if seen := s.sent[sessionID]; seen != nil {
		for _, id := range consumed {
			delete(seen, id)
		}
	}
	s.mu.Unlock()
	for _, id := range consumed {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM session_sent WHERE session_id = ? AND memory_id = ?`, sessionID, id)
	}
	return fallback.String()
}

func (s *Service) pendingSessionUpdates(ctx context.Context, sessionID string, refresh bool) map[int64]string {
	if sessionID == "" || refresh {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT su.memory_id, su.prev_content
		FROM session_updates su
		JOIN memories m ON m.id = su.memory_id
		WHERE su.session_id = ? AND m.active = 1`, sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var mid int64
		var prev string
		if rows.Scan(&mid, &prev) == nil && strings.TrimSpace(prev) != "" {
			out[mid] = strings.TrimSpace(prev)
		}
	}
	return out
}

func (s *Service) consumeSessionUpdates(ctx context.Context, sessionID string, ids []int64) {
	if sessionID == "" || len(ids) == 0 {
		return
	}
	for _, id := range ids {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM session_updates WHERE session_id = ? AND memory_id = ?`, sessionID, id)
	}
}

func (s *Service) QuerySessionMemory(ctx context.Context, sessionID, currentTask, category, rawScope string, refresh bool) (string, error) {
	scA := domain.NormalizeScope(rawScope)
	layers := s.ExpandProjectScopeChain(ctx, scA, "")
	return s.QuerySessionMemoryChain(ctx, sessionID, currentTask, category, ChainLoadOptions{
		Layers:          layers,
		Category:        category,
		IncludeGlobal:   strings.HasPrefix(scA, "project:"),
		IncludePersonal: strings.HasPrefix(scA, "project:") && s.IncludePersonalInProject(ctx),
	}, refresh)
}

func (s *Service) QuerySessionMemoryChain(ctx context.Context, sessionID, currentTask, category string, opts ChainLoadOptions, refresh bool) (string, error) {
	sessionID = domain.ScopedSessionID(ctx, sessionID)
	revokedNotice := s.collectRevokedSessionItems(ctx, sessionID, refresh)
	opts.Category = category
	if len(opts.Layers) > 0 && !opts.IncludePersonal {
		for _, l := range opts.Layers {
			if strings.HasPrefix(domain.NormalizeScope(l.Scope), "project:") && s.IncludePersonalInProject(ctx) {
				opts.IncludePersonal = true
				break
			}
		}
	}
	facts, baseScopes, err := s.LoadActiveFactsForChain(ctx, opts)
	if err != nil {
		return "", err
	}
	scopeLabel := domain.DefaultScope()
	if len(baseScopes) > 0 {
		scopeLabel = baseScopes[len(baseScopes)-1]
	}
	if len(facts) == 0 {
		if refresh && sessionID != "" {
			_ = s.snapshotSessionSeen(ctx, sessionID, true)
		}
		revokedNotice += s.applySessionSuperseded(ctx, sessionID, refresh, nil)
		if revokedNotice != "" {
			return revokedNotice, nil
		}
		return fmt.Sprintf("No active memories found for scope [%s].", scopeLabel), nil
	}

	seen := s.snapshotSessionSeen(ctx, sessionID, refresh)
	pendingUpd := s.pendingSessionUpdates(ctx, sessionID, refresh)
	var unsentPinned, unsentCandidates []domain.Fact
	var pendingUpdatedFacts []domain.Fact
	var alreadyIDs []string
	for _, f := range facts {
		if seen[f.ID] {
			alreadyIDs = append(alreadyIDs, fmt.Sprintf("#%d", f.ID))
			continue
		}
		if _, wasUpdated := pendingUpd[f.ID]; wasUpdated {
			pendingUpdatedFacts = append(pendingUpdatedFacts, f)
			continue
		}
		if f.Pinned {
			unsentPinned = append(unsentPinned, f)
		} else {
			unsentCandidates = append(unsentCandidates, f)
		}
	}

	th := s.GetThresholds(ctx)
	domain.SortFactsByPrefixTier(pendingUpdatedFacts)
	domain.SortFactsByPrefixTier(unsentPinned)
	var matched []matchedItem
	var consumedUpdates []int64
	for _, f := range pendingUpdatedFacts {
		prev := pendingUpd[f.ID]
		suf := fmt.Sprintf(" *(Updated #%d — replaces earlier text: %s)*", f.ID, prev)
		if sessionID == "" && f.Pinned && !f.IsTeam() {
			suf = " *(Core Rule)*" + suf
		}
		matched = append(matched, matchedItem{fact: f, suffix: suf})
		consumedUpdates = append(consumedUpdates, f.ID)
	}
	for _, f := range unsentPinned {
		suf := ""
		if sessionID == "" && !f.IsTeam() {
			suf = " *(Core Rule)*"
		}
		matched = append(matched, matchedItem{fact: f, suffix: suf})
	}
	normTask := strings.TrimSpace(currentTask)
	hasTaskPrompt := normTask != ""
	if len(unsentCandidates) > 0 && hasTaskPrompt {
		taskSig := fmt.Sprintf("%s\x00%.2f\x00%.2f\x00%t", normTask, th.MinRelevance, th.MinRelConfidence, s.IncludePersonalInProject(ctx))
		toEval := s.filterTurnUncheckedCandidates(sessionID, category, taskSig, unsentCandidates)
		if len(toEval) > 0 {
			ev := s.router.EvalForTask(ctx, domain.TaskRelevance)
			if ev == nil {
				return "", fmt.Errorf("no active evaluation engine configured")
			}
			evalStart := time.Now()
			scored, err := ev.ScoreRelevance(ctx, currentTask, toEval)
			s.router.RecordTelemetry(ctx, domain.TaskRelevance, ev, evalStart, len(toEval), err)
			if err != nil {
				if sessionID == "" || (len(matched) == 0 && revokedNotice == "") {
					return "", err
				}
			} else {
				s.recordTurnCheckedCandidates(sessionID, category, taskSig, toEval)
				sort.Slice(scored, func(i, j int) bool {
					if scored[i].Score != scored[j].Score {
						return scored[i].Score > scored[j].Score
					}
					return scored[i].ID < scored[j].ID
				})
				for _, sf := range scored {
					if sf.Score >= th.MinRelevance && sf.Confidence >= th.MinRelConfidence {
						sfx := ""
						if sessionID == "" {
							sfx = fmt.Sprintf(" *(score: %.1f, conf: %.2f)*", sf.Score, sf.Confidence)
						}
						matched = append(matched, matchedItem{
							fact:   sf.Fact,
							suffix: sfx,
						})
					}
				}
			}
		}
	}

	revokedNotice += s.applySessionSuperseded(ctx, sessionID, refresh, matched)

	if len(matched) == 0 {
		if len(alreadyIDs) > 0 && revokedNotice == "" {
			return fmt.Sprintf("No new memories (%d already active in session). Pass refresh=true if context was compacted.", len(alreadyIDs)), nil
		}
		if revokedNotice != "" {
			if len(alreadyIDs) > 0 {
				return fmt.Sprintf("%s_(+%d active in session)_\n", revokedNotice, len(alreadyIDs)), nil
			}
			return revokedNotice, nil
		}
		if !hasTaskPrompt {
			return fmt.Sprintf("No active pinned memories found for scope [%s] (task rules evaluate on prompt).", scopeLabel), nil
		}
		return fmt.Sprintf("No relevant memories matched threshold (Score >= %.2f, Confidence >= %.2f).", th.MinRelevance, th.MinRelConfidence), nil
	}

	rendered, _ := s.recordSessionItems(ctx, sessionID, matched)
	s.consumeSessionUpdates(ctx, sessionID, consumedUpdates)

	var sb strings.Builder
	sb.WriteString(revokedNotice)
	sb.WriteString(rendered)
	if len(alreadyIDs) > 0 {
		fmt.Fprintf(&sb, "_(+%d active in session)_\n", len(alreadyIDs))
	}
	return sb.String(), nil
}

func (s *Service) RecordTurnState(ctx context.Context, sessionID, rawScope, userInput string) {
	sid := domain.ScopedSessionID(ctx, sessionID)
	inp := strings.TrimSpace(userInput)
	if sid == "" || inp == "" {
		return
	}
	sc := domain.NormalizeScope(rawScope)
	now := time.Now().Unix()
	var baseID int64
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM memories`).Scan(&baseID)
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO turn_state (session_id, scope, last_input, turn_base_id, mutated_ids, mutated, gate_checked, stop_retry, updated_at)
		VALUES (?, ?, ?, ?, '', 0, 0, 0, ?)
		ON CONFLICT(session_id, scope) DO UPDATE SET
			turn_base_id = CASE WHEN turn_state.last_input = excluded.last_input THEN turn_state.turn_base_id ELSE excluded.turn_base_id END,
			mutated_ids = CASE WHEN turn_state.last_input = excluded.last_input THEN turn_state.mutated_ids ELSE '' END,
			mutated = CASE WHEN turn_state.last_input = excluded.last_input THEN turn_state.mutated ELSE 0 END,
			gate_checked = CASE WHEN turn_state.last_input = excluded.last_input THEN turn_state.gate_checked ELSE 0 END,
			stop_retry = CASE WHEN turn_state.last_input = excluded.last_input THEN turn_state.stop_retry ELSE 0 END,
			last_input = excluded.last_input,
			updated_at = excluded.updated_at
	`, sid, sc, inp, baseID, now)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM turn_state WHERE updated_at < ?`, now-7200)
}

func formatMutatedIDsFragment(ids []int64) string {
	var parts []string
	for _, id := range ids {
		if id > 0 {
			parts = append(parts, strconv.FormatInt(id, 10))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "," + strings.Join(parts, ",") + ","
}

func (s *Service) RecordTurnScopeMutatedIDsCtx(ctx context.Context, rawScope string, ids ...int64) {
	s.MarkTurnScopeMutatedCtx(ctx, rawScope)
	frag := formatMutatedIDsFragment(ids)
	if frag == "" {
		return
	}
	sc := domain.NormalizeScope(rawScope)
	if p, ok := domain.AuthPrincipalFromContext(ctx); ok && p.ServerMode && p.Account != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated_ids = mutated_ids || ? WHERE (scope = ? OR ? IN ('global', 'personal')) AND session_id LIKE ?`, frag, sc, sc, "u:"+p.Account+":%")
	} else {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated_ids = mutated_ids || ? WHERE scope = ? OR ? IN ('global', 'personal')`, frag, sc, sc)
	}
}

func (s *Service) RecordTurnMutatedIDsCtx(ctx context.Context, ids ...int64) {
	s.MarkAllTurnsMutatedCtx(ctx)
	frag := formatMutatedIDsFragment(ids)
	if frag == "" {
		return
	}
	if p, ok := domain.AuthPrincipalFromContext(ctx); ok && p.ServerMode && p.Account != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated_ids = mutated_ids || ? WHERE session_id LIKE ?`, frag, "u:"+p.Account+":%")
	} else {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated_ids = mutated_ids || ?`, frag)
	}
}

func (s *Service) TouchTurnSession(ctx context.Context, sessionID, rawScope string) {
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return
	}
	sc := domain.NormalizeScope(rawScope)
	now := time.Now().Unix()
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO turn_state (session_id, scope, last_input, mutated, gate_checked, updated_at)
		VALUES (?, ?, '', 0, 0, ?)
		ON CONFLICT(session_id, scope) DO UPDATE SET
			updated_at = excluded.updated_at
	`, sid, sc, now)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM turn_state WHERE updated_at < ?`, now-7200)
}

func (s *Service) MarkTurnScopeMutatedCtx(ctx context.Context, rawScope string) {
	sc := domain.NormalizeScope(rawScope)
	// In ServerMode, isolate turn_state updates to the acting account so one member's commit never clears another's gate.
	if p, ok := domain.AuthPrincipalFromContext(ctx); ok && p.ServerMode && p.Account != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated = 1 WHERE (scope = ? OR ? = 'global') AND session_id LIKE ?`, sc, sc, "u:"+p.Account+":%")
	} else {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated = 1 WHERE scope = ? OR ? = 'global'`, sc, sc)
	}
	s.bus.Publish("memories")
}

func (s *Service) MarkAllTurnsMutatedCtx(ctx context.Context) {
	if p, ok := domain.AuthPrincipalFromContext(ctx); ok && p.ServerMode && p.Account != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated = 1 WHERE session_id LIKE ?`, "u:"+p.Account+":%")
	} else {
		_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET mutated = 1`)
	}
	s.bus.Publish("memories")
}

func (s *Service) ConsumeTurnPreMutateCandidate(ctx context.Context, sessionID, rawScope, fallbackInput string) string {
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return ""
	}
	sc := domain.NormalizeScope(rawScope)
	cutoff := time.Now().Add(-domain.TurnInputTTL).Unix()
	var lastInput string
	var mutated, gateChecked int
	err := s.db.QueryRowContext(ctx,
		`SELECT last_input, mutated, gate_checked FROM turn_state WHERE session_id = ? AND scope = ? AND updated_at >= ?`,
		sid, sc, cutoff).Scan(&lastInput, &mutated, &gateChecked)
	if err != nil || strings.TrimSpace(lastInput) == "" {
		if fb := strings.TrimSpace(fallbackInput); fb != "" {
			s.RecordTurnState(ctx, sessionID, sc, fb)
			lastInput = fb
			mutated = 0
			gateChecked = 0
		} else {
			return ""
		}
	}
	if mutated != 0 || gateChecked != 0 || strings.TrimSpace(lastInput) == "" {
		return ""
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET gate_checked = 1 WHERE session_id = ? AND scope = ?`, sid, sc)
	return strings.TrimSpace(lastInput)
}

func (s *Service) ResetTurnGateChecked(ctx context.Context, sessionID, rawScope string) {
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return
	}
	sc := domain.NormalizeScope(rawScope)
	_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET gate_checked = 0 WHERE session_id = ? AND scope = ?`, sid, sc)
}

func (s *Service) IsTurnMutated(ctx context.Context, sessionID, rawScope string) bool {
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return false
	}
	sc := domain.NormalizeScope(rawScope)
	var mutated int
	if err := s.db.QueryRowContext(ctx, `SELECT mutated FROM turn_state WHERE session_id = ? AND scope = ?`, sid, sc).Scan(&mutated); err != nil {
		return false
	}
	return mutated != 0
}

func (s *Service) ActiveTurnInput(ctx context.Context, sessionID, rawScope string) string {
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return ""
	}
	sc := domain.NormalizeScope(rawScope)
	cutoff := time.Now().Add(-domain.TurnInputTTL).Unix()
	var lastInput string
	if err := s.db.QueryRowContext(ctx,
		`SELECT last_input FROM turn_state WHERE session_id = ? AND last_input != '' AND updated_at >= ? ORDER BY updated_at DESC, CASE WHEN scope = ? THEN 0 ELSE 1 END ASC LIMIT 1`,
		sid, cutoff, sc).Scan(&lastInput); err != nil {
		return ""
	}
	return strings.TrimSpace(lastInput)
}

type TurnOverrideContext struct {
	PromptContext string
	HasTurnBase   bool
	TurnBaseID    int64
	MutatedIDs    map[int64]bool
}

func (o TurnOverrideContext) IsRuleMutatedInTurn(f domain.Fact) bool {
	if f.IsTeam() || f.ID <= 0 {
		return false
	}
	if o.MutatedIDs[f.ID] {
		return true
	}
	return o.HasTurnBase && f.ID > o.TurnBaseID
}

func formatTurnDialogueContext(assistantTail, userInput string) string {
	user := strings.TrimSpace(userInput)
	if user == "" || len(user) > 1200 {
		return ""
	}
	asst := strings.TrimSpace(assistantTail)
	if asst == "" {
		return "User Reply: " + user
	}
	return "Prior Assistant Proposal: " + domain.TruncateUTF8Bytes(asst, 600) + "\nUser Reply: " + user
}

func (s *Service) ActiveTurnOverride(ctx context.Context, sessionID, rawScope, fallbackPrompt, transcriptPath, clientAssistantTail string) TurnOverrideContext {
	var out TurnOverrideContext
	resolveAsstTail := func() string {
		if t := strings.TrimSpace(clientAssistantTail); t != "" {
			return domain.RedactSecrets(t)
		}
		if domain.IsServerMode(ctx) {
			return ""
		}
		return config.ReadTranscriptAssistantTail(transcriptPath)
	}

	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		fb := strings.TrimSpace(fallbackPrompt)
		if fb != "" && len(fb) <= 1200 {
			out.PromptContext = formatTurnDialogueContext(resolveAsstTail(), fb)
		}
		return out
	}
	sc := domain.NormalizeScope(rawScope)
	cutoff := time.Now().Add(-domain.TurnInputTTL).Unix()
	var lastInput, rawMutIDs string
	var baseID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT last_input, turn_base_id, mutated_ids FROM turn_state WHERE session_id = ? AND last_input != '' AND updated_at >= ? ORDER BY updated_at DESC, CASE WHEN scope = ? THEN 0 ELSE 1 END ASC LIMIT 1`,
		sid, cutoff, sc).Scan(&lastInput, &baseID, &rawMutIDs)
	if err != nil {
		err = s.db.QueryRowContext(ctx,
			`SELECT last_input, turn_base_id, mutated_ids FROM turn_state WHERE session_id = ? AND scope = ? AND updated_at >= ?`,
			sid, sc, cutoff).Scan(&lastInput, &baseID, &rawMutIDs)
	}
	if err != nil {
		fb := strings.TrimSpace(fallbackPrompt)
		if fb != "" && len(fb) <= 1200 {
			out.PromptContext = formatTurnDialogueContext(resolveAsstTail(), fb)
		}
		return out
	}
	out.HasTurnBase = strings.TrimSpace(lastInput) != ""
	out.TurnBaseID = baseID
	if rawMutIDs != "" {
		out.MutatedIDs = make(map[int64]bool)
		for _, tok := range strings.Split(rawMutIDs, ",") {
			if id, perr := strconv.ParseInt(strings.TrimSpace(tok), 10, 64); perr == nil && id > 0 {
				out.MutatedIDs[id] = true
			}
		}
	}
	effLast := domain.FirstNonEmpty(strings.TrimSpace(lastInput), strings.TrimSpace(fallbackPrompt))
	if effLast != "" && len(effLast) <= 1200 {
		out.PromptContext = formatTurnDialogueContext(resolveAsstTail(), effLast)
	}
	return out
}

func (s *Service) HasUnsentPathScopedFacts(ctx context.Context, sessionID string, opts ChainLoadOptions) bool {
	if s == nil {
		return false
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	opts.FilterPaths = true
	if len(opts.Layers) > 0 && !opts.IncludePersonal {
		for _, l := range opts.Layers {
			if strings.HasPrefix(domain.NormalizeScope(l.Scope), "project:") && s.IncludePersonalInProject(ctx) {
				opts.IncludePersonal = true
				break
			}
		}
	}
	facts, _, err := s.LoadActiveFactsForChain(ctx, opts)
	if err != nil || len(facts) == 0 {
		return false
	}
	seen := s.snapshotSessionSeen(ctx, sid, false)
	pendingUpd := s.pendingSessionUpdates(ctx, sid, false)
	for _, f := range facts {
		if len(f.Paths) == 0 {
			continue
		}
		if !seen[f.ID] {
			return true
		}
		if _, upd := pendingUpd[f.ID]; upd {
			return true
		}
	}
	return false
}

func (s *Service) CanSkipMidTurnContext(ctx context.Context, sessionID, prompt, scopesSig string) bool {
	if s == nil {
		return false
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	inp := strings.TrimSpace(prompt)
	if sid == "" || inp == "" {
		return false
	}
	curBus := s.bus.Seq()
	curNotice := s.noticeSeq.Load()
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sent[sid] == nil {
		return false
	}
	stamp, ok := s.turnCache[sid]
	if !ok || stamp.prompt != inp || stamp.scopesSig != scopesSig || stamp.busSeq != curBus || stamp.noticeSeq != curNotice {
		return false
	}
	touchBoundedMapLocked(s.turnCache, &s.turnTouch, sid, now)
	return true
}

func (s *Service) CanSkipMidTurnBaseContext(ctx context.Context, sessionID, prompt, baseSig string) bool {
	if s == nil {
		return false
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	inp := strings.TrimSpace(prompt)
	if sid == "" || inp == "" || baseSig == "" {
		return false
	}
	curBus := s.bus.Seq()
	curNotice := s.noticeSeq.Load()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sent[sid] == nil {
		return false
	}
	stamp, ok := s.turnCache[sid]
	return ok && stamp.prompt == inp && stamp.baseSig == baseSig && stamp.busSeq == curBus && stamp.noticeSeq == curNotice
}

func (s *Service) RecordMidTurnContextStamp(ctx context.Context, sessionID, prompt, scopesSig string, baseSig ...string) {
	if s == nil {
		return
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	inp := strings.TrimSpace(prompt)
	if sid == "" || inp == "" {
		return
	}
	bSig := ""
	if len(baseSig) > 0 {
		bSig = baseSig[0]
	}
	stamp := midTurnContextStamp{
		prompt:    inp,
		scopesSig: scopesSig,
		baseSig:   bSig,
		busSeq:    s.bus.Seq(),
		noticeSeq: s.noticeSeq.Load(),
	}
	now := time.Now()
	s.mu.Lock()
	if s.turnCache == nil {
		s.turnCache = make(map[string]midTurnContextStamp)
	}
	s.turnCache[sid] = stamp
	touchBoundedMapLocked(s.turnCache, &s.turnTouch, sid, now)
	s.mu.Unlock()
}

func (s *Service) SetTurnPartialNotice(ctx context.Context, sessionID, rawScope, notice string) {
	if s == nil || s.db == nil {
		return
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	msg := strings.TrimSpace(notice)
	if sid == "" || msg == "" {
		return
	}
	sc := domain.NormalizeScope(rawScope)
	now := time.Now().Unix()
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO turn_state (session_id, scope, last_input, mutated, gate_checked, partial_notice, updated_at)
		VALUES (?, ?, '', 0, 0, ?, ?)
		ON CONFLICT(session_id, scope) DO UPDATE SET
			partial_notice = excluded.partial_notice,
			updated_at = excluded.updated_at
	`, sid, sc, msg, now)
	s.noticeSeq.Add(1)
}

func (s *Service) ConsumeTurnPartialNotice(ctx context.Context, sessionID, rawScope string) string {
	if s == nil || s.db == nil {
		return ""
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return ""
	}
	sc := domain.NormalizeScope(rawScope)
	cutoff := time.Now().Add(-domain.TurnBaselineTTL).Unix()
	var notice string
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(partial_notice, '') FROM turn_state WHERE session_id = ? AND scope = ? AND updated_at >= ?`,
		sid, sc, cutoff).Scan(&notice); err != nil {
		return ""
	}
	notice = strings.TrimSpace(notice)
	if notice != "" {
		_, _ = s.db.ExecContext(ctx,
			`UPDATE turn_state SET partial_notice = '' WHERE session_id = ? AND scope = ?`,
			sid, sc)
	}
	return notice
}

func (s *Service) MaxTurnStopRetry(ctx context.Context, sessionID string) int {
	if s == nil || s.db == nil {
		return 0
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return 0
	}
	cutoff := time.Now().Add(-domain.TurnBaselineTTL).Unix()
	var retry int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(stop_retry), 0) FROM turn_state WHERE session_id = ? AND updated_at >= ?`,
		sid, cutoff).Scan(&retry); err != nil {
		return 0
	}
	return retry
}

func (s *Service) SetTurnStopRetry(ctx context.Context, sessionID, rawScope string, retry int) {
	if s == nil || s.db == nil {
		return
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return
	}
	if retry < 0 {
		retry = 0
	}
	sc := domain.NormalizeScope(rawScope)
	now := time.Now().Unix()
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO turn_state (session_id, scope, last_input, mutated, gate_checked, stop_retry, updated_at)
		VALUES (?, ?, '', 0, 0, ?, ?)
		ON CONFLICT(session_id, scope) DO UPDATE SET
			stop_retry = excluded.stop_retry,
			updated_at = excluded.updated_at
	`, sid, sc, retry, now)
}

func (s *Service) ClearTurnStopRetries(ctx context.Context, sessionID string) {
	if s == nil || s.db == nil {
		return
	}
	sid := domain.ScopedSessionID(ctx, sessionID)
	if sid == "" {
		return
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE turn_state SET stop_retry = 0 WHERE session_id = ?`, sid)
}
