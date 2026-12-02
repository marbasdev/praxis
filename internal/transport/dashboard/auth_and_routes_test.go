package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"praxis/internal/domain"
	"praxis/internal/infra/config"
	"praxis/internal/infra/sqlite"
	thttp "praxis/internal/transport/http"
)

func TestI18nENKOParity(t *testing.T) {
	for k, v := range enTranslations {
		if kv, ok := koTranslations[k]; !ok || kv == "" {
			t.Errorf("en key %q (=%q) missing or empty in koTranslations", k, v)
		}
	}
	for k, v := range koTranslations {
		if ev, ok := enTranslations[k]; !ok || ev == "" {
			t.Errorf("ko key %q (=%q) missing or empty in enTranslations", k, v)
		}
	}
}

func TestDashboardHTTPRoutesMutationsEnginesAndCSRF(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})
	svc := deps.Memory

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	for _, enabled := range []string{"1", "0"} {
		if code, _ := doHX(t, http.MethodPost, ts.URL+"/ui/personal-toggle", url.Values{"enabled": {enabled}}); code != http.StatusOK {
			t.Fatalf("POST /ui/personal-toggle enabled=%s -> %d", enabled, code)
		}
		if got := svc.GetConfigMap(ctx)["include_personal_in_project"]; got != enabled {
			t.Fatalf("expected include_personal_in_project=%q, got %q", enabled, got)
		}
	}

	for _, txt := range []string{"첫 번째 라우트 테스트 규칙", "두 번째 라우트 테스트 규칙"} {
		if cCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/memories/commit", url.Values{
			"new_scope": {"project:routes"}, "new_category": {"architecture"}, "new_sub_category": {"routing"},
			"new_account": {"alice"}, "new_tags": {"http,ssr"}, "candidate": {txt},
		}); cCode != http.StatusOK {
			t.Fatalf("POST /ui/memories/commit(%q) -> %d", txt, cCode)
		}
	}

	if uCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/memories/update", url.Values{
		"id": {"1"}, "scope": {"project:routes"}, "category": {"architecture"}, "sub_category": {"security"},
		"account": {"bob"}, "tags": {"auth,csrf"}, "content": {"수정된 첫 번째 라우트 테스트 규칙"}, "pinned": {"1"},
	}); uCode != http.StatusOK {
		t.Fatalf("POST /ui/memories/update -> %d", uCode)
	}
	if detCode, detHTML := doHX(t, http.MethodGet, ts.URL+"/ui/modal/detail?id=1", nil); detCode != http.StatusOK || !strings.Contains(detHTML, "수정된 첫 번째 라우트 테스트 규칙") || !strings.Contains(detHTML, "bob") {
		t.Fatalf("GET /ui/modal/detail?id=1 failed (%d):\n%s", detCode, detHTML)
	}

	if prevCode, prevHTML := doHX(t, http.MethodPost, ts.URL+"/ui/consolidate/preview", url.Values{
		"merge_scope": {"project:routes"}, "merge_category": {"architecture"}, "ids": {"1", "2"},
	}); prevCode != http.StatusOK || !strings.Contains(prevHTML, "수정된 첫 번째 라우트 테스트 규칙") {
		t.Fatalf("POST /ui/consolidate/preview failed (%d):\n%s", prevCode, prevHTML)
	}
	if execCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/consolidate/execute", url.Values{
		"merge_scope": {"project:routes"}, "merge_category": {"architecture"}, "ids": {"1", "2"},
		"merge_pinned": {"1"}, "content": {"라우트 테스트 규칙 통합본"},
	}); execCode != http.StatusOK {
		t.Fatalf("POST /ui/consolidate/execute failed: %d", execCode)
	}
	for _, step := range []struct {
		path string
		form url.Values
	}{
		{"/ui/memories/forget", url.Values{"ids": {"3"}}},
		{"/ui/memories/undo", url.Values{"id": {"3"}}},
		{"/ui/memories/purge", url.Values{"scope": {"project:routes"}}},
	} {
		if code, _ := doHX(t, http.MethodPost, ts.URL+step.path, step.form); code != http.StatusOK {
			t.Fatalf("POST %s failed: %d", step.path, code)
		}
	}

	if thCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/thresholds", url.Values{
		"min_permanent": {"0.79"}, "min_confidence": {"0.83"}, "pin_invariant": {"0.91"},
		"min_relevance": {"3.7"}, "min_rel_confidence": {"0.77"},
	}); thCode != http.StatusOK {
		t.Fatalf("POST /ui/thresholds failed: %d", thCode)
	}
	if th := svc.GetThresholds(ctx); th.MinPermanent != 0.79 || th.PinInvariant != 0.91 {
		t.Fatalf("expected updated thresholds (0.79, 0.91), got %+v", th)
	}
	if rstCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/thresholds", url.Values{"reset": {"1"}}); rstCode != http.StatusOK {
		t.Fatalf("POST /ui/thresholds reset=1 failed: %d", rstCode)
	}
	if th := svc.GetThresholds(ctx); th != domain.DefaultThresholds() {
		t.Fatalf("expected reset thresholds %+v, got %+v", domain.DefaultThresholds(), th)
	}

	if verCode, verHTML := doHX(t, http.MethodPost, ts.URL+"/ui/verify", url.Values{
		"scope": {"project:routes"}, "plan": {"라우트 테스트 규칙을 준수해 안전하게 반영한다"},
	}); verCode != http.StatusOK || !strings.Contains(verHTML, "PASS") {
		t.Fatalf("POST /ui/verify failed (%d):\n%s", verCode, verHTML)
	}
	if prbCode, prbHTML := doHX(t, http.MethodPost, ts.URL+"/ui/probe", url.Values{
		"scope": {"project:routes"}, "query": {"라우트 테스트"},
	}); prbCode != http.StatusOK || !strings.Contains(prbHTML, "라우트 테스트 규칙 통합본") {
		t.Fatalf("POST /ui/probe failed (%d):\n%s", prbCode, prbHTML)
	}

	for _, view := range []string{"gemini", "gguf&discover_hf=1"} {
		if gCode, gHTML := doHX(t, http.MethodGet, ts.URL+"/ui/engines?view="+view, nil); gCode != http.StatusOK || len(gHTML) == 0 {
			t.Fatalf("GET /ui/engines?view=%s failed (%d)", view, gCode)
		}
	}

	secretVal := "AIzaSuperSecretValue987654321"
	sCode, sHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/save", url.Values{
		"provider": {"gemini"}, "gemini_model": {"gemini-3.5-flash-lite"}, "gemini_api_key": {secretVal},
	})
	if sCode != http.StatusOK || strings.Contains(sHTML, secretVal) {
		t.Fatalf("POST /ui/engines/save failed or leaked secret (code=%d)", sCode)
	}

	if discCode, discHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/discover-gemini", url.Values{"tier": {"speed"}}); discCode != http.StatusOK || !strings.Contains(discHTML, "gemini") {
		t.Fatalf("POST /ui/engines/discover-gemini failed (%d)", discCode)
	}
	if dlBadCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/models/download", url.Values{"custom_url": {"http://evil.example/insecure.gguf"}}); dlBadCode != http.StatusBadRequest {
		t.Fatalf("expected non-HTTPS/non-allowlisted custom model URL to return 400, got %d", dlBadCode)
	}
	if dlCancelCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/models/download", url.Values{"action": {"cancel"}}); dlCancelCode != http.StatusOK {
		t.Fatalf("POST /ui/models/download cancel -> %d", dlCancelCode)
	}
	if srvStopCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/models/server", url.Values{"action": {"stop"}}); srvStopCode != http.StatusOK {
		t.Fatalf("POST /ui/models/server stop -> %d", srvStopCode)
	}
	if srvBadCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/models/server", url.Values{"action": {"invalid"}}); srvBadCode != http.StatusBadRequest {
		t.Fatalf("POST /ui/models/server invalid -> expected 400, got %d", srvBadCode)
	}
}

func TestProgressAndGuardrailCleanupJSONCSRF(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t, ":memory:", newDashEval(), "", thttp.DashboardHooks{})

	for _, trk := range []string{"Track Alpha", "Track Beta"} {
		if _, err := deps.Progress.RecordProgress(ctx, domain.ProgressInput{
			Scope: "project:csrf", Track: trk, Summary: trk + " activity entry", Source: "agent",
		}); err != nil {
			t.Fatal(err)
		}
	}

	h := NewHandler(deps)

	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18095/api/progress/cleanup", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /api/progress/cleanup, got %d", getRec.Code)
	}

	plainReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/api/progress/cleanup", bytes.NewBufferString(`{"scope":"project:csrf"}`))
	plainReq.Header.Set("Content-Type", "text/plain")
	plainRec := httptest.NewRecorder()
	h.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain POST, got %d", plainRec.Code)
	}

	evilOrigReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/api/progress/cleanup", bytes.NewBufferString(`{"scope":"project:csrf","older_than_days":0}`))
	evilOrigReq.Header.Set("Content-Type", "application/json")
	evilOrigReq.Header.Set("Origin", "https://evil.example")
	evilOrigRec := httptest.NewRecorder()
	h.ServeHTTP(evilOrigRec, evilOrigReq)
	if evilOrigRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", evilOrigRec.Code)
	}

	okReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/api/progress/cleanup", bytes.NewBufferString(`{"scope":"project:csrf","older_than_days":0}`))
	okReq.Header.Set("Content-Type", "application/json")
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid JSON POST, got %d (%s)", okRec.Code, okRec.Body.String())
	}
	var res struct {
		Deleted int `json:"deleted"`
	}
	if err := json.NewDecoder(okRec.Body).Decode(&res); err != nil || res.Deleted != 2 {
		t.Fatalf("expected 2 deleted entries, got %+v err=%v", res, err)
	}
	if ov, err := deps.Progress.GetProgressOverviewWithQuery(ctx, domain.ProgressQuery{Scope: "project:csrf"}); err != nil || ov.TotalCount != 0 {
		t.Fatalf("expected empty activity history after older_than_days=0 cleanup, got %+v err=%v", ov, err)
	}
}

func TestDashboardServerModeAuthRBACAndPersonalIsolation(t *testing.T) {
	d := newTestDeps(t, "", newDashEval(), "", thttp.DashboardHooks{})
	d.ServerMode = true
	d.DB = d.Memory.DB()
	h := NewHandler(d)
	host := "team.example.com:18095"

	ctx := context.Background()
	adminIss, _, err := sqlite.EnsureBootstrapAdmin(ctx, d.DB, "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	bobIss, err := sqlite.CreateUser(ctx, d.DB, "bob", domain.RoleMember)
	if err != nil {
		t.Fatal(err)
	}

	if rec := doSessionReq(h, http.MethodGet, host, "/", false, nil); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
		t.Fatalf("expected 302 -> /login, got %d (%s)", rec.Code, rec.Header().Get("Location"))
	}
	if rec := doSessionReq(h, http.MethodGet, host, "/ui/memories", true, nil); rec.Code != http.StatusUnauthorized || rec.Header().Get("HX-Redirect") != "/login" {
		t.Fatalf("expected HTMX 401 + HX-Redirect, got %d (%s)", rec.Code, rec.Header().Get("HX-Redirect"))
	}
	if rec := doSessionReq(h, http.MethodGet, host, "/api/records", false, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected /api/records 401, got %d", rec.Code)
	}
	if rec := doSessionReq(h, http.MethodPost, host, "/login", false, url.Values{"token": {"bad"}}); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("expected 401 HTML on invalid token login, got %d (%s)", rec.Code, rec.Header().Get("Content-Type"))
	}

	adminCookie := loginSessionCookie(t, h, host, adminIss.PlainToken)

	recCreate := doSessionReq(h, http.MethodPost, host, "/ui/users/create", true, url.Values{"account": {"alice"}, "role": {"member"}}, adminCookie)
	if recCreate.Code != http.StatusOK || !strings.Contains(recCreate.Body.String(), "prx_") || !strings.Contains(recCreate.Body.String(), "alice") || !strings.Contains(recCreate.Body.String(), "/mcp") {
		t.Fatalf("admin user create failed (expected token and MCP snippet): %d %s", recCreate.Code, recCreate.Body.String())
	}

	recAdminHome := doSessionReq(h, http.MethodGet, host, "/", false, nil, adminCookie)
	if recAdminHome.Code != http.StatusOK || !strings.Contains(recAdminHome.Body.String(), "btnOpenUsers") || !strings.Contains(recAdminHome.Body.String(), "tabBtn-engines") {
		t.Fatalf("expected admin dashboard to expose users modal & engines tab")
	}

	if rec := doSessionReq(h, http.MethodPost, host, "/ui/users/delete", true, url.Values{"account": {"admin"}}, adminCookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected deleting last admin via dashboard to fail 400, got %d", rec.Code)
	}
	if rec := doSessionReq(h, http.MethodPost, host, "/ui/users/rotate", true, url.Values{"account": {"alice"}}, adminCookie); rec.Code != http.StatusOK {
		t.Fatalf("rotate alice token failed: %d", rec.Code)
	}

	bobCookie := loginSessionCookie(t, h, host, bobIss.PlainToken)
	recBobHome := doSessionReq(h, http.MethodGet, host, "/", false, nil, bobCookie)
	bodyBob := recBobHome.Body.String()
	if recBobHome.Code != http.StatusOK || strings.Contains(bodyBob, "tabBtn-engines") || strings.Contains(bodyBob, "tabBtn-calibrate") || strings.Contains(bodyBob, "btnOpenUsers") {
		t.Fatalf("member dashboard should hide admin tabs and user management")
	}

	for _, p := range []string{"/ui/engines", "/ui/calibrate", "/ui/modal/ports", "/ui/modal/users", "/ui/modal/categories"} {
		if rec := doSessionReq(h, http.MethodGet, host, p, false, nil, bobCookie); rec.Code != http.StatusForbidden {
			t.Fatalf("member GET %s expected 403, got %d", p, rec.Code)
		}
	}
	for _, p := range []string{"/ui/engines/save", "/ui/thresholds", "/ui/personal-toggle", "/ui/categories/save", "/ui/users/create", "/ui/progress/cleanup", "/ui/guardrail-logs/cleanup"} {
		if rec := doSessionReq(h, http.MethodPost, host, p, true, url.Values{}, bobCookie); rec.Code != http.StatusForbidden {
			t.Fatalf("member POST %s expected 403, got %d", p, rec.Code)
		}
	}

	recCommit := doSessionReq(h, http.MethodPost, host, "/ui/memories/commit", true, url.Values{
		"candidate": {"BOB_PRIVATE_NOTE_123"}, "new_scope": {"personal"}, "new_account": {"admin"},
	}, bobCookie)
	if recCommit.Code != http.StatusOK || !strings.Contains(recCommit.Body.String(), "BOB_PRIVATE_NOTE_123") {
		t.Fatalf("bob commit failed: %d %s", recCommit.Code, recCommit.Body.String())
	}

	if rec := doSessionReq(h, http.MethodGet, host, "/ui/memories?scope=personal&state=all", false, nil, adminCookie); strings.Contains(rec.Body.String(), "BOB_PRIVATE_NOTE_123") {
		t.Fatalf("admin should never see bob personal memory in /ui/memories")
	}

	if _, err := sqlite.RotateUserToken(ctx, d.DB, "bob"); err != nil {
		t.Fatal(err)
	}
	if rec := doSessionReq(h, http.MethodGet, host, "/api/records", false, nil, bobCookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected rotated member cookie to fail 401 immediately, got %d", rec.Code)
	}
	if rec := doSessionReq(h, http.MethodGet, host, "/ui/modal/remotes", false, nil, adminCookie); rec.Code != http.StatusNotFound {
		t.Fatalf("expected /ui/modal/remotes 404 in ServerMode, got %d", rec.Code)
	}
}

func TestDashboardLocalRemoteConnectionsUI(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("PRAXIS_DATA_DIR", tmp)
	dbPath := filepath.Join(tmp, "memories.db")
	d := newTestDeps(t, dbPath, newDashEval(), filepath.Join(tmp, "models"), thttp.DashboardHooks{})
	h := NewHandler(d)
	host := "127.0.0.1:18095"

	teamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/status" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer prx_valid_team" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(thttp.DaemonStatus{Running: true, ServerMode: true, Account: "alice", Role: "member"})
	}))
	defer teamSrv.Close()

	if recHome := doSessionReq(h, http.MethodGet, host, "/", false, nil); recHome.Code != http.StatusOK || !strings.Contains(recHome.Body.String(), "btnOpenRemotes") {
		t.Fatalf("expected solo dashboard to render btnOpenRemotes, code=%d", recHome.Code)
	}
	if recBad := doSessionReq(h, http.MethodPost, host, "/ui/remotes/connect", true, url.Values{"mode": {"global"}, "url": {teamSrv.URL}, "token": {"wrong"}}); recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected bad token connect to return 400, got %d", recBad.Code)
	}

	teamRepo := filepath.Join(tmp, "team-project")
	recGood := doSessionReq(h, http.MethodPost, host, "/ui/remotes/connect", true, url.Values{
		"mode": {"repo"}, "repo_path": {teamRepo}, "url": {teamSrv.URL}, "token": {"prx_valid_team"},
	})
	bodyGood := recGood.Body.String()
	if recGood.Code != http.StatusOK || !strings.Contains(bodyGood, teamSrv.URL) || !strings.Contains(bodyGood, "@alice") || !strings.Contains(bodyGood, `hx-swap-oob="outerHTML"`) {
		t.Fatalf("expected valid connect response with URL/@alice/OOB badge, got %d %s", recGood.Code, bodyGood)
	}
	if strings.Contains(bodyGood, "prx_valid_team") {
		t.Fatalf("plaintext token must not be leaked into HTML modal")
	}
	if got, ok := config.ResolveRemoteTarget(tmp, teamRepo); !ok || got.URL != teamSrv.URL {
		t.Fatalf("expected saved remote binding for %s, got ok=%v target=%+v", teamRepo, ok, got)
	}

	recDisc := doSessionReq(h, http.MethodPost, host, "/ui/remotes/disconnect", true, url.Values{"mode": {"repo"}, "repo_path": {teamRepo}})
	if recDisc.Code != http.StatusOK || strings.Contains(recDisc.Body.String(), teamRepo) {
		t.Fatalf("expected repo removed after disconnect: %d %s", recDisc.Code, recDisc.Body.String())
	}
	if _, ok := config.ResolveRemoteTarget(tmp, teamRepo); ok {
		t.Fatalf("expected remote binding cleared after disconnect")
	}
}

func TestDashboardServerModeTeamReadOnlyConfigRBACAndSharedToPersonalGuard(t *testing.T) {
	d := newTestDeps(t, "", newDashEval(), "", thttp.DashboardHooks{})
	d.ServerMode = true
	d.DB = d.Memory.DB()
	h := NewHandler(d)

	ctx := context.Background()
	adminIssue, _, err := sqlite.EnsureBootstrapAdmin(ctx, d.DB, "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	aliceIssue, err := sqlite.CreateUser(ctx, d.DB, "alice", domain.RoleMember)
	if err != nil {
		t.Fatal(err)
	}
	host := "127.0.0.1:18095"
	adminCookie := loginSessionCookie(t, h, host, adminIssue.PlainToken)
	aliceCookie := loginSessionCookie(t, h, host, aliceIssue.PlainToken)

	ctxAdmin := domain.WithAuthPrincipal(ctx, domain.AuthPrincipal{Account: "admin", Role: domain.RoleAdmin, ServerMode: true, Authenticated: true})
	if _, err := d.Memory.CommitMemoryFull(ctxAdmin, "SHARED_PROJECT_RULE", "architecture", "", "", "project:teamapp"); err != nil {
		t.Fatal(err)
	}
	var projMemID int64
	if err := d.DB.QueryRowContext(ctx, `SELECT id FROM memories WHERE content = 'SHARED_PROJECT_RULE' ORDER BY id DESC LIMIT 1`).Scan(&projMemID); err != nil || projMemID <= 0 {
		t.Fatalf("lookup seeded project memory ID: id=%d err=%v", projMemID, err)
	}

	recTeamAlice := doSessionReq(h, http.MethodGet, host, "/ui/team?team_scope=project:teamapp", false, nil, aliceCookie)
	bodyAlice := recTeamAlice.Body.String()
	if recTeamAlice.Code != http.StatusOK || !strings.Contains(bodyAlice, ".praxis/TEAM_RULES.md") ||
		strings.Contains(bodyAlice, `id="btnTeamSync"`) || strings.Contains(bodyAlice, `id="btnTeamToggleAdd"`) || strings.Contains(bodyAlice, `id="teamAuthorForm"`) {
		t.Fatalf("unexpected member /ui/team HTML (%d):\n%s", recTeamAlice.Code, bodyAlice)
	}

	recTeamAdmin := doSessionReq(h, http.MethodGet, host, "/ui/team?team_scope=project:teamapp", false, nil, adminCookie)
	bodyAdmin := recTeamAdmin.Body.String()
	if recTeamAdmin.Code != http.StatusOK || !strings.Contains(bodyAdmin, `id="teamAuthorForm"`) ||
		strings.Contains(bodyAdmin, `id="btnTeamSync"`) || strings.Contains(bodyAdmin, `id="btnTeamToggleAdd"`) {
		t.Fatalf("unexpected admin /ui/team HTML (%d):\n%s", recTeamAdmin.Code, bodyAdmin)
	}

	cfgForm := url.Values{"team_scope": {"project:teamapp"}, "author": {"lead"}}
	if rec := doSessionReq(h, http.MethodPost, host, "/ui/team/config", true, cfgForm, aliceCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("expected member POST /ui/team/config 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSessionReq(h, http.MethodPost, host, "/ui/team/config", true, cfgForm, adminCookie); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "@lead") {
		t.Fatalf("expected admin POST /ui/team/config 200 with @lead, got %d %s", rec.Code, rec.Body.String())
	}

	for _, ep := range []string{"/ui/team/sync", "/ui/modal/team-draft", "/ui/team/publish", "/ui/team/delete"} {
		rec := doSessionReq(h, http.MethodPost, host, ep, true, url.Values{"team_scope": {"project:teamapp"}, "rule_key": {"k"}, "raw_rule": {"test rule"}}, adminCookie)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected %s rejected (400) in ServerMode, got %d %s", ep, rec.Code, rec.Body.String())
		}
	}

	recDetail := doSessionReq(h, http.MethodGet, host, "/ui/modal/detail?id="+strconv.FormatInt(projMemID, 10), false, nil, aliceCookie)
	detailBody := recDetail.Body.String()
	if recDetail.Code != http.StatusOK || strings.Contains(detailBody, `"personal"`) || strings.Contains(detailBody, `"global"`) || strings.Contains(detailBody, "/ui/modal/team-promote") {
		t.Fatalf("expected ServerMode modal_detail to omit personal/global target & promote button (%d):\n%s", recDetail.Code, detailBody)
	}

	for _, privScope := range []string{"personal", "global"} {
		recUpd := doSessionReq(h, http.MethodPost, host, "/ui/memories/update", true, url.Values{
			"id": {strconv.FormatInt(projMemID, 10)}, "scope": {privScope}, "content": {"SHARED_PROJECT_RULE"},
		}, aliceCookie)
		if recUpd.Code == http.StatusOK {
			t.Fatalf("expected POST /ui/memories/update moving shared memory into %s to fail in ServerMode", privScope)
		}
	}

	if rec := doSessionReq(h, http.MethodPost, host, "/ui/team/conflict", true, url.Values{
		"team_scope": {"project:teamapp"}, "rule_key": {"sample-rule"}, "decision": {"local_override"},
	}, adminCookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected ServerMode local_override conflict resolution rejected (400), got %d %s", rec.Code, rec.Body.String())
	}

	if rec := doSessionReq(h, http.MethodGet, host, "/ui/progress", false, nil, aliceCookie); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `id="btnSyncProgress"`) {
		t.Fatalf("expected ServerMode /ui/progress to hide btnSyncProgress (%d)", rec.Code)
	}
	if rec := doSessionReq(h, http.MethodPost, host, "/ui/progress/sync", true, url.Values{"scope": {"project:teamapp"}}, aliceCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("expected member POST /ui/progress/sync 403 in ServerMode, got %d", rec.Code)
	}

	for i := 1; i <= 10; i++ {
		recBad := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodPost, "http://"+host+"/login", strings.NewReader("token=wrong"))
		reqBad.Host = host
		reqBad.RemoteAddr = "198.51.100.42:12345"
		reqBad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		h.ServeHTTP(recBad, reqBad)
		if (i < 10 && recBad.Code != http.StatusUnauthorized) || (i == 10 && recBad.Code != http.StatusTooManyRequests) {
			t.Fatalf("attempt %d unexpected status %d", i, recBad.Code)
		}
	}
	recLockedValid := httptest.NewRecorder()
	reqLockedValid := httptest.NewRequest(http.MethodPost, "http://"+host+"/login", strings.NewReader(url.Values{"token": {adminIssue.PlainToken}}.Encode()))
	reqLockedValid.Host = host
	reqLockedValid.RemoteAddr = "198.51.100.42:12345"
	reqLockedValid.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.ServeHTTP(recLockedValid, reqLockedValid)
	if recLockedValid.Code != http.StatusTooManyRequests {
		t.Fatalf("expected locked-out IP to stay 429, got %d", recLockedValid.Code)
	}
	recOtherIP := httptest.NewRecorder()
	reqOtherIP := httptest.NewRequest(http.MethodPost, "http://"+host+"/login", strings.NewReader(url.Values{"token": {adminIssue.PlainToken}}.Encode()))
	reqOtherIP.Host = host
	reqOtherIP.RemoteAddr = "198.51.100.77:12345"
	reqOtherIP.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.ServeHTTP(recOtherIP, reqOtherIP)
	if recOtherIP.Code != http.StatusSeeOther {
		t.Fatalf("expected non-throttled IP login 303, got %d", recOtherIP.Code)
	}
}

func TestDashboardMultiAccountSwitcherAndBundleImportModal(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "switcher.db")
	d := newTestDeps(t, dbPath, newDashEval(), "", thttp.DashboardHooks{})
	d.ServerMode = true
	d.DB = d.Memory.DB()
	admIss, _, err := sqlite.EnsureBootstrapAdmin(ctx, d.DB, "home", "")
	if err != nil {
		t.Fatal(err)
	}
	bobIss, err := sqlite.CreateUser(ctx, d.DB, "bob", domain.RoleMember)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(d)
	host := "home.local:18095"

	findCookie := func(res *http.Response, name string) *http.Cookie {
		for _, c := range res.Cookies() {
			if c.Name == name {
				return c
			}
		}
		return nil
	}

	recLogin := doSessionReq(h, http.MethodPost, host, "/login", false, url.Values{"token": {admIss.PlainToken}})
	if recLogin.Code != http.StatusSeeOther {
		t.Fatalf("login failed: %d", recLogin.Code)
	}
	sessCookie := findCookie(recLogin.Result(), domain.SessionCookieName)
	accCookie := findCookie(recLogin.Result(), domain.AccountsCookieName)
	if sessCookie == nil || accCookie == nil {
		t.Fatalf("expected both session and accounts cookies on login")
	}

	recAdd := doSessionReq(h, http.MethodPost, host, "/ui/accounts/add", true, url.Values{"token": {bobIss.PlainToken}}, sessCookie, accCookie)
	if recAdd.Code != http.StatusOK || recAdd.Header().Get("HX-Refresh") != "true" {
		t.Fatalf("add account bob failed: %d hdr=%v body=%s", recAdd.Code, recAdd.Header(), recAdd.Body.String())
	}
	sessCookie = findCookie(recAdd.Result(), domain.SessionCookieName)
	accCookie = findCookie(recAdd.Result(), domain.AccountsCookieName)

	recModal := doSessionReq(h, http.MethodGet, host, "/ui/modal/accounts", false, nil, sessCookie, accCookie)
	if recModal.Code != http.StatusOK || !strings.Contains(recModal.Body.String(), "@home") || !strings.Contains(recModal.Body.String(), "@bob") {
		t.Fatalf("modal_accounts missing accounts: %d %s", recModal.Code, recModal.Body.String())
	}

	recSw := doSessionReq(h, http.MethodPost, host, "/ui/accounts/switch", true, url.Values{"account": {"home"}}, sessCookie, accCookie)
	if recSw.Code != http.StatusOK || recSw.Header().Get("HX-Refresh") != "true" {
		t.Fatalf("switch back to home failed: %d %s", recSw.Code, recSw.Body.String())
	}
	sessCookie = findCookie(recSw.Result(), domain.SessionCookieName)
	if p, ok := sqlite.AuthenticateSessionCookie(ctx, d.DB, sessCookie.Value); !ok || p.Account != "home" {
		t.Fatalf("expected active session switched to home, got %+v ok=%v", p, ok)
	}

	bundlePayload := `{"format":"praxis.bundle.v1","items":[{"scope":"global","category":"convention","content":"Dashboard imported rule","pinned":true}]}`
	bundleForm := url.Values{"bundle_json": {bundlePayload}, "mode": {"exact"}}
	if recPrev := doSessionReq(h, http.MethodPost, host, "/ui/memories/import/preview", true, bundleForm, sessCookie); recPrev.Code != http.StatusOK || !strings.Contains(recPrev.Body.String(), "Dashboard imported rule") {
		t.Fatalf("import preview failed: %d %s", recPrev.Code, recPrev.Body.String())
	}
	if recApply := doSessionReq(h, http.MethodPost, host, "/ui/memories/import/apply", true, bundleForm, sessCookie); recApply.Code != http.StatusOK || !strings.Contains(recApply.Body.String(), "Dashboard imported rule") {
		t.Fatalf("import apply failed: %d %s", recApply.Code, recApply.Body.String())
	}
	if recExp := doSessionReq(h, http.MethodGet, host, "/ui/memories/export?scope=global", false, nil, sessCookie); recExp.Code != http.StatusOK || !strings.Contains(recExp.Body.String(), "Dashboard imported rule") {
		t.Fatalf("dashboard export failed: %d %s", recExp.Code, recExp.Body.String())
	}

	recOut := doSessionReq(h, http.MethodPost, host, "/logout", true, nil, sessCookie, accCookie)
	clearedSess := findCookie(recOut.Result(), domain.SessionCookieName)
	clearedAcc := findCookie(recOut.Result(), domain.AccountsCookieName)
	if clearedSess == nil || clearedSess.MaxAge >= 0 || clearedAcc == nil || clearedAcc.MaxAge >= 0 {
		t.Fatalf("logout must clear both session and accounts cookies: sess=%+v acc=%+v", clearedSess, clearedAcc)
	}
}
