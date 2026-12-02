package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"praxis/internal/domain"
	"praxis/internal/infra/sqlite"
	"praxis/internal/modules/guardrail"
	"praxis/internal/modules/memory"
	"praxis/internal/modules/progress"
	"praxis/internal/testkit"
	thttp "praxis/internal/transport/http"
	transportmcp "praxis/internal/transport/mcp"
)

func TestSecurityGuardsAndDaemonMux(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/mcp", nil)
	req.Host = "127.0.0.1:18095"
	req.Header.Set("Content-Type", "application/json")
	if !thttp.IsJSONPost(req, false) {
		t.Fatalf("expected localhost JSON POST to be accepted")
	}

	reqCross := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/mcp", nil)
	reqCross.Host = "127.0.0.1:18095"
	reqCross.Header.Set("Sec-Fetch-Site", "cross-site")
	reqCross.Header.Set("Content-Type", "application/json")
	if thttp.IsJSONPost(reqCross, false) {
		t.Fatalf("expected cross-site request to be rejected")
	}

	reqEvilOrigin := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18095/", nil)
	reqEvilOrigin.Host = "127.0.0.1:18095"
	reqEvilOrigin.Header.Set("Origin", "https://evil.example")
	if thttp.IsAllowedOrigin(reqEvilOrigin, false) {
		t.Fatalf("expected foreign Origin to be rejected")
	}

	t.Setenv("PRAXIS_DAEMON_ADDR", "127.0.0.1:29999")
	if got := thttp.ResolveDaemonAddrForDB("", ""); got != "127.0.0.1:29999" {
		t.Fatalf("ResolveDaemonAddrForDB env = %q", got)
	}

	dbPath := filepath.Join(t.TempDir(), "http.db")
	mem, err := memory.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	defer mem.Close()
	prog := progress.New(mem)
	gr := guardrail.New(mem, prog)
	mcpSrv := transportmcp.NewServer(transportmcp.Deps{Memory: mem, Progress: prog, Guardrail: gr, Version: "test"})

	mux := thttp.NewDaemonMux(thttp.DaemonDeps{
		Guardrail: gr,
		MCPServer: mcpSrv,
		BuildStatusFn: func() thttp.DaemonStatus {
			return thttp.DaemonStatus{Running: true, PID: 123, Version: "test", DBPath: dbPath}
		},
	})

	rebindReq := httptest.NewRequest(http.MethodGet, "http://evil.local/api/daemon/status", nil)
	rebindReq.Host = "evil.local:18095"
	rebindRec := httptest.NewRecorder()
	mux.ServeHTTP(rebindRec, rebindReq)
	if rebindRec.Code != http.StatusForbidden {
		t.Fatalf("expected DNS rebinding Host to fail with 403, got %d", rebindRec.Code)
	}

	stReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18095/api/daemon/status", nil)
	stReq.Host = "127.0.0.1:18095"
	stRec := httptest.NewRecorder()
	mux.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK || !strings.Contains(stRec.Body.String(), `"running":true`) {
		t.Fatalf("unexpected /api/daemon/status response: %d %s", stRec.Code, stRec.Body.String())
	}
	if stRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected SecurityHeadersMiddleware nosniff header")
	}

	rpcReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/api/daemon/mcp",
		bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	rpcReq.Host = "127.0.0.1:18095"
	rpcReq.Header.Set("Content-Type", "application/json")
	rpcReq.Header.Set("X-Praxis-Session", "http-test-sess")
	rpcRec := httptest.NewRecorder()
	mux.ServeHTTP(rpcRec, rpcReq)
	if rpcRec.Code != http.StatusOK || !strings.Contains(rpcRec.Body.String(), "query_project_memory") {
		t.Fatalf("unexpected /api/daemon/mcp response: %d %s", rpcRec.Code, rpcRec.Body.String())
	}

	hookBody, _ := json.Marshal(map[string]any{
		"mode":  "claude-pretool",
		"stdin": `{"cwd":"/tmp/demo","tool_name":"Read","tool_input":{"file_path":"a.go"}}`,
	})
	hookReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/api/daemon/hook", bytes.NewReader(hookBody))
	hookReq.Host = "127.0.0.1:18095"
	hookReq.Header.Set("Content-Type", "application/json")
	hookRec := httptest.NewRecorder()
	mux.ServeHTTP(hookRec, hookReq)
	if hookRec.Code != http.StatusOK || !strings.Contains(hookRec.Body.String(), `"exit_code":0`) {
		t.Fatalf("unexpected /api/daemon/hook response: %d %s", hookRec.Code, hookRec.Body.String())
	}
}

func TestIsAllowedOriginModes(t *testing.T) {
	reqExt := httptest.NewRequest(http.MethodGet, "http://team.example.com:18095/", nil)
	reqExt.Host = "team.example.com:18095"
	if thttp.IsAllowedOrigin(reqExt, false) {
		t.Fatalf("expected solo mode to reject non-loopback host")
	}
	if !thttp.IsAllowedOrigin(reqExt, true) {
		t.Fatalf("expected server mode to accept non-loopback host without cross-site Origin")
	}

	reqCross := httptest.NewRequest(http.MethodPost, "http://team.example.com:18095/ui/test", nil)
	reqCross.Host = "team.example.com:18095"
	reqCross.Header.Set("Sec-Fetch-Site", "cross-site")
	if thttp.IsAllowedOrigin(reqCross, true) {
		t.Fatalf("expected cross-site Sec-Fetch-Site blocked in server mode")
	}

	reqSameOrig := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/login", nil)
	reqSameOrig.RemoteAddr = "127.0.0.1:54321"
	reqSameOrig.Host = "127.0.0.1:18095"
	reqSameOrig.Header.Set("Origin", "https://team.company.com")
	if thttp.IsAllowedOrigin(reqSameOrig, true) {
		t.Fatalf("expected mismatched Origin rejected without X-Forwarded-Host")
	}
	reqSameOrig.Header.Set("X-Forwarded-Host", "team.company.com")
	if !thttp.IsAllowedOrigin(reqSameOrig, true) {
		t.Fatalf("expected matching X-Forwarded-Host from trusted proxy accepted in server mode")
	}

	reqUntrustedProxy := httptest.NewRequest(http.MethodPost, "http://team.example.com:18095/login", nil)
	reqUntrustedProxy.RemoteAddr = "203.0.113.9:54321"
	reqUntrustedProxy.Host = "team.example.com:18095"
	reqUntrustedProxy.Header.Set("Origin", "https://evil.example.com")
	reqUntrustedProxy.Header.Set("X-Forwarded-Host", "evil.example.com")
	if thttp.IsAllowedOrigin(reqUntrustedProxy, true) {
		t.Fatalf("expected X-Forwarded-Host from untrusted public IP to be ignored")
	}
}

func TestDaemonMuxServerAuthAndAntiSpoofing(t *testing.T) {
	ctx := context.Background()
	mem, err := memory.Open(":memory:", &testkit.StubEval{EvalName: "noop"})
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	prog := progress.New(mem)
	gr := guardrail.New(mem, prog)

	adminIss, _, err := sqlite.EnsureBootstrapAdmin(ctx, mem.DB(), "hostadmin", "")
	if err != nil {
		t.Fatal(err)
	}
	aliceIss, err := sqlite.CreateUser(ctx, mem.DB(), "alice", domain.RoleMember)
	if err != nil {
		t.Fatal(err)
	}

	mcpSrv := transportmcp.NewServer(transportmcp.Deps{
		Version:   "test",
		Memory:    mem,
		Progress:  prog,
		Guardrail: gr,
	})

	h := thttp.NewDaemonMux(thttp.DaemonDeps{
		ServerMode: true,
		DB:         mem.DB(),
		Memory:     mem,
		Guardrail:  gr,
		MCPServer:  mcpSrv,
		BuildStatusFn: func() thttp.DaemonStatus {
			return thttp.DaemonStatus{
				Running:    true,
				PID:        999,
				Version:    "test",
				ListenAddr: "0.0.0.0:18095",
				DBPath:     "/secret/server/memories.db",
				LogPath:    "/secret/server/daemon.log",
				Provider:   "mock",
			}
		},
	})

	for _, path := range []string{"/api/daemon/status", "/mcp"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://team.local:18095"+path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s expected 401, got %d", path, rec.Code)
		}
	}

	recMemSt := httptest.NewRecorder()
	reqMemSt := httptest.NewRequest(http.MethodGet, "http://team.local:18095/api/daemon/status", nil)
	reqMemSt.Header.Set("Authorization", "Bearer "+aliceIss.PlainToken)
	h.ServeHTTP(recMemSt, reqMemSt)
	if recMemSt.Code != http.StatusOK {
		t.Fatalf("member status expected 200, got %d", recMemSt.Code)
	}
	var stAlice thttp.DaemonStatus
	_ = json.NewDecoder(recMemSt.Body).Decode(&stAlice)
	if !stAlice.ServerMode || stAlice.Account != "alice" || stAlice.DBPath != "" || stAlice.LogPath != "" {
		t.Fatalf("expected member status redacted with account=alice, got %+v", stAlice)
	}

	recAdmSt := httptest.NewRecorder()
	reqAdmSt := httptest.NewRequest(http.MethodGet, "http://team.local:18095/api/daemon/status", nil)
	reqAdmSt.Header.Set("Authorization", "Bearer "+adminIss.PlainToken)
	h.ServeHTTP(recAdmSt, reqAdmSt)
	var stAdm thttp.DaemonStatus
	_ = json.NewDecoder(recAdmSt.Body).Decode(&stAdm)
	if stAdm.DBPath == "" || stAdm.Account != "hostadmin" {
		t.Fatalf("expected admin status to keep DBPath & account, got %+v", stAdm)
	}

	for _, path := range []string{"/api/daemon/port", "/api/daemon/restart", "/api/daemon/stop"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "http://team.local:18095"+path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+aliceIss.PlainToken)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("member POST %s expected 403, got %d", path, rec.Code)
		}
	}

	rpcBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"commit_memory","arguments":{"candidate_fact":"Prefer dark mode","scope":"personal","account":"bob","category":"preference"}}}`
	recMCP := httptest.NewRecorder()
	reqMCP := httptest.NewRequest(http.MethodPost, "http://team.local:18095/api/daemon/mcp", bytes.NewBufferString(rpcBody))
	reqMCP.Header.Set("Content-Type", "application/json")
	reqMCP.Header.Set("Authorization", "Bearer "+aliceIss.PlainToken)
	reqMCP.Header.Set("X-Praxis-Account", "bob")
	h.ServeHTTP(recMCP, reqMCP)
	if recMCP.Code != http.StatusOK {
		t.Fatalf("member MCP call failed: %d %s", recMCP.Code, recMCP.Body.String())
	}

	ctxAlice := domain.WithAuthPrincipal(ctx, domain.AuthPrincipal{Account: "alice", Role: domain.RoleMember, ServerMode: true, Authenticated: true})
	ctxBob := domain.WithAuthPrincipal(ctx, domain.AuthPrincipal{Account: "bob", Role: domain.RoleMember, ServerMode: true, Authenticated: true})
	alicePage, _ := mem.QueryRecordsPage(ctxAlice, domain.RecordQuery{Scope: "personal", State: "all"})
	bobPage, _ := mem.QueryRecordsPage(ctxBob, domain.RecordQuery{Scope: "personal", State: "all"})
	if len(alicePage.Records) != 1 || alicePage.Records[0].Account != "alice" || len(bobPage.Records) != 0 {
		t.Fatalf("anti-spoofing failed: alice=%+v bob=%+v", alicePage.Records, bobPage.Records)
	}

	t.Run("healthz_unauthenticated_in_server_mode", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://10.0.0.5:18095/healthz", nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Fatalf("GET /healthz expected 200 ok, got %d %s", rec.Code, rec.Body.String())
		}

		headRec := httptest.NewRecorder()
		headReq := httptest.NewRequest(http.MethodHead, "http://10.0.0.5:18095/healthz", nil)
		h.ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusOK {
			t.Fatalf("HEAD /healthz expected 200, got %d", headRec.Code)
		}

		postRec := httptest.NewRecorder()
		postReq := httptest.NewRequest(http.MethodPost, "http://10.0.0.5:18095/healthz", nil)
		h.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST /healthz expected 405, got %d", postRec.Code)
		}
	})

	t.Run("daemon_export_and_import_bundle_with_auth_isolation", func(t *testing.T) {
		impBody, _ := json.Marshal(map[string]any{
			"bundle": domain.MemoryBundle{
				Format: domain.MemoryBundleFormat,
				Items: []domain.MemoryBundleItem{
					{Scope: "global", Category: "convention", Content: "Alice imported global rule", Pinned: true},
				},
			},
			"options": domain.BundleImportOptions{Mode: "exact"},
		})
		recNoAuth := httptest.NewRecorder()
		reqNoAuth := httptest.NewRequest(http.MethodPost, "http://team.local:18095/api/daemon/import", bytes.NewReader(impBody))
		reqNoAuth.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(recNoAuth, reqNoAuth)
		if recNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated /api/daemon/import expected 401, got %d", recNoAuth.Code)
		}

		recImp := httptest.NewRecorder()
		reqImp := httptest.NewRequest(http.MethodPost, "http://team.local:18095/api/daemon/import", bytes.NewReader(impBody))
		reqImp.Header.Set("Content-Type", "application/json")
		reqImp.Header.Set("Authorization", "Bearer "+aliceIss.PlainToken)
		reqImp.Header.Set("X-Praxis-Account", "hostadmin") // spoof attempt must be ignored
		h.ServeHTTP(recImp, reqImp)
		if recImp.Code != http.StatusOK {
			t.Fatalf("alice /api/daemon/import failed: %d %s", recImp.Code, recImp.Body.String())
		}
		var impRes domain.BundleImportResult
		if err := json.NewDecoder(recImp.Body).Decode(&impRes); err != nil || impRes.Inserted != 1 {
			t.Fatalf("unexpected import result: %+v err=%v", impRes, err)
		}

		recExpAlice := httptest.NewRecorder()
		reqExpAlice := httptest.NewRequest(http.MethodGet, "http://team.local:18095/api/daemon/export?scope=global&download=1", nil)
		reqExpAlice.Header.Set("Authorization", "Bearer "+aliceIss.PlainToken)
		h.ServeHTTP(recExpAlice, reqExpAlice)
		if recExpAlice.Code != http.StatusOK || !strings.Contains(recExpAlice.Header().Get("Content-Disposition"), "praxis-bundle.json") {
			t.Fatalf("alice /api/daemon/export failed: %d hdr=%q", recExpAlice.Code, recExpAlice.Header().Get("Content-Disposition"))
		}
		var expAlice domain.MemoryBundle
		if err := json.NewDecoder(recExpAlice.Body).Decode(&expAlice); err != nil || len(expAlice.Items) != 1 {
			t.Fatalf("expected 1 global rule for alice export, got %+v err=%v", expAlice, err)
		}

		recExpAdm := httptest.NewRecorder()
		reqExpAdm := httptest.NewRequest(http.MethodGet, "http://team.local:18095/api/daemon/export?scope=global", nil)
		reqExpAdm.Header.Set("Authorization", "Bearer "+adminIss.PlainToken)
		h.ServeHTTP(recExpAdm, reqExpAdm)
		var expAdm domain.MemoryBundle
		_ = json.NewDecoder(recExpAdm.Body).Decode(&expAdm)
		if len(expAdm.Items) != 0 {
			t.Fatalf("admin export must not see alice's private global rule: %+v", expAdm)
		}
	})
}

func TestProxySecurityHelpersAndHealthzDBFailure(t *testing.T) {
	t.Run("trusted_proxy_and_client_ip", func(t *testing.T) {
		if !thttp.IsTrustedProxyPeer("127.0.0.1:4321") || !thttp.IsTrustedProxyPeer("10.0.0.2:80") || thttp.IsTrustedProxyPeer("8.8.8.8:443") {
			t.Fatalf("unexpected IsTrustedProxyPeer classification")
		}
		reqProxy := httptest.NewRequest(http.MethodGet, "http://internal:18095/", nil)
		reqProxy.RemoteAddr = "10.0.0.10:5555"
		reqProxy.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.10")
		reqProxy.Header.Set("X-Forwarded-Host", "praxis.team.example")
		reqProxy.Header.Set("X-Forwarded-Proto", "https")
		reqProxy.Header.Set("Origin", "https://praxis.team.example")
		if got := thttp.ClientPeerIP(reqProxy); got != "203.0.113.7" {
			t.Fatalf("ClientPeerIP = %q", got)
		}
		if !thttp.IsSecureRequest(reqProxy) || !thttp.IsAllowedOrigin(reqProxy, true) {
			t.Fatalf("expected trusted proxy https/origin accepted in ServerMode")
		}
		reqProxy.Header.Set("X-Forwarded-Host", "bad/host")
		if thttp.TrustedForwardedHost(reqProxy) != "" {
			t.Fatalf("expected malformed X-Forwarded-Host rejected")
		}

		reqUntrusted := httptest.NewRequest(http.MethodGet, "http://team.example/", nil)
		reqUntrusted.RemoteAddr = "198.51.100.2:9000"
		reqUntrusted.Header.Set("X-Forwarded-For", "1.2.3.4")
		reqUntrusted.Header.Set("X-Forwarded-Proto", "https")
		if got := thttp.ClientPeerIP(reqUntrusted); got != "198.51.100.2" || thttp.IsSecureRequest(reqUntrusted) {
			t.Fatalf("untrusted peer must not spoof X-Forwarded-* headers")
		}
	})

	t.Run("bearer_post_json_and_closed_db_healthz", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18095/test", strings.NewReader(`{"x":1}`))
		req.Host = "127.0.0.1:18095"
		req.Header.Set("Authorization", "Bearer prx_abc")
		if tok, ok := thttp.ExtractBearerToken(req); !ok || tok != "prx_abc" {
			t.Fatalf("ExtractBearerToken = %q %v", tok, ok)
		}
		handler := thttp.PostJSONMode(false, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]int
			if thttp.DecodeJSON(w, r, &body) {
				thttp.WriteJSON(w, http.StatusOK, body)
			}
		})
		recNoCT := httptest.NewRecorder()
		handler.ServeHTTP(recNoCT, req)
		if recNoCT.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("expected 415 without Content-Type, got %d", recNoCT.Code)
		}
		req.Header.Set("Content-Type", "application/json")
		recOK := httptest.NewRecorder()
		handler.ServeHTTP(recOK, req)
		if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"x":1`) {
			t.Fatalf("expected 200 JSON echo, got %d %s", recOK.Code, recOK.Body.String())
		}

		db, err := sqlite.Open(filepath.Join(t.TempDir(), "closed.db"))
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		hClosed := thttp.NewDaemonMux(thttp.DaemonDeps{ServerMode: true, DB: db})
		rec503 := httptest.NewRecorder()
		hClosed.ServeHTTP(rec503, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18095/healthz", nil))
		if rec503.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected /healthz 503 on closed DB, got %d", rec503.Code)
		}
	})
}
