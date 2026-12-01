package progress

import (
	"context"
	"fmt"
	"strings"
	"time"

	"praxis/internal/domain"
)

func splitDetailLines(details, summary string) []string {
	var lines []string
	for _, raw := range strings.Split(details, "\n") {
		if line := strings.TrimSpace(raw); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 1 && lines[0] == strings.TrimSpace(summary) {
		return nil
	}
	return lines
}

func ParseProgressTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05-07:00",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.In(time.Local), true
		}
	}
	for _, utcLayout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	} {
		if t, err := time.ParseInLocation(utcLayout, s, time.UTC); err == nil {
			return t.In(time.Local), true
		}
	}
	return time.Time{}, false
}

func extractProgressDateTime(r *domain.ProgressRecord) {
	sum := strings.TrimSpace(r.Summary)
	if r.Source == "git_sync" && len(sum) >= 12 && sum[0] == '(' && sum[11] == ')' && sum[5] == '-' && sum[8] == '-' {
		r.Date = sum[1:11]
	}
	ts := strings.TrimSpace(r.UpdatedAt)
	if ts == "" {
		ts = strings.TrimSpace(r.CreatedAt)
	}
	if localT, ok := ParseProgressTimestamp(ts); ok {
		r.UpdatedAt = localT.Format(time.RFC3339)
		if r.Date == "" {
			r.Date = localT.Format("2006-01-02")
		}
		r.Time = localT.Format("15:04")
		return
	}
	if len(ts) >= 10 && r.Date == "" {
		r.Date = ts[:10]
	}
	if len(ts) >= 16 {
		r.Time = ts[11:16]
	}
	if r.Date == "" {
		r.Date = "recent"
	}
}

func (s *Service) RecordProgress(ctx context.Context, in domain.ProgressInput) (domain.ProgressRecord, error) {
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		return domain.ProgressRecord{}, fmt.Errorf("progress summary cannot be empty")
	}
	nextStep := strings.TrimSpace(in.NextStep)
	details := strings.TrimSpace(in.Details)
	trackRaw := strings.TrimSpace(in.Track)
	if reason := domain.CheckSecurityGuard(trackRaw + "\n" + summary + "\n" + details + "\n" + nextStep); reason != "" {
		return domain.ProgressRecord{}, fmt.Errorf("security guard: %s", reason)
	}
	sc := domain.NormalizeScope(in.Scope)
	if err := domain.CanModifyScope(ctx, sc); err != nil {
		return domain.ProgressRecord{}, err
	}
	rawCat := strings.TrimSpace(in.Category)
	if rawCat == "" && trackRaw != "" {
		rawCat = "general"
	}
	cat, sub := domain.SplitCategoryAndSub(sc, rawCat, in.SubCategory)
	track := domain.EffectiveProgressTrack(trackRaw, cat, sub)
	src := strings.TrimSpace(in.Source)
	if src == "" {
		src = "agent"
	}
	sha := strings.TrimSpace(in.CommitSHA)
	if len(sha) > 12 {
		sha = sha[:12]
	}
	sid := strings.TrimSpace(in.SessionID)
	if sid == "" && src != "git_sync" && src != "memory_sync" {
		sid = s.mem.ResolveEffectiveSessionID(ctx, sc, "")
	}
	memStr := domain.FormatInt64IDList(in.MemoryIDs)
	acc := strings.TrimSpace(in.Account)
	if domain.IsServerMode(ctx) || acc == "" {
		if s.mem != nil {
			acc = s.mem.CurrentAccount(ctx)
		} else {
			acc = domain.EffectivePrincipalAccount(ctx)
		}
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO project_progress (scope, account, session_id, track, category, sub_category, summary, details, next_step, memory_ids, commit_sha, source, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`, sc, acc, sid, track, cat, sub, summary, details, nextStep, memStr, sha, src)
	if err != nil {
		return domain.ProgressRecord{}, err
	}
	s.notifyProgressChange()
	id, _ := res.LastInsertId()
	return s.GetProgressByID(ctx, id)
}

func (s *Service) GetProgressByID(ctx context.Context, id int64) (domain.ProgressRecord, error) {
	var r domain.ProgressRecord
	var memStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, scope, COALESCE(account, ''), COALESCE(session_id, ''), COALESCE(track, ''), category, COALESCE(sub_category, ''),
		       summary, COALESCE(details, ''), COALESCE(next_step, ''),
		       COALESCE(memory_ids, ''), COALESCE(commit_sha, ''), COALESCE(source, 'manual'),
		       COALESCE(created_at, ''), COALESCE(updated_at, '')
		FROM project_progress WHERE id = ?
	`, id).Scan(&r.ID, &r.Scope, &r.Account, &r.SessionID, &r.Track, &r.Category, &r.SubCategory,
		&r.Summary, &r.Details, &r.NextStep, &memStr, &r.CommitSHA, &r.Source, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return domain.ProgressRecord{}, fmt.Errorf("progress #%d not found", id)
	}
	r.ProjectName = domain.ProjectShortName(r.Scope)
	r.Track = domain.EffectiveProgressTrack(r.Track, r.Category, r.SubCategory)
	r.MemoryIDs = domain.ParseInt64IDList(memStr)
	r.Kind = domain.ProgressWorkKind(r.Source, r.CommitSHA, r.MemoryIDs)
	r.DetailsLines = splitDetailLines(r.Details, r.Summary)
	extractProgressDateTime(&r)
	return r, nil
}

func authorizeProgressMutation(ctx context.Context, cur domain.ProgressRecord) error {
	if err := domain.CanModifyScope(ctx, cur.Scope); err != nil {
		return err
	}
	if domain.IsServerMode(ctx) {
		if curAcc := domain.EffectivePrincipalAccount(ctx); cur.Account == "" || cur.Account != curAcc {
			if err := domain.RequireAdmin(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) UpdateProgress(ctx context.Context, id int64, in domain.ProgressInput) error {
	cur, err := s.GetProgressByID(ctx, id)
	if err != nil {
		return err
	}
	if err := authorizeProgressMutation(ctx, cur); err != nil {
		return err
	}
	sc := cur.Scope
	if strings.TrimSpace(in.Scope) != "" {
		sc = domain.NormalizeScope(in.Scope)
	}
	if domain.IsServerMode(ctx) && !domain.IsUserPrivateScope(ctx, cur.Scope) && domain.IsUserPrivateScope(ctx, sc) {
		return fmt.Errorf("permission denied: cannot move shared %s progress #%d into %s scope in server mode", cur.Scope, id, sc)
	}
	if err := domain.CanModifyScope(ctx, sc); err != nil {
		return err
	}
	sid := cur.SessionID
	if strings.TrimSpace(in.SessionID) != "" {
		sid = strings.TrimSpace(in.SessionID)
	} else if sid == "" && cur.Source != "git_sync" && cur.Source != "memory_sync" {
		if csid := s.mem.ResolveEffectiveSessionID(ctx, sc, ""); csid != "" {
			sid = csid
		}
	}
	cat, sub := cur.Category, cur.SubCategory
	if strings.TrimSpace(in.Category) != "" || strings.TrimSpace(in.SubCategory) != "" {
		rawCat := in.Category
		if strings.TrimSpace(rawCat) == "" {
			rawCat = cur.Category
		}
		cat, sub = domain.SplitCategoryAndSub(sc, rawCat, in.SubCategory)
	}
	track := cur.Track
	if strings.TrimSpace(in.Track) != "" {
		track = strings.TrimSpace(in.Track)
	} else if strings.TrimSpace(in.Category) != "" || strings.TrimSpace(in.SubCategory) != "" {
		if cur.Track == domain.EffectiveProgressTrack("", cur.Category, cur.SubCategory) {
			track = domain.EffectiveProgressTrack("", cat, sub)
		}
	}
	summary := cur.Summary
	if strings.TrimSpace(in.Summary) != "" {
		summary = strings.TrimSpace(in.Summary)
	}
	details := cur.Details
	if in.Details != "" {
		details = strings.TrimSpace(in.Details)
	}
	nextStep := strings.TrimSpace(in.NextStep)
	if reason := domain.CheckSecurityGuard(track + "\n" + summary + "\n" + details + "\n" + nextStep); reason != "" {
		return fmt.Errorf("security guard: %s", reason)
	}
	memStr := domain.FormatInt64IDList(cur.MemoryIDs)
	if in.MemoryIDs != nil {
		memStr = domain.FormatInt64IDList(in.MemoryIDs)
	}
	sha := cur.CommitSHA
	if strings.TrimSpace(in.CommitSHA) != "" {
		sha = strings.TrimSpace(in.CommitSHA)
		if len(sha) > 12 {
			sha = sha[:12]
		}
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE project_progress
		SET scope = ?, session_id = ?, track = ?, category = ?, sub_category = ?, summary = ?, details = ?, next_step = ?,
		    memory_ids = ?, commit_sha = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, sc, sid, track, cat, sub, summary, details, nextStep, memStr, sha, id)
	if err == nil {
		s.notifyProgressChange()
	}
	return err
}

func (s *Service) DeleteProgress(ctx context.Context, id int64) error {
	cur, err := s.GetProgressByID(ctx, id)
	if err != nil {
		return err
	}
	if err := authorizeProgressMutation(ctx, cur); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM project_progress WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("progress #%d not found", id)
	}
	s.notifyProgressChange()
	return nil
}

func (s *Service) GetProgressOverviewByTrack(ctx context.Context, rawScope, trackFilter, categoryFilter, explicitRepo string) (domain.ProgressOverview, error) {
	return s.GetProgressOverviewPaged(ctx, rawScope, trackFilter, categoryFilter, explicitRepo, 1, 200)
}

func (s *Service) GetProgressOverviewPaged(ctx context.Context, rawScope, trackFilter, categoryFilter, explicitRepo string, page, pageSize int) (domain.ProgressOverview, error) {
	sc := strings.TrimSpace(rawScope)
	if sc == "" {
		sc = s.TopProjectScope(ctx)
	}
	return s.GetProgressOverviewWithQuery(ctx, domain.ProgressQuery{
		Scope:        sc,
		Track:        trackFilter,
		Category:     categoryFilter,
		ExplicitRepo: explicitRepo,
		Page:         page,
		PageSize:     pageSize,
	})
}
