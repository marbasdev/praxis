package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"praxis/internal/domain"
	"praxis/internal/inference/providers"
	"praxis/internal/testkit"
	thttp "praxis/internal/transport/http"
)

func TestModularStaticAssetsDNSRebindingAndPinPreservation(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})
	svc := deps.Memory

	if _, err := svc.CommitMemory(ctx, "핵심 고정 불변 규칙", "architecture", "project:ui"); err != nil {
		t.Fatalf("CommitMemory: %v", err)
	}

	h := NewHandler(deps)
	ts := httptest.NewServer(h)
	defer ts.Close()

	for _, tc := range []struct {
		path, ctype, want string
	}{
		{"/", "text/html", `/assets/styles.css`},
		{"/assets/styles.css", "text/css", "--bg:"},
		{"/assets/ui.js", "application/javascript", "dashboardApp"},
		{"/assets/vendor/htmx.min.js", "application/javascript", "htmx"},
		{"/assets/vendor/alpine.min.js", "application/javascript", "MutationObserver"},
	} {
		resp, err := http.Get(ts.URL + tc.path)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: status=%v err=%v", tc.path, resp, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(resp.Header.Get("Content-Type"), tc.ctype) || !strings.Contains(string(body), tc.want) {
			t.Fatalf("GET %s unexpected Content-Type %q or missing %q", tc.path, resp.Header.Get("Content-Type"), tc.want)
		}
	}

	rebindReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18095/api/records", nil)
	rebindReq.Host = "evil-rebind.attacker.example:18095"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rebindReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected DNS rebinding Host header to be blocked with 403, got %d", rec.Code)
	}

	crossSiteReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18095/api/records", nil)
	crossSiteReq.Header.Set("Sec-Fetch-Site", "cross-site")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossSiteReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("expected Sec-Fetch-Site: cross-site to be blocked with 403, got %d", crossRec.Code)
	}

	if err := svc.UpdateMemoryFull(ctx, 1, "", "", nil, "수정된 핵심 고정 불변 규칙 (svc)", nil); err != nil {
		t.Fatalf("UpdateMemoryFull partial failed: %v", err)
	}
	if page, _ := svc.QueryRecordsPage(ctx, domain.RecordQuery{Scope: "project:ui", State: "all", PageSize: 50}); len(page.Records) != 1 || !page.Records[0].Pinned || page.Records[0].Content != "수정된 핵심 고정 불변 규칙 (svc)" {
		t.Fatalf("expected nil pinned pointer to preserve Pinned=true, got %+v", page.Records)
	}
	if code, body := doHX(t, http.MethodPost, ts.URL+"/ui/memories/update", url.Values{
		"id": {"1"}, "scope": {"project:ui"}, "category": {"architecture"},
		"content": {"수정된 핵심 고정 불변 규칙"}, "pinned": {"1"},
	}); code != http.StatusOK {
		t.Fatalf("POST /ui/memories/update failed (%d): %s", code, body)
	}
	if page, _ := svc.QueryRecordsPage(ctx, domain.RecordQuery{Scope: "project:ui", State: "all", PageSize: 50}); len(page.Records) != 1 || !page.Records[0].Pinned || page.Records[0].Content != "수정된 핵심 고정 불변 규칙" {
		t.Fatalf("expected /ui/memories/update to preserve Pinned=true, got %+v", page.Records)
	}

	if _, err := svc.CommitMemory(ctx, "   ", "architecture", "project:ui"); err == nil {
		t.Fatalf("expected whitespace-only CommitMemory to fail")
	}
	if emptyCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/memories/commit", url.Values{"new_scope": {"project:ui"}, "candidate": {"  "}}); emptyCode != http.StatusBadRequest {
		t.Fatalf("expected POST /ui/memories/commit with empty candidate to return 400, got %d", emptyCode)
	}

	flideSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok","model":"OmniJev/OneJev1.6-0.8B","format":"bf16","engine":"flide","version":"0.2.0"}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"name":"OmniJev/OneJev1.6-0.8B","description":"0.8B System 1 decider"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer flideSrv.Close()

	if discCode, discHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/discover-jev", url.Values{"jev_api_url": {flideSrv.URL}}); discCode != http.StatusOK || !strings.Contains(discHTML, "OmniJev/OneJev1.6-0.8B") {
		t.Fatalf("expected POST /ui/engines/discover-jev to discover OmniJev/OneJev1.6-0.8B (status=%d):\n%s", discCode, discHTML)
	}
	if provCode, provHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/save", url.Values{
		"provider": {"jev"}, "jev_api_url": {flideSrv.URL}, "jev_model": {"OmniJev/OneJev1.6-0.8B"},
	}); provCode != http.StatusOK || !strings.Contains(provHTML, "OmniJev/OneJev1.6-0.8B") {
		t.Fatalf("POST /ui/engines/save for Flide failed (%d):\n%s", provCode, provHTML)
	}
	if cfg := svc.GetConfigMap(ctx); cfg["jev_model"] != "OmniJev/OneJev1.6-0.8B" {
		t.Fatalf("expected saved jev_model=OmniJev/OneJev1.6-0.8B, got %q", cfg["jev_model"])
	}
}

func TestServerSideRecordsPaginationStatsFacetsAndLookup(t *testing.T) {
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})
	svc := deps.Memory

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	commitOne := func(scope, account, cat, subCat, text string) {
		t.Helper()
		if code, body := doHX(t, http.MethodPost, ts.URL+"/ui/memories/commit", url.Values{
			"new_scope": {scope}, "new_account": {account}, "new_category": {cat}, "new_sub_category": {subCat}, "candidate": {text},
		}); code != http.StatusOK {
			t.Fatalf("POST /ui/memories/commit (%s) failed (%d): %s", text, code, body)
		}
	}

	for i := 1; i <= 23; i++ {
		commitOne("project:scale", "", "architecture", "storage", fmt.Sprintf("대용량 페이지네이션 검증 항목 %02d", i))
	}
	commitOne("personal", "alice", "preference", "naming", "정확한 언더스코어 토큰 foo_bar 매칭 규칙")
	commitOne("personal", "bob", "preference", "naming", "언더스코어 오탐 방지용 fooXbar 규칙")

	recResp, err := http.Get(ts.URL + "/api/records")
	if err != nil || recResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/records failed: %v", err)
	}
	var stPage domain.RecordPage
	_ = json.NewDecoder(recResp.Body).Decode(&stPage)
	_ = recResp.Body.Close()
	if len(stPage.Records) != 20 || stPage.PageSize != 20 || stPage.TotalRecords != 25 || stPage.TotalPages != 2 {
		t.Fatalf("expected capped page_size=20 out of 25 (2 pages), got %+v", stPage)
	}

	ctx := context.Background()
	if stats, err := svc.GetDashboardStatsForScope(ctx, ""); err != nil || stats.ActiveCount != 25 || stats.ConfidenceBins[4] != 25 {
		t.Fatalf("unexpected global stats (%v): %+v", err, stats)
	}
	if facets, err := svc.GetDashboardFacets(ctx); err != nil || len(facets.Accounts) < 2 || len(facets.Categories) < 2 || len(facets.SubCategories["preference"]) == 0 {
		t.Fatalf("expected distinct facets (%v): %+v", err, facets)
	}

	rootResp, err := http.Get(ts.URL + "/")
	if err != nil || rootResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: %v", err)
	}
	rootBytes, _ := io.ReadAll(rootResp.Body)
	_ = rootResp.Body.Close()
	if !strings.Contains(string(rootBytes), "alice") || !strings.Contains(string(rootBytes), "bob") {
		t.Fatalf("expected SSR / to render account facets alice & bob")
	}

	qResp, err := http.Get(ts.URL + "/api/records?q=foo_bar&state=active&page=1&page_size=10")
	if err != nil || qResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/records?q=foo_bar failed: %v", err)
	}
	var qPage domain.RecordPage
	_ = json.NewDecoder(qResp.Body).Decode(&qPage)
	_ = qResp.Body.Close()
	if qPage.FilteredRecords != 1 || len(qPage.Records) != 1 || !strings.Contains(qPage.Records[0].Content, "foo_bar") {
		t.Fatalf("expected exact 1 match for literal underscore foo_bar, got %+v", qPage)
	}

	idsResp, err := http.Get(ts.URL + "/api/records?scope=project:scale&state=active&ids_only=1")
	if err != nil || idsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/records?ids_only=1 failed: %v", err)
	}
	var idsPayload struct {
		IDs []int64 `json:"ids"`
	}
	_ = json.NewDecoder(idsResp.Body).Decode(&idsPayload)
	_ = idsResp.Body.Close()
	if len(idsPayload.IDs) != 23 {
		t.Fatalf("expected 23 matching active IDs for project:scale, got %d", len(idsPayload.IDs))
	}

	if detCode, detHTML := doHX(t, http.MethodGet, ts.URL+"/ui/modal/detail?id=24", nil); detCode != http.StatusOK || !strings.Contains(detHTML, "foo_bar") {
		t.Fatalf("expected GET /ui/modal/detail?id=24 to return foo_bar record (status=%d)", detCode)
	}
	if lookedUp, err := svc.GetRecordsByIDs(ctx, []int64{1, 24, 25}); err != nil || len(lookedUp) != 3 {
		t.Fatalf("expected 3 looked-up records (%v), got %d", err, len(lookedUp))
	}
}

func TestSessionFilterConsolidationCapAndLanguageDropdown(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})
	svc := deps.Memory

	_, _ = svc.CommitMemory(ctx, "세션 A에 로드될 첫 번째 아키텍처 규칙", "architecture", "project:alpha")
	_, _ = svc.CommitMemory(ctx, "세션 A에 로드될 두 번째 아키텍처 규칙", "architecture", "project:alpha")
	_, _ = svc.CommitMemory(ctx, "세션 B에만 로드될 별도 프로젝트 규칙", "architecture", "project:beta")

	_, _ = svc.QuerySessionMemory(ctx, "sess-alpha-123456", "아키텍처 작업", "", "project:alpha", false)
	_, _ = svc.QuerySessionMemory(ctx, "sess-beta-654321", "별도 작업", "", "project:beta", false)

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	uiResp, err := http.Get(ts.URL + "/")
	if err != nil || uiResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	htmlStr := string(uiBody)
	for _, needle := range []string{`id="langSelect"`, `id="filterSession"`, `id="daemonBadge"`} {
		if !strings.Contains(htmlStr, needle) {
			t.Fatalf("expected UI HTML to contain %q", needle)
		}
	}
	for _, forbidden := range []string{`id="btnRestartDaemon"`, `id="btnRefresh"`} {
		if strings.Contains(htmlStr, forbidden) {
			t.Fatalf("expected UI header HTML to omit %q", forbidden)
		}
	}

	if memCode, memHTML := doHX(t, http.MethodGet, ts.URL+"/ui/memories", nil); memCode != http.StatusOK || !strings.Contains(memHTML, "sess-alpha-123456") || !strings.Contains(memHTML, "sess-beta-654321") {
		t.Fatalf("expected 2 active sessions in /ui/memories (status=%d)", memCode)
	}

	sessResp, err := http.Get(ts.URL + "/api/records?session_id=sess-alpha-123456&state=active")
	if err != nil || sessResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/records?session_id=sess-alpha-123456 failed: %v", err)
	}
	var sessPage domain.RecordPage
	_ = json.NewDecoder(sessResp.Body).Decode(&sessPage)
	_ = sessResp.Body.Close()
	if sessPage.FilteredRecords != 2 || len(sessPage.Records) != 2 || sessPage.Records[0].Scope != "project:alpha" || sessPage.Records[1].Scope != "project:alpha" {
		t.Fatalf("expected 2 project:alpha records in sess-alpha-123456, got %+v", sessPage)
	}

	tokResp, err := http.Get(ts.URL + "/api/records?q=session:sess-beta&state=active")
	if err != nil || tokResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/records?q=session:sess-beta failed: %v", err)
	}
	var tokPage domain.RecordPage
	_ = json.NewDecoder(tokResp.Body).Decode(&tokPage)
	_ = tokResp.Body.Close()
	if tokPage.FilteredRecords != 1 || tokPage.Records[0].Scope != "project:beta" {
		t.Fatalf("expected 1 project:beta record for q=session:sess-beta, got %+v", tokPage)
	}

	tooLong := strings.Repeat("가", domain.MaxConsolidatedRunes+1)
	if badCode, badBody := doHX(t, http.MethodPost, ts.URL+"/ui/consolidate/execute", url.Values{
		"merge_scope": {"project:alpha"}, "merge_category": {"architecture"}, "ids": {"1", "2"}, "merge_pinned": {"1"}, "content": {tooLong},
	}); badCode != http.StatusBadRequest {
		t.Fatalf("expected >%d-char consolidation to fail with 400, got %d (%s)", domain.MaxConsolidatedRunes, badCode, badBody)
	}

	if okCode, okBody := doHX(t, http.MethodPost, ts.URL+"/ui/consolidate/execute", url.Values{
		"merge_scope": {"project:alpha"}, "merge_category": {"architecture"}, "ids": {"1", "2"}, "merge_pinned": {"1"},
		"content": {"세션 A의 첫 번째·두 번째 아키텍처 규칙을 하나로 통합한 간결한 원칙"},
	}); okCode != http.StatusOK {
		t.Fatalf("expected concise consolidation to succeed, got %d (%s)", okCode, okBody)
	}
}

func TestSSRv3PartialsNewestSortQuickTabsAndEngineActiveIsolation(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})
	svc := deps.Memory

	_, _ = svc.CommitMemory(ctx, "오래된 핵심 고정 규칙 #1", "architecture", "project:ssr")
	_, _ = svc.CommitMemory(ctx, "방금 추가한 일반 최신 규칙 #2", "architecture", "project:ssr")
	pinnedFalse := false
	sub := ""
	if err := svc.UpdateMemoryFull(domain.WithAdminBypass(ctx), 2, "project:ssr", "architecture", &sub, "방금 추가한 일반 최신 규칙 #2", &pinnedFalse); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	getBody := func(path string) string {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: status=%v err=%v", path, resp, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return string(b)
	}

	activeHTML := getBody("/ui/memories?state=active")
	if idxNew, idxOld := strings.Index(activeHTML, "방금 추가한 일반 최신 규칙 #2"), strings.Index(activeHTML, "오래된 핵심 고정 규칙 #1"); idxNew < 0 || idxOld < 0 || idxNew >= idxOld {
		t.Fatalf("expected newest general memory #2 BEFORE older pinned memory #1 (idxNew=%d, idxOld=%d)", idxNew, idxOld)
	}
	if pinnedHTML := getBody("/ui/memories?state=pinned"); !strings.Contains(pinnedHTML, "오래된 핵심 고정 규칙 #1") || strings.Contains(pinnedHTML, "방금 추가한 일반 최신 규칙 #2") {
		t.Fatalf("expected state=pinned partial to contain ONLY #1")
	}
	if generalHTML := getBody("/ui/memories?state=general"); !strings.Contains(generalHTML, "방금 추가한 일반 최신 규칙 #2") || strings.Contains(generalHTML, "오래된 핵심 고정 규칙 #1") {
		t.Fatalf("expected state=general partial to contain ONLY unpinned #2")
	}

	noHXReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/engines/save", strings.NewReader("provider=gemini"))
	noHXReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	noHXResp, err := http.DefaultClient.Do(noHXReq)
	if err != nil || noHXResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected POST /ui/engines/save without HX-Request header to return 403, got %v (%v)", noHXResp, err)
	}
	_ = noHXResp.Body.Close()

	hxReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/engines/save", strings.NewReader(url.Values{"provider": {"gemini"}, "gemini_model": {"gemini-3.5-flash-lite"}}.Encode()))
	hxReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hxReq.Header.Set("HX-Request", "true")
	hxResp, err := http.DefaultClient.Do(hxReq)
	if err != nil || hxResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/engines/save with HX-Request failed: %v (%v)", hxResp, err)
	}
	saveHTMLBytes, _ := io.ReadAll(hxResp.Body)
	_ = hxResp.Body.Close()
	saveHTML := string(saveHTMLBytes)
	if !strings.Contains(hxResp.Header.Get("HX-Trigger"), "praxisToast") || !strings.Contains(saveHTML, `id="engineActiveBadge"`) || strings.Contains(saveHTML, `id="providerBadge"`) {
		t.Fatalf("expected HX-Trigger toast and in-tab engineActiveBadge without topbar providerBadge OOB")
	}
	if strings.Contains(getBody("/"), `id="providerBadge"`) {
		t.Fatalf("expected topbar header NOT to render #providerBadge")
	}

	jevPreviewHTML := getBody("/ui/engines?view=jev")
	if !strings.Contains(jevPreviewHTML, "ACTIVE: GEMINI · PREVIEW: JEV (Unsaved)") {
		t.Fatalf("expected preview mode badge, got:\n%s", jevPreviewHTML)
	}
	catIdx := strings.Index(jevPreviewHTML, `id="jevCatalog"`)
	if catIdx < 0 {
		t.Fatalf("expected #jevCatalog in preview HTML")
	}
	jevCatalogHTML := jevPreviewHTML[catIdx:]
	if routeIdx := strings.Index(jevCatalogHTML, `id="taskRoutingSection"`); routeIdx >= 0 {
		jevCatalogHTML = jevCatalogHTML[:routeIdx]
	}
	if strings.Contains(jevCatalogHTML, `class="badge b-ok"`) || !strings.Contains(jevCatalogHTML, `Selected`) {
		t.Fatalf("expected muted 'Selected' badge without green ACTIVE badge inside #jevCatalog:\n%s", jevCatalogHTML)
	}

	if resetEnginesHTML := getBody("/ui/engines"); !strings.Contains(resetEnginesHTML, `id="pane-gemini"`) || !strings.Contains(resetEnginesHTML, `>ACTIVE: GEMINI<`) {
		t.Fatalf("expected /ui/engines without view param to reset to active pane-gemini")
	}
	if detailHTML := getBody("/ui/modal/detail?id=1"); !strings.Contains(detailHTML, `hx-post="/ui/memories/update"`) || !strings.Contains(detailHTML, "오래된 핵심 고정 규칙 #1") {
		t.Fatalf("expected SSR detail modal for #1, got:\n%s", detailHTML)
	}

	langReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/lang", strings.NewReader("lang=ko"))
	langReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	langReq.Header.Set("HX-Request", "true")
	langResp, err := http.DefaultClient.Do(langReq)
	if err != nil || langResp.StatusCode != http.StatusOK || langResp.Header.Get("HX-Refresh") != "true" {
		t.Fatalf("POST /ui/lang failed: %v (%v)", langResp, err)
	}
	_ = langResp.Body.Close()
}

func TestDashboardSecurityHardeningAndDevHotReloadGate(t *testing.T) {
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{
		DaemonStatusFn: func() thttp.DaemonPortState {
			return thttp.DaemonPortState{PID: 1001, ListenAddr: "127.0.0.1:18095", ConfiguredPort: 18095, ActivePort: 18095}
		},
		ApplyDaemonPortFn: func(_ context.Context, dp, gp int) (thttp.DaemonPortApplyResult, error) {
			return thttp.DaemonPortApplyResult{
				ListenAddr: fmt.Sprintf("127.0.0.1:%d", dp), ActiveDaemonPort: dp,
				NewURL: fmt.Sprintf("http://127.0.0.1:%d", dp), ActiveGGUFPort: gp,
			}, nil
		},
	})
	svc := deps.Memory

	ctx := context.Background()
	if err := svc.SaveConfig(ctx, map[string]string{"typesafe_api_key": "secret-typesafe-token"}); err != nil {
		t.Fatal(err)
	}

	var leakedAuth string
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			leakedAuth = auth
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"foreign/model"}]}`))
	}))
	defer foreignSrv.Close()

	h := NewHandler(deps)

	emptyHostReq := httptest.NewRequest(http.MethodGet, "/", nil)
	emptyHostReq.Host = ""
	emptyHostRec := httptest.NewRecorder()
	h.ServeHTTP(emptyHostRec, emptyHostReq)
	if emptyHostRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for empty Host header, got %d", emptyHostRec.Code)
	}

	ts := httptest.NewServer(h)
	defer ts.Close()

	rootResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	rootBytes, _ := io.ReadAll(rootResp.Body)
	_ = rootResp.Body.Close()
	if rootResp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		rootResp.Header.Get("X-Frame-Options") != "DENY" ||
		rootResp.Header.Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(rootResp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("missing expected security headers: %+v", rootResp.Header)
	}
	if !strings.Contains(string(rootBytes), `praxisRefreshEngines from:body`) {
		t.Fatalf("expected layout #enginesSection to listen for praxisRefreshEngines event")
	}

	xssScope := `global"',alert(1),"`
	memCode, memHTML := doHX(t, http.MethodGet, ts.URL+"/ui/memories?scope="+url.QueryEscape(xssScope), nil)
	if memCode != http.StatusOK || strings.Contains(memHTML, xssScope) || strings.Contains(memHTML, `",alert(1),`) || strings.Contains(memHTML, `',alert(1),`) {
		t.Fatalf("detected unescaped x-data XSS breakout in /ui/memories (code=%d):\n%s", memCode, memHTML)
	}

	if dlCode, dlHTML := doHX(t, http.MethodGet, ts.URL+"/ui/engines/download-box", nil); dlCode != http.StatusOK || !strings.Contains(dlHTML, `id="engineDownloadBox"`) {
		t.Fatalf("expected GET /ui/engines/download-box to render #engineDownloadBox (code=%d):\n%s", dlCode, dlHTML)
	}
	if discCode, discHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/discover-jev", url.Values{"jev_api_url": {foreignSrv.URL + "/v1"}}); discCode != http.StatusOK || !strings.Contains(discHTML, "foreign/model") {
		t.Fatalf("POST /ui/engines/discover-jev failed (%d):\n%s", discCode, discHTML)
	}
	if leakedAuth != "" {
		t.Fatalf("security failure: leaked stored Authorization header %q to foreign discovery URL", leakedAuth)
	}

	portReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/ports/save", strings.NewReader(url.Values{"daemon_port": {"19295"}, "gguf_port": {"19288"}}.Encode()))
	portReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	portReq.Header.Set("HX-Request", "true")
	portReq.AddCookie(&http.Cookie{Name: "praxis_lang", Value: "ko"})
	portResp, err := http.DefaultClient.Do(portReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = portResp.Body.Close()
	rawTrigger := portResp.Header.Get("HX-Trigger")
	for i := 0; i < len(rawTrigger); i++ {
		if rawTrigger[i] >= 0x80 {
			t.Fatalf("expected pure ASCII \\uXXXX-escaped HX-Trigger header, got non-ASCII byte at %d: %q", i, rawTrigger)
		}
	}
	if !strings.Contains(rawTrigger, `\u`) {
		t.Fatalf("expected Korean HX-Trigger toast to contain \\uXXXX escapes, got %q", rawTrigger)
	}

	cwdTmp := t.TempDir()
	t.Chdir(cwdTmp)
	liveThemePath := filepath.Join(cwdTmp, "internal", "transport", "dashboard", "assets", "theme.js")
	_ = os.MkdirAll(filepath.Dir(liveThemePath), 0o755)
	_ = os.WriteFile(liveThemePath, []byte("// HOTRELOAD_GATE_MARKER\n"), 0o644)

	t.Setenv("PRAXIS_DEV_HOTRELOAD", "")
	resOff, err := http.Get(ts.URL + "/assets/theme.js")
	if err != nil {
		t.Fatal(err)
	}
	bodyOff, _ := io.ReadAll(resOff.Body)
	_ = resOff.Body.Close()
	if strings.Contains(string(bodyOff), "HOTRELOAD_GATE_MARKER") {
		t.Fatalf("expected embedded theme.js when PRAXIS_DEV_HOTRELOAD is unset, got live override")
	}

	t.Setenv("PRAXIS_DEV_HOTRELOAD", "1")
	resOn, err := http.Get(ts.URL + "/assets/theme.js")
	if err != nil {
		t.Fatal(err)
	}
	bodyOn, _ := io.ReadAll(resOn.Body)
	_ = resOn.Body.Close()
	if !strings.Contains(string(bodyOn), "HOTRELOAD_GATE_MARKER") {
		t.Fatalf("expected live theme.js override when PRAXIS_DEV_HOTRELOAD=1, got %q", string(bodyOn))
	}
}

func TestAIConsolidationSuggestAndOneClickConfirm(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.FullStubEval{StubEval: testkit.StubEval{EvalName: "mock-ai-planner", Decision: testkit.InsertDecision("architecture", "invariant")}}
	deps := newTestDeps(t, ":memory:", eval, "", thttp.DashboardHooks{})
	svc := deps.Memory

	_, _ = svc.CommitMemory(ctx, "UI 템플릿 파일은 800줄 미만으로 유지한다", "architecture/ui", "project:ai-merge")
	_, _ = svc.CommitMemory(ctx, "커스텀 CSS 및 JS 자산 파일도 800줄 미만으로 분리한다", "architecture/ui", "project:ai-merge")
	_, _ = svc.CommitMemory(ctx, "데이터베이스 트랜잭션은 WAL 모드로 동작한다", "database/schema", "project:ai-merge")
	_, _ = svc.CommitMemoryFull(ctx, "분포 패널은 2단 타일 맵으로 표시한다", "architecture", "", "", "project:ai-merge")

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	modalResp, err := http.Get(ts.URL + "/ui/modal/consolidate")
	if err != nil || modalResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/modal/consolidate failed: %v", err)
	}
	modalBytes, _ := io.ReadAll(modalResp.Body)
	_ = modalResp.Body.Close()
	if !strings.Contains(string(modalBytes), `hx-post="/ui/consolidate/suggest"`) || !strings.Contains(string(modalBytes), `<option value="project:ai-merge" selected>`) {
		t.Fatalf("expected AI Recommend modal defaulting to project:ai-merge")
	}

	sugCode, sugHTML := doHX(t, http.MethodPost, ts.URL+"/ui/consolidate/suggest", url.Values{"merge_scope": {"project:ai-merge"}})
	if sugCode != http.StatusOK {
		t.Fatalf("POST /ui/consolidate/suggest failed: %d", sugCode)
	}
	for _, needle := range []string{
		`id="btnConfirmAIMerge"`, `value="1,2"`, `동일 카테고리 중복 통합`, `mock-ai-planner`,
		`AI Merge Recommendations`, `AI Re-categorize`, `value="observability"`,
	} {
		if !strings.Contains(sugHTML, needle) {
			t.Fatalf("expected unified AI suggestion partial to contain %q, got:\n%s", needle, sugHTML)
		}
	}

	applyForm := url.Values{
		"merge_scope": {"project:ai-merge"}, "group_idx": {"0"}, "group_0_ids": {"1,2"},
		"group_0_cat": {"architecture/ui"}, "group_0_pinned": {"1"}, "group_0_content": {"통합된 카테고리 규칙 요약"},
		"item_idx": {"0"}, "item_0_id": {"4"}, "item_0_cat": {"architecture"}, "item_0_sub": {"observability"},
	}
	appReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/consolidate/apply-plan", strings.NewReader(applyForm.Encode()))
	appReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	appReq.Header.Set("HX-Request", "true")
	appResp, err := http.DefaultClient.Do(appReq)
	if err != nil || appResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/consolidate/apply-plan failed: %v (%v)", appResp, err)
	}
	_ = appResp.Body.Close()
	if !strings.Contains(appResp.Header.Get("HX-Trigger"), "praxisCloseModal") {
		t.Fatalf("expected praxisCloseModal HX-Trigger after apply-plan")
	}

	page, err := svc.QueryRecordsPage(ctx, domain.RecordQuery{Scope: "project:ai-merge", State: "active", Page: 1, PageSize: 20})
	if err != nil || len(page.Records) != 3 || page.Records[0].ID != 5 || !page.Records[0].Pinned {
		t.Fatalf("expected 3 active records with pinned #5 merged rule, got %+v (%v)", page.Records, err)
	}
	if rec4, _ := svc.GetRecordsByIDs(ctx, []int64{4}); len(rec4) != 1 || rec4[0].SubCategory != "observability" || rec4[0].Content != "분포 패널은 2단 타일 맵으로 표시한다" {
		t.Fatalf("expected #4 re-categorized to observability with untouched content, got %+v", rec4)
	}
}

func TestIndividualConfidenceAndRecalibration(t *testing.T) {
	ctx := context.Background()

	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		prompt := ""
		if len(req.Messages) > 0 {
			prompt = req.Messages[len(req.Messages)-1].Content
		}
		var content string
		switch {
		case strings.Contains(prompt, "Assign an individual semantic confidence"):
			content = `{"items":[{"id":1,"confidence":0.97},{"id":2,"confidence":0.92},{"id":3,"confidence":0.82}]}`
		case strings.Contains(prompt, "Current Task:"):
			content = `{"items":[{"id":2,"score":4.4,"confidence":0.93},{"id":3,"score":4.1,"confidence":0.68}]}`
		default:
			content = `{"category":"architecture","sub_category":"core","tags":["test"],"tier":"rule","cardinality":"additive","is_permanent":0.90,"is_global_invariant":0.40,"confidence":0.91,"action":"INSERT","conflict_fact_ids":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, content)
	}))
	defer llm.Close()

	ev := providers.NewOpenAICompatibleAdapter(llm.URL+"/v1", "qwen3:4b", "")
	deps := newTestDeps(t, ":memory:", ev, "", thttp.DashboardHooks{})
	svc := deps.Memory

	for _, txt := range []string{
		"CGO 없이 순수 Go로만 빌드한다",
		"API 타임아웃은 기본 10초로 설정한다",
		"주석은 가급적 간결한 문장을 선호한다",
	} {
		if _, err := svc.CommitMemory(ctx, txt, "architecture", "project:conf"); err != nil {
			t.Fatal(err)
		}
	}
	pinTrue := true
	sub := "build"
	if err := svc.UpdateMemoryFull(domain.WithAdminBypass(ctx), 1, "project:conf", "architecture", &sub, "CGO 없이 순수 Go로만 빌드한다", &pinTrue); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	calCode, calHTML := doHX(t, http.MethodPost, ts.URL+"/ui/calibrate-confidence?lang=ko", url.Values{"cal_scope": {"project:conf"}, "scope": {"project:conf"}})
	if calCode != http.StatusOK {
		t.Fatalf("POST /ui/calibrate-confidence failed: %d", calCode)
	}
	for _, want := range []string{`id="calHistScope"`, `<option value="project:conf" selected>`, `id="confHist"`, "conf 0.97", "conf 0.92", "conf 0.82"} {
		if !strings.Contains(calHTML, want) {
			t.Fatalf("expected recalibrated SSR response to contain %q, got:\n%s", want, calHTML)
		}
	}

	if stats, err := svc.GetDashboardStatsForScope(ctx, ""); err != nil || stats.ConfidenceBins[1] != 1 || stats.ConfidenceBins[3] != 1 || stats.ConfidenceBins[4] != 1 {
		t.Fatalf("expected individualized distribution [0 1 0 1 1], got %+v err=%v", stats, err)
	}

	pCode, pHTML := doHX(t, http.MethodPost, ts.URL+"/ui/probe", url.Values{"scope": {"project:conf"}, "query": {"API 타임아웃 확인"}})
	if pCode != http.StatusOK || !strings.Contains(pHTML, "PASS · 4.4 · conf 0.93") || !strings.Contains(pHTML, "DROP · 4.1 · conf 0.68") {
		t.Fatalf("expected probe results to show per-item PASS/DROP with Score and Conf (code=%d):\n%s", pCode, pHTML)
	}
}

func TestTelemetryDashboardGuardrailAndReset(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})

	if _, err := deps.Memory.CommitMemory(ctx, "Always run gofmt on Go packages", "architecture", "project:telui"); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Guardrail.VerifyPlan(ctx, "Run gofmt across cmd/ and internal/", "project:telui"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	grResp, err := http.Get(ts.URL + "/ui/guardrail-logs?gr_scope=project:telui")
	if err != nil {
		t.Fatal(err)
	}
	grBodyBytes, _ := io.ReadAll(grResp.Body)
	_ = grResp.Body.Close()
	if grResp.StatusCode != http.StatusOK || (!strings.Contains(string(grBodyBytes), "ms</span>") && !strings.Contains(string(grBodyBytes), "s</span>")) {
		t.Fatalf("expected elapsed latency badge in /ui/guardrail-logs (%d)", grResp.StatusCode)
	}

	engResp, err := http.Get(ts.URL + "/ui/engines?view=gemini")
	if err != nil {
		t.Fatal(err)
	}
	engBytes, _ := io.ReadAll(engResp.Body)
	_ = engResp.Body.Close()
	engHTML := string(engBytes)
	if strings.Count(engHTML, `id="telemetrySummaryBadge"`) != 1 {
		t.Fatalf("expected exactly 1 #telemetrySummaryBadge, got %d", strings.Count(engHTML, `id="telemetrySummaryBadge"`))
	}
	if telIdx, pillsIdx := strings.Index(engHTML, `id="evalTelemetryPanel"`), strings.Index(engHTML, `id="enginePills"`); telIdx < 0 || pillsIdx < 0 || telIdx > pillsIdx {
		t.Fatalf("expected #evalTelemetryPanel above #enginePills (tel=%d, pills=%d)", telIdx, pillsIdx)
	}
	for _, want := range []string{`id="btnResetTelemetry"`, `id="telemetryTaskChart"`, `id="telemetryEngineChart"`, `id="telemetrySparkChart"`, "noop · "} {
		if !strings.Contains(engHTML, want) {
			t.Fatalf("expected %q in /ui/engines HTML", want)
		}
	}

	for _, tc := range []struct{ tw, want string }{{"7d", "7d:"}, {"all", "All:"}} {
		wResp, err := http.Get(ts.URL + "/ui/engines?view=gemini&tw=" + tc.tw)
		if err != nil {
			t.Fatal(err)
		}
		wBytes, _ := io.ReadAll(wResp.Body)
		_ = wResp.Body.Close()
		if wResp.StatusCode != http.StatusOK || !strings.Contains(string(wBytes), tc.want) {
			t.Fatalf("expected %q for tw=%s (status=%d)", tc.want, tc.tw, wResp.StatusCode)
		}
	}

	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/engines/telemetry/reset", nil)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without HX-Request on /ui/engines/telemetry/reset, got %d", badResp.StatusCode)
	}

	resetCode, resetHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/telemetry/reset", url.Values{"view": {"gemini"}, "tw": {"7d"}})
	if resetCode != http.StatusOK || !strings.Contains(resetHTML, "7d: 0 calls") || strings.Contains(resetHTML, `id="btnResetTelemetry"`) {
		t.Fatalf("expected reset HTML to show 7d: 0 calls and omit reset button (status=%d):\n%s", resetCode, resetHTML)
	}

	if _, err := deps.Memory.CommitMemory(ctx, "Never use raw SQL in transport", "architecture", "project:demo"); err != nil {
		t.Fatal(err)
	}
	recsBefore, err := deps.Memory.QueryRecordsPage(ctx, domain.RecordQuery{Scope: "project:demo", State: "active", Page: 1, PageSize: 10})
	if err != nil || len(recsBefore.Records) == 0 {
		t.Fatalf("QueryRecordsPage project:demo failed: %v (%+v)", err, recsBefore)
	}
	targetRuleID := recsBefore.Records[0].ID
	if _, err := deps.Guardrail.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
		Scope: "project:demo", Source: "claude-pretool", ToolName: "Edit",
		Blocked: true, ViolatedIDs: []int64{targetRuleID}, PlanSnippet: `db.Query("SELECT * FROM memories")`,
	}); err != nil {
		t.Fatal(err)
	}

	if modCode, modHTML := doHX(t, http.MethodGet, ts.URL+"/ui/modal/guardrail-refine?gr_scope=project:demo", nil); modCode != http.StatusOK || !strings.Contains(modHTML, `id="grRefineDialog"`) {
		t.Fatalf("GET /ui/modal/guardrail-refine failed (%d):\n%s", modCode, modHTML)
	}
	if sugCode, sugHTML := doHX(t, http.MethodPost, ts.URL+"/ui/guardrail-logs/refine/suggest", url.Values{"refine_scope": {"project:demo"}}); sugCode != http.StatusOK || !strings.Contains(sugHTML, "refined via dashboard") {
		t.Fatalf("POST /ui/guardrail-logs/refine/suggest failed (%d):\n%s", sugCode, sugHTML)
	}
	appCode, appHTML := doHX(t, http.MethodPost, ts.URL+"/ui/guardrail-logs/refine/apply", url.Values{
		"gr_scope": {"project:demo"}, "item_idx": {"0"}, "item_0_id": {fmt.Sprintf("%d", targetRuleID)},
		"item_0_content": {"Never use raw SQL in transport; call owning module service methods instead"},
	})
	if appCode != http.StatusOK || !strings.Contains(appHTML, `id="guardrailLogsSection"`) || !strings.Contains(appHTML, "call owning module service methods instead") {
		t.Fatalf("POST /ui/guardrail-logs/refine/apply failed (%d):\n%s", appCode, appHTML)
	}
}
