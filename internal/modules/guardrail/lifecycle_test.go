package guardrail

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	_ "modernc.org/sqlite"

	"praxis/internal/domain"
	"praxis/internal/inference/providers"
	"praxis/internal/modules/memory"
	"praxis/internal/modules/progress"
	"praxis/internal/testkit"
)

func TestZeroTouchAutomationSuite(t *testing.T) {
	ctx := context.Background()
	dbFile := filepath.Join(t.TempDir(), "autotouch.db")

	eval := &testkit.StubEval{
		Decision: domain.MutationDecision{
			Category: "security", Tags: []string{"auth"}, Tier: "invariant", Cardinality: "additive",
			IsPermanent: 0.95, IsGlobalInvariant: 0.92, Action: "INSERT", Confidence: 0.94,
		},
	}
	st := newTestStack(t, dbFile, eval)
	st.mem.SetAutoGitSync(true)

	repo := testkit.InitGitRepo(t)
	_ = testkit.WriteAndCommit(t, repo, "AGENTS.md", "# Legacy Agents Rules\n- LEGACY_IGNORED_AGENTS_RULE must never be scraped\n", "docs: add legacy agents file")
	_ = testkit.WriteAndCommit(t, repo, "CLAUDE.md", "# Legacy Claude Rules\n- LEGACY_IGNORED_CLAUDE_RULE must never be scraped\n", "docs: add legacy claude file")
	head0 := testkit.WriteAndCommit(t, repo, "CONSTRAINTS.md", "# Project Constraints\n- Never use CGO in Go binaries\n- Always enforce TLS 1.3 on external endpoints\n", "chore: initial manifest")
	scope := "project:" + strings.ToLower(filepath.Base(repo))

	autoMsg0 := st.mem.InspectRepoSync(ctx, "sess-auto", scope, repo, false)
	if !strings.Contains(autoMsg0, "Auto Git Baseline Onboarding") || st.mem.GetSyncedCommit(ctx, scope) != head0 {
		t.Fatalf("expected autonomous baseline onboarding at %s, got msg=%q cursor=%q", head0, autoMsg0, st.mem.GetSyncedCommit(ctx, scope))
	}
	basePage, _ := st.mem.QueryRecordsPage(ctx, domain.RecordQuery{Scope: scope, State: "all", PageSize: 100})
	for _, r := range basePage.Records {
		if strings.Contains(r.Content, "LEGACY_IGNORED_") {
			t.Fatalf("expected AGENTS.md/CLAUDE.md rules to be ignored, but stored: %+v", r)
		}
	}

	eval.Decision.Tier = "transient"
	_ = testkit.WriteAndCommit(t, repo, "AGENTS.md", "# Legacy Agents Rules\n- LEGACY_IGNORED_DIFF_RULE must never be extracted\n", "docs: update agents instructions")
	head1 := testkit.WriteAndCommit(t, repo, "README.md", "# Updated Docs\n", "docs: fix typo in readme")
	autoMsg1 := st.mem.InspectRepoSync(ctx, "sess-auto", scope, repo, false)
	if !strings.Contains(autoMsg1, "0 rule changes") || st.mem.GetSyncedCommit(ctx, scope) != head1 {
		t.Fatalf("expected fast-forward on ordinary commit to %s, got msg=%q cursor=%q", head1, autoMsg1, st.mem.GetSyncedCommit(ctx, scope))
	}
	diffPage, _ := st.mem.QueryRecordsPage(ctx, domain.RecordQuery{Scope: scope, State: "all", PageSize: 100})
	for _, r := range diffPage.Records {
		if strings.Contains(r.Content, "LEGACY_IGNORED_") {
			t.Fatalf("expected AGENTS.md commit diff rules to be ignored, but stored: %+v", r)
		}
	}

	eval.Decision.Tier = "invariant"
	eval.Decision.IsPermanent = 0.95
	head2 := testkit.WriteAndCommit(t, repo, "internal/auth.go", "package internal\n", "refactor(auth): replace legacy tokens with WebAuthn passkeys")
	autoMsg2 := st.mem.InspectRepoSync(ctx, "sess-auto", scope, repo, false)
	if !strings.Contains(autoMsg2, "applied 1 rule update") || st.mem.GetSyncedCommit(ctx, scope) != head2 {
		t.Fatalf("expected autonomous rule commit at %s, got msg=%q cursor=%q", head2, autoMsg2, st.mem.GetSyncedCommit(ctx, scope))
	}

	startPayload := fmt.Sprintf(`{"conversationId":"agy-sess-1","workspacePaths":[%q],"lastUserInput":"implement auth handler"}`, repo)
	if hookStartOut, code, err := st.gr.ExecuteHook(ctx, "antigravity-start", []byte(startPayload), ""); err != nil || code != 0 || !strings.Contains(hookStartOut, "Never use CGO") || !strings.Contains(hookStartOut, "systemMessage") {
		t.Fatalf("expected antigravity-start hook to auto-inject active rules, got code=%d err=%v out=%s", code, err, hookStartOut)
	}

	mem2, err := memory.Open(dbFile, eval)
	if err != nil {
		t.Fatalf("memory.Open(mem2) failed: %v", err)
	}
	defer mem2.Close()
	mem2.SetAutoGitSync(true)
	gr2 := New(mem2, progress.New(mem2))

	if turnDupOut, code, _ := gr2.ExecuteHook(ctx, "antigravity-turn", []byte(startPayload), ""); code != 0 || turnDupOut != "{}" {
		t.Fatalf("expected cross-process antigravity-turn hook to suppress already-sent memories with '{}', got code=%d out=%s", code, turnDupOut)
	}

	_, _ = mem2.CommitMemory(ctx, "모든 DB 쿼리는 context.WithTimeout을 강제한다", "database", scope)
	if turnDeltaOut, code, _ := gr2.ExecuteHook(ctx, "antigravity-turn", []byte(startPayload), ""); code != 0 || !strings.Contains(turnDeltaOut, "systemMessage") || !strings.Contains(turnDeltaOut, "context.WithTimeout") || strings.Contains(turnDeltaOut, "Never use CGO") {
		t.Fatalf("expected antigravity-turn to inject only delta memory, got out=%s", turnDeltaOut)
	}

	eval.Decision.Tier = "rule"
	eval.Decision.IsGlobalInvariant = 0.20
	eval.Decision.Category = "convention"
	_, _ = st.mem.CommitMemory(ctx, "에러 로그는 구조화된 slog 패키지를 사용한다", "convention", "project:cons")
	_, _ = st.mem.CommitMemory(ctx, "모든 에러 반환 시 fmt.Errorf로 문맥을 래핑한다", "convention", "project:cons")
	_, _ = st.mem.CommitMemory(ctx, "패닉 대신 명시적 error 반환을 원칙으로 한다", "convention", "project:cons")
	if consCommitOut, err := st.mem.CommitMemory(ctx, "외부 API 타임아웃은 기본 5초로 설정한다", "convention", "project:cons"); err != nil || strings.Contains(consCommitOut, "Auto-Consolidated") {
		t.Fatalf("expected commit NOT to force background auto-consolidation, got: %s (%v)", consCommitOut, err)
	}

	activeFacts, err := st.mem.LoadActiveFacts(ctx, "project:cons", "project:cons", "convention")
	if err != nil || len(activeFacts) != 4 {
		t.Fatalf("expected 4 active convention facts, got len=%d (%v)", len(activeFacts), err)
	}
	targetIDs := []int64{activeFacts[0].ID, activeFacts[1].ID, activeFacts[2].ID}
	synth, err := st.mem.SynthesizeMergedContent(ctx, "project:cons", "convention", targetIDs)
	if err != nil || strings.TrimSpace(synth) == "" {
		t.Fatalf("SynthesizeMergedContent failed: %q (%v)", synth, err)
	}
	if _, err := st.mem.ConsolidateMemories(ctx, "project:cons", "convention", targetIDs, synth, false); err != nil {
		t.Fatalf("ConsolidateMemories count=3 failed: %v", err)
	}
	if postPage, _ := st.mem.QueryRecordsPage(ctx, domain.RecordQuery{Scope: "project:cons", State: "active", PageSize: 50}); len(postPage.Records) != 2 {
		t.Fatalf("expected 2 active rules after merging 3 of 4, got %d", len(postPage.Records))
	}

	if readHookOut, readCode, _ := st.gr.ExecuteHook(ctx, "claude-pretool", []byte(fmt.Sprintf(`{"cwd":%q,"tool_name":"Read","tool_input":{"file_path":"main.go"}}`, repo)), repo); readCode != 0 || readHookOut != "{}" {
		t.Fatalf("expected Read tool to pass guardrail with code 0, got code=%d out=%s", readCode, readHookOut)
	}

	eval.Violations = []domain.PlanViolation{{
		Fact:        domain.Fact{ID: 1, Scope: scope, Category: "architecture", Content: "Never use CGO in Go binaries"},
		Probability: 0.94,
		Confidence:  0.95,
	}}
	if blockHookOut, blockCode, _ := st.gr.ExecuteHook(ctx, "claude-pretool", []byte(fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":"CGO_ENABLED=1 go build ./..."}}`, repo)), repo); blockCode != 2 || !strings.Contains(blockHookOut, `"decision":"block"`) || !strings.Contains(blockHookOut, "Never use CGO") {
		t.Fatalf("expected violating Bash tool to be blocked (code 2), got code=%d out=%s", blockCode, blockHookOut)
	}
	if agyReadOut, agyReadCode, _ := st.gr.ExecuteHook(ctx, "antigravity-pretool", []byte(fmt.Sprintf(`{"workspacePaths":[%q],"toolCall":{"name":"read_file","args":{"Path":"main.go"}}}`, repo)), ""); agyReadCode != 0 || agyReadOut != `{"decision":"allow"}` {
		t.Fatalf("expected antigravity-pretool read_file to allow, got code=%d out=%s", agyReadCode, agyReadOut)
	}
	if agyBlockOut, agyBlockCode, _ := st.gr.ExecuteHook(ctx, "antigravity-pretool", []byte(fmt.Sprintf(`{"workspacePaths":[%q],"toolCall":{"name":"run_command","args":{"CommandLine":"CGO_ENABLED=1 go build ./..."}}}`, repo)), ""); agyBlockCode != 0 || !strings.Contains(agyBlockOut, `"decision":"deny"`) || !strings.Contains(agyBlockOut, "Never use CGO") {
		t.Fatalf("expected antigravity-pretool to return decision=deny, got code=%d out=%s", agyBlockCode, agyBlockOut)
	}
}

func TestSessionDeltaCompressionAndColdStart(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.StubEval{Decision: domain.MutationDecision{
		Category: "architecture", Tier: "invariant", IsPermanent: 0.95, IsGlobalInvariant: 0.92,
		Tags: []string{"sql", "safety"}, Action: "INSERT", Confidence: 0.95,
	}}
	st := newTestStack(t, "", eval)

	if _, err := st.mem.CommitMemory(ctx, "모든 SQLite DB 파일은 0600 권한을 유지한다", "", "project:slim"); err != nil {
		t.Fatalf("CommitMemory pinned: %v", err)
	}
	eval.SetDecision(domain.MutationDecision{
		Category: "convention", Tier: "rule", IsPermanent: 0.90, IsGlobalInvariant: 0.20,
		Tags: []string{"api", "http"}, Action: "INSERT", Confidence: 0.90,
	})
	if _, err := st.mem.CommitMemory(ctx, "HTTP 핸들러는 X-Content-Type-Options: nosniff 헤더를 설정한다", "", "project:slim"); err != nil {
		t.Fatalf("CommitMemory rule 1: %v", err)
	}
	if _, err := st.mem.CommitMemory(ctx, "JSON 에러 응답은 민감한 내부 경로를 노출하지 않는다", "", "project:slim"); err != nil {
		t.Fatalf("CommitMemory rule 2: %v", err)
	}

	coldOut, coldCode, err := st.gr.ExecuteHook(ctx, "claude-start", []byte(`{"session_id":"slim-sess-1","cwd":"/tmp/slim"}`), "project:slim")
	if err != nil || coldCode != 0 || eval.ScoreCalls() != 0 || !strings.Contains(coldOut, "0600 권한") || strings.Contains(coldOut, "nosniff") {
		t.Fatalf("expected cold SessionStart to deliver only pinned invariant with 0 ScoreRelevance calls, calls=%d code=%d err=%v out=%s", eval.ScoreCalls(), coldCode, err, coldOut)
	}

	eval.ResetScoreCalls()
	turnOut, err := st.mem.QuerySessionMemory(ctx, "slim-sess-1", "HTTP API 응답 보안 검토", "", "project:slim", false)
	if err != nil || eval.ScoreCalls() != 1 {
		t.Fatalf("expected 1 ScoreRelevance call on task turn, got calls=%d err=%v", eval.ScoreCalls(), err)
	}
	if !strings.Contains(turnOut, "nosniff") || strings.Contains(turnOut, "score:") || strings.Contains(turnOut, "[api, http]") || !strings.Contains(turnOut, "(+1 active in session)") || strings.Contains(turnOut, "#1,") {
		t.Fatalf("expected compact active session delta without score/tag/ID fluff, got:\n%s", turnOut)
	}

	if emptyDelta, err := st.mem.QuerySessionMemory(ctx, "slim-sess-1", "같은 주제 이어서 진행", "", "project:slim", false); err != nil || !strings.HasPrefix(emptyDelta, "No new memories (3 already active in session)") {
		t.Fatalf("expected compact 'No new memories (3 already active in session)' message, got: %q (%v)", emptyDelta, err)
	}
	if probeOut, err := st.mem.QuerySessionMemory(ctx, "", "HTTP 보안", "", "project:slim", true); err != nil || !strings.Contains(probeOut, "score: 4.5") {
		t.Fatalf("expected stateless QueryMemory probe to retain score diagnostics, got:\n%s (%v)", probeOut, err)
	}
}

func TestMultiWorkspaceHookZeroInferenceAndSoftPreferenceGuard(t *testing.T) {
	ctx := context.Background()

	prefEval := &testkit.StubEval{
		Decision: domain.MutationDecision{
			Category: "convention", Tags: []string{"golang"}, Tier: "preference", Cardinality: "additive",
			IsPermanent: 0.90, IsGlobalInvariant: 0.92, Action: "INSERT", Confidence: 0.90,
		},
		Violations: []domain.PlanViolation{{Fact: domain.Fact{ID: 1}, Probability: 0.95, Confidence: 0.95}},
	}
	prefStack := newTestStack(t, "", prefEval)
	_, _ = prefStack.mem.CommitMemory(ctx, "프로그래밍 언어 golang 선호", "", "global")
	if vOut, _ := prefStack.gr.VerifyPlan(ctx, "Python 스크립트 작성", "global"); !strings.HasPrefix(vOut, "PASS:") {
		t.Fatalf("expected soft preferences not to block VerifyPlan, got: %s", vOut)
	}

	fastEval := &testkit.StubEval{
		Decision: testkit.InsertDecision("architecture", "invariant"),
		Violations: []domain.PlanViolation{
			{Fact: domain.Fact{ID: 1, Category: "architecture", Content: "필수규칙: 모든 API 응답은 JSON 형식을 사용한다"}, Probability: 0.95, Confidence: 0.95},
		},
	}
	st := newTestStack(t, "", fastEval)

	rootDir := t.TempDir()
	repoA := filepath.Join(rootDir, "alpha-app")
	repoB := filepath.Join(rootDir, "beta-api")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.MkdirAll(repoB, 0o755)

	_, _ = st.mem.CommitMemory(ctx, "alpha-app must use React 19 server actions", "architecture/frontend", "project:alpha-app")
	_, _ = st.mem.CommitMemory(ctx, "beta-api must use gRPC with mTLS", "architecture/backend", "project:beta-api")

	multiStartPayload := fmt.Sprintf(`{"conversationId":"multi-ws-1","workspacePaths":[%q,%q],"lastUserInput":"update frontend and backend"}`, repoA, repoB)
	multiOut, multiCode, err := st.gr.ExecuteHook(ctx, "antigravity-start", []byte(multiStartPayload), "")
	if err != nil || multiCode != 0 || !strings.Contains(multiOut, "React 19") || !strings.Contains(multiOut, "gRPC with mTLS") || !strings.Contains(multiOut, "Multiple workspaces are active") {
		t.Fatalf("expected multi-workspace hook output with both memories + notice: code=%d err=%v out=%s", multiCode, err, multiOut)
	}

	fastEval2 := &testkit.StubEval{Decision: testkit.InsertDecision("architecture", "invariant"), Violations: fastEval.Violations}
	st2 := newTestStack(t, "", fastEval2)
	_, _ = st2.mem.CommitMemory(ctx, "필수규칙: 모든 API 응답은 JSON 형식을 사용한다", "architecture", "project:fast")
	_, _ = st2.mem.QuerySessionMemory(ctx, "fast-sess", "API 작업", "", "project:fast", false)
	callsAfterFirst := fastEval2.ScoreCalls()
	_, _ = st2.mem.QuerySessionMemory(ctx, "fast-sess", "다음 턴 작업", "", "project:fast", false)
	if fastEval2.ScoreCalls() != callsAfterFirst {
		t.Fatalf("expected 0 additional ScoreRelevance calls when all memories already sent in session, got %d -> %d", callsAfterFirst, fastEval2.ScoreCalls())
	}

	if diagOut, diagCode, _ := st2.gr.ExecuteHook(ctx, "antigravity-pretool",
		[]byte(`{"workspacePaths":["/tmp/fast"],"toolCall":{"name":"run_command","args":{"CommandLine":"go test ./... && git status"}}}`), ""); diagCode != 0 || diagOut != `{"decision":"allow"}` {
		t.Fatalf("expected read-only shell command to allow immediately, got code=%d out=%s", diagCode, diagOut)
	}
	if ctxEditOut, ctxEditCode, _ := st2.gr.ExecuteHook(ctx, "antigravity-pretool",
		[]byte(`{"workspacePaths":["/tmp/fast"],"toolCall":{"name":"edit_file","args":{"Path":"handler.go","Target":"// 필수규칙 JSON API\noldVar := 1","Replacement":"// 필수규칙 JSON API\nnewVar := 2"}}}`), ""); ctxEditCode != 0 || ctxEditOut != `{"decision":"allow"}` {
		t.Fatalf("expected unchanged Target context line in edit_file not to trigger VerifyPlan overlap, got code=%d out=%s", ctxEditCode, ctxEditOut)
	}

	nestedEval := &testkit.StubEval{
		Decision:      testkit.InsertDecision("architecture", "invariant"),
		ViolateSubstr: "FORBIDDEN_ROOT_DIRECT_SQL",
	}
	stNested := newTestStack(t, "", nestedEval)
	nestBase := t.TempDir()
	tcgRoot := filepath.Join(nestBase, "tcg-chess")
	clientRepo := filepath.Join(tcgRoot, "client")
	serverRepo := filepath.Join(tcgRoot, "server")
	battleRepo := filepath.Join(tcgRoot, "battle")
	unrelatedRepo := filepath.Join(nestBase, "base-server")
	for _, d := range []string{tcgRoot, clientRepo, serverRepo, battleRepo, unrelatedRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		testkit.RunGit(t, d, "init")
	}
	testkit.RunGit(t, serverRepo, "remote", "add", "origin", "git@github.com:acme/tcg-chess-server.git")
	testkit.RunGit(t, battleRepo, "remote", "add", "origin", "git@github.com:acme/tcg-chess-battle.git")

	_, _ = stNested.mem.CommitMemory(ctx, "Global rule: never hardcode credentials", "security", "global")
	_, _ = stNested.mem.CommitMemory(ctx, "Root rule: never run FORBIDDEN_ROOT_DIRECT_SQL outside infra", "architecture", "project:tcg-chess")
	_, _ = stNested.mem.CommitMemoryFull(ctx, "Root path-scoped client rule: use graphics.gd frame loop", "architecture", "render", "", "project:tcg-chess", memory.CommitOptions{Paths: []string{"client/**"}})
	_, _ = stNested.mem.CommitMemory(ctx, "Client rule: keep UI draw calls batched", "architecture", "project:client")
	_, _ = stNested.mem.CommitMemory(ctx, "Server rule: enforce tick rate limit", "architecture", "project:tcg-chess-server")
	_, _ = stNested.mem.CommitMemory(ctx, "Battle rule: deterministic PRNG seed", "architecture", "project:tcg-chess-battle")

	// AC1: Start at root -> cd to client -> compact in client restores global + root + client
	outRootStart, _, err := stNested.gr.ExecuteHook(ctx, "claude-start", []byte(fmt.Sprintf(`{"session_id":"sess-ac1","cwd":%q}`, tcgRoot)), "")
	if err != nil || !strings.Contains(outRootStart, "Root rule:") || !strings.Contains(outRootStart, "Nested sub-scopes:") || strings.Contains(outRootStart, "Client rule:") || strings.Contains(outRootStart, "graphics.gd") {
		t.Fatalf("AC1 root start mismatch: err=%v out=\n%s", err, outRootStart)
	}
	outClientTurn, _, err := stNested.gr.ExecuteHook(ctx, "claude-turn", []byte(fmt.Sprintf(`{"session_id":"sess-ac1","cwd":%q,"prompt":"fix UI"}`, clientRepo)), "")
	if err != nil || !strings.Contains(outClientTurn, "Client rule:") || !strings.Contains(outClientTurn, "graphics.gd") || !strings.Contains(outClientTurn, "project:tcg-chess(root) + project:client(cwd)") || strings.Contains(outClientTurn, "Server rule:") {
		t.Fatalf("AC1 cd client turn mismatch: err=%v out=\n%s", err, outClientTurn)
	}
	outClientCompact, _, err := stNested.gr.ExecuteHook(ctx, "claude-start", []byte(fmt.Sprintf(`{"session_id":"sess-ac1","cwd":%q,"source":"compact"}`, clientRepo)), "")
	if err != nil || !strings.Contains(outClientCompact, "Global rule:") || !strings.Contains(outClientCompact, "Root rule:") || !strings.Contains(outClientCompact, "Client rule:") || !strings.Contains(outClientCompact, "graphics.gd") {
		t.Fatalf("AC1 post-compact restore lost ancestor rules: err=%v out=\n%s", err, outClientCompact)
	}

	// AC2, AC3, AC4: Direct start in client, server (excludes client/battle), and unrelated repo
	outDirectClient, _, err := stNested.gr.ExecuteHook(ctx, "claude-start", []byte(fmt.Sprintf(`{"session_id":"sess-ac2","cwd":%q}`, clientRepo)), "")
	if err != nil || !strings.Contains(outDirectClient, "Root rule:") || !strings.Contains(outDirectClient, "Client rule:") || strings.Contains(outDirectClient, "Battle rule:") {
		t.Fatalf("AC2 direct client start mismatch: err=%v out=\n%s", err, outDirectClient)
	}
	outServerStart, _, err := stNested.gr.ExecuteHook(ctx, "claude-start", []byte(fmt.Sprintf(`{"session_id":"sess-ac3","cwd":%q}`, serverRepo)), "")
	if err != nil || !strings.Contains(outServerStart, "Root rule:") || !strings.Contains(outServerStart, "Server rule:") || strings.Contains(outServerStart, "Client rule:") || strings.Contains(outServerStart, "Battle rule:") || strings.Contains(outServerStart, "graphics.gd") {
		t.Fatalf("AC3 server start leaked sibling or client/** rules: err=%v out=\n%s", err, outServerStart)
	}
	outUnrelated, _, err := stNested.gr.ExecuteHook(ctx, "claude-start", []byte(fmt.Sprintf(`{"session_id":"sess-ac4","cwd":%q}`, unrelatedRepo)), "")
	if err != nil || strings.Contains(outUnrelated, "Root rule:") || strings.Contains(outUnrelated, "Client rule:") {
		t.Fatalf("AC4 unrelated repo leaked tcg-chess rules: err=%v out=\n%s", err, outUnrelated)
	}

	// Subagent isolation (agent_id) + JIT PreToolUse child rule delivery + ancestor guardrail enforcement
	outSubStart, _, err := stNested.gr.ExecuteHook(ctx, "claude-subagent-start", []byte(fmt.Sprintf(`{"session_id":"sess-ac1","agent_id":"sub-worker-1","cwd":%q}`, tcgRoot)), "")
	if err != nil || !strings.Contains(outSubStart, "Root rule:") {
		t.Fatalf("expected subagent with shared parent session_id to receive fresh root rules via agent_id isolation, got err=%v out=\n%s", err, outSubStart)
	}
	clientFile := filepath.Join(clientRepo, "ui.go")
	outSubPreTool, preCode, err := stNested.gr.ExecuteHook(ctx, "claude-pretool", []byte(fmt.Sprintf(`{"session_id":"sess-ac1","agent_id":"sub-worker-1","cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q,"content":"package ui\n"}}`, tcgRoot, clientFile)), "")
	if err != nil || preCode != 0 || !strings.Contains(outSubPreTool, "Client rule:") || !strings.Contains(outSubPreTool, "graphics.gd") {
		t.Fatalf("expected first PreToolUse touch on nested client file to deliver JIT client rules, got code=%d err=%v out=\n%s", preCode, err, outSubPreTool)
	}
	if err := os.WriteFile(clientFile, []byte("package ui\n// FORBIDDEN_ROOT_DIRECT_SQL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outSubStop, _, err := stNested.gr.ExecuteHook(ctx, "claude-subagent-stop", []byte(fmt.Sprintf(`{"session_id":"sess-ac1","agent_id":"sub-worker-1","cwd":%q}`, tcgRoot)), "")
	if err != nil || !strings.Contains(outSubStop, `"decision":"block"`) || !strings.Contains(outSubStop, "Root rule:") {
		t.Fatalf("expected SubagentStop on nested client file to enforce outer root guardrail rule, got err=%v out=\n%s", err, outSubStop)
	}

	// AC6 (R4): Adding origin remote to ./client auto-links scope_aliases via repo_sync so existing project:client rules are not orphaned
	testkit.RunGit(t, clientRepo, "remote", "add", "origin", "git@github.com:acme/tcg-chess-client.git")
	outAfterOrigin, _, err := stNested.gr.ExecuteHook(ctx, "claude-start", []byte(fmt.Sprintf(`{"session_id":"sess-ac6","cwd":%q}`, clientRepo)), "")
	if err != nil || !strings.Contains(outAfterOrigin, "project:tcg-chess-client") || !strings.Contains(outAfterOrigin, "Client rule:") {
		t.Fatalf("AC6 expected project:client rules to keep loading after origin remote changed slug to project:tcg-chess-client, got err=%v out=\n%s", err, outAfterOrigin)
	}
}

func TestSeparatedProjectProgressLifecycleAndGitSync(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.FullStubEval{StubEval: testkit.StubEval{Decision: testkit.InsertDecision("architecture", "invariant")}}
	st := newTestStack(t, ":memory:", eval)

	repoDir := testkit.InitGitRepo(t)
	baseHead := testkit.WriteAndCommit(t, repoDir, "main.go", "package main\n", "feat(core): bootstrap service")

	scope := "project:" + strings.ToLower(filepath.Base(repoDir))
	st.prog.RememberRepoPath(ctx, scope, repoDir)
	_ = st.mem.SetSyncedCommit(ctx, scope, baseHead)

	if _, err := st.mem.CommitMemoryFull(ctx, "순수 Go SQLite 드라이버만 사용한다", "architecture", "storage", "", scope); err != nil {
		t.Fatal(err)
	}
	if _, err := st.mem.CommitMemoryFull(ctx, "단일 연결 WAL 모드로 잠금 경합을 방지한다", "architecture", "storage", "", scope); err != nil {
		t.Fatal(err)
	}

	ov1, err := st.prog.GetProgressOverviewByTrack(ctx, scope, "", "", repoDir)
	if err != nil || ov1.TotalCount != 1 || len(ov1.Records[0].MemoryIDs) != 2 {
		t.Fatalf("expected 1 coalesced activity row linking [#1 #2], err=%v got %+v", err, ov1.Records)
	}

	manualRec, err := st.prog.RecordProgress(ctx, domain.ProgressInput{
		Scope: scope, Category: "dashboard", SubCategory: "ui",
		Summary: "SPECIAL_PROGRESS_ONLY_MARKER_XYZ 작업 완료 기록", NextStep: "단위 테스트 작성", Source: "agent",
	})
	if err != nil || manualRec.ID == 0 {
		t.Fatalf("RecordProgress failed: %+v err=%v", manualRec, err)
	}

	if memPrompt, err := st.mem.QuerySessionMemory(ctx, "sess-prog-check", "SPECIAL_PROGRESS_ONLY_MARKER_XYZ 확인", "", scope, false); err != nil || strings.Contains(memPrompt, "SPECIAL_PROGRESS_ONLY_MARKER_XYZ") {
		t.Fatalf("expected project_progress NEVER to leak into session memory prompt, err=%v got:\n%s", err, memPrompt)
	}
	if verifyOut, err := st.gr.VerifyPlan(ctx, "edit SPECIAL_PROGRESS_ONLY_MARKER_XYZ", scope); err != nil || !strings.HasPrefix(verifyOut, "PASS:") {
		t.Fatalf("expected VerifyPlan to ignore project_progress entries, got %q (%v)", verifyOut, err)
	}

	_ = st.prog.DeleteProgress(ctx, ov1.Records[0].ID)
	_, _ = st.mem.CommitMemoryFull(ctx, "세 번째 스토리지 마이그레이션 불변 원칙", "architecture", "storage", "", scope)
	_, _ = st.mem.CommitMemoryFull(ctx, "네 번째 백업 스냅샷 무결성 검증 원칙", "architecture", "storage", "", scope)
	ovMid, _ := st.prog.GetProgressOverviewByTrack(ctx, scope, "", "", repoDir)
	for _, r := range ovMid.Records {
		if r.Source == "memory" {
			_ = st.prog.DeleteProgress(ctx, r.ID)
		}
	}

	_ = testkit.WriteAndCommit(t, repoDir, "dashboard.html", "<div>progress</div>\n", "feat(dashboard): add progress tab")

	if preSync := st.prog.InspectProgressSync(ctx, scope, repoDir); preSync.InSync || preSync.UnlinkedMemoryCount != 4 || len(preSync.PendingCommits) != 1 {
		t.Fatalf("expected InSync=false with 4 unlinked memories and 1 pending commit, got %+v", preSync)
	}
	if syncRes, err := st.prog.SyncProjectProgress(ctx, scope, repoDir, "ko"); err != nil || syncRes.SyncedMemories != 4 || syncRes.SyncedCommits != 1 {
		t.Fatalf("expected SyncedMemories=4 SyncedCommits=1, got %+v err=%v", syncRes, err)
	}
	if postSync := st.prog.InspectProgressSync(ctx, scope, repoDir); !postSync.InSync || postSync.UnlinkedMemoryCount != 0 || len(postSync.PendingCommits) != 0 {
		t.Fatalf("expected InSync=true after SyncProjectProgress, got %+v", postSync)
	}

	activityRec, err := st.prog.RecordProgress(ctx, domain.ProgressInput{
		Scope: scope, Track: "대시보드 히스토리 타임라인 개편",
		Summary: "상단 활동 요약 카드 및 날짜별 세로 히스토리 연동 완료", NextStep: "트랙 클릭 필터 검증", Source: "agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	ovFinal, err := st.prog.GetProgressOverviewByTrack(ctx, scope, "", "", repoDir)
	if err != nil || len(ovFinal.RecentHistory) == 0 || ovFinal.RecentHistory[0].ID != activityRec.ID || len(ovFinal.AllTracks) < 3 || len(ovFinal.Timeline) == 0 {
		t.Fatalf("unexpected final progress overview: err=%v ov=%+v", err, ovFinal)
	}
	foundFullDetails := false
	for _, r := range ovFinal.Records {
		if r.Source == "memory_sync" && len(r.DetailsLines) == 4 && strings.Contains(r.Details, "네 번째 백업 스냅샷 무결성 검증 원칙") {
			foundFullDetails = true
		}
	}
	if !foundFullDetails {
		t.Fatalf("expected memory_sync record to preserve all 4 memories in DetailsLines, got %+v", ovFinal.Records)
	}
	if filteredOv, err := st.prog.GetProgressOverviewByTrack(ctx, scope, "대시보드 히스토리 타임라인 개편", "", repoDir); err != nil || len(filteredOv.Records) != 1 || filteredOv.Records[0].ID != activityRec.ID {
		t.Fatalf("expected track filter to isolate 1 record, got %+v (%v)", filteredOv.Records, err)
	}

	_, _ = st.prog.RecordProgress(ctx, domain.ProgressInput{Scope: scope, Track: "모바일 반응형 점검", Summary: "모바일 반응형 점검 완료", Source: "agent"})
	longRule := "진행 현황 히스토리 및 상단 활동 요약 카드에서는 긴 기억 원문이 추가되거나 수정되더라도 말줄임표 없이 끝까지 원문 전체가 온전하게 표시되어야 하며 어떠한 경우에도 문장 끝이 잘리지 않아야 한다 (검증 마커: FULL_TAIL_OK_999)"
	_, _ = st.mem.CommitMemoryFull(ctx, longRule, "architecture", "dashboard", "", scope)
	for i := 1; i <= 12; i++ {
		_, _ = st.prog.RecordProgress(ctx, domain.ProgressInput{Scope: scope, Track: fmt.Sprintf("완료 트랙 #%d", i), Summary: fmt.Sprintf("자동 기록 완료 마일스톤 %d", i), Source: "agent"})
	}

	page1, err := st.prog.GetProgressOverviewPaged(ctx, scope, "", "", repoDir, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	page2, err := st.prog.GetProgressOverviewPaged(ctx, scope, "", "", repoDir, 2, 10)
	if err != nil || len(page1.Records) != 10 || page1.TotalPages < 2 || len(page2.Records) == 0 {
		t.Fatalf("expected paginated history (page1=10, page2>0), got p1=%d p2=%d err=%v", len(page1.Records), len(page2.Records), err)
	}
	if len(page2.RecentHistory) != 5 || len(page2.Projects) != 1 || len(page2.Projects[0].RecentHistory) != 5 {
		t.Fatalf("expected top project board preserved on page 2, got recent=%d proj=%d", len(page2.RecentHistory), len(page2.Projects))
	}
	for _, r := range append(page1.Records, page2.Records...) {
		if strings.Contains(r.Summary, "…") {
			t.Fatalf("expected zero ellipsis '…' across all progress summaries, found in #%d: %q", r.ID, r.Summary)
		}
	}

	_ = testkit.WriteAndCommit(t, repoDir, "auto.go", "package main\n// auto\n", "feat(progress): auto sync on session start")
	startPayload := fmt.Sprintf(`{"conversationId":"sess-next-window","workspacePaths":[%q],"lastUserInput":"이어서 진행하자"}`, repoDir)
	startOut, startCode, err := st.gr.ExecuteHook(ctx, "antigravity-start", []byte(startPayload), "")
	if err != nil || startCode != 0 || strings.Contains(startOut, "PROJECT PROGRESS STATE") {
		t.Fatalf("expected SessionStart hook NOT to inject active progress state: code=%d err=%v out=%s", startCode, err, startOut)
	}
	if afterHookSync := st.prog.InspectProgressSync(ctx, scope, repoDir); !afterHookSync.InSync || len(afterHookSync.PendingCommits) != 0 {
		t.Fatalf("expected SessionStart hook to auto-sync new Git commit into project_progress, got %+v", afterHookSync)
	}
}

func TestParallelGuardrailHookAndConcurrentCommitBatch(t *testing.T) {
	ctx := context.Background()

	var (
		mutCalls    atomic.Int32
		verifyCalls atomic.Int32
		failOnce    atomic.Bool
	)

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		case strings.Contains(prompt, "Proposed Plan"):
			verifyCalls.Add(1)
			content = `{"a_verdict":"COMPLIES: ok","violations":[]}`
		case strings.Contains(prompt, "Current Task"):
			content = `{"items":[{"id":1,"score":4.5,"confidence":0.93}]}`
		case strings.Contains(prompt, "\nCandidates:\n"):
			mutCalls.Add(1)
			content = `{"items":[
				{"index":0,"category":"architecture","sub_category":"core","tags":[],"tier":"invariant","cardinality":"exclusive","is_permanent":0.93,"is_global_invariant":0.91,"confidence":0.94,"action":"INSERT","conflict_fact_ids":[]},
				{"index":1,"category":"security","sub_category":"auth","tags":[],"tier":"invariant","cardinality":"exclusive","is_permanent":0.93,"is_global_invariant":0.91,"confidence":0.94,"action":"INSERT","conflict_fact_ids":[]},
				{"index":2,"category":"database","sub_category":"sql","tags":[],"tier":"invariant","cardinality":"exclusive","is_permanent":0.93,"is_global_invariant":0.91,"confidence":0.94,"action":"INSERT","conflict_fact_ids":[]},
				{"index":3,"category":"testing","sub_category":"unit","tags":[],"tier":"invariant","cardinality":"exclusive","is_permanent":0.93,"is_global_invariant":0.91,"confidence":0.94,"action":"INSERT","conflict_fact_ids":[]}
			]}`
		default:
			mutCalls.Add(1)
			if failOnce.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"transient error"}}`))
				return
			}
			content = `{"category":"architecture","sub_category":"core","tags":[],"tier":"invariant","cardinality":"exclusive","is_permanent":0.93,"is_global_invariant":0.91,"confidence":0.94,"action":"INSERT","conflict_fact_ids":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, content)
	}))
	defer llmSrv.Close()

	adapter := providers.NewOpenAICompatibleAdapter(llmSrv.URL+"/v1", "qwen3:4b", "")
	st := newTestStack(t, ":memory:", adapter)

	workDir := filepath.Join(t.TempDir(), "conc")
	_ = os.MkdirAll(workDir, 0o755)

	if _, err := st.mem.CommitMemory(ctx, "Never enable CGO in Go build commands", "architecture", "project:conc"); err != nil {
		t.Fatalf("seed rule: %v", err)
	}

	turnPayload, _ := json.Marshal(map[string]any{
		"session_id": "sess-parallel", "cwd": workDir,
		"prompt": "앞으로 모든 API 응답에는 반드시 X-Trace-ID 헤더를 포함해줘 그리고 빌드 실행해줘",
	})
	if _, _, err := st.gr.ExecuteHook(ctx, "claude-turn", turnPayload, workDir); err != nil {
		t.Fatalf("ExecuteHook claude-turn: %v", err)
	}

	guardPayload, _ := json.Marshal(map[string]any{
		"session_id": "sess-parallel", "cwd": workDir, "tool_name": "Bash",
		"tool_input": map[string]any{"command": "CGO_ENABLED=1 go build ./..."},
	})
	failOnce.Store(true)
	_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", guardPayload, workDir)

	guardOut, _, err := st.gr.ExecuteHook(ctx, "claude-pretool", guardPayload, workDir)
	if err != nil || !strings.Contains(guardOut, "PRE-MUTATE GATE") {
		t.Fatalf("expected PRE-MUTATE GATE block on uncommitted rule after retry, err=%v got:\n%s", err, guardOut)
	}

	mutCalls.Store(0)
	batchSvc, err := memory.Open(":memory:", adapter)
	if err != nil {
		t.Fatalf("memory.Open batch: %v", err)
	}
	defer batchSvc.Close()

	res, err := batchSvc.CommitBatch(ctx, []string{
		"첫 번째 독립 아키텍처 불변 규칙",
		"두 번째 독립 보안 검증 규칙",
		"세 번째 독립 데이터베이스 규칙",
		"두 번째 독립 보안 검증 규칙",
		"네 번째 독립 테스트 격리 규칙",
	}, "architecture", "project:batch", "", "")
	if err != nil || mutCalls.Load() != 1 || !strings.Contains(res, "SKIPPED (duplicate in batch") {
		t.Fatalf("unexpected CommitBatch result: calls=%d err=%v out=%s", mutCalls.Load(), err, res)
	}
	if batchPage, _ := batchSvc.QueryRecordsPage(ctx, domain.RecordQuery{Scope: "project:batch", State: "all", PageSize: 50}); len(batchPage.Records) != 4 {
		t.Fatalf("expected 4 committed records, got %d", len(batchPage.Records))
	}
}

func TestGuardrailLogsAuditPaginationAndIsolation(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.FullStubEval{StubEval: testkit.StubEval{
		EvalName: "guardrail-audit-eval",
		Decision: testkit.InsertDecision("architecture", "invariant"),
	}}
	st := newTestStack(t, ":memory:", eval)

	if _, err := st.mem.CommitMemory(ctx, "CGO_ENABLED=0 순수 Go 바이너리 빌드만 허용하며 C 바인딩을 금지한다", "architecture", "project:guard"); err != nil {
		t.Fatalf("CommitMemory: %v", err)
	}

	eval.Violate = true
	hookPayload := []byte(`{"tool_name":"run_command","tool_input":{"command":"CGO_ENABLED=1 go build -ldflags sk-1234567890abcdefghijklmnop"},"cwd":"/tmp/guard"}`)
	if outDeny, _, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", hookPayload, "project:guard"); err != nil || !strings.Contains(outDeny, `"decision":"deny"`) {
		t.Fatalf("expected antigravity-pretool deny, got %q (%v)", outDeny, err)
	}

	eval.Violate = false
	passPayload := []byte(`{"tool_name":"run_command","tool_input":{"command":"CGO_ENABLED=0 go build ./cmd/praxis"},"cwd":"/tmp/guard"}`)
	if outAllow, _, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", passPayload, "project:guard"); err != nil || !strings.Contains(outAllow, `"decision":"allow"`) {
		t.Fatalf("expected antigravity-pretool allow, got %q (%v)", outAllow, err)
	}

	eval.Violate = true
	for i := 1; i <= 11; i++ {
		if vOut, vErr := st.gr.VerifyPlan(ctx, fmt.Sprintf("GUARDRAIL_ONLY_SECRET_MARKER_%d: CGO_ENABLED=1 빌드 전환 시도", i), "project:guard"); vErr != nil || !strings.Contains(vOut, "Violations Detected") {
			t.Fatalf("VerifyPlan %d expected violation, got %q (%v)", i, vOut, vErr)
		}
	}

	page1, err := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: "project:guard", State: "all", Page: 1, PageSize: 10})
	if err != nil || page1.TotalCount != 13 || page1.BlockedCount != 12 || page1.PassCount != 1 || page1.TotalPages != 2 || len(page1.Records) != 10 {
		t.Fatalf("unexpected page 1 metrics: err=%v page=%+v", err, page1)
	}

	page2, err := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: "project:guard", State: "all", Page: 2, PageSize: 10})
	if err != nil || len(page2.Records) != 3 {
		t.Fatalf("expected 3 records on page 2, got %+v (%v)", page2, err)
	}
	oldest := page2.Records[len(page2.Records)-1]
	if oldest.Verdict != domain.GuardrailVerdictRuleViolation || strings.Contains(oldest.PlanSnippet, "sk-123456") || !strings.Contains(oldest.PlanSnippet, "[REDACTED]") {
		t.Fatalf("expected secret redaction and rule_violation on oldest PreToolUse log, got %+v", oldest)
	}

	prePass, err := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: "project:guard", State: "pass", Source: "pretool", Page: 1, PageSize: 10})
	if err != nil || prePass.FilteredCount != 1 || prePass.Records[0].Verdict != domain.GuardrailVerdictPass {
		t.Fatalf("expected 1 pretool pass entry, got %+v (%v)", prePass, err)
	}

	if qOut, err := st.mem.QuerySessionMemory(ctx, "sess-guard-iso", "GUARDRAIL_ONLY_SECRET_MARKER", "", "project:guard", true); err != nil || strings.Contains(qOut, "GUARDRAIL_ONLY_SECRET_MARKER") {
		t.Fatalf("guardrail_logs leaked into QuerySessionMemory: err=%v out=%s", err, qOut)
	}
}

func TestRetentionAndCleanupProgressAndGuardrailLogs(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "retention.db")
	eval := &testkit.FullStubEval{StubEval: testkit.StubEval{Decision: testkit.InsertDecision("architecture", "invariant")}}
	st := newTestStack(t, dbPath, eval)

	if defPol := st.prog.GetRetentionPolicy(ctx); defPol.ProgressDays != 0 || defPol.GuardrailDays != 0 || defPol.GuardrailIncludeBlocked {
		t.Fatalf("expected default forever (0d) retention policy, got: %+v", defPol)
	}

	scope := "project:ret"
	_, _ = st.mem.CommitMemoryFull(ctx, "첫 번째 보관 정책 불변 규칙", "architecture", "storage", "", scope)
	_, _ = st.mem.CommitMemoryFull(ctx, "두 번째 보관 정책 불변 규칙", "architecture", "storage", "", scope)
	oldTrackA, _ := st.prog.RecordProgress(ctx, domain.ProgressInput{Scope: scope, Track: "오래된 작업 트랙 A", Summary: "15일 전 완료된 작업 A"})
	oldTrackB, _ := st.prog.RecordProgress(ctx, domain.ProgressInput{Scope: scope, Track: "오래된 작업 트랙 B", Summary: "15일 전 완료된 작업 B"})
	recentDone, _ := st.prog.RecordProgress(ctx, domain.ProgressInput{Scope: scope, Track: "오늘 완료 트랙", Summary: "방금 완료된 최신 작업"})

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()

	if _, err := rawDB.ExecContext(ctx, `UPDATE project_progress SET created_at = datetime('now', '-15 days'), updated_at = datetime('now', '-15 days') WHERE id != ?`, recentDone.ID); err != nil {
		t.Fatal(err)
	}

	if deletedProg, err := st.prog.CleanupProgressHistory(ctx, scope, 7); err != nil || deletedProg != 3 {
		t.Fatalf("expected 3 old rows deleted, got %d (%v)", deletedProg, err)
	}
	ovAfter, err := st.prog.GetProgressOverviewByTrack(ctx, scope, "", "", "")
	if err != nil || ovAfter.TotalCount != 1 || ovAfter.Records[0].ID != recentDone.ID || ovAfter.Records[0].ID == oldTrackA.ID || ovAfter.Records[0].ID == oldTrackB.ID {
		t.Fatalf("expected only recent record %d preserved, err=%v got %+v", recentDone.ID, err, ovAfter.Records)
	}

	if syncState := st.prog.InspectProgressSync(ctx, scope, ""); syncState.UnlinkedMemoryCount != 0 || !syncState.InSync {
		t.Fatalf("expected watermark to prevent pruned memories from appearing unlinked, got %+v", syncState)
	}
	if syncRes, err := st.prog.SyncProjectProgress(ctx, scope, "", "ko"); err != nil || syncRes.SyncedMemories != 0 {
		t.Fatalf("expected SyncProjectProgress to resurrect 0 pruned memories, got %+v (%v)", syncRes, err)
	}

	if _, err := rawDB.ExecContext(ctx, `INSERT INTO memories (scope, account, category, sub_category, tags, content, confidence, pinned, active) VALUES (?, 'tester', 'architecture', 'storage', '', '새로 추가된 세 번째 규칙', 0.92, 0, 1)`, scope); err != nil {
		t.Fatal(err)
	}
	if syncStateNew := st.prog.InspectProgressSync(ctx, scope, ""); syncStateNew.UnlinkedMemoryCount != 1 {
		t.Fatalf("expected 1 new unlinked memory above watermark, got %+v", syncStateNew)
	}

	oldPassID, _ := st.gr.RecordGuardrailLog(ctx, domain.GuardrailLogInput{Scope: scope, Source: "antigravity-pretool", ToolName: "edit_file", Verdict: domain.GuardrailVerdictPass, RuleCount: 4, PlanSnippet: "old pass log"})
	oldBlockedID, _ := st.gr.RecordGuardrailLog(ctx, domain.GuardrailLogInput{Scope: scope, Source: "antigravity-pretool", ToolName: "run_command", Verdict: domain.GuardrailVerdictRuleViolation, Blocked: true, RuleCount: 4, ViolatedIDs: []int64{1}, PlanSnippet: "old blocked violation"})
	_, _ = st.gr.RecordGuardrailLog(ctx, domain.GuardrailLogInput{Scope: scope, Source: "mcp:verify_plan", ToolName: "verify_plan", Verdict: domain.GuardrailVerdictPass, RuleCount: 4, PlanSnippet: "recent pass log"})
	if _, err := rawDB.ExecContext(ctx, `UPDATE guardrail_logs SET created_at = datetime('now', '-10 days') WHERE id IN (?, ?)`, oldPassID, oldBlockedID); err != nil {
		t.Fatal(err)
	}

	if delGrPass, err := st.gr.CleanupGuardrailLogs(ctx, scope, 7, false); err != nil || delGrPass != 1 {
		t.Fatalf("expected 1 old PASS log deleted, got %d (%v)", delGrPass, err)
	}
	if grAfterPass, err := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: scope, State: "all", Page: 1, PageSize: 10}); err != nil || grAfterPass.TotalCount != 2 || grAfterPass.BlockedCount != 1 || grAfterPass.PassCount != 1 {
		t.Fatalf("expected 1 blocked + 1 recent pass remaining, got %+v (%v)", grAfterPass, err)
	}
	if delGrBlocked, err := st.gr.CleanupGuardrailLogs(ctx, scope, 7, true); err != nil || delGrBlocked != 1 {
		t.Fatalf("expected 1 old blocked log deleted with includeBlocked=true, got %d (%v)", delGrBlocked, err)
	}
	if grFinal, _ := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: scope, State: "all", Page: 1, PageSize: 10}); grFinal.TotalCount != 1 || grFinal.PassCount != 1 || grFinal.BlockedCount != 0 {
		t.Fatalf("expected only recent pass log left, got %+v", grFinal)
	}

	if _, err := rawDB.ExecContext(ctx, `UPDATE project_progress SET created_at = datetime('now', '-8 days'), updated_at = datetime('now', '-8 days') WHERE id = ?`, recentDone.ID); err != nil {
		t.Fatal(err)
	}
	if polSaved, autoDeleted, err := st.prog.SetProgressRetentionDays(ctx, 7); err != nil || polSaved.ProgressDays != 7 || autoDeleted != 1 {
		t.Fatalf("expected SetProgressRetentionDays(7) to auto-delete 1 expired done entry, got pol=%+v deleted=%d err=%v", polSaved, autoDeleted, err)
	}
}
