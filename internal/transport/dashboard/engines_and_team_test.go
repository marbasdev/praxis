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
	"strconv"
	"strings"
	"testing"

	"praxis/internal/domain"
	"praxis/internal/inference/discovery"
	"praxis/internal/infra/config"
	"praxis/internal/modules/rulepack"
	"praxis/internal/testkit"
	thttp "praxis/internal/transport/http"
)

func TestGeminiDecisionsCatalogAndFeatureRoutingUI(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "dash_routing.db")
	deps := newTestDeps(t, dbPath, newDashEval(), filepath.Join(t.TempDir(), "models"), thttp.DashboardHooks{})
	svc := deps.Memory

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	decCode, decHTML := doHX(t, http.MethodGet, ts.URL+"/ui/engines?view=gemini&gtier=decision", nil)
	if decCode != http.StatusOK || !strings.Contains(decHTML, "gemini-decision-1") || !strings.Contains(decHTML, "Decision-Only (No text gen)") {
		t.Fatalf("expected gemini-decision-1 with Decision-Only badge in gtier=decision (%d):\n%s", decCode, decHTML)
	}

	saveCode, saveHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/save", url.Values{
		"provider": {"gemini"}, "gemini_model": {"gemini-decision-1"},
	})
	if saveCode != http.StatusOK {
		t.Fatalf("POST /ui/engines/save(gemini-decision-1) failed status=%d body=%s", saveCode, saveHTML)
	}
	for _, want := range []string{
		`id="engineActiveBadge"`, `id="taskRoutingSection"`, `name="gen_provider"`,
		`gemini:gemini-decision-1`, `Built-in Heuristic`,
	} {
		if !strings.Contains(saveHTML, want) {
			t.Fatalf("expected %q in engines HTML after saving gemini-decision-1:\n%s", want, saveHTML)
		}
	}

	for _, invalidForm := range []url.Values{
		{"task_consolidate_provider": {"gemini"}, "task_consolidate_model": {"gemini-decision-1"}},
		{"gen_provider": {"jev"}},
		{"task_progress_provider": {"jev"}},
	} {
		if code, body := doHX(t, http.MethodPost, ts.URL+"/ui/engines/routing", invalidForm); code != http.StatusBadRequest {
			t.Fatalf("expected 400 rejecting invalid routing %v, got %d (%s)", invalidForm, code, body)
		}
	}

	okCode, okHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/routing", url.Values{
		"gen_provider": {"gemini"}, "gen_model": {"gemini-3.8-flash"},
		"task_taxonomy_provider": {"local"}, "task_taxonomy_model": {"qwen3:4b"},
	})
	if okCode != http.StatusOK {
		t.Fatalf("expected 200 on valid routing save, got %d (%s)", okCode, okHTML)
	}
	for _, want := range []string{`+1 custom`, "Custom Routing", "gemini:gemini-3.8-flash", "local:qwen3:4b"} {
		if !strings.Contains(okHTML, want) {
			t.Fatalf("expected %q in custom routing response:\n%s", want, okHTML)
		}
	}

	if rstCode, rstHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/routing", url.Values{"mode": {"reset_all"}}); rstCode != http.StatusOK || !strings.Contains(rstHTML, "Bulk Mode (All Inherit)") {
		t.Fatalf("expected Reset All to Bulk to restore Bulk Mode, got status=%d\n%s", rstCode, rstHTML)
	}

	if okMixCode, okMixBody := doHX(t, http.MethodPost, ts.URL+"/ui/engines/routing", url.Values{
		"gen_provider": {"gemini"}, "gen_model": {"gemini-3.5-flash-lite"},
		"task_verify_provider": {"gemini"}, "task_verify_model": {"gemini-decision-1"},
		"task_progress_provider": {"local"}, "task_progress_model": {"qwen3:4b"},
	}); okMixCode != http.StatusOK {
		t.Fatalf("expected 200 from /ui/engines/routing mixed update, got %d (%s)", okMixCode, okMixBody)
	}
	if p := svc.ProviderNameForTask(ctx, domain.TaskVerify); p != "gemini:gemini-decision-1" {
		t.Fatalf("expected TaskVerify gemini:gemini-decision-1, got %q", p)
	}
	if p := svc.ProviderNameForTask(ctx, domain.TaskProgress); p != "local:qwen3:4b" {
		t.Fatalf("expected TaskProgress local:qwen3:4b, got %q", p)
	}
	if p := svc.ProviderNameForTask(ctx, domain.TaskConsolidate); p != "gemini:gemini-3.5-flash-lite" {
		t.Fatalf("expected TaskConsolidate gemini:gemini-3.5-flash-lite, got %q", p)
	}
}

func TestTopEngineSetupWarningBannerAndOOBClearing(t *testing.T) {
	for _, k := range []string{"GEMINI_API_KEY", "PRAXIS_PROVIDER", "TYPESAFE_API_KEY", "LOCAL_MODEL_URL"} {
		t.Setenv(k, "")
	}

	deps := newTestDeps(t, ":memory:", nil, "", thttp.DashboardHooks{})
	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	getRoot := func(lang string) string {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
		if lang != "" {
			req.AddCookie(&http.Cookie{Name: "praxis_lang", Value: lang})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	if enRoot := getRoot("en"); !strings.Contains(enRoot, `id="engineSetupAlert" class="setup-alert"`) || !strings.Contains(enRoot, `id="btnGoEngines"`) {
		t.Fatalf("expected visible #engineSetupAlert banner and #btnGoEngines on unconfigured dashboard:\n%s", enRoot)
	}
	if koRoot := getRoot("ko"); !strings.Contains(koRoot, "추론 엔진 설정 필요") || !strings.Contains(koRoot, "추론 엔진 설정하기") {
		t.Fatalf("expected Korean setup warning text on dashboard:\n%s", koRoot)
	}

	code, noKeyHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/save", url.Values{"provider": {"gemini"}, "gemini_model": {"gemini-3.5-flash-lite"}})
	if code != http.StatusOK || !strings.Contains(noKeyHTML, `id="engineSetupAlert" class="setup-alert" role="alert" hx-swap-oob="outerHTML"`) || !strings.Contains(noKeyHTML, "GEMINI_API_KEY") {
		t.Fatalf("expected OOB GEMINI_API_KEY warning after saving gemini without key (code=%d):\n%s", code, noKeyHTML)
	}

	code, withKeyHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/save", url.Values{
		"provider": {"gemini"}, "gemini_model": {"gemini-3.5-flash-lite"}, "gemini_api_key": {"AIzaTestDummyKeyForUnitTest1234"},
	})
	if code != http.StatusOK || !strings.Contains(withKeyHTML, `<div id="engineSetupAlert" hidden hx-swap-oob="outerHTML"></div>`) {
		t.Fatalf("expected OOB hidden #engineSetupAlert after saving valid gemini key (code=%d):\n%s", code, withKeyHTML)
	}
	if clearedRoot := getRoot("en"); strings.Contains(clearedRoot, `class="setup-alert"`) || !strings.Contains(clearedRoot, `<div id="engineSetupAlert" hidden ></div>`) {
		t.Fatalf("expected hidden #engineSetupAlert after reload:\n%s", clearedRoot)
	}
}

func TestPortModalSaveResetCSRFAndDaemonHooks(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "memories.db")
	modelsDir := filepath.Join(tmp, "models")

	var appliedDP, appliedGP int
	deps := newTestDeps(t, dbPath, newDashEval(), modelsDir, thttp.DashboardHooks{
		DaemonStatusFn: func() thttp.DaemonPortState {
			cfg := config.LoadPortConfig(dbPath)
			return thttp.DaemonPortState{
				PID: 4242, ListenAddr: fmt.Sprintf("127.0.0.1:%d", cfg.DaemonPort),
				UptimeSec: 12, ConfiguredPort: cfg.DaemonPort, ActivePort: cfg.DaemonPort,
			}
		},
		ApplyDaemonPortFn: func(_ context.Context, dp, gp int) (thttp.DaemonPortApplyResult, error) {
			appliedDP, appliedGP = dp, gp
			return thttp.DaemonPortApplyResult{
				ListenAddr: fmt.Sprintf("127.0.0.1:%d", dp), ActiveDaemonPort: dp, Restarting: true,
				NewURL: fmt.Sprintf("http://127.0.0.1:%d", dp), ActiveGGUFPort: gp, GGUFEndpoint: fmt.Sprintf("http://127.0.0.1:%d", gp),
			}, nil
		},
	})
	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	rootResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	rootBytes, _ := io.ReadAll(rootResp.Body)
	_ = rootResp.Body.Close()
	if !strings.Contains(string(rootBytes), `id="daemonBadge"`) || !strings.Contains(string(rootBytes), `/ui/modal/ports`) {
		t.Fatalf("expected clickable #daemonBadge linked to /ui/modal/ports in root HTML")
	}

	code, modalHTML := doHX(t, http.MethodGet, ts.URL+"/ui/modal/ports", nil)
	if code != http.StatusOK || !strings.Contains(modalHTML, `id="portsDialog"`) ||
		!strings.Contains(modalHTML, `name="daemon_port"`) || !strings.Contains(modalHTML, `name="gguf_port"`) {
		t.Fatalf("expected modal_ports HTML (code=%d):\n%s", code, modalHTML)
	}

	unauthResp, err := http.PostForm(ts.URL+"/ui/ports/save", url.Values{"daemon_port": {"19095"}, "gguf_port": {"19088"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for non-HX POST /ui/ports/save, got %d", unauthResp.StatusCode)
	}

	if badCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/ports/save", url.Values{"daemon_port": {"19000"}, "gguf_port": {"19000"}}); badCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for equal ports, got %d", badCode)
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/ports/save", strings.NewReader(url.Values{"daemon_port": {"19195"}, "gguf_port": {"19188"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	saveResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	saveBody, _ := io.ReadAll(saveResp.Body)
	_ = saveResp.Body.Close()
	if saveResp.StatusCode != http.StatusOK || appliedDP != 19195 || appliedGP != 19188 {
		t.Fatalf("expected 200 OK & applied (19195,19188), got code=%d applied=(%d,%d) body=%s", saveResp.StatusCode, appliedDP, appliedGP, string(saveBody))
	}
	if cfg := config.LoadPortConfig(dbPath); cfg.DaemonPort != 19195 || cfg.GGUFPort != 19188 {
		t.Fatalf("expected saved ports.json (19195, 19188), got %+v", cfg)
	}
	var trig map[string]any
	if err := json.Unmarshal([]byte(saveResp.Header.Get("HX-Trigger")), &trig); err != nil {
		t.Fatalf("parse HX-Trigger %q: %v", saveResp.Header.Get("HX-Trigger"), err)
	}
	if redir, _ := trig["praxisPortRedirect"].(map[string]any); redir["url"] != "http://127.0.0.1:19195" {
		t.Fatalf("expected praxisPortRedirect url http://127.0.0.1:19195, got %+v", trig)
	}

	if resetCode, _ := doHX(t, http.MethodPost, ts.URL+"/ui/ports/save", url.Values{"reset": {"1"}}); resetCode != http.StatusOK || appliedDP != domain.DefaultDaemonPort || appliedGP != domain.DefaultGGUFPort {
		t.Fatalf("expected reset to restore (18095, 18088), got code=%d applied=(%d,%d)", resetCode, appliedDP, appliedGP)
	}
}

func TestLocalInferenceProbeAndSetupLanding(t *testing.T) {
	ctx := context.Background()

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen3:4b"},{"id":"gemma3:12b"}]}`))
	}))
	defer ollamaSrv.Close()

	flideSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","model":"OmniJev/OneJev1.6-0.8B"}`))
	}))
	defer flideSrv.Close()

	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body>not an engine</body></html>`))
	}))
	defer htmlSrv.Close()

	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	got := discovery.ProbeLocalInferenceServers(ctx,
		discovery.LocalProbeTarget{Label: "Ollama", Provider: "local", BaseURL: ollamaSrv.URL + "/v1"},
		discovery.LocalProbeTarget{Label: "Flide / OmniJev", Provider: "jev", BaseURL: flideSrv.URL},
		discovery.LocalProbeTarget{Label: "WebUI", Provider: "local", BaseURL: htmlSrv.URL},
		discovery.LocalProbeTarget{Label: "Down", Provider: "local", BaseURL: closedURL},
	)
	if len(got) != 2 || got[0].Provider != "local" || len(got[0].Models) != 2 || got[1].Provider != "jev" || got[1].Models[0] != "jev-latest" {
		t.Fatalf("unexpected ProbeLocalInferenceServers result: %+v", got)
	}

	for _, k := range []string{"PRAXIS_PROVIDER", "GEMINI_API_KEY", "TYPESAFE_API_KEY", "FLIDE_API_KEY", "JEV_API_URL", "LOCAL_MODEL_URL", "LOCAL_GGUF_URL"} {
		t.Setenv(k, "")
	}
	deps := newTestDeps(t, ":memory:", &testkit.StubEval{EvalName: "none"}, "", thttp.DashboardHooks{})
	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	resp1, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if !strings.Contains(string(body1), `data-setup-required="1"`) {
		t.Fatalf("expected data-setup-required=\"1\" on unconfigured landing page")
	}

	if code, _ := doHX(t, http.MethodPost, ts.URL+"/ui/engines/save", url.Values{"provider": {"gemini"}, "gemini_api_key": {"AIzaTestKey123456"}}); code != http.StatusOK {
		t.Fatalf("POST /ui/engines/save status = %d", code)
	}

	resp2, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if strings.Contains(string(body2), `data-setup-required="1"`) || !strings.Contains(string(body2), `data-setup-required=""`) {
		t.Fatalf("expected data-setup-required=\"\" after configuring Gemini key")
	}

	if discCode, discHTML := doHX(t, http.MethodPost, ts.URL+"/ui/engines/discover-local", url.Values{
		"local_model_url": {ollamaSrv.URL + "/v1"}, "local_model_name": {"qwen3:4b"},
	}); discCode != http.StatusOK || !strings.Contains(discHTML, "Live API (2)") || !strings.Contains(discHTML, "gemma3:12b") {
		t.Fatalf("expected /ui/engines/discover-local to render Live API (2) and gemma3:12b (code=%d):\n%s", discCode, discHTML)
	}
}

func TestDashboardTeamRulesHTMXWorkflowAndLineBudget(t *testing.T) {
	ctx := context.Background()
	_, devADir, devBDir := testkit.InitOriginAndTwoClones(t)

	ev := newDashEval()
	deps := newTestDeps(t, filepath.Join(t.TempDir(), "mem.db"), ev, "", thttp.DashboardHooks{})
	rpSvc := rulepack.New(deps.Memory)
	deps.Memory.AttachExtraFactsProvider(rpSvc)
	deps.Guardrail.AttachRulePack(rpSvc)
	deps.RulePack = rpSvc

	_, devFacetRepo, devFacetRemote := testkit.InitOriginAndTwoClones(t)
	rpRemote := newTestDeps(t, filepath.Join(t.TempDir(), "remote.db"), newDashEval(), "", thttp.DashboardHooks{})
	rpRemoteSvc := rulepack.New(rpRemote.Memory)
	if _, err := rpRemoteSvc.PublishProposal(ctx, rulepack.PublishInput{
		Scope: "project:facetonly", RepoDir: devFacetRemote,
		Proposal: domain.RulePlacementProposal{Category: "architecture", Title: "Seed team_rules scope facet discovery"},
	}); err != nil {
		t.Fatalf("seed facetonly remote: %v", err)
	}
	deps.Memory.RememberRepoPath(ctx, "project:facetonly", devFacetRepo)
	if _, err := rpSvc.SyncExplicit(ctx, "project:facetonly", devFacetRepo, true); err != nil {
		t.Fatalf("sync facetonly: %v", err)
	}
	facets, err := deps.Memory.GetDashboardFacets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundFacetOnly := false
	for _, sc := range facets.Scopes {
		if sc == "project:facetonly" {
			foundFacetOnly = true
			break
		}
	}
	if !foundFacetOnly {
		t.Fatalf("expected project:facetonly in GetDashboardFacets.Scopes, got %v", facets.Scopes)
	}

	const projScope = "project:teamui"
	deps.Memory.RememberRepoPath(ctx, projScope, devADir)

	for _, s := range []struct {
		scope, cat, sub, txt string
	}{
		{"global", "convention", "naming", "Global naming rule should not get project promote button"},
		{projScope, "testing", "go", "Always run go test -race before merge"},
		{projScope, "testing", "go", "Run race detector tests before merging PRs"},
		{projScope, "database", "sqlite", "Always use CGO_ENABLED=0 and keep local debug port 19090"},
		{projScope, "database", "postgres", "Use PostgreSQL in local staging"},
	} {
		if _, err := deps.Memory.CommitMemoryFull(ctx, s.txt, s.cat, s.sub, "", s.scope); err != nil {
			t.Fatal(err)
		}
	}

	facts, err := deps.Memory.LoadActiveFacts(ctx, projScope, projScope, "")
	if err != nil || len(facts) != 4 {
		t.Fatalf("expected 4 active local facts in %s, got %d (err=%v)", projScope, len(facts), err)
	}
	var promoteID, dupID, partialID, conflictID int64
	for _, f := range facts {
		switch {
		case strings.Contains(f.Content, "go test -race"):
			promoteID = f.ID
		case strings.Contains(f.Content, "merging PRs"):
			dupID = f.ID
		case strings.Contains(f.Content, "debug port 19090"):
			partialID = f.ID
		case strings.Contains(f.Content, "PostgreSQL"):
			conflictID = f.ID
		}
	}
	if promoteID == 0 || dupID == 0 || partialID == 0 || conflictID == 0 {
		t.Fatalf("failed to resolve seeded local memory IDs from %+v", facts)
	}

	ts := httptest.NewServer(NewHandler(deps))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	rootBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	rootHTML := string(rootBytes)
	for _, want := range []string{`id="panel-team"`, `id="teamSection"`, `id="tabBtn-team"`, "/ui/modal/team-promote?id="} {
		if !strings.Contains(rootHTML, want) {
			t.Fatalf("GET / missing %q", want)
		}
	}
	if strings.Contains(rootHTML, "/ui/modal/team-promote?id=1&") {
		t.Fatalf("global memory #1 must not expose project team-promote button")
	}

	code, cfgHTML := doHX(t, http.MethodPost, ts.URL+"/ui/team/config", url.Values{"team_scope": {projScope}, "author": {"Alice Lead"}})
	if code != http.StatusOK || !strings.Contains(cfgHTML, "@Alice-Lead") || rpSvc.AuthorName(ctx, "", devADir) != "@Alice-Lead" {
		t.Fatalf("POST /ui/team/config failed (%d):\n%s", code, cfgHTML)
	}

	code, draftHTML := doHX(t, http.MethodPost, ts.URL+"/ui/modal/team-draft", url.Values{
		"team_scope": {projScope}, "category": {"testing"}, "sub_category": {"go"}, "raw_rule": {"Enforce clean test isolation"},
	})
	if code != http.StatusOK || !strings.Contains(draftHTML, `id="teamPublishDialog"`) || !strings.Contains(draftHTML, "Enforce clean test isolation") {
		t.Fatalf("POST /ui/modal/team-draft failed (%d):\n%s", code, draftHTML)
	}
	if strings.Contains(draftHTML, `name="rule_key"`) || strings.Contains(draftHTML, `name="added_by"`) || strings.Contains(draftHTML, `name="pr_fallback"`) || strings.Contains(draftHTML, "[invariant]") {
		t.Fatalf("team draft modal must not expose internal fields:\n%s", draftHTML)
	}

	const raceTitle = "Always run go test -race before merge"
	raceKey := domain.ComputeRuleKey("testing", raceTitle)
	code, promHTML := doHX(t, http.MethodGet, ts.URL+"/ui/modal/team-promote?id="+strconv.FormatInt(promoteID, 10)+"&team_scope="+url.QueryEscape(projScope), nil)
	if code != http.StatusOK || !strings.Contains(promHTML, `name="retire_local"`) || !strings.Contains(promHTML, raceTitle) || !strings.Contains(promHTML, "comboBox(") {
		t.Fatalf("GET /ui/modal/team-promote failed (%d):\n%s", code, promHTML)
	}
	if strings.Contains(promHTML, `name="rule_key"`) || strings.Contains(promHTML, `name="added_by"`) || strings.Contains(promHTML, `name="pr_fallback"`) || strings.Contains(promHTML, "[invariant]") {
		t.Fatalf("team promote modal must not expose internal fields:\n%s", promHTML)
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/team/publish", strings.NewReader(url.Values{
		"team_scope": {projScope}, "local_memory_id": {strconv.FormatInt(promoteID, 10)},
		"category": {"testing"}, "sub_category": {"go"}, "title": {raceTitle}, "retire_local": {"1"},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	pubResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	pubBytes, _ := io.ReadAll(pubResp.Body)
	_ = pubResp.Body.Close()
	pubHTML := string(pubBytes)
	if pubResp.StatusCode != http.StatusOK || !strings.Contains(pubHTML, raceTitle) || !strings.Contains(pubResp.Header.Get("HX-Trigger"), "praxisCloseModal") {
		t.Fatalf("POST /ui/team/publish failed status=%d:\n%s", pubResp.StatusCode, pubHTML)
	}
	if strings.Contains(pubHTML, `class="team-rule-key"`) || strings.Contains(pubHTML, "[invariant]") || strings.Contains(pubHTML, "[rule]") || !strings.Contains(pubHTML, `hx-target="#modalHost"`) {
		t.Fatalf("team UI must not render rule_key/tier tags and must target #modalHost:\n%s", pubHTML)
	}

	activeAfter, err := deps.Memory.LoadActiveFacts(ctx, projScope, projScope, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range activeAfter {
		if f.ID == promoteID {
			t.Fatalf("expected promoted local memory #%d to be retired", promoteID)
		}
	}

	testkit.RunGit(t, devBDir, "pull", "origin", "main")
	rawRemote, err := os.ReadFile(filepath.Join(devBDir, domain.RulePackRelPath))
	if err != nil || !strings.Contains(string(rawRemote), raceTitle) || !strings.Contains(string(rawRemote), "@Alice-Lead") || strings.Contains(string(rawRemote), raceKey) {
		t.Fatalf("unexpected remote TEAM_RULES.md (err=%v):\n%s", err, string(rawRemote))
	}

	const dbTitle = "Use pure-Go modernc SQLite without CGO"
	dbKey := domain.ComputeRuleKey("database", dbTitle)
	teammateDeps := newTestDeps(t, filepath.Join(t.TempDir(), "teammate.db"), newDashEval(), "", thttp.DashboardHooks{})
	teammateRP := rulepack.New(teammateDeps.Memory)
	if _, err := teammateRP.PublishProposal(ctx, rulepack.PublishInput{
		Scope: projScope, RepoDir: devBDir,
		Proposal: domain.RulePlacementProposal{Category: "database", Title: dbTitle, AddedBy: "Bob Teammate"},
	}); err != nil {
		t.Fatalf("teammate publish: %v", err)
	}

	ev.ConfigureFull(func(f *testkit.FullStubEval) {
		f.MutateFn = func(_ context.Context, _, cand string, existing []domain.Fact) (domain.MutationDecision, error) {
			if strings.Contains(cand, "modernc SQLite") {
				for _, f := range existing {
					if f.ID == conflictID {
						return domain.MutationDecision{Action: "OVERWRITE", ConflictFactID: conflictID, Confidence: 0.94}, nil
					}
				}
			}
			return domain.MutationDecision{Action: "INSERT", Category: "architecture", Confidence: 0.9}, nil
		}
	})
	code, syncHTML := doHX(t, http.MethodPost, ts.URL+"/ui/team/sync", url.Values{"team_scope": {projScope}})
	if code != http.StatusOK || !strings.Contains(syncHTML, dbTitle) || !strings.Contains(syncHTML, "1 conflict(s)") || strings.Contains(syncHTML, "["+dbKey+"]") {
		t.Fatalf("POST /ui/team/sync expected clean pending conflict for %q, got (%d):\n%s", dbTitle, code, syncHTML)
	}

	code, confHTML := doHX(t, http.MethodPost, ts.URL+"/ui/team/conflict", url.Values{
		"team_scope": {projScope}, "rule_key": {dbKey},
		"decision": {domain.RuleStateLocalOverride}, "note": {"Keep local staging override for integration test"},
	})
	if code != http.StatusOK || strings.Contains(confHTML, "1 conflict(s)") || !strings.Contains(confHTML, "local_override") {
		t.Fatalf("POST /ui/team/conflict failed (%d):\n%s", code, confHTML)
	}

	ev.ConfigureFull(func(f *testkit.FullStubEval) {
		f.RedundancyFn = func(_ context.Context, _ string, _ []domain.TeamRule, _ []domain.Fact) ([]domain.RuleDuplicateSuggestion, error) {
			return []domain.RuleDuplicateSuggestion{
				{LocalMemoryID: dupID, LocalCategory: "testing", LocalContent: "Run race detector tests before merging PRs", TeamRuleKey: raceKey, TeamRuleTitle: raceTitle, Kind: "duplicate", Reason: "Fully covered by team rule"},
				{LocalMemoryID: partialID, LocalCategory: "database", LocalContent: "Always use CGO_ENABLED=0 and keep local debug port 19090", TeamRuleKey: dbKey, TeamRuleTitle: dbTitle, Kind: "partial_overlap", TrimmedContent: "Keep local debug port 19090", Reason: "Retain personal port"},
			}, nil
		}
	})
	code, dupModalHTML := doHX(t, http.MethodGet, ts.URL+"/ui/modal/team-duplicates?team_scope="+url.QueryEscape(projScope), nil)
	if code != http.StatusOK || !strings.Contains(dupModalHTML, `id="teamDupesDialog"`) || !strings.Contains(dupModalHTML, "Keep local debug port 19090") || strings.Contains(dupModalHTML, "["+raceKey+"]") {
		t.Fatalf("GET /ui/modal/team-duplicates failed (%d):\n%s", code, dupModalHTML)
	}

	rulesBefore, _ := rpSvc.ListTeamRules(ctx, projScope)
	applyForm := url.Values{"team_scope": {projScope}, "ids": {strconv.FormatInt(dupID, 10), strconv.FormatInt(partialID, 10)}}
	applyForm.Set("action_"+strconv.FormatInt(dupID, 10), "delete")
	applyForm.Set("action_"+strconv.FormatInt(partialID, 10), "trim")
	applyForm.Set("trimmed_"+strconv.FormatInt(partialID, 10), "Keep local debug port 19090")

	if code, _ = doHX(t, http.MethodPost, ts.URL+"/ui/team/duplicates/apply", applyForm); code != http.StatusOK {
		t.Fatalf("POST /ui/team/duplicates/apply failed: %d", code)
	}
	activeAfterCleanup, err := deps.Memory.LoadActiveFacts(ctx, projScope, projScope, "")
	if err != nil {
		t.Fatal(err)
	}
	activeByID := make(map[int64]domain.Fact, len(activeAfterCleanup))
	for _, f := range activeAfterCleanup {
		activeByID[f.ID] = f
	}
	if _, exists := activeByID[dupID]; exists {
		t.Fatalf("expected duplicate local memory #%d to be deactivated", dupID)
	}
	if trimmed, ok := activeByID[partialID]; !ok || trimmed.Content != "Keep local debug port 19090" {
		t.Fatalf("expected partial local memory #%d trimmed, got %+v", partialID, trimmed)
	}
	if rulesAfter, _ := rpSvc.ListTeamRules(ctx, projScope); len(rulesAfter) != len(rulesBefore) {
		t.Fatalf("team_rules must stay untouched during duplicate cleanup: before=%d after=%d", len(rulesBefore), len(rulesAfter))
	}

	code, editHTML := doHX(t, http.MethodGet, ts.URL+"/ui/modal/team-edit?team_scope="+url.QueryEscape(projScope)+"&rule_key="+url.QueryEscape(raceKey), nil)
	if code != http.StatusOK || !strings.Contains(editHTML, raceTitle) || !strings.Contains(editHTML, "/ui/team/update") || !strings.Contains(editHTML, "comboBox(") || strings.Contains(editHTML, `name="added_by"`) {
		t.Fatalf("GET /ui/modal/team-edit failed (%d):\n%s", code, editHTML)
	}
	var taxBefore map[string][]string
	_ = json.Unmarshal([]byte(deps.Memory.EffectiveTaxonomyJSON(ctx)), &taxBefore)
	if !strings.Contains(strings.Join(taxBefore["testing"], ","), "go") {
		t.Fatalf("expected team rule sub_category testing/go in EffectiveTaxonomyJSON, got %v", taxBefore["testing"])
	}

	const updatedRaceTitle = "Always run go test -race -count=1 before merge"
	ev.ConfigureFull(func(f *testkit.FullStubEval) {
		f.DraftFn = func(_ context.Context, _, raw, _, _ string, _ []domain.RuleOutlineEntry) (domain.RulePlacementProposal, error) {
			return domain.RulePlacementProposal{
				RuleKey: domain.ComputeRuleKey("testing", raw), Category: "testing", SubCategory: "race-ci", Title: raw,
			}, nil
		}
	})
	updReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ui/team/update", strings.NewReader(url.Values{
		"team_scope": {projScope}, "target_key": {raceKey}, "category": {""}, "sub_category": {""}, "title": {updatedRaceTitle},
	}.Encode()))
	updReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	updReq.Header.Set("HX-Request", "true")
	updResp, err := http.DefaultClient.Do(updReq)
	if err != nil {
		t.Fatal(err)
	}
	updBytes, _ := io.ReadAll(updResp.Body)
	_ = updResp.Body.Close()
	if updResp.StatusCode != http.StatusOK || !strings.Contains(string(updBytes), updatedRaceTitle) || !strings.Contains(updResp.Header.Get("HX-Trigger"), "praxisCloseModal") {
		t.Fatalf("POST /ui/team/update failed status=%d:\n%s", updResp.StatusCode, string(updBytes))
	}
	if taxJSON := deps.Memory.EffectiveTaxonomyJSON(ctx); !strings.Contains(taxJSON, `"race-ci"`) {
		t.Fatalf("expected auto-classified team rule sub_category race-ci registered in EffectiveTaxonomyJSON, got %s", taxJSON)
	}

	testkit.RunGit(t, devBDir, "pull", "origin", "main")
	rawAfterUpd, err := os.ReadFile(filepath.Join(devBDir, domain.RulePackRelPath))
	if err != nil || !strings.Contains(string(rawAfterUpd), updatedRaceTitle) || strings.Contains(string(rawAfterUpd), raceTitle) {
		t.Fatalf("expected updated rule %q in origin, err=%v content=%s", updatedRaceTitle, err, string(rawAfterUpd))
	}

	updatedRaceKey := domain.ComputeRuleKey("testing", updatedRaceTitle)
	code, delHTML := doHX(t, http.MethodPost, ts.URL+"/ui/team/delete", url.Values{"team_scope": {projScope}, "rule_key": {updatedRaceKey}})
	if code != http.StatusOK || strings.Contains(delHTML, updatedRaceTitle) || !strings.Contains(delHTML, dbTitle) {
		t.Fatalf("POST /ui/team/delete failed (%d):\n%s", code, delHTML)
	}

	testkit.RunGit(t, devBDir, "pull", "origin", "main")
	rawAfterDel, err := os.ReadFile(filepath.Join(devBDir, domain.RulePackRelPath))
	if err != nil || strings.Contains(string(rawAfterDel), updatedRaceTitle) || !strings.Contains(string(rawAfterDel), dbTitle) {
		t.Fatalf("expected deleted rule %q absent and %q kept in origin, err=%v content=%s", updatedRaceTitle, dbTitle, err, string(rawAfterDel))
	}
}
