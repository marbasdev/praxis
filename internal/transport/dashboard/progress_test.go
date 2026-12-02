package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"praxis/internal/domain"
	thttp "praxis/internal/transport/http"
)

func TestFourTabProgressDistributionAndScopeStatsUI(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})
	svc := deps.Memory
	prog := deps.Progress
	gr := deps.Guardrail

	for i := 1; i <= 6; i++ {
		sub := "ui"
		if i == 6 {
			sub = ""
		}
		if _, err := svc.CommitMemoryFull(ctx, fmt.Sprintf("프로젝트 원 아키텍처 핵심 규칙 #%d", i), "architecture", sub, "", "project:one"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 2; i++ {
		if _, err := svc.CommitMemoryFull(ctx, fmt.Sprintf("프로젝트 투 별도 규칙 #%d", i), "database", "wal", "", "project:two"); err != nil {
			t.Fatal(err)
		}
	}

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()
	defer deps.Memory.Bus().Close()

	rootResp, err := http.Get(ts.URL + "/?lang=ko")
	if err != nil || rootResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /?lang=ko failed: %v", err)
	}
	rootBytes, _ := io.ReadAll(rootResp.Body)
	_ = rootResp.Body.Close()
	rootHTML := string(rootBytes)
	for _, needle := range []string{`id="tabBtn-progress"`, `id="panel-progress"`, `id="tabBtn-guardrails"`, `id="panel-guardrails"`, `id="tabBtn-calibrate"`, `treemap-2d`, `(미분류)`} {
		if !strings.Contains(rootHTML, needle) {
			t.Fatalf("expected root HTML to contain %q", needle)
		}
	}

	memCode, memHTML := doHX(t, http.MethodGet, ts.URL+"/ui/memories?scope=project:one&state=active", nil)
	if memCode != http.StatusOK || !strings.Contains(memHTML, `id="kpiStrip"`) || !strings.Contains(memHTML, `id="statActive">6<`) || strings.Contains(memHTML, `id="confHist"`) {
		t.Fatalf("expected OOB #statActive=6 without overwriting #confHist (status=%d)", memCode)
	}

	for _, tc := range []struct {
		scope string
		want  string
	}{
		{"project:one", `>6</span>`},
		{"project:two", `>2</span>`},
	} {
		hResp, err := http.Get(ts.URL + "/ui/calibrate/histogram?cal_scope=" + tc.scope + "&lang=ko")
		if err != nil || hResp.StatusCode != http.StatusOK {
			t.Fatalf("GET histogram %s failed: %v", tc.scope, err)
		}
		hb, _ := io.ReadAll(hResp.Body)
		_ = hResp.Body.Close()
		if !strings.Contains(string(hb), `<option value="`+tc.scope+`" selected>`) || !strings.Contains(string(hb), tc.want) {
			t.Fatalf("expected histogram for %s to show %s:\n%s", tc.scope, tc.want, string(hb))
		}
	}

	csrfReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/progress/sync", strings.NewReader("scope=project:one"))
	csrfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfResp, err := http.DefaultClient.Do(csrfReq)
	if err != nil || csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected POST /ui/progress/sync without HX-Request to fail with 403, got %v (%v)", csrfResp, err)
	}
	_ = csrfResp.Body.Close()

	for i := 1; i <= 12; i++ {
		_, _ = prog.RecordProgress(ctx, domain.ProgressInput{
			Scope: "project:one", Track: fmt.Sprintf("완료 작업 #%d", i), Summary: fmt.Sprintf("완료된 마일스톤 항목 %d", i), Source: "agent",
		})
	}
	_, _ = prog.RecordProgress(ctx, domain.ProgressInput{
		Scope: "project:one", Track: "4탭 진행현황 타임라인 개편", Summary: "4탭 진행상황 UI 구현",
		Details: "상단 활동 요약 카드\n날짜별 세로 히스토리 페이지네이션", NextStep: "E2E 검증", MemoryIDs: []int64{1, 2}, Source: "agent",
	})

	progCode, progHTML := doHX(t, http.MethodGet, ts.URL+"/ui/progress?scope=project:one&lang=ko&page=1&page_size=10", nil)
	if progCode != http.StatusOK {
		t.Fatalf("GET /ui/progress page 1 failed: %d", progCode)
	}
	for _, needle := range []string{`id="projectProgressBoard"`, `id="btnSyncProgress"`, `id="progressTimeline"`, `id="progPaginationBar"`, `4탭 진행상황 UI 구현`, `E2E 검증`, `id="progRetentionDays"`, `id="btnCleanupProgress"`} {
		if !strings.Contains(progHTML, needle) {
			t.Fatalf("expected progress page 1 HTML to contain %q", needle)
		}
	}
	for _, forbidden := range []string{"/ui/progress/add", "/ui/progress/status", "/ui/progress/update", "/ui/progress/delete", "/ui/modal/progress-edit"} {
		if strings.Contains(progHTML, forbidden) {
			t.Fatalf("expected read-only progress HTML to omit manual mutation route %q", forbidden)
		}
	}

	if p2Code, p2HTML := doHX(t, http.MethodGet, ts.URL+"/ui/progress?scope=project:one&lang=ko&page=2&page_size=10", nil); p2Code != http.StatusOK || !strings.Contains(p2HTML, "완료된 마일스톤 항목 1") || !strings.Contains(p2HTML, `id="projectProgressBoard"`) {
		t.Fatalf("expected page 2 to render older history items while preserving top project board")
	}
	if trkCode, trkHTML := doHX(t, http.MethodGet, ts.URL+"/ui/progress?scope=project:one&track="+url.QueryEscape("4탭 진행현황 타임라인 개편"), nil); trkCode != http.StatusOK || !strings.Contains(trkHTML, "4탭 진행상황 UI 구현") {
		t.Fatalf("expected track-filtered progress HTML to include matching track item")
	}

	syncReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/progress/sync?lang=ko", strings.NewReader("scope=project:one"))
	syncReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	syncReq.Header.Set("HX-Request", "true")
	syncResp, err := http.DefaultClient.Do(syncReq)
	if err != nil || syncResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/progress/sync?lang=ko failed: %v (%v)", syncResp, err)
	}
	_ = syncResp.Body.Close()
	rawTrig := syncResp.Header.Get("HX-Trigger")
	for i := 0; i < len(rawTrig); i++ {
		if rawTrig[i] > 0x7F {
			t.Fatalf("expected HX-Trigger HTTP header to be pure 7-bit ASCII, found byte 0x%X in %q", rawTrig[i], rawTrig)
		}
	}
	var trigMap map[string]any
	if err := json.Unmarshal([]byte(rawTrig), &trigMap); err != nil || !strings.HasPrefix(fmt.Sprint(trigMap["praxisToast"]), "동기화 완료") {
		t.Fatalf("expected decoded Korean toast starting with '동기화 완료', got %q (err=%v)", rawTrig, err)
	}

	for i := 1; i <= 11; i++ {
		_, _ = gr.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
			Scope: "project:one", Source: "antigravity-pretool", ToolName: "run_command",
			Verdict: domain.GuardrailVerdictRuleViolation, Blocked: true, RuleCount: 3, ViolatedIDs: []int64{1},
			PlanSnippet: fmt.Sprintf("위반 명령 테스트 #%d", i), Details: "[#1 project:one/architecture · 96%] 핵심 규칙 위반 차단",
		})
	}
	if verCode, verBody := doHX(t, http.MethodPost, ts.URL+"/ui/verify?lang=ko", url.Values{"scope": {"project:one"}, "plan": {"정상 아키텍처 준수 계획 점검"}}); verCode != http.StatusOK || !strings.Contains(verBody, `id="guardrailLogsSection"`) || !strings.Contains(verBody, `hx-swap-oob="true"`) {
		t.Fatalf("expected POST /ui/verify to include OOB #guardrailLogsSection refresh")
	}

	grTabResp, err := http.Get(ts.URL + "/ui/guardrails?lang=ko")
	if err != nil || grTabResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/guardrails failed: %v", err)
	}
	grTabBytes, _ := io.ReadAll(grTabResp.Body)
	_ = grTabResp.Body.Close()
	grTabHTML := string(grTabBytes)
	if verIdx, logIdx := strings.Index(grTabHTML, `id="verifySimulatorCard"`), strings.Index(grTabHTML, `id="guardrailLogsSection"`); verIdx < 0 || logIdx < 0 || verIdx > logIdx || strings.Contains(grTabHTML, `id="thresholdsCard"`) {
		t.Fatalf("expected /ui/guardrails to place verifySimulatorCard ABOVE guardrailLogsSection and exclude thresholdsCard")
	}

	calTabResp, err := http.Get(ts.URL + "/ui/calibrate?lang=ko")
	if err != nil || calTabResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/calibrate failed: %v", err)
	}
	calTabBytes, _ := io.ReadAll(calTabResp.Body)
	_ = calTabResp.Body.Close()
	calTabHTML := string(calTabBytes)
	if !strings.Contains(calTabHTML, `id="thresholdsCard"`) || !strings.Contains(calTabHTML, `id="probeResults"`) || strings.Contains(calTabHTML, `id="guardrailLogsSection"`) || strings.Contains(calTabHTML, `id="verifySimulatorCard"`) {
		t.Fatalf("expected /ui/calibrate to contain thresholds + relevance probe ONLY")
	}

	grPage1Resp, err := http.Get(ts.URL + "/ui/guardrail-logs?gr_scope=project:one&gr_page=1&gr_page_size=10&lang=ko")
	if err != nil || grPage1Resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/guardrail-logs page 1 failed: %v", err)
	}
	grPage1Bytes, _ := io.ReadAll(grPage1Resp.Body)
	_ = grPage1Resp.Body.Close()
	for _, needle := range []string{`id="guardrailLogsSection"`, `위반 명령 테스트 #11`, `id="guardrailPaginationBar"`, `id="guardrailRetentionDays"`, `id="guardrailCleanupIncBlocked"`} {
		if !strings.Contains(string(grPage1Bytes), needle) {
			t.Fatalf("expected guardrail logs page 1 HTML to contain %q", needle)
		}
	}

	grPage2Resp, err := http.Get(ts.URL + "/ui/guardrail-logs?gr_scope=project:one&gr_page=2&gr_page_size=10&lang=ko")
	if err != nil || grPage2Resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/guardrail-logs page 2 failed: %v", err)
	}
	grPage2Bytes, _ := io.ReadAll(grPage2Resp.Body)
	_ = grPage2Resp.Body.Close()
	if !strings.Contains(string(grPage2Bytes), `위반 명령 테스트 #1`) {
		t.Fatalf("expected guardrail logs page 2 to contain older entry '위반 명령 테스트 #1'")
	}

	if code, _ := doHX(t, http.MethodPost, ts.URL+"/ui/progress/retention?lang=ko", url.Values{"scope": {"project:one"}, "retention_days": {"30"}}); code != http.StatusOK {
		t.Fatalf("POST /ui/progress/retention failed: %d", code)
	}
	if code, _ := doHX(t, http.MethodPost, ts.URL+"/ui/guardrail-logs/retention?lang=ko", url.Values{"gr_scope": {"project:one"}, "retention_days": {"7"}}); code != http.StatusOK {
		t.Fatalf("POST /ui/guardrail-logs/retention failed: %d", code)
	}
	apiRetResp, err := http.Get(ts.URL + "/api/retention")
	if err != nil || apiRetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/retention failed: %v", err)
	}
	var retPol domain.RetentionPolicy
	_ = json.NewDecoder(apiRetResp.Body).Decode(&retPol)
	_ = apiRetResp.Body.Close()
	if retPol.ProgressDays != 30 || retPol.GuardrailDays != 7 {
		t.Fatalf("expected ProgressDays=30 GuardrailDays=7, got %+v", retPol)
	}

	if code, _ := doHX(t, http.MethodPost, ts.URL+"/ui/guardrail-logs/cleanup?lang=ko", url.Values{"gr_scope": {"project:one"}, "older_than_days": {"0"}}); code != http.StatusOK {
		t.Fatalf("POST /ui/guardrail-logs/cleanup (PASS only) failed: %d", code)
	}
	if grAfterPassPage, _ := gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: "project:one", State: "all", Page: 1, PageSize: 50}); grAfterPassPage.TotalCount != 11 || grAfterPassPage.BlockedCount != 11 {
		t.Fatalf("expected PASS-only cleanup to preserve all 11 blocked logs, got %+v", grAfterPassPage)
	}

	if code, _ := doHX(t, http.MethodPost, ts.URL+"/ui/guardrail-logs/cleanup?lang=ko", url.Values{"gr_scope": {"project:one"}, "older_than_days": {"0"}, "include_blocked": {"1"}}); code != http.StatusOK {
		t.Fatalf("POST /ui/guardrail-logs/cleanup (include_blocked=1) failed: %d", code)
	}
	if grAfterAllPage, _ := gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: "project:one", State: "all", Page: 1, PageSize: 50}); grAfterAllPage.TotalCount != 0 {
		t.Fatalf("expected 0 guardrail logs after include_blocked=1 cleanup, got %+v", grAfterAllPage)
	}

	if code, cleanHTML := doHX(t, http.MethodPost, ts.URL+"/ui/progress/cleanup?lang=ko", url.Values{"scope": {"project:one"}, "older_than_days": {"0"}}); code != http.StatusOK || strings.Contains(cleanHTML, "4탭 진행상황 UI 구현") {
		t.Fatalf("expected older_than_days=0 cleanup to remove all project activity entries (code=%d)", code)
	}
	if ovAfterClean, err := prog.GetProgressOverviewWithQuery(ctx, domain.ProgressQuery{Scope: "project:one", Page: 1, PageSize: 10}); err != nil || ovAfterClean.TotalCount != 0 {
		t.Fatalf("expected 0 remaining progress rows after cleanup, got ov=%+v err=%v", ovAfterClean, err)
	}
}

func TestUnifiedProgressBoardAndLiveSSE(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})
	prog := deps.Progress

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()
	defer deps.Memory.Bus().Close()

	evilReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	evilReq.Header.Set("Origin", "https://evil.example.com")
	evilResp, err := http.DefaultClient.Do(evilReq)
	if err != nil || evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected cross-origin /api/events to return 403, got %v (%v)", evilResp, err)
	}
	_ = evilResp.Body.Close()

	sseCtx, sseCancel := context.WithTimeout(ctx, 4*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil || sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/events failed: %v (%v)", sseResp, err)
	}
	defer sseResp.Body.Close()

	reader := bufio.NewReader(sseResp.Body)
	if firstLine, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(firstLine, ": connected") {
		t.Fatalf("expected initial ': connected' SSE comment, got %q (%v)", firstLine, err)
	}
	gotHello := false
	for i := 0; i < 5; i++ {
		hline, herr := reader.ReadString('\n')
		if herr != nil {
			t.Fatalf("read SSE hello line: %v", herr)
		}
		if strings.HasPrefix(hline, "event: hello") {
			if hdata, _ := reader.ReadString('\n'); strings.Contains(hdata, `"boot":`) {
				gotHello = true
				break
			}
		}
	}
	if !gotHello {
		t.Fatalf("expected initial SSE 'event: hello' with boot ID")
	}

	ctxAlpha := domain.WithSessionID(ctx, "sess-alpha-11112222")
	if _, err := prog.RecordProgress(ctxAlpha, domain.ProgressInput{
		Scope: "project:alpha", Track: "인증 게이트웨이", Summary: "ALPHA_WORK_SUMMARY JWT 토큰 회전 구현 완료",
		NextStep: "ALPHA_NEXT_STEP 리프레시 토큰 검증", Source: "agent",
	}); err != nil {
		t.Fatal(err)
	}

	gotChangeEvent := false
	for i := 0; i < 6; i++ {
		line, rerr := reader.ReadString('\n')
		if rerr != nil {
			t.Fatalf("read SSE event line: %v", rerr)
		}
		if strings.HasPrefix(line, "event: change") {
			if dataLine, _ := reader.ReadString('\n'); strings.HasPrefix(dataLine, "data: {\"seq\":") && strings.Contains(dataLine, `"domain":"progress"`) {
				gotChangeEvent = true
				break
			}
		}
	}
	if !gotChangeEvent {
		t.Fatalf("expected real-time SSE 'event: change' notification after RecordProgress")
	}
	sseCancel()

	ctxBeta := domain.WithSessionID(ctx, "sess-beta-33334444")
	_, _ = prog.RecordProgress(ctxBeta, domain.ProgressInput{
		Scope: "project:beta", Track: "결제 정산 배치", Summary: "BETA_WORK_SUMMARY 정산 파이프라인 구축 완료",
		NextStep: "BETA_NEXT_STEP 실패 재시도 큐", Source: "agent",
	})
	_, _ = prog.RecordProgress(ctxBeta, domain.ProgressInput{
		Scope: "project:beta", Track: "architecture / settlement", Summary: "BETA_MEM_SUMMARY 정산 멱등성 키 불변 규칙 반영",
		MemoryIDs: []int64{7}, Source: "memory",
	})
	_, _ = prog.RecordProgress(ctx, domain.ProgressInput{
		Scope: "project:alpha", Track: "architecture / auth", Summary: "ALPHA_GIT_SUMMARY feat(auth): add JWKS cache",
		CommitSHA: "a1b2c3d4", Source: "git_sync",
	})

	fetchProg := func(query string) string {
		t.Helper()
		code, body := doHX(t, http.MethodGet, ts.URL+"/ui/progress?"+query, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /ui/progress?%s failed: %d", query, code)
		}
		return body
	}

	allHTML := fetchProg("lang=ko")
	for _, needle := range []string{"전체 프로젝트", "alpha", "beta", "ALPHA_WORK_SUMMARY", "BETA_WORK_SUMMARY", "BETA_MEM_SUMMARY", "ALPHA_GIT_SUMMARY"} {
		if !strings.Contains(allHTML, needle) {
			t.Fatalf("expected All-Projects unified progress HTML to contain %q", needle)
		}
	}

	betaScopeHTML := fetchProg("lang=ko&scope=project:beta")
	if !strings.Contains(betaScopeHTML, "BETA_WORK_SUMMARY") || !strings.Contains(betaScopeHTML, "BETA_MEM_SUMMARY") ||
		strings.Contains(betaScopeHTML, "ALPHA_WORK_SUMMARY") || strings.Contains(betaScopeHTML, "ALPHA_GIT_SUMMARY") {
		t.Fatalf("expected beta scope filter to isolate beta entries")
	}

	gitOnlyHTML := fetchProg("lang=ko&kind=git")
	if !strings.Contains(gitOnlyHTML, "ALPHA_GIT_SUMMARY") || strings.Contains(gitOnlyHTML, "ALPHA_WORK_SUMMARY") || strings.Contains(gitOnlyHTML, "BETA_MEM_SUMMARY") {
		t.Fatalf("expected kind=git filter to include only git commit milestones")
	}

	trackOnlyHTML := fetchProg("lang=ko&track=" + url.QueryEscape("결제 정산 배치"))
	if !strings.Contains(trackOnlyHTML, "BETA_WORK_SUMMARY") || strings.Contains(trackOnlyHTML, "ALPHA_WORK_SUMMARY") {
		t.Fatalf("expected track filter to isolate selected track")
	}

	winKO := fetchProg("scope=project:alpha&done_window=24h&lang=ko")
	if !strings.Contains(winKO, `id="progDoneWindow"`) || !strings.Contains(winKO, `value="24h" selected`) {
		t.Fatalf("expected Korean done_window=24h selector in progress HTML")
	}
	winEN := fetchProg("scope=project:alpha&done_window=30d&lang=en")
	if !strings.Contains(winEN, `value="30d" selected`) || !strings.Contains(winEN, `Project Activity`) {
		t.Fatalf("expected English done_window=30d selector in progress HTML")
	}
}
