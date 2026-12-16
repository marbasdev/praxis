package dashboard

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"praxis/internal/domain"
)

type ssrGuardrailLogsData struct {
	Lang       string
	OOB        bool
	ServerMode bool
	CanAdmin   bool
	Query      domain.GuardrailLogQuery
	Scopes     []string
	Page       domain.GuardrailLogPage
	Retention  domain.RetentionPolicy
	PageNums   []string
	PageSizes  []int
	PageInfo   string
	IsFiltered bool
}

func parseGuardrailQuery(q url.Values) domain.GuardrailLogQuery {
	st := strings.ToLower(strings.TrimSpace(q.Get("gr_state")))
	if st == "" {
		st = strings.ToLower(strings.TrimSpace(q.Get("state")))
	}
	if st == "" {
		st = "all"
	}
	src := strings.TrimSpace(q.Get("gr_source"))
	if src == "" {
		src = strings.TrimSpace(q.Get("source"))
	}
	sc := strings.TrimSpace(q.Get("gr_scope"))
	if _, hasGrScope := q["gr_scope"]; !hasGrScope {
		sc = strings.TrimSpace(q.Get("scope"))
	}
	page, _ := strconv.Atoi(domain.FirstNonEmpty(q.Get("gr_page"), q.Get("page")))
	pageSize, _ := strconv.Atoi(domain.FirstNonEmpty(q.Get("gr_page_size"), q.Get("page_size")))
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 10
	}
	return domain.GuardrailLogQuery{
		Scope:    sc,
		State:    st,
		Source:   src,
		Page:     page,
		PageSize: pageSize,
	}
}

func resolveKnownScopes(ctx context.Context, d Deps, extra ...string) []string {
	facets, _ := d.Memory.GetDashboardFacets(ctx)
	scopes := facets.Scopes
	if len(scopes) == 0 {
		scopes = []string{"global", "personal"}
	}
	for _, ex := range extra {
		ex = strings.TrimSpace(ex)
		if ex == "" {
			continue
		}
		found := false
		for _, s := range scopes {
			if s == ex {
				found = true
				break
			}
		}
		if !found {
			scopes = append([]string{ex}, scopes...)
		}
	}
	return scopes
}

func buildGuardrailLogsView(ctx context.Context, d Deps, lang string, q url.Values, oob bool) (ssrGuardrailLogsData, error) {
	gq := parseGuardrailQuery(q)
	pageRes, err := d.Guardrail.QueryGuardrailLogsPage(ctx, gq)
	if err != nil {
		return ssrGuardrailLogsData{}, err
	}
	scopes := resolveKnownScopes(ctx, d, gq.Scope)
	isFiltered := (gq.State != "" && gq.State != "all") || gq.Source != ""
	return ssrGuardrailLogsData{
		Lang:       lang,
		OOB:        oob,
		ServerMode: domain.IsServerMode(ctx),
		CanAdmin:   domain.CanAccessAdminFeatures(ctx),
		Query:      gq,
		Scopes:     scopes,
		Page:       pageRes,
		Retention:  d.Guardrail.GetRetentionPolicy(ctx),
		PageNums:   buildPageNums(pageRes.Page, pageRes.TotalPages),
		PageSizes:  []int{10, 20, 50},
		PageInfo:   formatPageRangeInfo(lang, pageRes.Page, pageRes.PageSize, pageRes.FilteredCount, pageRes.TotalCount, isFiltered, "검증 기록", "verification logs", "logs"),
		IsFiltered: isFiltered,
	}, nil
}

func buildConfHistSectionData(ctx context.Context, d Deps, lang, calScope string, scopes []string) ssrCalibrateData {
	sc := strings.TrimSpace(calScope)
	if len(scopes) == 0 {
		scopes = resolveKnownScopes(ctx, d, sc)
	}
	stats, _ := d.Memory.GetDashboardStatsForScope(ctx, sc)
	return ssrCalibrateData{
		Lang:            lang,
		Thresholds:      d.Memory.GetThresholds(ctx),
		HistScope:       sc,
		HistActiveCount: stats.ActiveCount,
		Histogram:       buildHistogramData(stats.ConfidenceBins, false),
		Scopes:          scopes,
	}
}

func buildGuardrailsView(ctx context.Context, d Deps, lang string, q url.Values, scopes []string) ssrGuardrailsData {
	if len(scopes) == 0 {
		scopes = resolveKnownScopes(ctx, d)
	}
	grQuery := url.Values{}
	for k, v := range q {
		if strings.HasPrefix(k, "gr_") {
			grQuery[k] = v
		}
	}
	grLogs, _ := buildGuardrailLogsView(ctx, d, lang, grQuery, false)
	if len(grLogs.Scopes) > 0 {
		scopes = grLogs.Scopes
	}
	return ssrGuardrailsData{
		Lang:          lang,
		Scopes:        scopes,
		GuardrailLogs: grLogs,
	}
}

func buildCalibrateView(ctx context.Context, d Deps, lang string, q url.Values, scopes []string) ssrCalibrateData {
	calScope := strings.TrimSpace(q.Get("cal_scope"))
	return buildConfHistSectionData(ctx, d, lang, calScope, scopes)
}

func registerSSRCalibrateRoutes(mux *http.ServeMux, d Deps) {
	mux.HandleFunc("/ui/guardrails", getHX(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		view := buildGuardrailsView(r.Context(), d, lang, r.URL.Query(), nil)
		writeHTMLTemplate(w, "guardrails_section", view)
	}))

	mux.HandleFunc("/ui/calibrate", getHX(requireAdminRoute(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		view := buildCalibrateView(r.Context(), d, lang, r.URL.Query(), nil)
		writeHTMLTemplate(w, "calibrate_section", view)
	})))

	mux.HandleFunc("/ui/calibrate/histogram", getHX(requireAdminRoute(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		q := r.URL.Query()
		calScope := q.Get("cal_scope")
		if _, ok := q["cal_scope"]; !ok {
			calScope = q.Get("scope")
		}
		view := buildConfHistSectionData(r.Context(), d, lang, calScope, nil)
		writeHTMLTemplate(w, "conf_hist_section", view)
	})))

	mux.HandleFunc("/ui/guardrail-logs", getHX(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		view, err := buildGuardrailLogsView(r.Context(), d, lang, r.URL.Query(), false)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeHTMLTemplate(w, "guardrail_logs_section", view)
	}))

	renderGuardrailLogsAfterMutation := func(w http.ResponseWriter, r *http.Request, lang, msg string) {
		r.Form.Set("gr_page", "1")
		view, err := buildGuardrailLogsView(r.Context(), d, lang, r.Form, false)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		setHXTriggers(w, msg, false, false)
		writeHTMLTemplate(w, "guardrail_logs_section", view)
	}

	mux.HandleFunc("/ui/guardrail-logs/retention", postHX(requireAdminRoute(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		days, err := strconv.Atoi(strings.TrimSpace(r.FormValue("retention_days")))
		if err != nil {
			http.Error(w, "invalid retention_days", http.StatusBadRequest)
			return
		}
		pol, deleted, err := d.Guardrail.SetGuardrailRetentionPolicy(r.Context(), days, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		msg := formatRetentionToast(lang, "Guardrail log policy saved", "가드레일 기록 보관 정책 저장", pol.GuardrailDays, deleted)
		renderGuardrailLogsAfterMutation(w, r, lang, msg)
	})))

	mux.HandleFunc("/ui/guardrail-logs/cleanup", postHX(requireAdminRoute(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		sc := strings.TrimSpace(r.FormValue("gr_scope"))
		if _, has := r.Form["gr_scope"]; !has {
			sc = strings.TrimSpace(r.FormValue("scope"))
		}
		days := 7
		if raw := strings.TrimSpace(r.FormValue("older_than_days")); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 0 {
				http.Error(w, "invalid older_than_days", http.StatusBadRequest)
				return
			}
			days = v
		}
		incBlocked := strings.TrimSpace(r.FormValue("include_blocked")) == "1"
		deleted, err := d.Guardrail.CleanupGuardrailLogs(r.Context(), sc, days, incBlocked)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		enMsg := fmt.Sprintf("Cleaned %d guardrail logs", deleted)
		if !incBlocked {
			enMsg = fmt.Sprintf("Cleaned %d PASS logs (blocked violations preserved)", deleted)
		}
		var koMsg string
		switch {
		case deleted == 0:
			koMsg = "선택한 조건에 정리할 가드레일 기록이 없습니다"
		case incBlocked:
			koMsg = fmt.Sprintf("가드레일 검증 기록 %d건 정리 완료 (위반 · 차단 포함)", deleted)
		default:
			koMsg = fmt.Sprintf("가드레일 통과(PASS) 기록 %d건 정리 완료 (위반 · 차단 이력 보존)", deleted)
		}
		renderGuardrailLogsAfterMutation(w, r, lang, langText(lang, enMsg, koMsg))
	})))

	mux.HandleFunc("/ui/thresholds", postHX(requireAdminRoute(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		ctx := r.Context()
		var target domain.Thresholds
		toast := langText(lang, "Thresholds saved", "판단 임계값 저장 완료")
		if r.FormValue("reset") == "1" {
			target = domain.DefaultThresholds()
			toast = langText(lang, "Thresholds reset", "임계값 기본값 복원 완료")
		} else {
			pf := func(k string, def float64) float64 {
				if v, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue(k)), 64); err == nil {
					return v
				}
				return def
			}
			cur := d.Memory.GetThresholds(ctx)
			target = domain.Thresholds{
				MinPermanent:     pf("min_permanent", cur.MinPermanent),
				MinConfidence:    pf("min_confidence", cur.MinConfidence),
				PinInvariant:     pf("pin_invariant", cur.PinInvariant),
				MinRelevance:     pf("min_relevance", cur.MinRelevance),
				MinRelConfidence: pf("min_rel_confidence", cur.MinRelConfidence),
			}
		}
		saved, err := d.Memory.SaveThresholds(ctx, target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		calScope := r.FormValue("cal_scope")
		view := buildConfHistSectionData(ctx, d, lang, calScope, nil)
		view.Thresholds = saved
		setHXTriggers(w, toast, false, false)
		writeHTMLTemplate(w, "thresholds_card", view)
	})))

	mux.HandleFunc("/ui/calibrate-confidence", postHX(requireAdminRoute(func(w http.ResponseWriter, r *http.Request) {
		ctx := domain.WithAdminBypass(r.Context())
		lang := requestLang(r)
		calScope := r.FormValue("cal_scope")
		if _, hasCal := r.Form["cal_scope"]; !hasCal {
			calScope = r.FormValue("scope")
		}
		updated, err := d.Memory.RecalibrateConfidence(ctx, calScope)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		scopeLabel := strings.TrimSpace(calScope)
		if scopeLabel == "" {
			scopeLabel = langText(lang, "all scopes", "전체 스코프")
		}
		toast := langText(lang,
			fmt.Sprintf("Recalibrated %d active memories (%s)", updated, scopeLabel),
			fmt.Sprintf("[%s] 활성 기억 %d건 개별 확신도 재산정 완료", scopeLabel, updated),
		)
		view := buildConfHistSectionData(ctx, d, lang, calScope, nil)
		body, err := renderSSRTemplate("conf_hist_section", view)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if memView, mErr := buildMemoriesView(r.Context(), d, lang, r.Form, true); mErr == nil {
			if memBody, rErr := renderSSRTemplate("memories_section", memView); rErr == nil {
				body = append(body, []byte("\n<div class=\"card\" id=\"memoriesSection\" hx-swap-oob=\"innerHTML\">")...)
				body = append(body, memBody...)
				body = append(body, []byte("</div>")...)
			}
		}
		setHXTriggers(w, toast, false, false)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		_, _ = w.Write(body)
	})))

	mux.HandleFunc("/ui/probe", postHX(requireAdminRoute(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		res, err := d.Memory.DiagnoseRelevance(r.Context(), r.FormValue("scope"), r.FormValue("query"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		passCnt := len(res.Pinned)
		scored := make([]ssrScoredProbeItem, 0, len(res.Scored))
		for _, s := range res.Scored {
			ok := s.Score >= res.Thresholds.MinRelevance && s.Confidence >= res.Thresholds.MinRelConfidence
			if ok {
				passCnt++
			}
			pct := math.Min(100, math.Max(2, (s.Score/5.0)*100.0))
			scored = append(scored, ssrScoredProbeItem{
				ID:         s.ID,
				Content:    s.Content,
				Score:      s.Score,
				Confidence: s.Confidence,
				Pass:       ok,
				Pct:        pct,
			})
		}
		writeHTMLTemplate(w, "probe_results", ssrProbeResultsData{
			Lang:       lang,
			ElapsedMs:  res.ElapsedMs,
			PassCount:  passCnt,
			TotalCount: max(res.TotalCount, len(res.Pinned)+len(res.Scored)),
			Pinned:     res.Pinned,
			Scored:     scored,
		})
	})))

	mux.HandleFunc("/ui/verify", postHX(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		ctx := domain.WithVerifySource(r.Context(), "ui:verify")
		out, err := d.Guardrail.VerifyPlan(ctx, r.FormValue("plan"), r.FormValue("scope"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		grLogs, _ := buildGuardrailLogsView(r.Context(), d, lang, r.Form, true)
		writeHTMLTemplate(w, "verify_results", ssrVerifyResultsData{
			Passed:        strings.HasPrefix(out, "PASS"),
			Output:        out,
			GuardrailLogs: grLogs,
		})
	}))

	mux.HandleFunc("/ui/modal/guardrail-refine", getHX(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		ctx := r.Context()
		q := r.URL.Query()
		sc := strings.TrimSpace(domain.FirstNonEmpty(q.Get("refine_scope"), q.Get("gr_scope"), q.Get("scope")))
		ruleID, _ := strconv.ParseInt(strings.TrimSpace(q.Get("rule_id")), 10, 64)
		logID, _ := strconv.ParseInt(strings.TrimSpace(q.Get("log_id")), 10, 64)
		writeHTMLTemplate(w, "modal_guardrail_refine", ssrGuardrailRefineModalData{
			Lang:   lang,
			Scope:  sc,
			RuleID: ruleID,
			LogID:  logID,
			Scopes: resolveKnownScopes(ctx, d, sc),
		})
	}))

	mux.HandleFunc("/ui/guardrail-logs/refine/suggest", postHX(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		ctx := domain.WithAdminBypass(r.Context())
		sc := strings.TrimSpace(domain.FirstNonEmpty(r.FormValue("refine_scope"), r.FormValue("gr_scope")))
		ruleID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("rule_id")), 10, 64)
		logID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("log_id")), 10, 64)
		items, srcLabel, err := d.Guardrail.SuggestRuleRefinements(ctx, sc, ruleID, logID)
		view := ssrGuardrailRefineModalData{
			Lang:        lang,
			Scope:       sc,
			RuleID:      ruleID,
			LogID:       logID,
			SourceLabel: srcLabel,
			Items:       items,
		}
		if err != nil {
			view.Error = err.Error()
		}
		writeHTMLTemplate(w, "guardrail_refine_plan", view)
	}))

	mux.HandleFunc("/ui/guardrail-logs/refine/apply", postHX(func(w http.ResponseWriter, r *http.Request) {
		lang := requestLang(r)
		ctx := domain.WithAdminBypass(r.Context())
		checkedSet := make(map[string]bool)
		var items []domain.GuardrailRuleRefinement
		for _, idxStr := range r.Form["item_idx"] {
			idxStr = strings.TrimSpace(idxStr)
			if idxStr == "" {
				continue
			}
			checkedSet[idxStr] = true
			id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("item_"+idxStr+"_id")), 10, 64)
			if err != nil || id <= 0 {
				continue
			}
			txt := strings.TrimSpace(r.FormValue("item_" + idxStr + "_content"))
			if txt == "" {
				continue
			}
			rawPaths := strings.TrimSpace(r.FormValue("item_" + idxStr + "_paths"))
			items = append(items, domain.GuardrailRuleRefinement{
				ID:             id,
				RefinedContent: txt,
				SuggestedPaths: domain.NormalizePathGlobs([]string{rawPaths}),
			})
		}
		dismissed := make(map[int64]int64)
		totalItems, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("total_items")))
		for i := 0; i < totalItems; i++ {
			idxStr := strconv.Itoa(i)
			if checkedSet[idxStr] {
				continue
			}
			id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("item_"+idxStr+"_id")), 10, 64)
			if err != nil || id <= 0 {
				continue
			}
			maxLogID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("item_"+idxStr+"_max_log_id")), 10, 64)
			dismissed[id] = maxLogID
		}
		updated, skipped, err := d.Guardrail.ApplyRuleRefinements(ctx, items, dismissed)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var toast string
		switch {
		case updated > 0 && skipped > 0:
			toast = langText(lang,
				fmt.Sprintf("Refined %d rule(s), kept %d as-is", updated, skipped),
				fmt.Sprintf("규칙 %d건 다듬기 반영 · %d건 현행 유지(이력 스킵)", updated, skipped),
			)
		case updated == 0 && skipped > 0:
			toast = langText(lang,
				fmt.Sprintf("Kept %d rule(s) as-is (current friction logs dismissed)", skipped),
				fmt.Sprintf("규칙 %d건 현행 유지 처리 완료 (현재 차단 이력 스킵)", skipped),
			)
		default:
			toast = langText(lang,
				fmt.Sprintf("Refined %d rule(s) from guardrail friction", updated),
				fmt.Sprintf("차단 이력 분석 기반 규칙 %d건 다듬기 반영 완료", updated),
			)
		}
		r.Form.Set("gr_page", "1")
		grView, err := buildGuardrailLogsView(r.Context(), d, lang, r.Form, false)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		body, err := renderSSRTemplate("guardrail_logs_section", grView)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if memView, mErr := buildMemoriesView(r.Context(), d, lang, url.Values{}, true); mErr == nil {
			if memBody, rErr := renderSSRTemplate("memories_section", memView); rErr == nil {
				body = append(body, []byte("\n<div class=\"card\" id=\"memoriesSection\" hx-swap-oob=\"innerHTML\">")...)
				body = append(body, memBody...)
				body = append(body, []byte("</div>")...)
			}
		}
		setHXTriggers(w, toast, true, false)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		_, _ = w.Write(body)
	}))
}
