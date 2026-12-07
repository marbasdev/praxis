package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"praxis/internal/domain"
	"praxis/internal/infra/config"
	"praxis/internal/infra/sqlite"
	"praxis/internal/modules/guardrail"
	"praxis/internal/modules/memory"
	"praxis/internal/modules/progress"
	"praxis/internal/testkit"
	"praxis/internal/transport/dashboard"
	thttp "praxis/internal/transport/http"
	tmcp "praxis/internal/transport/mcp"
)

func TestHookTimeoutParsingAndBudgets(t *testing.T) {
	if d, ok := parseTimeoutSpec("12s"); !ok || d != 12*time.Second {
		t.Fatalf("parseTimeoutSpec(12s) = (%v, %v)", d, ok)
	}
	if d, ok := parseTimeoutSpec("7.5"); !ok || d != 7500*time.Millisecond {
		t.Fatalf("parseTimeoutSpec(7.5) = (%v, %v)", d, ok)
	}
	if _, ok := parseTimeoutSpec("off"); ok {
		t.Fatalf("expected off to disable timeout")
	}

	pluginDir := t.TempDir()
	hooksJSON := `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"praxis -hook claude-pretool","timeout":8}]}]}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRAXIS_HOOK_TIMEOUT", "")
	os.Unsetenv("PRAXIS_HOOK_TIMEOUT")
	t.Setenv("PRAXIS_PLUGIN_DIR", pluginDir)

	if d, ok := resolveConfiguredHookTimeout("claude-pretool"); !ok || d != 8*time.Second {
		t.Fatalf("resolveConfiguredHookTimeout = (%v, %v), want 8s", d, ok)
	}
	fhCfg := `{"hooks":{"pre_bash":[{"command":"'/usr/local/bin/praxis' -hook freehand-pretool","timeout_s":12}]}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "config.json"), []byte(fhCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if d, ok := resolveConfiguredHookTimeout("freehand-pretool"); !ok || d != 12*time.Second {
		t.Fatalf("resolveConfiguredHookTimeout(freehand-pretool) = (%v, %v), want 12s", d, ok)
	}
	if d, ok := resolveConfiguredHookTimeout("git-precommit"); ok || d != 0 {
		t.Fatalf("expected no cap for git-precommit, got d=%v ok=%v", d, ok)
	}

	t.Setenv("PRAXIS_HOOK_TIMEOUT", "4s")
	if d, ok := resolveConfiguredHookTimeout("claude-pretool"); !ok || d != 4*time.Second {
		t.Fatalf("PRAXIS_HOOK_TIMEOUT override = (%v, %v), want 4s", d, ok)
	}
	t.Setenv("PRAXIS_HOOK_TIMEOUT", "0")
	if _, ok := resolveConfiguredHookTimeout("claude-pretool"); ok {
		t.Fatalf("expected PRAXIS_HOOK_TIMEOUT=0 to disable deadline")
	}

	srv, cliB, alive := remainingHookBudgets(time.Now().Add(-500*time.Millisecond), 5*time.Second)
	if !alive || srv <= 0 || cliB <= srv {
		t.Fatalf("unexpected remainingHookBudgets: srv=%v cli=%v alive=%v", srv, cliB, alive)
	}
	if _, _, stillAlive := remainingHookBudgets(time.Now().Add(-10*time.Second), 5*time.Second); stillAlive {
		t.Fatalf("expected expired hook budget to return alive=false")
	}
}

func TestExecuteDispatchWithRuntimeHooksAndPortCLI(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "memories.db")
	t.Setenv("PRAXIS_DB_PATH", dbPath)
	t.Setenv("PRAXIS_MODELS_DIR", filepath.Join(tmp, "models"))

	if code := executeArgs([]string{"-version"}, "9.9.9-unit", RuntimeHooks{}); code != 0 {
		t.Fatalf("-version exited %d", code)
	}

	if code := executeArgs([]string{"daemon", "port", "--daemon", "19195", "--gguf", "19188", "--json"}, "9.9.9-unit", RuntimeHooks{}); code != 0 {
		t.Fatalf("daemon port set exited %d", code)
	}
	if code := executeArgs([]string{"daemon", "port", "--reset", "--json"}, "9.9.9-unit", RuntimeHooks{}); code != 0 {
		t.Fatalf("daemon port reset exited %d", code)
	}
	if code := executeArgs([]string{"daemon", "port", "--json"}, "9.9.9-unit", RuntimeHooks{}); code != 0 {
		t.Fatalf("daemon port status exited %d", code)
	}

	t.Setenv("PRAXIS_DISABLE_BG_DASHBOARD", "1")
	var hookCalled bool
	var gotHookMode string
	code := executeArgs([]string{"-hook", "claude-start"}, "9.9.9-unit", RuntimeHooks{
		RunInlineHook: func(ctx context.Context, db, models, mode string, rawStdin []byte) (string, int) {
			hookCalled = true
			gotHookMode = mode
			return `{"continue":true}`, 0
		},
	})
	if code != 0 || !hookCalled || gotHookMode != "claude-start" {
		t.Fatalf("inline hook mismatch: code=%d called=%v mode=%q", code, hookCalled, gotHookMode)
	}

	var daemonServed bool
	code = executeArgs([]string{"-daemon", "-addr", "127.0.0.1:0"}, "9.9.9-unit", RuntimeHooks{
		RunDaemonServer: func(explicitAddr, gotDB, gotModels string) int {
			daemonServed = explicitAddr == "127.0.0.1:0" && gotDB == dbPath
			return 0
		},
	})
	if code != 0 || !daemonServed {
		t.Fatalf("-daemon dispatch mismatch: code=%d served=%v", code, daemonServed)
	}

	var inlineStdioCalled bool
	code = executeArgs(nil, "9.9.9-unit", RuntimeHooks{
		ServeInlineStdio: func(gotDB, gotModels string, withDash bool, dashAddr string) int {
			inlineStdioCalled = gotDB == dbPath && !withDash
			return 0
		},
	})
	if code != 0 || !inlineStdioCalled {
		t.Fatalf("inline stdio dispatch mismatch: code=%d called=%v", code, inlineStdioCalled)
	}
}

func TestRunHookViaDaemonHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/hook" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"output":    "ok:" + req["mode"].(string),
			"exit_code": 0,
		})
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	out, code, ok := runHookViaDaemon(addr, t.TempDir()+"/memories.db", "", "antigravity-start", []byte(`{}`), time.Now(), func(explicitAddr, dbPath, modelsDir string) (*thttp.DaemonStatus, bool) {
		return &thttp.DaemonStatus{Running: true, ListenAddr: addr}, true
	})
	if !ok || code != 0 || out != "ok:antigravity-start" {
		t.Fatalf("runHookViaDaemon = (%q, %d, %v)", out, code, ok)
	}
}

func captureStdout(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := fn()
	_ = w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	_ = r.Close()
	return code, string(b)
}

func TestCLIUserConnectAndThinClientEndToEnd(t *testing.T) {
	tmpRoot := t.TempDir()
	srvDBPath := filepath.Join(tmpRoot, "server", "memories.db")
	cliDataDir := filepath.Join(tmpRoot, "client")
	cliDBPath := filepath.Join(cliDataDir, "memories.db")
	teamRepo := filepath.Join(tmpRoot, "repos", "team-service")
	soloRepo := filepath.Join(tmpRoot, "repos", "solo-notes")
	if err := os.MkdirAll(teamRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(soloRepo, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PRAXIS_DATA_DIR", "")
	t.Setenv("PRAXIS_DB_PATH", srvDBPath)

	code, out := captureStdout(t, func() int {
		return executeArgs([]string{"user", "add", "hostadmin", "--role", "admin", "--json"}, "test", RuntimeHooks{})
	})
	if code != 0 {
		t.Fatalf("user add hostadmin failed (%d): %s", code, out)
	}
	if code, _ := captureStdout(t, func() int {
		return executeArgs([]string{"user", "disable", "hostadmin"}, "test", RuntimeHooks{})
	}); code == 0 {
		t.Fatalf("expected disabling sole admin to exit non-zero")
	}

	code, aliceOut := captureStdout(t, func() int {
		return executeArgs([]string{"user", "add", "alice", "--role", "member", "--json"}, "test", RuntimeHooks{})
	})
	if code != 0 {
		t.Fatalf("user add alice failed (%d): %s", code, aliceOut)
	}
	var aliceIssue domain.UserTokenIssue
	if err := json.Unmarshal([]byte(aliceOut), &aliceIssue); err != nil || aliceIssue.PlainToken == "" {
		t.Fatalf("decode alice token issue failed: %v (%s)", err, aliceOut)
	}

	mem, err := memory.Open(srvDBPath, &testkit.StubEval{
		EvalName:      "cli-team-eval",
		Decision:      testkit.InsertDecision("security", "invariant"),
		ViolateSubstr: "BAD_TEAM_TOKEN",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	prog := progress.New(mem)
	gr := guardrail.New(mem, prog)

	ctxAdmin := domain.WithAuthPrincipal(context.Background(), domain.AuthPrincipal{
		Account: "hostadmin", Role: domain.RoleAdmin, ServerMode: true, Authenticated: true,
	})
	if _, err := mem.CommitMemoryFull(ctxAdmin, "Never write BAD_TEAM_TOKEN in source files", "security", "", "", "project:team-service"); err != nil {
		t.Fatal(err)
	}

	dashH := dashboard.NewHandler(dashboard.Deps{
		ServerMode: true, DB: mem.DB(), Memory: mem, Progress: prog, Guardrail: gr,
	})
	srv := httptest.NewServer(thttp.NewDaemonMux(thttp.DaemonDeps{
		ServerMode:    true,
		DB:            mem.DB(),
		Memory:        mem,
		Guardrail:     gr,
		Dashboard:     dashH,
		BuildStatusFn: func() thttp.DaemonStatus { return thttp.DaemonStatus{Running: true, Version: "test"} },
	}))
	defer srv.Close()

	t.Setenv("PRAXIS_DB_PATH", cliDBPath)
	code, connOut := captureStdout(t, func() int {
		return executeArgs([]string{"connect", "--url", srv.URL, "--token", aliceIssue.PlainToken, "--repo", teamRepo, "--json"}, "test", RuntimeHooks{})
	})
	if code != 0 || !strings.Contains(connOut, `"account":"alice"`) {
		t.Fatalf("connect failed: code=%d out=%s", code, connOut)
	}
	if _, ok := config.ResolveRemoteTarget(cliDataDir, soloRepo); ok {
		t.Fatalf("unbound personal repo should remain local solo")
	}

	targetFile := filepath.Join(teamRepo, "handler.go")
	if err := os.WriteFile(targetFile, []byte("package main\nfunc ok() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctxAlice := domain.WithAuthPrincipal(context.Background(), domain.AuthPrincipal{
		Account: "alice", Role: domain.RoleMember, ServerMode: true, Authenticated: true,
	})
	mem.MarkTurnScopeMutatedCtx(ctxAlice, "project:team-service")

	preJSON, _ := json.Marshal(map[string]any{
		"session_id":      "cli-s1",
		"workspace_roots": []string{teamRepo},
		"tool_name":       "edit_file",
		"tool_input":      map[string]any{"file_path": targetFile},
	})
	_, _, handled := runHookViaRemote(domain.RemoteTargetConfig{URL: srv.URL, Token: aliceIssue.PlainToken}, cliDataDir, "claude-pretool", preJSON, time.Now())
	if !handled {
		t.Fatalf("expected remote pretool handled")
	}

	if err := os.WriteFile(targetFile, []byte("package main\nfunc ok() { BAD_TEAM_TOKEN() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stopJSON, _ := json.Marshal(map[string]any{
		"session_id":      "cli-s1",
		"workspace_roots": []string{teamRepo},
	})
	outStop, _, handled := runHookViaRemote(domain.RemoteTargetConfig{URL: srv.URL, Token: aliceIssue.PlainToken}, cliDataDir, "claude-stop", stopJSON, time.Now())
	if !handled || !strings.Contains(outStop, "block") {
		t.Fatalf("expected remote Thin Client Stop hook to block BAD_TEAM_TOKEN, out=%s", outStop)
	}
	logs, err := gr.QueryGuardrailLogsPage(ctxAlice, domain.GuardrailLogQuery{State: "all", PageSize: 10})
	if err != nil || logs.TotalCount != 1 || logs.Records[0].Account != "alice" {
		t.Fatalf("expected guardrail log attributed to alice, got %+v (err=%v)", logs, err)
	}
	if rem := config.ConsumeClientTurnDiffs(cliDataDir, "cli-s1", false); len(rem) == 0 {
		t.Fatalf("expected client baseline kept while Stop blocked")
	}

	if err := os.WriteFile(targetFile, []byte("package main\nfunc ok() { cleanCall() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outClean, _, _ := runHookViaRemote(domain.RemoteTargetConfig{URL: srv.URL, Token: aliceIssue.PlainToken}, cliDataDir, "claude-stop", stopJSON, time.Now())
	if strings.Contains(outClean, "block") {
		t.Fatalf("expected clean Stop to pass, got %s", outClean)
	}
	if rem := config.ConsumeClientTurnDiffs(cliDataDir, "cli-s1", false); len(rem) != 0 {
		t.Fatalf("expected client baseline cleared after passing Stop, got %d", len(rem))
	}

	_, _, _ = runHookViaRemote(domain.RemoteTargetConfig{URL: srv.URL, Token: aliceIssue.PlainToken}, cliDataDir, "antigravity-pretool", preJSON, time.Now())
	if err := os.WriteFile(targetFile, []byte("package main\nfunc ok() { BAD_TEAM_TOKEN() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agyStopOut, _, _ := runHookViaRemote(domain.RemoteTargetConfig{URL: srv.URL, Token: aliceIssue.PlainToken}, cliDataDir, "antigravity-stop", stopJSON, time.Now())
	if !strings.Contains(agyStopOut, `"decision":"continue"`) {
		t.Fatalf("expected antigravity remote Stop to return continue decision, got %s", agyStopOut)
	}
	if rem := config.ConsumeClientTurnDiffs(cliDataDir, "cli-s1", false); len(rem) == 0 {
		t.Fatalf("expected antigravity continue Stop to retain baseline for re-verify")
	}
	turnResetJSON, _ := json.Marshal(map[string]any{
		"session_id":      "cli-s1",
		"workspace_roots": []string{teamRepo},
		"prompt":          "Start fresh turn",
	})
	_, _, _ = runHookViaRemote(domain.RemoteTargetConfig{URL: srv.URL, Token: aliceIssue.PlainToken}, cliDataDir, "antigravity-turn", turnResetJSON, time.Now())
	if rem := config.ConsumeClientTurnDiffs(cliDataDir, "cli-s1", false); len(rem) != 0 {
		t.Fatalf("expected new user turn to wipe stale remote client baselines, got %d", len(rem))
	}

	code, discOut := captureStdout(t, func() int {
		return executeArgs([]string{"disconnect", "--repo", teamRepo, "--json"}, "test", RuntimeHooks{})
	})
	if code != 0 || !strings.Contains(discOut, `"disconnected":true`) {
		t.Fatalf("disconnect failed: code=%d out=%s", code, discOut)
	}
	if _, ok := config.ResolveRemoteTarget(cliDataDir, teamRepo); ok {
		t.Fatalf("expected teamRepo unbound after disconnect")
	}
}

func TestSingleBinaryInstallersAndEmbeddedMCPResource(t *testing.T) {
	if !strings.Contains(memory.PlaybookSkillMD, "name: memory-curator") {
		t.Fatalf("expected embedded PlaybookSkillMD frontmatter")
	}
	body := memory.PlaybookBodyMD()
	if strings.HasPrefix(body, "---") || !strings.Contains(body, "Golden Filter") {
		t.Fatalf("expected stripped PlaybookBodyMD, got:\n%s", body)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	binPath := testkit.BuildBinary(t, repoRoot, "1.5.0-test")

	verOut, err := exec.Command(binPath, "-version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(verOut)) != "praxis 1.5.0-test" {
		t.Fatalf("unexpected -version output: %q (%v)", string(verOut), err)
	}

	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	instGit := exec.Command(binPath, "-install", "git-hook")
	instGit.Dir = repoDir
	instGit.Env = append(os.Environ(), "PRAXIS_DATA_DIR="+dataDir)
	if out, err := instGit.CombinedOutput(); err != nil {
		t.Fatalf("-install git-hook failed: %v\n%s", err, string(out))
	}
	hookPath := filepath.Join(repoDir, ".git", "hooks", "pre-commit")
	hookBytes, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("missing pre-commit hook: %v", err)
	}
	realBinPath, err := filepath.EvalSymlinks(binPath)
	if err != nil {
		realBinPath = binPath
	}
	if !strings.Contains(string(hookBytes), "'"+realBinPath+"'") && !strings.Contains(string(hookBytes), "'"+binPath+"'") {
		t.Fatalf("expected single-quoted binary path in pre-commit hook, got:\n%s", string(hookBytes))
	}
	if runtime.GOOS != "windows" {
		symRepo := filepath.Join(tmp, "symrepo")
		if err := os.MkdirAll(filepath.Join(symRepo, ".git", "hooks"), 0o755); err != nil {
			t.Fatal(err)
		}
		targetVictim := filepath.Join(tmp, "victim.txt")
		if err := os.WriteFile(targetVictim, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}
		symHook := filepath.Join(symRepo, ".git", "hooks", "pre-commit")
		if err := os.Symlink(targetVictim, symHook); err != nil {
			t.Fatal(err)
		}
		symCmd := exec.Command(binPath, "-install", "git-hook")
		symCmd.Dir = symRepo
		symCmd.Env = append(os.Environ(), "PRAXIS_DATA_DIR="+dataDir)
		if out, err := symCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected -install git-hook to refuse symlink pre-commit hook, output:\n%s", string(out))
		}
		if got, _ := os.ReadFile(targetVictim); string(got) != "untouched" {
			t.Fatalf("symlink target was modified by -install git-hook")
		}
	}

	srvCmd := exec.Command(binPath)
	srvCmd.Env = append(os.Environ(),
		"PRAXIS_DB_PATH="+filepath.Join(tmp, "stdio.db"),
		"PRAXIS_DISABLE_BG_DASHBOARD=1",
	)
	stdin, err := srvCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := srvCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := srvCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = srvCmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	sendRPC := func(msg string) string {
		t.Helper()
		_, _ = stdin.Write([]byte(msg + "\n"))
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read rpc line: %v", err)
		}
		return line
	}

	initLine := sendRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`)
	if !strings.Contains(initLine, memory.PlaybookURI) {
		t.Fatalf("expected serverInstructions in initialize response to reference %s, got: %s", memory.PlaybookURI, initLine)
	}
	var initPayload struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(initLine), &initPayload); err != nil {
		t.Fatalf("unmarshal initialize response: %v (%s)", err, initLine)
	}
	if initPayload.Result.Instructions != tmcp.ServerInstructions || !strings.Contains(initPayload.Result.Instructions, "self-revoke") {
		t.Fatalf("unexpected serverInstructions in initialize response: %q", initPayload.Result.Instructions)
	}

	resLine := sendRPC(`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"praxis://playbook/memory-curator"}}`)
	var resPayload struct {
		Result struct {
			Contents []struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"contents"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(resLine), &resPayload); err != nil {
		t.Fatalf("unmarshal resources/read: %v (%s)", err, resLine)
	}
	if len(resPayload.Result.Contents) != 1 || !strings.Contains(resPayload.Result.Contents[0].Text, "Golden Filter") || !strings.Contains(resPayload.Result.Contents[0].Text, "Evolve Stale Rules Explicitly") {
		t.Fatalf("unexpected embedded MCP resource contents: %+v", resPayload)
	}

	promptLine := sendRPC(`{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"memory-curator"}}`)
	if !strings.Contains(promptLine, "Golden Filter") {
		t.Fatalf("expected prompts/get memory-curator to return playbook text, got: %s", promptLine)
	}

	autoRepo := filepath.Join(tmp, "auto-hook-repo")
	testkit.RunGit(t, tmp, "init", autoRepo)
	callQueryRPC := func(id int, rPath, sid string) string {
		reqObj := map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "query_project_memory",
				"arguments": map[string]any{
					"current_task": "check repo setup",
					"repo_path":    rPath,
					"session_id":   sid,
				},
			},
		}
		b, _ := json.Marshal(reqObj)
		return sendRPC(string(b))
	}
	autoResp := callQueryRPC(4, autoRepo, "sess-auto")
	if strings.Contains(autoResp, "PRAXIS GIT HOOK NOTICE") {
		t.Fatalf("unexpected hook notice on clean repo: %s", autoResp)
	}
	autoHookBytes, err := os.ReadFile(filepath.Join(autoRepo, ".git", "hooks", "pre-commit"))
	if err != nil || !strings.Contains(string(autoHookBytes), "Managed by praxis") {
		t.Fatalf("expected query_project_memory to auto-install pre-commit hook, err=%v body=%q", err, string(autoHookBytes))
	}

	huskyRepo := filepath.Join(tmp, "husky-repo")
	testkit.RunGit(t, tmp, "init", huskyRepo)
	testkit.RunGit(t, huskyRepo, "config", "core.hooksPath", ".husky")
	huskyResp1 := callQueryRPC(5, huskyRepo, "sess-husky")
	if !strings.Contains(huskyResp1, "PRAXIS GIT HOOK NOTICE") || !strings.Contains(huskyResp1, ".husky") {
		t.Fatalf("expected one-time core.hooksPath notice on first query, got: %s", huskyResp1)
	}
	if _, err := os.Stat(filepath.Join(huskyRepo, ".husky", "pre-commit")); !os.IsNotExist(err) {
		t.Fatalf("expected .husky/pre-commit not to be auto-created")
	}
	huskyResp2 := callQueryRPC(6, huskyRepo, "sess-husky")
	if strings.Contains(huskyResp2, "PRAXIS GIT HOOK NOTICE") {
		t.Fatalf("expected hook notice not to repeat in same session, got: %s", huskyResp2)
	}
}

func packageBinaryTarGz(t *testing.T, binBytes []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: "praxis",
		Mode: 0o755,
		Size: int64(len(binBytes)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	return archive, hex.EncodeToString(sum[:])
}

func TestPluginManifestsAndAutoUpdateBootstrapper(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	readManifestVersion := func(relPath string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(repoRoot, relPath))
		if err != nil {
			t.Fatalf("read %s: %v", relPath, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid JSON in %s: %v", relPath, err)
		}
		if v, ok := doc["version"].(string); ok && v != "" {
			return v
		}
		if plugins, ok := doc["plugins"].([]any); ok && len(plugins) > 0 {
			if first, ok := plugins[0].(map[string]any); ok {
				if v, ok := first["version"].(string); ok {
					return v
				}
			}
		}
		return ""
	}

	agyVer := readManifestVersion("plugins/praxis/plugin.json")
	claudeVer := readManifestVersion("plugins/praxis/.claude-plugin/plugin.json")
	mpVer := readManifestVersion(".claude-plugin/marketplace.json")
	if agyVer == "" || agyVer != claudeVer || agyVer != mpVer {
		t.Fatalf("version mismatch across manifests: agy=%q claude=%q marketplace=%q", agyVer, claudeVer, mpVer)
	}

	for _, rel := range []string{
		"plugins/praxis/mcp_config.json",
		"plugins/praxis/hooks.json",
		"plugins/praxis/.claude-plugin/plugin.json",
	} {
		raw, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid JSON in %s: %v", rel, err)
		}
		if rel == "plugins/praxis/.claude-plugin/plugin.json" {
			if d, ok := findHookTimeoutInJSON(raw, "claude-pretool"); !ok || d != 12*time.Second {
				t.Fatalf("expected claude-pretool timeout 12s in %s, got (%v, %v)", rel, d, ok)
			}
			if d, ok := findHookTimeoutInJSON(raw, "claude-stop"); !ok || d != 20*time.Second {
				t.Fatalf("expected claude-stop timeout 20s in %s, got (%v, %v)", rel, d, ok)
			}
		}
	}

	if _, err := os.Stat(filepath.Join(repoRoot, "plugins/praxis/rules/AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("plugins/praxis/rules/AGENTS.md must not exist (praxis replaces static AGENTS.md rule files via MCP instructions & DB rules); stat err=%v", err)
	}

	skillBytes, err := os.ReadFile(filepath.Join(repoRoot, "plugins/praxis/skills/memory-curator/SKILL.md"))
	if err != nil {
		t.Fatalf("read plugin SKILL.md: %v", err)
	}
	if string(skillBytes) != memory.PlaybookSkillMD {
		t.Fatalf("plugins/praxis/skills/memory-curator/SKILL.md is out of sync with internal/modules/memory/playbook/SKILL.md")
	}

	if runtime.GOOS == "windows" {
		return
	}
	tmp := t.TempDir()
	bin100Path := testkit.BuildBinary(t, repoRoot, "1.0.0")
	bin110Path := testkit.BuildBinary(t, repoRoot, "1.1.0")

	b100, err := os.ReadFile(bin100Path)
	if err != nil {
		t.Fatal(err)
	}
	b110, err := os.ReadFile(bin110Path)
	if err != nil {
		t.Fatal(err)
	}
	archiveName := fmt.Sprintf("praxis-%s-%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	tgz100, sum100 := packageBinaryTarGz(t, b100)
	tgz110, sum110 := packageBinaryTarGz(t, b110)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/org/praxis/-/releases/v1.0.0/downloads/" + archiveName,
			"/github.com/org/praxis/releases/download/v1.0.0/" + archiveName:
			_, _ = w.Write(tgz100)
		case "/org/praxis/-/releases/v1.0.0/downloads/SHA256SUMS",
			"/github.com/org/praxis/releases/download/v1.0.0/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s  ./%s\n", sum100, archiveName)
		case "/org/praxis/-/releases/v1.1.0/downloads/" + archiveName,
			"/github.com/org/praxis/releases/download/v1.1.0/" + archiveName:
			_, _ = w.Write(tgz110)
		case "/org/praxis/-/releases/v1.1.0/downloads/SHA256SUMS",
			"/github.com/org/praxis/releases/download/v1.1.0/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s  ./%s\n", sum110, archiveName)
		case "/org/nosums/-/releases/v1.0.0/downloads/" + archiveName:
			_, _ = w.Write(tgz100)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	isolatedPlugin := filepath.Join(tmp, "isolated-plugin", "praxis")
	if err := os.MkdirAll(filepath.Join(isolatedPlugin, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	runnerBytes, err := os.ReadFile(filepath.Join(repoRoot, "plugins/praxis/scripts/run-praxis.sh"))
	if err != nil {
		t.Fatal(err)
	}
	runnerPath := filepath.Join(isolatedPlugin, "scripts", "run-praxis.sh")
	if err := os.WriteFile(runnerPath, runnerBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(tmp, "user-data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbMarkerPath := filepath.Join(dataDir, "memories.db")
	if err := os.WriteFile(dbMarkerPath, []byte("sqlite-state-preserved"), 0o600); err != nil {
		t.Fatal(err)
	}

	writePluginManifest := func(ver string) {
		t.Helper()
		manifest := fmt.Sprintf("{\n  \"name\": \"praxis\",\n  \"version\": %q,\n  \"repository\": %q\n}\n", ver, srv.URL+"/org/praxis")
		if err := os.WriteFile(filepath.Join(isolatedPlugin, "plugin.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writePluginManifest("1.0.0")
	cmd100 := exec.Command("/bin/sh", runnerPath, "-version")
	cmd100.Env = append(os.Environ(), "PRAXIS_DATA_DIR="+dataDir)
	var stdout100, stderr100 bytes.Buffer
	cmd100.Stdout = &stdout100
	cmd100.Stderr = &stderr100
	if err := cmd100.Run(); err != nil {
		t.Fatalf("run-praxis.sh v1.0.0 failed: %v\nstderr: %s", err, stderr100.String())
	}
	if strings.TrimSpace(stdout100.String()) != "praxis 1.0.0" {
		t.Fatalf("expected clean stdout 'praxis 1.0.0', got %q (stderr: %s)", stdout100.String(), stderr100.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "bin", "praxis-1.0.0")); err != nil {
		t.Fatalf("expected cached praxis-1.0.0 binary: %v", err)
	}

	writePluginManifest("1.1.0")
	cmd110 := exec.Command("/bin/sh", runnerPath, "-version")
	cmd110.Env = append(os.Environ(), "PRAXIS_DATA_DIR="+dataDir)
	var stdout110, stderr110 bytes.Buffer
	cmd110.Stdout = &stdout110
	cmd110.Stderr = &stderr110
	if err := cmd110.Run(); err != nil {
		t.Fatalf("run-praxis.sh v1.1.0 upgrade failed: %v\nstderr: %s", err, stderr110.String())
	}
	if strings.TrimSpace(stdout110.String()) != "praxis 1.1.0" {
		t.Fatalf("expected clean stdout 'praxis 1.1.0', got %q (stderr: %s)", stdout110.String(), stderr110.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "bin", "praxis-1.1.0")); err != nil {
		t.Fatalf("expected cached praxis-1.1.0 binary: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "bin", "praxis-1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("expected outdated praxis-1.0.0 binary to be pruned, stat err=%v", err)
	}
	preservedDB, err := os.ReadFile(dbMarkerPath)
	if err != nil || string(preservedDB) != "sqlite-state-preserved" {
		t.Fatalf("expected memories.db to be preserved across binary upgrade")
	}

	ghDataDir := filepath.Join(tmp, "gh-user-data")
	ghManifest := fmt.Sprintf("{\n  \"name\": \"praxis\",\n  \"version\": \"1.1.0\",\n  \"repository\": %q\n}\n", srv.URL+"/github.com/org/praxis")
	if err := os.WriteFile(filepath.Join(isolatedPlugin, "plugin.json"), []byte(ghManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdGH := exec.Command("/bin/sh", runnerPath, "-version")
	cmdGH.Env = append(os.Environ(), "PRAXIS_DATA_DIR="+ghDataDir)
	var stdoutGH, stderrGH bytes.Buffer
	cmdGH.Stdout = &stdoutGH
	cmdGH.Stderr = &stderrGH
	if err := cmdGH.Run(); err != nil {
		t.Fatalf("run-praxis.sh GitHub release bootstrap failed: %v\nstderr: %s", err, stderrGH.String())
	}
	if strings.TrimSpace(stdoutGH.String()) != "praxis 1.1.0" {
		t.Fatalf("expected clean stdout 'praxis 1.1.0' from GitHub release bootstrap, got %q", stdoutGH.String())
	}

	noSumsDataDir := filepath.Join(tmp, "nosums-data")
	noSumsManifest := fmt.Sprintf("{\n  \"name\": \"praxis\",\n  \"version\": \"1.0.0\",\n  \"repository\": %q\n}\n", srv.URL+"/org/nosums")
	if err := os.WriteFile(filepath.Join(isolatedPlugin, "plugin.json"), []byte(noSumsManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdNoSums := exec.Command("/bin/sh", runnerPath, "-version")
	cmdNoSums.Env = append(os.Environ(), "PRAXIS_DATA_DIR="+noSumsDataDir)
	if out, err := cmdNoSums.CombinedOutput(); err == nil {
		t.Fatalf("expected run-praxis.sh to fail closed when SHA256SUMS is missing, output:\n%s", string(out))
	}
	if _, err := os.Stat(filepath.Join(noSumsDataDir, "bin", "praxis-1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("expected no binary installed when SHA256SUMS is missing, stat err=%v", err)
	}

	httpDataDir := filepath.Join(tmp, "insecure-http-data")
	cmdInsecure := exec.Command("/bin/sh", runnerPath, "-version")
	cmdInsecure.Env = append(os.Environ(),
		"PRAXIS_DATA_DIR="+httpDataDir,
		"PRAXIS_RELEASE_BASE_URL=http://evil.example.com/v{VERSION}",
	)
	if out, err := cmdInsecure.CombinedOutput(); err == nil {
		t.Fatalf("expected run-praxis.sh to reject non-HTTPS PRAXIS_RELEASE_BASE_URL, output:\n%s", string(out))
	}
}

func TestCLISwitchPushExportAndImportEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	srvDBPath := filepath.Join(tmp, "server", "memories.db")
	cliDataDir := filepath.Join(tmp, "client")
	cliDBPath := filepath.Join(cliDataDir, "memories.db")
	if err := os.MkdirAll(filepath.Dir(srvDBPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cliDataDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srvMem, err := memory.Open(srvDBPath, &testkit.StubEval{Decision: testkit.InsertDecision("security", "invariant")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srvMem.Close() })
	ctx := context.Background()
	homeIss, _, err := sqlite.EnsureBootstrapAdmin(ctx, srvMem.DB(), "home", "")
	if err != nil {
		t.Fatal(err)
	}
	aliceIss, err := sqlite.CreateUser(ctx, srvMem.DB(), "alice", domain.RoleMember)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(thttp.NewDaemonMux(thttp.DaemonDeps{
		ServerMode:    true,
		DB:            srvMem.DB(),
		Memory:        srvMem,
		BuildStatusFn: func() thttp.DaemonStatus { return thttp.DaemonStatus{Running: true, Version: "test"} },
	}))
	defer srv.Close()

	// Seed local Solo DB on the client machine with global + project memories.
	locMem, err := memory.Open(cliDBPath, &testkit.StubEval{Decision: testkit.InsertDecision("security", "invariant")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locMem.ImportBundle(ctx, domain.MemoryBundle{
		Format: domain.MemoryBundleFormat,
		Items: []domain.MemoryBundleItem{
			{Scope: "global", Category: "workflow", Content: "Always use gopls before grep", Pinned: true},
			{Scope: "project:secret-work", Category: "architecture", Content: "Internal work-only note"},
		},
	}, domain.BundleImportOptions{Mode: "exact"}); err != nil {
		t.Fatal(err)
	}
	_ = locMem.Close()

	t.Setenv("PRAXIS_DATA_DIR", cliDataDir)
	t.Setenv("PRAXIS_DB_PATH", cliDBPath)
	t.Setenv("PRAXIS_REMOTE_URL", "")
	t.Setenv("PRAXIS_REMOTE_TOKEN", "")

	// Connect both @home and @alice tokens (auto-saved into remotes.json profiles).
	if code, out := captureStdout(t, func() int {
		return executeArgs([]string{"connect", "--global", "--url", srv.URL, "--token", homeIss.PlainToken, "--json"}, "test", RuntimeHooks{})
	}); code != 0 || !strings.Contains(out, `"account":"home"`) {
		t.Fatalf("connect home failed: %d %s", code, out)
	}
	if code, out := captureStdout(t, func() int {
		return executeArgs([]string{"connect", "--global", "--url", srv.URL, "--token", aliceIss.PlainToken, "--json"}, "test", RuntimeHooks{})
	}); code != 0 || !strings.Contains(out, `"account":"alice"`) {
		t.Fatalf("connect alice failed: %d %s", code, out)
	}

	// Switch back to @home using saved profile token.
	if code, out := captureStdout(t, func() int {
		return executeArgs([]string{"switch", "home", "--json"}, "test", RuntimeHooks{})
	}); code != 0 || !strings.Contains(out, `"account":"home"`) {
		t.Fatalf("switch home failed: %d %s", code, out)
	}
	if code, out := captureStdout(t, func() int {
		return executeArgs([]string{"switch", "--json"}, "test", RuntimeHooks{})
	}); code != 0 || !strings.Contains(out, `"active_account":"home"`) || !strings.Contains(out, `"alice"`) {
		t.Fatalf("switch list failed: %d %s", code, out)
	}

	// Safety check: `praxis push` without --scope or --all must refuse.
	if code, _ := captureStdout(t, func() int {
		return executeArgs([]string{"push"}, "test", RuntimeHooks{})
	}); code == 0 {
		t.Fatalf("expected push without --scope or --all to fail safety check")
	}

	// Push only global scope to @home (must NOT upload project:secret-work).
	if code, out := captureStdout(t, func() int {
		return executeArgs([]string{"push", "--scope", "global", "--json"}, "test", RuntimeHooks{})
	}); code != 0 || !strings.Contains(out, `"inserted":1`) {
		t.Fatalf("push --scope global failed: %d %s", code, out)
	}

	ctxHome := domain.WithAuthPrincipal(ctx, domain.AuthPrincipal{Account: "home", Role: domain.RoleAdmin, ServerMode: true, Authenticated: true})
	homePage, _ := srvMem.QueryRecordsPage(ctxHome, domain.RecordQuery{State: "active"})
	if len(homePage.Records) != 1 || homePage.Records[0].Scope != "global" || !homePage.Records[0].Pinned {
		t.Fatalf("expected only pushed global memory on server for @home, got %+v", homePage.Records)
	}

	// Export @home's global rules to JSON file, then import into @alice's profile.
	bundleFile := filepath.Join(tmp, "shared-global.json")
	if code, _ := captureStdout(t, func() int {
		return executeArgs([]string{"export", "--scope", "global", "-o", bundleFile}, "test", RuntimeHooks{})
	}); code != 0 {
		t.Fatalf("export failed: %d", code)
	}
	if code, out := captureStdout(t, func() int {
		return executeArgs([]string{"import", bundleFile, "--profile", "alice", "--mode", "exact", "--json"}, "test", RuntimeHooks{})
	}); code != 0 || !strings.Contains(out, `"inserted":1`) {
		t.Fatalf("import to alice failed: %d %s", code, out)
	}

	ctxAlice := domain.WithAuthPrincipal(ctx, domain.AuthPrincipal{Account: "alice", Role: domain.RoleMember, ServerMode: true, Authenticated: true})
	alicePage, _ := srvMem.QueryRecordsPage(ctxAlice, domain.RecordQuery{Scope: "global", State: "active"})
	if len(alicePage.Records) != 1 || alicePage.Records[0].Account != "alice" {
		t.Fatalf("expected alice to receive imported global rule under her own account, got %+v", alicePage.Records)
	}
}

func TestDoctorCLIReportAndJSON(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "memories.db")
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("PRAXIS_DB_PATH", dbPath)
	t.Setenv("PRAXIS_MODELS_DIR", filepath.Join(tmp, "models"))
	t.Setenv("PRAXIS_DISABLE_BG_DASHBOARD", "1")

	// 1. Test doctor with --json flag
	var report DoctorReport
	code, out := captureStdout(t, func() int {
		return executeArgs([]string{"doctor", "--json"}, "1.3.0-test", RuntimeHooks{})
	})
	if code != 0 {
		t.Fatalf("expected doctor --json exit 0, got %d. Output: %s", code, out)
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("unmarshal doctor --json output failed: %v\nOutput: %s", err, out)
	}
	if report.Version != "1.3.0-test" {
		t.Errorf("expected version 1.3.0-test, got %q", report.Version)
	}
	if len(report.Checks) == 0 {
		t.Errorf("expected doctor checks to be non-empty")
	}

	categories := make(map[string]bool)
	for _, c := range report.Checks {
		categories[c.Category] = true
	}
	for _, wantCat := range []string{"binary", "daemon", "storage", "git_scope", "inference", "remotes"} {
		if !categories[wantCat] {
			t.Errorf("expected category %q in doctor report checks, got %v", wantCat, categories)
		}
	}

	// 2. Test daemon doctor human-readable output
	codeDaemon, outDaemon := captureStdout(t, func() int {
		return executeArgs([]string{"daemon", "doctor"}, "1.3.0-test", RuntimeHooks{})
	})
	if codeDaemon != 0 {
		t.Fatalf("expected daemon doctor exit 0, got %d. Output: %s", codeDaemon, outDaemon)
	}
	if !strings.Contains(outDaemon, "[praxis doctor]") {
		t.Errorf("expected daemon doctor output to contain header, got: %s", outDaemon)
	}
	if !strings.Contains(outDaemon, "v1.3.0-test") {
		t.Errorf("expected daemon doctor output to contain version, got: %s", outDaemon)
	}
	if codeDaemonJSON, outDaemonJSON := captureStdout(t, func() int {
		return executeArgs([]string{"daemon", "doctor", "--json"}, "1.3.0-test", RuntimeHooks{})
	}); codeDaemonJSON != 0 || !strings.Contains(outDaemonJSON, `"version":"1.3.0-test"`) {
		t.Fatalf("expected daemon doctor --json to forward --json flag, code=%d out=%s", codeDaemonJSON, outDaemonJSON)
	}

	// 3. Test plugin SKILL.md & MCP instructions sync detection
	pluginDir := filepath.Join(tmp, ".gemini", "config", "plugins", "praxis")
	skillDir := filepath.Join(pluginDir, "skills", "memory-curator")
	mcpCacheDir := filepath.Join(tmp, ".gemini", "antigravity", "mcp", "praxis_mcp")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mcpCacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"version":"1.3.0-test"}`), 0o644)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("stale skill"), 0o644)
	_ = os.WriteFile(filepath.Join(mcpCacheDir, "instructions.md"), []byte("stale mcp"), 0o644)

	driftCheck := checkDoctorBinary("1.3.0-test")
	if driftCheck.Status != "warn" || !strings.Contains(driftCheck.Detail, "SKILL.md out of date") || !strings.Contains(driftCheck.Detail, "host MCP cache out of date") {
		t.Fatalf("expected warn on stale SKILL.md & MCP cache, got: %+v", driftCheck)
	}

	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(memory.PlaybookSkillMD), 0o644)
	_ = os.WriteFile(filepath.Join(mcpCacheDir, "instructions.md"), []byte(tmcp.ServerInstructions), 0o644)
	syncCheck := checkDoctorBinary("1.3.0-test")
	if syncCheck.Status != "ok" || !strings.Contains(syncCheck.Detail, "in-sync") {
		t.Fatalf("expected ok once SKILL.md & MCP cache match, got: %+v", syncCheck)
	}

	claudeCacheDir := filepath.Join(tmp, ".claude", "plugins", "cache", "praxis-marketplace", "praxis", "1.3.0-test")
	_ = os.MkdirAll(filepath.Join(claudeCacheDir, "skills", "memory-curator"), 0o755)
	_ = os.MkdirAll(filepath.Join(claudeCacheDir, ".claude-plugin"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, ".claude", "plugins"), 0o755)
	regJSON := fmt.Sprintf(`{"version":2,"plugins":{"praxis@praxis-marketplace":[{"installPath":%q,"version":"1.2.9"}]}}`, claudeCacheDir)
	_ = os.WriteFile(filepath.Join(tmp, ".claude", "plugins", "installed_plugins.json"), []byte(regJSON), 0o644)
	_ = os.WriteFile(filepath.Join(claudeCacheDir, "skills", "memory-curator", "SKILL.md"), []byte("stale claude skill"), 0o644)
	_ = os.WriteFile(filepath.Join(claudeCacheDir, ".claude-plugin", "plugin.json"), []byte(`{"hooks":{}}`), 0o644)

	claudeDrift := checkDoctorBinary("1.3.0-test")
	if claudeDrift.Status != "warn" || !strings.Contains(claudeDrift.Detail, "Claude plugin cache v1.2.9") || !strings.Contains(claudeDrift.Detail, "Claude cached SKILL.md out of date") || !strings.Contains(claudeDrift.Detail, "Claude cached plugin.json out of date") {
		t.Fatalf("expected Claude cache drift warnings, got: %+v", claudeDrift)
	}

	regOK := fmt.Sprintf(`{"version":2,"plugins":{"praxis@praxis-marketplace":[{"installPath":%q,"version":"1.3.0-test"}]}}`, claudeCacheDir)
	_ = os.WriteFile(filepath.Join(tmp, ".claude", "plugins", "installed_plugins.json"), []byte(regOK), 0o644)
	_ = os.WriteFile(filepath.Join(claudeCacheDir, "skills", "memory-curator", "SKILL.md"), []byte(memory.PlaybookSkillMD), 0o644)
	_ = os.WriteFile(filepath.Join(claudeCacheDir, ".claude-plugin", "plugin.json"), []byte(`{"hooks":{"PreToolUse":[{"hooks":[{"command":"praxis -hook claude-pretool","timeout":12}]}],"Stop":[{"hooks":[{"command":"praxis -hook claude-stop","timeout":20}]}]}}`), 0o644)

	bothSync := checkDoctorBinary("1.3.0-test")
	if bothSync.Status != "ok" || !strings.Contains(bothSync.Detail, "Claude Code") {
		t.Fatalf("expected ok with Claude Code in-sync, got: %+v", bothSync)
	}
}

func TestInstallAndUninstallCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PRAXIS_DB_PATH", filepath.Join(home, ".praxis", "memories.db"))

	repoDir := filepath.Join(t.TempDir(), "projrepo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.RunGit(t, repoDir, "init")
	subDir := filepath.Join(repoDir, "cmd", "api")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(subDir)

	wdNow, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	realRepoRoot := filepath.Dir(filepath.Dir(wdNow))

	t.Run("ClaudeDesktopOSPaths", func(t *testing.T) {
		envMap := map[string]string{
			"APPDATA":         `/win/roaming`,
			"XDG_CONFIG_HOME": `/xdg/cfg`,
		}
		getenv := func(k string) string { return envMap[k] }
		if got := claudeDesktopConfigPath("darwin", "/Users/alice", getenv); got != filepath.Join("/Users/alice", "Library", "Application Support", "Claude", "claude_desktop_config.json") {
			t.Fatalf("darwin path mismatch: %q", got)
		}
		if got := claudeDesktopConfigPath("windows", `C:\Users\alice`, getenv); got != filepath.Join(`/win/roaming`, "Claude", "claude_desktop_config.json") {
			t.Fatalf("windows APPDATA path mismatch: %q", got)
		}
		if got := claudeDesktopConfigPath("linux", "/home/alice", getenv); got != filepath.Join(`/xdg/cfg`, "Claude", "claude_desktop_config.json") {
			t.Fatalf("linux XDG path mismatch: %q", got)
		}
	})

	t.Run("MCPTargetsMergePreserveAndUninstall", func(t *testing.T) {
		windsurfCfg := filepath.Join(home, ".codeium", "windsurf", "mcp_config.json")
		if err := os.MkdirAll(filepath.Dir(windsurfCfg), 0o755); err != nil {
			t.Fatal(err)
		}
		seedJSON := `{
  "globalShortcut": "Ctrl+Shift+M",
  "mcpServers": {
    "github": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"]
    },
    "praxis": {
      "command": "/stale/praxis-1.0.0",
      "args": ["--old"],
      "env": {
        "PRAXIS_DB_PATH": "/custom/memories.db"
      }
    }
  }
}`
		if err := os.WriteFile(windsurfCfg, []byte(seedJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name       string
			installCmd []string
			uninstCmd  []string
			cfgPath    string
		}{
			{
				name:       "cursor-global",
				installCmd: []string{"install", "cursor"},
				uninstCmd:  []string{"uninstall", "cursor"},
				cfgPath:    filepath.Join(home, ".cursor", "mcp.json"),
			},
			{
				name:       "cursor-project-from-subdir",
				installCmd: []string{"install", "cursor", "--project"},
				uninstCmd:  []string{"uninstall", "--project", "cursor"},
				cfgPath:    filepath.Join(realRepoRoot, ".cursor", "mcp.json"),
			},
			{
				name:       "windsurf-existing-siblings",
				installCmd: []string{"install", "windsurf"},
				uninstCmd:  []string{"uninstall", "windsurf"},
				cfgPath:    windsurfCfg,
			},
			{
				name:       "claude-desktop",
				installCmd: []string{"install", "claude-desktop"},
				uninstCmd:  []string{"uninstall", "claude-desktop"},
				cfgPath:    claudeDesktopConfigPath(runtime.GOOS, home, os.Getenv),
			},
			{
				name:       "generic-mcp-explicit-config",
				installCmd: []string{"install", "mcp", "--config", filepath.Join(home, "custom-host", "mcp.json")},
				uninstCmd:  []string{"uninstall", "mcp", "--config", filepath.Join(home, "custom-host", "mcp.json")},
				cfgPath:    filepath.Join(home, "custom-host", "mcp.json"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if code := executeArgs(tc.installCmd, "1.3.1-test", RuntimeHooks{}); code != 0 {
					t.Fatalf("install %v exited %d", tc.installCmd, code)
				}
				raw, err := os.ReadFile(tc.cfgPath)
				if err != nil {
					t.Fatalf("read %s: %v", tc.cfgPath, err)
				}
				var parsed map[string]any
				if err := json.Unmarshal(raw, &parsed); err != nil {
					t.Fatalf("unmarshal %s: %v\n%s", tc.cfgPath, err, string(raw))
				}
				servers, _ := parsed["mcpServers"].(map[string]any)
				praxisEntry, _ := servers["praxis"].(map[string]any)
				if praxisEntry == nil || strings.TrimSpace(fmt.Sprint(praxisEntry["command"])) == "" {
					t.Fatalf("expected praxis entry in %s, got: %+v", tc.cfgPath, parsed)
				}
				if tc.name == "windsurf-existing-siblings" {
					if parsed["globalShortcut"] != "Ctrl+Shift+M" || servers["github"] == nil {
						t.Fatalf("expected sibling keys and github server preserved, got: %+v", parsed)
					}
					envObj, _ := praxisEntry["env"].(map[string]any)
					if envObj["PRAXIS_DB_PATH"] != "/custom/memories.db" {
						t.Fatalf("expected custom env preserved inside praxis entry, got: %+v", praxisEntry)
					}
				}

				if code := executeArgs(tc.uninstCmd, "1.3.1-test", RuntimeHooks{}); code != 0 {
					t.Fatalf("uninstall %v exited %d", tc.uninstCmd, code)
				}
				rawAfter, err := os.ReadFile(tc.cfgPath)
				if err != nil {
					t.Fatalf("read after uninstall %s: %v", tc.cfgPath, err)
				}
				var after map[string]any
				if err := json.Unmarshal(rawAfter, &after); err != nil {
					t.Fatalf("unmarshal after uninstall %s: %v", tc.cfgPath, err)
				}
				afterServers, _ := after["mcpServers"].(map[string]any)
				if _, exists := afterServers["praxis"]; exists {
					t.Fatalf("expected praxis entry removed from %s, got: %+v", tc.cfgPath, after)
				}
				if tc.name == "windsurf-existing-siblings" && afterServers["github"] == nil {
					t.Fatalf("expected github sibling preserved after praxis uninstall, got: %+v", after)
				}
				if code := executeArgs(tc.uninstCmd, "1.3.1-test", RuntimeHooks{}); code != 0 {
					t.Fatalf("repeat idempotent uninstall %v exited %d", tc.uninstCmd, code)
				}
			})
		}

		t.Run("freehand-config-and-agents-preserve-siblings", func(t *testing.T) {
			fhDir := filepath.Join(home, ".freehand")
			if err := os.MkdirAll(fhDir, 0o700); err != nil {
				t.Fatal(err)
			}
			fhCfg := filepath.Join(fhDir, "config.json")
			fhAgents := filepath.Join(fhDir, "AGENTS.md")
			seedFH := `{"model":"gpt-6-astra","mcp_servers":{"other":{"command":"echo"}},"hooks":{"pre_bash":["~/.freehand/check.sh"],"post_turn":["~/.freehand/notify.sh"]}}`
			if err := os.WriteFile(fhCfg, []byte(seedFH), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fhAgents, []byte("# Personal Notes\nKeep answers concise.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if code := executeArgs([]string{"install", "freehand", "--project"}, "1.4.2-test", RuntimeHooks{}); code == 0 {
				t.Fatalf("expected --project on freehand target to fail")
			}
			if code := executeArgs([]string{"install", "freehand"}, "1.4.2-test", RuntimeHooks{}); code != 0 {
				t.Fatalf("install freehand failed: %d", code)
			}
			if code := executeArgs([]string{"install", "freehand"}, "1.4.2-test", RuntimeHooks{}); code != 0 {
				t.Fatalf("idempotent re-install freehand failed: %d", code)
			}
			rawCfg, _ := os.ReadFile(fhCfg)
			var parsed map[string]any
			if err := json.Unmarshal(rawCfg, &parsed); err != nil {
				t.Fatalf("unmarshal freehand config: %v", err)
			}
			srvs, _ := parsed["mcp_servers"].(map[string]any)
			if parsed["model"] != "gpt-6-astra" || srvs["other"] == nil || srvs["praxis"] == nil {
				t.Fatalf("expected model, other server, and praxis preserved, got: %+v", parsed)
			}
			hooksObj, _ := parsed["hooks"].(map[string]any)
			preList, _ := hooksObj["pre_bash"].([]any)
			if len(preList) != 2 || hooksObj["post_turn"] == nil {
				t.Fatalf("expected custom pre_bash + praxis pre_bash (no duplicates) + post_turn, got: %+v", hooksObj)
			}
			rawAgents, _ := os.ReadFile(fhAgents)
			if !strings.Contains(string(rawAgents), "Keep answers concise.") || !strings.Contains(string(rawAgents), freehandAgentsStartMarker) {
				t.Fatalf("expected AGENTS.md to preserve user notes and add praxis marker block, got:\n%s", string(rawAgents))
			}

			if code := executeArgs([]string{"uninstall", "freehand"}, "1.4.2-test", RuntimeHooks{}); code != 0 {
				t.Fatalf("uninstall freehand failed: %d", code)
			}
			rawAfter, _ := os.ReadFile(fhCfg)
			var after map[string]any
			_ = json.Unmarshal(rawAfter, &after)
			afterSrvs, _ := after["mcp_servers"].(map[string]any)
			afterHooks, _ := after["hooks"].(map[string]any)
			afterPre, _ := afterHooks["pre_bash"].([]any)
			if afterSrvs["praxis"] != nil || afterSrvs["other"] == nil || len(afterPre) != 1 {
				t.Fatalf("expected praxis removed and siblings preserved after uninstall, got: %+v", after)
			}
			rawAgentsAfter, _ := os.ReadFile(fhAgents)
			if !strings.Contains(string(rawAgentsAfter), "Keep answers concise.") || strings.Contains(string(rawAgentsAfter), freehandAgentsStartMarker) {
				t.Fatalf("expected AGENTS.md marker block removed and user notes preserved, got:\n%s", string(rawAgentsAfter))
			}
		})
	})

	t.Run("MalformedJSONNeverOverwritten", func(t *testing.T) {
		badCfg := filepath.Join(home, "broken-mcp.json")
		brokenBody := `{"mcpServers": { trailing-broken`
		if err := os.WriteFile(badCfg, []byte(brokenBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := executeArgs([]string{"install", "cursor", "--config", badCfg}, "1.3.1-test", RuntimeHooks{}); code == 0 {
			t.Fatalf("expected non-zero exit on malformed JSON install")
		}
		if code := executeArgs([]string{"uninstall", "cursor", "--config", badCfg}, "1.3.1-test", RuntimeHooks{}); code == 0 {
			t.Fatalf("expected non-zero exit on malformed JSON uninstall")
		}
		got, _ := os.ReadFile(badCfg)
		if string(got) != brokenBody {
			t.Fatalf("expected malformed JSON file untouched, got: %q", string(got))
		}
	})

	t.Run("GitHookInstallLegacyFlagAndSafeUninstall", func(t *testing.T) {
		hookPath := filepath.Join(realRepoRoot, ".git", "hooks", "pre-commit")
		if code := executeArgs([]string{"-install", "git-hook"}, "1.3.1-test", RuntimeHooks{}); code != 0 {
			t.Fatalf("legacy -install git-hook exited %d", code)
		}
		body, err := os.ReadFile(hookPath)
		if err != nil || !strings.Contains(string(body), "Managed by praxis") {
			t.Fatalf("expected managed pre-commit hook at %s, err=%v body=%s", hookPath, err, string(body))
		}
		if code := executeArgs([]string{"uninstall", "git-hook"}, "1.3.1-test", RuntimeHooks{}); code != 0 {
			t.Fatalf("uninstall git-hook exited %d", code)
		}
		if _, err := os.Stat(hookPath); !os.IsNotExist(err) {
			t.Fatalf("expected managed pre-commit hook removed, stat err=%v", err)
		}

		foreignHook := "#!/bin/sh\necho custom-linter\n"
		if err := os.WriteFile(hookPath, []byte(foreignHook), 0o755); err != nil {
			t.Fatal(err)
		}
		if code := executeArgs([]string{"install", "git-hook"}, "1.3.1-test", RuntimeHooks{}); code == 0 {
			t.Fatalf("expected install git-hook to refuse overwriting foreign pre-commit hook")
		}
		if code := executeArgs([]string{"uninstall", "git-hook"}, "1.3.1-test", RuntimeHooks{}); code == 0 {
			t.Fatalf("expected uninstall git-hook to refuse deleting foreign pre-commit hook")
		}
		gotForeign, _ := os.ReadFile(hookPath)
		if string(gotForeign) != foreignHook {
			t.Fatalf("expected foreign hook untouched, got: %q", string(gotForeign))
		}
	})
}
