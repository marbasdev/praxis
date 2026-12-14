package memory

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"praxis/internal/domain"
)

func (s *Service) clearInMemorySessionIDs(ids ...int64) {
	s.mu.Lock()
	for _, seen := range s.sent {
		for _, id := range ids {
			delete(seen, id)
		}
	}
	for _, entry := range s.relCache {
		if entry != nil {
			for _, id := range ids {
				delete(entry.checked, id)
			}
		}
	}
	s.mu.Unlock()
}

func (s *Service) clearSessionIDs(ids ...int64) {
	s.clearInMemorySessionIDs(ids...)
	for _, id := range ids {
		_, _ = s.db.Exec(`DELETE FROM session_sent WHERE memory_id = ?`, id)
	}
}

func (s *Service) checkPersonalOwnership(ctx context.Context, id int64, recScope, recAccount string) error {
	if s.canBypassPersonal(ctx) || !domain.IsUserPrivateScope(ctx, recScope) {
		return nil
	}
	cur := s.CurrentAccount(ctx)
	if (recAccount != "" || domain.IsServerMode(ctx)) && recAccount != cur {
		return fmt.Errorf("permission denied: %s memory #%d belongs to account %q (current: %q)", recScope, id, recAccount, cur)
	}
	return nil
}

func (s *Service) loadOwnedScope(ctx context.Context, id int64) (string, string, error) {
	var scope, curAcc string
	if err := s.db.QueryRowContext(ctx, `SELECT scope, COALESCE(account, '') FROM memories WHERE id = ?`, id).Scan(&scope, &curAcc); err != nil {
		return "", "", fmt.Errorf("memory #%d not found", id)
	}
	if err := s.checkPersonalOwnership(ctx, id, scope, curAcc); err != nil {
		return "", "", err
	}
	return scope, curAcc, nil
}

// ForgetMemories deactivates active memories by ID while keeping session_sent rows so active sessions receive a 1-time [REVOKED] notice.
func (s *Service) ForgetMemories(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	for _, id := range ids {
		var sc, acc string
		if err := s.db.QueryRowContext(ctx, `SELECT scope, COALESCE(account, '') FROM memories WHERE id = ?`, id).Scan(&sc, &acc); err == nil {
			if err := s.checkPersonalOwnership(ctx, id, sc, acc); err != nil {
				return 0, err
			}
			if err := domain.CanModifyScope(ctx, sc); err != nil {
				return 0, err
			}
		}
	}
	var total int64
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			res, err := tx.ExecContext(ctx, `UPDATE memories SET active = 0 WHERE id = ? AND active = 1`, id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				total += n
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	for _, id := range ids {
		_, _ = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO session_sent (session_id, memory_id) SELECT session_id, memory_id FROM session_updates WHERE memory_id = ?`, id)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM session_updates WHERE memory_id = ?`, id)
	}
	// Keep session_sent rows intact until each active session consumes a 1-time [REVOKED] notice
	s.clearInMemorySessionIDs(ids...)
	s.MarkAllTurnsMutatedCtx(ctx)
	return total, nil
}

func (s *Service) UndoMemory(ctx context.Context, id int64) (string, error) {
	var act int
	var recScope, recAcc string
	if err := s.db.QueryRowContext(ctx, `SELECT active, scope, COALESCE(account, '') FROM memories WHERE id = ?`, id).Scan(&act, &recScope, &recAcc); err != nil {
		return "", fmt.Errorf("memory #%d not found", id)
	}
	if err := s.checkPersonalOwnership(ctx, id, recScope, recAcc); err != nil {
		return "", err
	}
	if err := domain.CanModifyScope(ctx, recScope); err != nil {
		return "", err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, scope, COALESCE(account, '') FROM memories WHERE superseded_by = ?`, id)
	if err != nil {
		return "", err
	}
	var children []int64
	var childErr error
	for rows.Next() {
		var cid int64
		var cScope, cAcc string
		if rows.Scan(&cid, &cScope, &cAcc) == nil {
			if err := s.checkPersonalOwnership(ctx, cid, cScope, cAcc); err != nil && childErr == nil {
				childErr = err
			}
			if err := domain.CanModifyScope(ctx, cScope); err != nil && childErr == nil {
				childErr = err
			}
			children = append(children, cid)
		}
	}
	rows.Close()
	if childErr != nil {
		return "", childErr
	}

	privSQL, privArgs := s.privateScopeSQL(ctx, "", true)
	var msg string
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		if act == 1 && len(children) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE memories SET active = 0 WHERE id = ?`, id); err != nil {
				return err
			}
			qArgs := append([]any{id}, privArgs...)
			if _, err := tx.ExecContext(ctx, `
				UPDATE memories
				SET active = 1, superseded_by = NULL
				WHERE superseded_by = ?
				  AND `+privSQL, qArgs...); err != nil {
				return err
			}
			msg = fmt.Sprintf("UNDONE OVERWRITE: deactivated #%d and restored %v", id, children)
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET active = 1, superseded_by = NULL WHERE id = ?`, id); err != nil {
			return err
		}
		msg = fmt.Sprintf("RESTORED: memory #%d is active again", id)
		return nil
	}); err != nil {
		return "", err
	}
	if act == 1 && len(children) > 0 {
		s.clearSessionIDs(append(children, id)...)
	} else {
		s.clearSessionIDs(id)
	}
	s.RecordTurnMutatedIDsCtx(ctx, append(children, id)...)
	return msg, nil
}

func (s *Service) UpdateMemoryFull(ctx context.Context, id int64, rawScope, category string, subCategory *string, content string, pinned *bool, pathsOpt ...[]string) error {
	var curScope, curAcc, curCat, curSub, curPaths, curContent string
	var curPin int
	if err := s.db.QueryRowContext(ctx, `SELECT scope, COALESCE(account, ''), category, COALESCE(sub_category, ''), COALESCE(paths, ''), content, pinned FROM memories WHERE id = ?`, id).Scan(&curScope, &curAcc, &curCat, &curSub, &curPaths, &curContent, &curPin); err != nil {
		return fmt.Errorf("memory #%d not found", id)
	}
	if err := s.checkPersonalOwnership(ctx, id, curScope, curAcc); err != nil {
		return err
	}
	if err := domain.CanModifyScope(ctx, curScope); err != nil {
		return err
	}
	scope := curScope
	if strings.TrimSpace(rawScope) != "" {
		scope = domain.NormalizeScope(rawScope)
	}
	if domain.IsServerMode(ctx) && !domain.IsUserPrivateScope(ctx, curScope) && domain.IsUserPrivateScope(ctx, scope) {
		return fmt.Errorf("permission denied: cannot move shared %s memory #%d into %s scope in server mode", curScope, id, scope)
	}
	if err := domain.CanModifyScope(ctx, scope); err != nil {
		return err
	}
	acc := curAcc
	if acc == "" || (domain.IsUserPrivateScope(ctx, scope) && domain.IsServerMode(ctx)) {
		acc = s.CurrentAccount(ctx)
	}
	cat := curCat
	sub := curSub
	if strings.TrimSpace(category) != "" {
		if strings.Contains(category, "/") && subCategory == nil {
			cat, sub = domain.SplitCategoryAndSub(scope, category, "")
		} else {
			cat = domain.NormalizeCategoryForScope(scope, category)
		}
	}
	if subCategory != nil {
		sub = domain.NormalizeSubCategory(*subCategory)
	}

	txt := curContent
	if strings.TrimSpace(content) != "" {
		if reason := domain.CheckSecurityGuard(content); reason != "" {
			return fmt.Errorf("security guard: %s", reason)
		}
		txt = strings.TrimSpace(content)
	}
	pin := curPin
	if pinned != nil {
		pin = boolToInt(*pinned)
	}
	pathsStr := curPaths
	if len(pathsOpt) > 0 && pathsOpt[0] != nil {
		pathsStr = domain.EncodePathGlobs(pathsOpt[0])
	}
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		if txt != curContent {
			_, err := tx.ExecContext(ctx, `
				UPDATE memories
				SET scope = ?, account = ?, category = ?, sub_category = ?, paths = ?, content = ?, pinned = ?,
				    refine_cursor_log_id = COALESCE((SELECT MAX(id) FROM guardrail_logs), refine_cursor_log_id)
				WHERE id = ?`, scope, acc, cat, sub, pathsStr, txt, pin, id)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE memories SET scope = ?, account = ?, category = ?, sub_category = ?, paths = ?, content = ?, pinned = ? WHERE id = ?`, scope, acc, cat, sub, pathsStr, txt, pin, id)
		return err
	}); err != nil {
		return err
	}
	if txt != curContent {
		_, _ = s.db.ExecContext(ctx, `
			INSERT INTO session_updates (session_id, memory_id, prev_content, updated_at)
			SELECT session_id, ?, ?, CURRENT_TIMESTAMP FROM session_sent WHERE memory_id = ?
			ON CONFLICT(session_id, memory_id) DO UPDATE SET updated_at = CURRENT_TIMESTAMP
		`, id, curContent, id)
	}
	s.clearSessionIDs(id)
	s.RecordTurnMutatedIDsCtx(ctx, id)
	s.RegisterTaxonomyAppendOnly(ctx, scope, cat, sub)
	if txt != curContent || cat != curCat || sub != curSub {
		s.emitMutation(ctx, MutationEvent{
			Scope:       scope,
			Category:    cat,
			SubCategory: sub,
			ActionKind:  "update",
			MemoryID:    id,
			Content:     txt,
		})
	}
	return nil
}

func (s *Service) AdvanceRefineCursors(ctx context.Context, cursors map[int64]int64) (int, error) {
	if s == nil || s.db == nil || len(cursors) == 0 {
		return 0, nil
	}
	var maxLogID int64
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM guardrail_logs`).Scan(&maxLogID)
	advanced := 0
	for id, targetCur := range cursors {
		if id <= 0 {
			continue
		}
		recScope, _, err := s.loadOwnedScope(ctx, id)
		if err != nil {
			return advanced, err
		}
		if err := domain.CanModifyScope(ctx, recScope); err != nil {
			return advanced, err
		}
		cur := targetCur
		if maxLogID > cur {
			cur = maxLogID
		}
		if cur <= 0 {
			continue
		}
		res, err := s.db.ExecContext(ctx, `
			UPDATE memories
			SET refine_cursor_log_id = CASE WHEN COALESCE(refine_cursor_log_id, 0) < ? THEN ? ELSE refine_cursor_log_id END
			WHERE id = ? AND active = 1`, cur, cur, id)
		if err != nil {
			return advanced, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			advanced++
		}
	}
	return advanced, nil
}

func (s *Service) UpdateMemoryAccount(ctx context.Context, id int64, rawAccount string) error {
	recScope, _, err := s.loadOwnedScope(ctx, id)
	if err != nil {
		return err
	}
	if err := domain.CanModifyScope(ctx, recScope); err != nil {
		return err
	}
	acc := domain.NormalizeAccount(rawAccount)
	if acc == "" {
		acc = s.CurrentAccount(ctx)
	}
	if domain.IsServerMode(ctx) && domain.IsUserPrivateScope(ctx, recScope) && acc != s.CurrentAccount(ctx) {
		return fmt.Errorf("permission denied: cannot reassign %s memory #%d across accounts in server mode", recScope, id)
	}
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE memories SET account = ? WHERE id = ?`, acc, id)
		return err
	}); err != nil {
		return err
	}
	s.clearSessionIDs(id)
	s.bus.Publish("memories")
	return nil
}

func (s *Service) UpdateMemoryTags(ctx context.Context, id int64, rawTags string) error {
	scope, _, err := s.loadOwnedScope(ctx, id)
	if err != nil {
		return err
	}
	if err := domain.CanModifyScope(ctx, scope); err != nil {
		return err
	}
	parts := strings.FieldsFunc(rawTags, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '#'
	})
	tags := domain.NormalizeTags(scope, parts)
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE memories SET tags = ? WHERE id = ?`, strings.Join(tags, " "), id)
		return err
	}); err != nil {
		return err
	}
	s.clearSessionIDs(id)
	s.bus.Publish("memories")
	return nil
}

func (s *Service) PurgeTombstones(ctx context.Context, scopeFilter string) (int64, error) {
	sc := strings.TrimSpace(scopeFilter)
	if domain.IsServerMode(ctx) && !domain.IsUserPrivateScope(ctx, sc) {
		if err := domain.RequireAdmin(ctx); err != nil {
			return 0, err
		}
	}
	privSQL, privArgs := s.privateScopeSQL(ctx, "", true)
	var n int64
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		selArgs := append([]any{sc, sc}, privArgs...)
		rows, err := tx.QueryContext(ctx, `
			SELECT superseded_by, content FROM memories
			WHERE active = 0 AND superseded_by IS NOT NULL AND (? = '' OR scope = ?)
			  AND `+privSQL+`
			ORDER BY id ASC`, selArgs...)
		if err == nil {
			byParent := make(map[int64][]string)
			for rows.Next() {
				var pid int64
				var c string
				if rows.Scan(&pid, &c) == nil && strings.TrimSpace(c) != "" {
					byParent[pid] = append(byParent[pid], strings.TrimSpace(c))
				}
			}
			rows.Close()
			for pid, items := range byParent {
				var existing string
				_ = tx.QueryRowContext(ctx, `SELECT COALESCE(replaces_text, '') FROM memories WHERE id = ?`, pid).Scan(&existing)
				seen := make(map[string]bool)
				var merged []string
				for _, line := range strings.Split(existing, "\n") {
					if line = strings.TrimSpace(line); line != "" && !seen[line] {
						seen[line] = true
						merged = append(merged, line)
					}
				}
				for _, it := range items {
					if !seen[it] {
						seen[it] = true
						merged = append(merged, it)
					}
				}
				if _, perr := tx.ExecContext(ctx, `UPDATE memories SET replaces_text = ? WHERE id = ?`, strings.Join(merged, "\n"), pid); perr != nil {
					return perr
				}
			}
		}

		delArgs := append([]any{sc, sc}, privArgs...)
		_, _ = tx.ExecContext(ctx, `DELETE FROM session_sent WHERE memory_id IN (SELECT id FROM memories WHERE active = 0 AND (? = '' OR scope = ?) AND `+privSQL+`)`, delArgs...)
		res, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE active = 0 AND (? = '' OR scope = ?) AND `+privSQL, delArgs...)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	}); err != nil {
		return 0, err
	}
	if n > 0 {
		s.bus.Publish("memories")
	}
	return n, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *Service) RecalibrateConfidence(ctx context.Context, scopeFilter string) (int, error) {
	if err := domain.RequireAdmin(ctx); err != nil {
		return 0, err
	}
	ev := s.router.EvalForTask(ctx, domain.TaskCalibrate)
	if ev == nil {
		return 0, fmt.Errorf("no active evaluation engine configured")
	}
	cal, ok := ev.(domain.ConfidenceCalibrator)
	if !ok || !domain.EvaluatorSupportsTask(ev, domain.TaskCalibrate) {
		return 0, fmt.Errorf("active engine %q uses native System 1 confidence or does not support batch recalibration", ev.Name())
	}

	sc := strings.TrimSpace(scopeFilter)
	privSQL, privArgs := s.privateScopeSQL(ctx, "", true)
	qArgs := append([]any{sc, sc}, privArgs...)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, scope, COALESCE(account, ''), category, COALESCE(sub_category, ''), tags, content, pinned
		FROM memories
		WHERE active = 1 AND (? = '' OR scope = ?)
		  AND `+privSQL+`
		ORDER BY scope ASC, id ASC`, qArgs...)
	if err != nil {
		return 0, err
	}
	byScope := make(map[string][]domain.Fact)
	var scopeOrder []string
	for rows.Next() {
		var f domain.Fact
		var tagStr string
		var pin int
		if err := rows.Scan(&f.ID, &f.Scope, &f.Account, &f.Category, &f.SubCategory, &tagStr, &f.Content, &pin); err != nil {
			rows.Close()
			return 0, err
		}
		f.Pinned = pin == 1
		f.Tags = parseTagStr(tagStr)
		if _, seen := byScope[f.Scope]; !seen {
			scopeOrder = append(scopeOrder, f.Scope)
		}
		byScope[f.Scope] = append(byScope[f.Scope], f)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(scopeOrder) == 0 {
		return 0, nil
	}

	updates := make(map[int64]float64)
	for _, scopeName := range scopeOrder {
		evalStart := time.Now()
		part, err := cal.CalibrateConfidence(ctx, scopeName, byScope[scopeName])
		s.router.RecordTelemetry(ctx, domain.TaskCalibrate, ev, evalStart, len(byScope[scopeName]), err)
		if err != nil {
			return 0, err
		}
		for id, conf := range part {
			updates[id] = domain.Clamp(conf, 0.05, 1.00)
		}
	}
	if len(updates) == 0 {
		return 0, nil
	}

	updated := 0
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		for id, conf := range updates {
			res, err := tx.ExecContext(ctx, `UPDATE memories SET confidence = ? WHERE id = ? AND active = 1`, conf, id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				updated++
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if updated > 0 {
		s.bus.Publish("memories")
	}
	return updated, nil
}
