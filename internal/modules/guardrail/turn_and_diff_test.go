package guardrail

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"praxis/internal/domain"
	"praxis/internal/modules/memory"
	"praxis/internal/testkit"
)

func TestDecodeHookEventAndCodecs(t *testing.T) {
	ev := decodeHookEvent("antigravity-pretool", []byte(`{
		"conversationId": "conv-123",
		"workspacePaths": ["/tmp/ws1"],
		"lastUserInput": "always use strict types",
		"toolCall": {"name": "run_command", "args": {"CommandLine": "rm -rf build"}}
	}`))
	if !ev.Valid || ev.Agent != "antigravity" || ev.Phase != domain.HookPhasePreTool {
		t.Fatalf("unexpected parsed meta: %+v", ev)
	}
	if ev.SessionID != "conv-123" || ev.ToolName != "run_command" || ev.TurnPrompt != "always use strict types" {
		t.Fatalf("unexpected normalized fields: %+v", ev)
	}

	out, code, _ := codecForAgent("claude").FormatDenyPreTool("blocked")
	if code != 2 {
		t.Fatalf("expected claude pretool deny exit code 2, got %d", code)
	}
	var payload map[string]string
	if json.Unmarshal([]byte(out), &payload) != nil || payload["decision"] != "block" {
		t.Fatalf("unexpected claude deny body: %s", out)
	}

	outA, codeA, _ := codecForAgent("antigravity").FormatDenyPreTool("blocked")
	if codeA != 0 || json.Unmarshal([]byte(outA), &payload) != nil || payload["decision"] != "deny" {
		t.Fatalf("unexpected antigravity deny body (code=%d): %s", codeA, outA)
	}

	evFH := decodeHookEvent("freehand-pretool", []byte(`{"event":"pre_bash","session":"fh-99","cwd":"/tmp/ws1","command":"rm -rf build"}`))
	if !evFH.Valid || evFH.Agent != "freehand" || evFH.SessionID != "fh-99" || evFH.ToolName != "bash" || evFH.ToolInput["command"] != "rm -rf build" {
		t.Fatalf("unexpected freehand hook event: %+v", evFH)
	}
	if _, allowCode, _ := codecForAgent("freehand").FormatAllowPreTool(); allowCode != 0 {
		t.Fatalf("expected freehand allow exit code 0, got %d", allowCode)
	}
	if askOut, askCode, _ := codecForAgent("freehand").FormatAskPreTool("confirm drop"); askCode != 1 || !strings.Contains(askOut, "CONFIRMATION REQUIRED") {
		t.Fatalf("expected freehand ask exit code 1 with prompt hint, got %d: %s", askCode, askOut)
	}
	if !isReadOnlyShellCommand(`freehand mcp call praxis commit_memory '{"candidate_facts":["x"]}'`) || !isReadOnlyShellCommand("freehand mcp tools praxis") {
		t.Fatalf("expected freehand mcp tools / praxis call to bypass pre_bash inference")
	}
	if isReadOnlyShellCommand(`freehand mcp call external_srv delete_all '{}'`) {
		t.Fatalf("expected non-praxis freehand mcp call to remain guarded")
	}
}

func newCompactSpyEval(lastTask *string, lastCount *int) *testkit.StubEval {
	return &testkit.StubEval{
		EvalName: "gemini:compact-spy",
		Decision: domain.MutationDecision{
			Category: "architecture", Tier: "rule", Cardinality: "additive",
			IsPermanent: 0.95, Action: "INSERT", Confidence: 0.95,
		},
		ScoreFn: func(_ context.Context, currentTask string, candidates []domain.Fact) ([]domain.ScoredFact, error) {
			*lastTask = currentTask
			*lastCount = len(candidates)
			out := make([]domain.ScoredFact, 0, len(candidates))
			lower := strings.ToLower(currentTask)
			for _, c := range candidates {
				score := 0.2
				if strings.Contains(lower, "sqlite") && strings.Contains(strings.ToLower(c.Content), "sqlite") {
					score = 9.0
				}
				out = append(out, domain.ScoredFact{Fact: c, Score: score, Confidence: 0.95})
			}
			return out, nil
		},
	}
}

func TestClaudePostCompactAndSessionStartCompactAutoRestoresRules(t *testing.T) {
	ctx := context.Background()
	var lastTask string
	var lastCount int
	eval := newCompactSpyEval(&lastTask, &lastCount)
	st := newTestStack(t, ":memory:", eval)

	repo := t.TempDir()
	scope := "project:" + strings.ToLower(filepath.Base(repo))
	if _, err := st.mem.CommitMemory(ctx, "Always enable SQLite WAL mode for concurrent reads", "architecture", scope); err != nil {
		t.Fatal(err)
	}
	if _, err := st.mem.CommitMemory(ctx, "Format SQL migrations with uppercase keywords", "architecture", scope); err != nil {
		t.Fatal(err)
	}

	sid := "claude-compact-sess"
	turn1Payload, _ := json.Marshal(map[string]any{"session_id": sid, "cwd": repo, "prompt": "Configure SQLite persistence"})
	out1, code, err := st.gr.ExecuteHook(ctx, "claude-turn", turn1Payload, repo)
	if err != nil || code != 0 || !strings.Contains(out1, "SQLite WAL mode") || lastCount != 2 {
		t.Fatalf("turn 1 unexpected: code=%d count=%d err=%v out=%q", code, lastCount, err, out1)
	}

	turn2Payload, _ := json.Marshal(map[string]any{"session_id": sid, "cwd": repo, "prompt": "Check SQLite WAL setting again"})
	out2, code, err := st.gr.ExecuteHook(ctx, "claude-turn", turn2Payload, repo)
	if err != nil || code != 0 || out2 != "" || lastCount != 1 {
		t.Fatalf("turn 2 unexpected: code=%d count=%d err=%v out=%q", code, lastCount, err, out2)
	}

	compactPayload, _ := json.Marshal(map[string]any{
		"session_id": sid, "cwd": repo, "hook_event_name": "PostCompact",
		"compact_summary": "Refactored SQLite storage layer and connection pool.",
	})
	if outC, codeC, errC := st.gr.ExecuteHook(ctx, "claude-compact", compactPayload, repo); errC != nil || codeC != 0 || outC != "" {
		t.Fatalf("claude-compact failed: code=%d err=%v out=%q", codeC, errC, outC)
	}

	startCompactPayload, _ := json.Marshal(map[string]any{"session_id": sid, "cwd": repo, "hook_event_name": "SessionStart", "source": "compact"})
	outRestore, codeR, errR := st.gr.ExecuteHook(ctx, "claude-start", startCompactPayload, repo)
	if errR != nil || codeR != 0 || lastCount != 2 {
		t.Fatalf("claude-start after compact unexpected: code=%d count=%d err=%v", codeR, lastCount, errR)
	}
	if !strings.Contains(outRestore, "Post-Compact Restored") || !strings.Contains(outRestore, "SQLite WAL mode") || !strings.Contains(lastTask, "Refactored SQLite storage layer") {
		t.Fatalf("unexpected post-compact output/task: task=%q out=\n%s", lastTask, outRestore)
	}
}

func TestAntigravityTranscriptCheckpointTriggersAutoPostCompactRecovery(t *testing.T) {
	ctx := context.Background()
	var lastTask string
	var lastCount int
	eval := newCompactSpyEval(&lastTask, &lastCount)
	st := newTestStack(t, ":memory:", eval)

	repo := t.TempDir()
	scope := "project:" + strings.ToLower(filepath.Base(repo))
	if _, err := st.mem.CommitMemory(ctx, "Always enable SQLite WAL mode for concurrent reads", "architecture", scope); err != nil {
		t.Fatal(err)
	}

	transcriptPath := filepath.Join(t.TempDir(), "transcript.jsonl")
	initialLine := `{"step_index":0,"source":"USER","type":"USER_INPUT","status":"DONE","content":"hello"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(initialLine), 0o600); err != nil {
		t.Fatal(err)
	}

	sid := "agy-compact-sess"
	startPayload, _ := json.Marshal(map[string]any{"conversationId": sid, "workspacePaths": []string{repo}, "transcriptPath": transcriptPath})
	if _, code, err := st.gr.ExecuteHook(ctx, "antigravity-start", startPayload, repo); err != nil || code != 0 {
		t.Fatalf("antigravity-start failed: code=%d err=%v", code, err)
	}

	turn1, _ := json.Marshal(map[string]any{"conversationId": sid, "workspacePaths": []string{repo}, "transcriptPath": transcriptPath, "lastUserInput": "Inspect sqlite layer"})
	if out1, code1, err1 := st.gr.ExecuteHook(ctx, "antigravity-turn", turn1, repo); err1 != nil || code1 != 0 || !strings.Contains(out1, "SQLite WAL mode") {
		t.Fatalf("expected SQLite rule on turn 1: code=%d err=%v out=%s", code1, err1, out1)
	}

	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"working"}` + "\n")
	_ = f.Close()

	turn2, _ := json.Marshal(map[string]any{"conversationId": sid, "workspacePaths": []string{repo}, "transcriptPath": transcriptPath, "lastUserInput": "Continue implementation"})
	if out2, _, err2 := st.gr.ExecuteHook(ctx, "antigravity-turn", turn2, repo); err2 != nil || out2 != "{}" {
		t.Fatalf("expected '{}' before compaction, got %q (err=%v)", out2, err2)
	}

	ckptLine, _ := json.Marshal(map[string]any{
		"step_index": 12, "source": "SYSTEM", "type": "CHECKPOINT", "status": "DONE",
		"created_at": "2026-11-14T00:15:00Z",
		"content":    "# Resuming from a compaction\n\nYou are continuing work.\n\n# Task Overview\nRefactoring sqlite journal storage and connection setup.",
	})
	f2, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintln(f2, string(ckptLine))
	_ = f2.Close()

	turn3, _ := json.Marshal(map[string]any{"conversationId": sid, "workspacePaths": []string{repo}, "transcriptPath": transcriptPath, "lastUserInput": "Proceed to step 2"})
	out3, code3, err3 := st.gr.ExecuteHook(ctx, "antigravity-turn", turn3, repo)
	if err3 != nil || code3 != 0 || !strings.Contains(out3, "Post-Compact Restored") || !strings.Contains(out3, "SQLite WAL mode") {
		t.Fatalf("expected automatic post-compact restoration in antigravity-turn: code=%d err=%v out=%s", code3, err3, out3)
	}
	if !strings.Contains(lastTask, "Refactoring sqlite journal storage") || !strings.Contains(lastTask, "Proceed to step 2") {
		t.Fatalf("expected query task to combine summary + prompt, got %q", lastTask)
	}

	turn4, _ := json.Marshal(map[string]any{"conversationId": sid, "workspacePaths": []string{repo}, "transcriptPath": transcriptPath, "lastUserInput": "Run checks"})
	if out4, _, err4 := st.gr.ExecuteHook(ctx, "antigravity-turn", turn4, repo); err4 != nil || out4 != "{}" {
		t.Fatalf("expected normal empty delta on subsequent turn after recovery, got %q (err=%v)", out4, err4)
	}

	f3, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	largeToolLine := `{"step_index":13,"source":"MODEL","type":"GENERIC","status":"DONE","content":"` + strings.Repeat("x", 700*1024) + `"}` + "\n"
	_, _ = f3.WriteString(largeToolLine)
	_ = f3.Close()

	turn5, _ := json.Marshal(map[string]any{"conversationId": sid, "workspacePaths": []string{repo}, "transcriptPath": transcriptPath, "lastUserInput": "Next feature"})
	if out5, code5, err5 := st.gr.ExecuteHook(ctx, "antigravity-turn", turn5, repo); err5 != nil || code5 != 0 || out5 != "{}" {
		t.Fatalf("expected large transcript window not to emit artificial context bloat warning, got code=%d err=%v out=%s", code5, err5, out5)
	}

	ckptLine2, _ := json.Marshal(map[string]any{
		"step_index": 25, "source": "SYSTEM", "type": "CHECKPOINT", "status": "DONE",
		"created_at": "2026-11-14T01:15:00Z",
		"content":    "# Task Overview\nCompacted again before large subagent tool output.",
	})
	f4, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintln(f4, string(ckptLine2))
	_, _ = f4.WriteString(`{"step_index":26,"source":"MODEL","type":"GENERIC","status":"DONE","content":"` + strings.Repeat("y", 768*1024) + `"}` + "\n")
	_ = f4.Close()

	turn6, _ := json.Marshal(map[string]any{"conversationId": sid, "workspacePaths": []string{repo}, "transcriptPath": transcriptPath, "lastUserInput": "After second sqlite compact"})
	out6, _, err6 := st.gr.ExecuteHook(ctx, "antigravity-turn", turn6, repo)
	if err6 != nil || !strings.Contains(out6, "Post-Compact Restored") || !strings.Contains(out6, "SQLite WAL mode") {
		t.Fatalf("expected checkpoint followed by >512KB tool output in same turn to still trigger post-compact restoration, got err=%v out=%s", err6, out6)
	}
}

func TestStopDiffChunkingAndContextScaling(t *testing.T) {
	ctx := context.Background()

	var hugeLines, modLines strings.Builder
	hugeLines.WriteString("package app\n")
	for i := 0; i < 150; i++ {
		fmt.Fprintf(&hugeLines, "func step_%03d(v int) int { return v + %d }\n", i, i)
	}
	hugeLines.WriteString("func tail() { _ = \"OVERSIZED_BOTTOM_RULE_BREAK\" }\n")

	modLines.WriteString("package mod\n")
	for i := 0; i < 220; i++ {
		fmt.Fprintf(&modLines, "func fn_%03d(x int) int { return x + %d }\n", i, i)
	}

	type fileSpec struct {
		name, before, after string
	}
	for _, tc := range []struct {
		name          string
		ctxLimit      int
		batchSize     int
		violateSubstr string
		files         []fileSpec
		wantBlocked   bool
		minChunks     int
		maxChunks     int
		wantInPlans   []string
		forbidInPlans []string
	}{
		{
			name:          "multi_file_4kb_tail_violation",
			violateSubstr: "TAIL_VIOLATION_MARKER",
			files: []fileSpec{
				{"a_first.go", "package app\n", "package app\n" + strings.Repeat("func f1(x int) int { return x + 1 }\n", 60)},
				{"b_mid.go", "package app\n", "package app\n" + strings.Repeat("func f2(x int) int { return x + 2 }\n", 60)},
				{"z_last.go", "package app\n", "package app\n" + strings.Repeat("func f3(x int) int { return x + 3 }\n", 55) + "func bad() { _ = \"TAIL_VIOLATION_MARKER\" }\n"},
			},
			wantBlocked: true,
			minChunks:   2,
			wantInPlans: []string{"File: a_first.go", "File: b_mid.go", "File: z_last.go"},
		},
		{
			name:          "whitespace_compaction_and_oversized_file_parts",
			violateSubstr: "OVERSIZED_BOTTOM_RULE_BREAK",
			files: []fileSpec{
				{
					"ws_only.go",
					"package app\n" + strings.Repeat("func keep(a int) int { return a }\n", 120),
					"package app\n\n" + strings.Repeat("  func keep(a int) int { return a }\n\n", 120),
				},
				{"huge.go", "package app\n", hugeLines.String()},
			},
			wantBlocked:   true,
			minChunks:     2,
			wantInPlans:   []string{"File: ws_only.go (whitespace/formatting only)", "File: huge.go (part 1/", "OVERSIZED_BOTTOM_RULE_BREAK"},
			forbidInPlans: []string{"+  func keep(a int)"},
		},
		{
			name:      "unknown_ctx_budget_splits_8kb",
			ctxLimit:  0,
			batchSize: 20,
			files:     []fileSpec{{"mod.go", "package mod\n", modLines.String()}},
			minChunks: 3,
		},
		{
			name:      "large_262k_ctx_budget_single_chunk",
			ctxLimit:  262144,
			batchSize: 20,
			files:     []fileSpec{{"mod.go", "package mod\n", modLines.String()}},
			minChunks: 1,
			maxChunks: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eval := &testkit.StubEval{
				ViolateSubstr: tc.violateSubstr,
				CtxLimit:      tc.ctxLimit,
				BatchSize:     tc.batchSize,
			}
			st := newTestStack(t, ":memory:", eval)
			repo, _ := st.seedRepoRule(t, eval, "Rule for "+tc.name, "convention")

			for _, f := range tc.files {
				p := filepath.Join(repo, f.name)
				if err := os.WriteFile(p, []byte(f.before), 0o600); err != nil {
					t.Fatal(err)
				}
				pre, _ := json.Marshal(map[string]any{"session_id": tc.name, "cwd": repo, "tool_name": "Edit", "tool_input": map[string]any{"file_path": p}})
				if out, code, err := st.gr.ExecuteHook(ctx, "claude-pretool", pre, repo); err != nil || code != 0 || out != "{}" {
					t.Fatalf("pretool %s failed: code=%d out=%q err=%v", f.name, code, out, err)
				}
				if err := os.WriteFile(p, []byte(f.after), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			stopPayload, _ := json.Marshal(map[string]any{"session_id": tc.name, "cwd": repo})
			stopOut, stopCode, err := st.gr.ExecuteHook(ctx, "claude-stop", stopPayload, repo)
			if err != nil || stopCode != 0 {
				t.Fatalf("claude-stop failed: code=%d err=%v", stopCode, err)
			}
			if tc.wantBlocked != strings.Contains(stopOut, `"decision":"block"`) {
				t.Fatalf("wantBlocked=%v, got out=%q", tc.wantBlocked, stopOut)
			}
			plans := eval.Plans()
			if len(plans) < tc.minChunks || (tc.maxChunks > 0 && len(plans) > tc.maxChunks) {
				t.Fatalf("unexpected chunk count %d (want [%d..%d])", len(plans), tc.minChunks, tc.maxChunks)
			}
			joined := strings.Join(plans, "\n")
			for _, w := range tc.wantInPlans {
				if !strings.Contains(joined, w) {
					t.Fatalf("missing %q in evaluated chunks:\n%s", w, joined)
				}
			}
			for _, fb := range tc.forbidInPlans {
				if strings.Contains(joined, fb) {
					t.Fatalf("unexpected %q in evaluated chunks:\n%s", fb, joined)
				}
			}
		})
	}
}

func TestStopDeadlinePartialVerificationFailOpenNoticeAndFailClosed(t *testing.T) {
	setupAndRun := func(t *testing.T, failClosed bool) (string, *testStack, string) {
		t.Helper()
		if failClosed {
			t.Setenv("PRAXIS_GUARDRAIL_FAIL_CLOSED", "1")
		} else {
			t.Setenv("PRAXIS_GUARDRAIL_FAIL_CLOSED", "0")
		}

		eval := &testkit.StubEval{}
		st := newTestStack(t, ":memory:", eval)
		repo, _ := st.seedRepoRule(t, eval, "Keep functions short", "convention")

		for i, name := range []string{"first.go", "second.go"} {
			p := filepath.Join(repo, name)
			_ = os.WriteFile(p, []byte("package app\n"), 0o600)
			pre, _ := json.Marshal(map[string]any{"session_id": "sess-partial", "cwd": repo, "tool_name": "Edit", "tool_input": map[string]any{"file_path": p}})
			_, _, _ = st.gr.ExecuteHook(context.Background(), "claude-pretool", pre, repo)

			var b strings.Builder
			b.WriteString("package app\n")
			for j := 0; j < 110; j++ {
				fmt.Fprintf(&b, "func p%d_%03d() int { return %d }\n", i, j, j)
			}
			_ = os.WriteFile(p, []byte(b.String()), 0o600)
		}

		stopCtx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		stopPayload, _ := json.Marshal(map[string]any{"session_id": "sess-partial", "cwd": repo})
		out, _, err := st.gr.ExecuteHook(stopCtx, "claude-stop", stopPayload, repo)
		if err != nil {
			t.Fatalf("ExecuteHook stop err=%v", err)
		}
		return out, st, repo
	}

	outOpen, stOpen, repoOpen := setupAndRun(t, false)
	if outOpen != "" {
		t.Fatalf("expected fail-open partial Stop to yield cleanly, got %q", outOpen)
	}
	scopeOpen := "project:" + strings.ToLower(filepath.Base(repoOpen))
	pageOpen, err := stOpen.gr.QueryGuardrailLogsPage(context.Background(), domain.GuardrailLogQuery{Scope: scopeOpen, Source: "stop", Page: 1, PageSize: 10})
	if err != nil || pageOpen.TotalCount != 1 || pageOpen.Records[0].Verdict != domain.GuardrailVerdictPartial || pageOpen.Records[0].Blocked || !strings.Contains(pageOpen.Records[0].Details, "second.go") {
		t.Fatalf("expected unblocked partial guardrail log listing second.go, got err=%v page=%+v", err, pageOpen)
	}

	turnNext, _ := json.Marshal(map[string]any{"session_id": "sess-partial", "cwd": repoOpen, "prompt": "continue"})
	if turnOut1, _, _ := stOpen.gr.ExecuteHook(context.Background(), "claude-turn", turnNext, repoOpen); !strings.Contains(turnOut1, "[PRAXIS GUARDRAIL NOTICE]") || !strings.Contains(turnOut1, "second.go") {
		t.Fatalf("expected next turn to receive one-shot partial verification notice, got %q", turnOut1)
	}
	if turnOut2, _, _ := stOpen.gr.ExecuteHook(context.Background(), "claude-turn", turnNext, repoOpen); strings.Contains(turnOut2, "[PRAXIS GUARDRAIL NOTICE]") {
		t.Fatalf("expected partial notice to clear after first delivery, got %q", turnOut2)
	}

	outClosed, stClosed, repoClosed := setupAndRun(t, true)
	if !strings.Contains(outClosed, `"decision":"block"`) || !strings.Contains(outClosed, "second.go") {
		t.Fatalf("expected fail-closed partial Stop to block listing second.go, got %q", outClosed)
	}
	scopeClosed := "project:" + strings.ToLower(filepath.Base(repoClosed))
	pageClosed, err := stClosed.gr.QueryGuardrailLogsPage(context.Background(), domain.GuardrailLogQuery{Scope: scopeClosed, Source: "stop", Page: 1, PageSize: 10})
	if err != nil || pageClosed.TotalCount != 1 || pageClosed.Records[0].Verdict != domain.GuardrailVerdictPartial || !pageClosed.Records[0].Blocked {
		t.Fatalf("expected blocked partial guardrail log under fail-closed, got err=%v page=%+v", err, pageClosed)
	}
}

func TestGitPreCommitEvaluatesAllStagedFilesWithout2KBCap(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.StubEval{ViolateSubstr: "PRECOMMIT_TAIL_FORBIDDEN"}
	st := newTestStack(t, ":memory:", eval)

	repo := testkit.InitGitRepo(t)
	scope := "project:" + strings.ToLower(filepath.Base(repo))
	eval.SetDecision(testkit.InsertDecision("security", "rule"))
	if _, err := st.mem.CommitMemory(ctx, "Never commit PRECOMMIT_TAIL_FORBIDDEN", "security", scope); err != nil {
		t.Fatal(err)
	}
	eval.SetDecision(domain.MutationDecision{Action: "IGNORE"})

	_ = os.WriteFile(filepath.Join(repo, "a_head.go"), []byte("package main\n"+strings.Repeat("func a() int { return 1 }\n", 80)), 0o600)
	_ = os.WriteFile(filepath.Join(repo, "b_mid.go"), []byte("package main\n"+strings.Repeat("func b() int { return 2 }\n", 80)), 0o600)
	_ = os.WriteFile(filepath.Join(repo, "z_tail.go"), []byte("package main\nfunc bad() { _ = \"PRECOMMIT_TAIL_FORBIDDEN\" }\n"), 0o600)
	testkit.RunGit(t, repo, "add", "a_head.go", "b_mid.go", "z_tail.go")

	out, code, err := st.gr.ExecuteHook(ctx, "git-precommit", []byte("{}"), repo)
	if err != nil || code != 1 || !strings.Contains(out, "PRECOMMIT_TAIL_FORBIDDEN") || eval.PlanCount() < 2 {
		t.Fatalf("expected git-precommit to evaluate >=2 staged chunks and block z_tail.go, got code=%d plans=%d out=%q err=%v", code, eval.PlanCount(), out, err)
	}
}

func TestStopBatchEvaluatesMultipleFilesOnceAndIsolatesPreExistingDirtyLines(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.StubEval{}
	st := newTestStack(t, ":memory:", eval)
	repo, scope := st.seedRepoRule(t, eval, "Never call panic() in production handlers", "architecture")

	fileA := filepath.Join(repo, "a.go")
	fileB := filepath.Join(repo, "b.go")
	preExistingA := "package main\nfunc oldLegacy() { panic(\"preexisting-before-turn\") }\nfunc keepMiddle() {}\nfunc okFooter() {}\n"
	if err := os.WriteFile(fileA, []byte(preExistingA), 0o600); err != nil {
		t.Fatal(err)
	}

	turnPayload, _ := json.Marshal(map[string]any{"session_id": "claude-batch-1", "cwd": repo, "prompt": "Update footer in a.go and create b.go"})
	_, _, _ = st.gr.ExecuteHook(ctx, "claude-turn", turnPayload, repo)

	for _, editArgs := range []struct {
		tool  string
		input map[string]any
	}{
		{"Edit", map[string]any{"file_path": fileA, "old_string": "okFooter() {}", "new_string": "okFooter() { panic(\"temp\") }"}},
		{"Edit", map[string]any{"file_path": fileA, "old_string": "okFooter() { panic(\"temp\") }", "new_string": "okFooter() { return }"}},
		{"Write", map[string]any{"file_path": fileB, "content": "package main\nfunc b() {}\n"}},
	} {
		payload, _ := json.Marshal(map[string]any{"session_id": "claude-batch-1", "cwd": repo, "tool_name": editArgs.tool, "tool_input": editArgs.input})
		if out, code, err := st.gr.ExecuteHook(ctx, "claude-pretool", payload, repo); err != nil || code != 0 || out != "{}" {
			t.Fatalf("expected file edit PreToolUse to allow immediately, got code=%d out=%q err=%v", code, out, err)
		}
	}
	if eval.PlanCount() != 0 {
		t.Fatalf("expected 0 VerifyPlan calls during PreToolUse file edits, got %d", eval.PlanCount())
	}

	_ = os.WriteFile(fileA, []byte("package main\nfunc oldLegacy() { panic(\"preexisting-before-turn\") }\nfunc keepMiddle() {}\nfunc okFooter() { return }\n"), 0o600)
	_ = os.WriteFile(fileB, []byte("package main\nfunc b() {}\n"), 0o600)

	stopPayload, _ := json.Marshal(map[string]any{"session_id": "claude-batch-1", "cwd": repo, "stop_hook_active": false})
	if stopOut, stopCode, err := st.gr.ExecuteHook(ctx, "claude-stop", stopPayload, repo); err != nil || stopCode != 0 || stopOut != "" {
		t.Fatalf("expected clean Claude Stop batch to pass silently, got code=%d out=%q err=%v", stopCode, stopOut, err)
	}
	plans := eval.Plans()
	if len(plans) != 1 {
		t.Fatalf("expected exactly 1 VerifyPlan call across 3 edits at Stop, got %d", len(plans))
	}
	plan := plans[0]
	if !strings.Contains(plan, "+ func okFooter() { return }") || !strings.Contains(plan, "+ func b() {}") ||
		strings.Contains(plan, "preexisting-before-turn") || strings.Contains(plan, "panic(\"temp\")") {
		t.Fatalf("unexpected Stop net diff plan:\n%s", plan)
	}

	eval.Violate = true
	turn2, _ := json.Marshal(map[string]any{"session_id": "claude-batch-1", "cwd": repo, "prompt": "Add helper to b.go"})
	_, _, _ = st.gr.ExecuteHook(ctx, "claude-turn", turn2, repo)
	editB, _ := json.Marshal(map[string]any{
		"session_id": "claude-batch-1", "cwd": repo, "tool_name": "Edit",
		"tool_input": map[string]any{"file_path": fileB, "old_string": "func b() {}", "new_string": "func b() { panic(\"bad\") }"},
	})
	_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", editB, repo)
	_ = os.WriteFile(fileB, []byte("package main\nfunc b() { panic(\"bad\") }\n"), 0o600)

	if blockOut, blockCode, err := st.gr.ExecuteHook(ctx, "claude-stop", stopPayload, repo); err != nil || blockCode != 0 || !strings.Contains(blockOut, `"decision":"block"`) || !strings.Contains(blockOut, "Never call panic()") {
		t.Fatalf("expected Claude Stop to return decision=block with reason, got code=%d out=%q err=%v", blockCode, blockOut, err)
	}

	if page, err := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: scope, Source: "stop", Page: 1, PageSize: 10}); err != nil || page.TotalCount != 2 || len(page.Records) != 2 {
		t.Fatalf("expected 2 stop logs in audit query, got err=%v page=%+v", err, page)
	}
}

func TestStopGuardsAndNoOpEditsSkipLooping(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.StubEval{Violate: true}
	st := newTestStack(t, ":memory:", eval)
	repo, _ := st.seedRepoRule(t, eval, "Always return wrapped errors", "architecture")

	target := filepath.Join(repo, "svc.go")
	_ = os.WriteFile(target, []byte("package svc\nfunc run() {}\n"), 0o600)
	editPayload := fmt.Sprintf(`{"conversationId":"conv-stop-guards","workspacePaths":[%q],"lastUserInput":"Refactor svc","toolCall":{"name":"edit_file","args":{"Path":%q,"Replacement":"bad"}}}`,
		repo, target)

	_, _, _ = st.gr.ExecuteHook(ctx, "antigravity-pretool", []byte(editPayload), "")
	noOpStop := fmt.Sprintf(`{"conversationId":"conv-stop-guards","workspacePaths":[%q],"terminationReason":"NO_TOOL_CALL"}`, repo)
	if out, code, _ := st.gr.ExecuteHook(ctx, "antigravity-stop", []byte(noOpStop), ""); code != 0 || out != `{}` || eval.PlanCount() != 0 {
		t.Fatalf("expected unchanged disk file at Stop to skip VerifyPlan, got code=%d calls=%d out=%s", code, eval.PlanCount(), out)
	}

	_, _, _ = st.gr.ExecuteHook(ctx, "antigravity-pretool", []byte(editPayload), "")
	_ = os.WriteFile(target, []byte("package svc\nfunc run() { println(1) }\n"), 0o600)
	canceledStop := fmt.Sprintf(`{"conversationId":"conv-stop-guards","workspacePaths":[%q],"terminationReason":"USER_CANCELED"}`, repo)
	if out, code, _ := st.gr.ExecuteHook(ctx, "antigravity-stop", []byte(canceledStop), ""); code != 0 || out != `{}` || eval.PlanCount() != 0 {
		t.Fatalf("expected USER_CANCELED Stop to skip evaluation and yield, got code=%d calls=%d out=%s", code, eval.PlanCount(), out)
	}
	if out, code, _ := st.gr.ExecuteHook(ctx, "antigravity-stop", []byte(noOpStop), ""); code != 0 || out != `{}` || eval.PlanCount() != 0 {
		t.Fatalf("expected cleared pending edits after USER_CANCELED, got code=%d calls=%d out=%s", code, eval.PlanCount(), out)
	}

	_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", []byte(fmt.Sprintf(`{"session_id":"conv-stop-guards","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q}}`, repo, target)), repo)
	_ = os.WriteFile(target, []byte("package svc\nfunc run() { println(2) }\n"), 0o600)
	activeStop := fmt.Sprintf(`{"session_id":"conv-stop-guards","cwd":%q,"stop_hook_active":true}`, repo)
	if cOut, cCode, _ := st.gr.ExecuteHook(ctx, "claude-stop", []byte(activeStop), repo); cCode != 0 || cOut != "" || eval.PlanCount() != 0 {
		t.Fatalf("expected stop_hook_active=true to bypass re-blocking, got code=%d calls=%d out=%q", cCode, eval.PlanCount(), cOut)
	}
}

func TestStopReverifiesContinuationAndCatchesNewViolations(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.StubEval{ViolateSubstr: "BAD_CALL"}
	st := newTestStack(t, ":memory:", eval)
	repo, scope := st.seedRepoRule(t, eval, "Never invoke BAD_CALL in handlers", "architecture")

	fileA := filepath.Join(repo, "a.go")
	fileB := filepath.Join(repo, "b.go")
	_ = os.WriteFile(fileA, []byte("package app\nfunc a() {}\n"), 0o600)
	_ = os.WriteFile(fileB, []byte("package app\nfunc b() {}\n"), 0o600)

	turnStart, _ := json.Marshal(map[string]any{"session_id": "sess-reverify", "cwd": repo, "prompt": "update a and b"})
	_, _, _ = st.gr.ExecuteHook(ctx, "claude-turn", turnStart, repo)

	for _, f := range []string{fileA, fileB} {
		pre, _ := json.Marshal(map[string]any{"session_id": "sess-reverify", "cwd": repo, "tool_name": "Edit", "tool_input": map[string]any{"file_path": f}})
		_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", pre, repo)
	}
	_ = os.WriteFile(fileA, []byte("package app\nfunc a() { BAD_CALL() }\n"), 0o600)
	_ = os.WriteFile(fileB, []byte("package app\nfunc b() { ok() }\n"), 0o600)

	stop1, _ := json.Marshal(map[string]any{"session_id": "sess-reverify", "cwd": repo, "stop_hook_active": false})
	if out1, _, _ := st.gr.ExecuteHook(ctx, "claude-stop", stop1, repo); !strings.Contains(out1, `"decision":"block"`) {
		t.Fatalf("expected Stop #1 to block BAD_CALL in a.go, got %q", out1)
	}

	for _, f := range []string{fileA, fileB} {
		pre, _ := json.Marshal(map[string]any{"session_id": "sess-reverify", "cwd": repo, "tool_name": "Edit", "tool_input": map[string]any{"file_path": f}})
		_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", pre, repo)
	}
	_ = os.WriteFile(fileA, []byte("package app\nfunc a() { fixed() }\n"), 0o600)
	_ = os.WriteFile(fileB, []byte("package app\nfunc b() { BAD_CALL() }\n"), 0o600)

	stopCont, _ := json.Marshal(map[string]any{"session_id": "sess-reverify", "cwd": repo, "stop_hook_active": true})
	if out2, _, _ := st.gr.ExecuteHook(ctx, "claude-stop", stopCont, repo); !strings.Contains(out2, `"decision":"block"`) {
		t.Fatalf("expected Stop #2 continuation to re-verify and catch new BAD_CALL in b.go, got %q", out2)
	}

	_ = os.WriteFile(fileB, []byte("package app\nfunc b() { ok() }\n"), 0o600)
	if out3, _, _ := st.gr.ExecuteHook(ctx, "claude-stop", stopCont, repo); out3 != "" {
		t.Fatalf("expected Stop #3 after full fix to pass cleanly, got %q", out3)
	}
	page, err := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: scope, Source: "stop", Page: 1, PageSize: 10})
	if err != nil || page.TotalCount != 3 || page.BlockedCount != 2 || page.PassCount != 1 {
		t.Fatalf("expected 3 Stop log entries (2 blocks + 1 pass), got err=%v page=%+v", err, page)
	}
	if eval.PlanCount() != 5 {
		t.Fatalf("expected 5 VerifyPlan calls (2x Phase1+2 on blocks + 1x clean Phase1), got %d", eval.PlanCount())
	}
}

func TestStopReverifyCapYieldsAndWarnsNextTurn(t *testing.T) {
	ctx := context.Background()
	eval := &testkit.StubEval{ViolateSubstr: "PERSISTENT_VIOLATION"}
	st := newTestStack(t, ":memory:", eval)
	repo, scope := st.seedRepoRule(t, eval, "Never use PERSISTENT_VIOLATION", "architecture")

	target := filepath.Join(repo, "loop.go")
	_ = os.WriteFile(target, []byte("package app\nfunc f() {}\n"), 0o600)
	pre, _ := json.Marshal(map[string]any{"session_id": "sess-cap", "cwd": repo, "tool_name": "Edit", "tool_input": map[string]any{"file_path": target}})
	_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", pre, repo)
	_ = os.WriteFile(target, []byte("package app\nfunc f() { PERSISTENT_VIOLATION() }\n"), 0o600)

	stopInit, _ := json.Marshal(map[string]any{"session_id": "sess-cap", "cwd": repo, "stop_hook_active": false})
	stopCont, _ := json.Marshal(map[string]any{"session_id": "sess-cap", "cwd": repo, "stop_hook_active": true})

	if out1, _, _ := st.gr.ExecuteHook(ctx, "claude-stop", stopInit, repo); !strings.Contains(out1, `"decision":"block"`) {
		t.Fatalf("expected Stop #1 block, got %q", out1)
	}
	if out2, _, _ := st.gr.ExecuteHook(ctx, "claude-stop", stopCont, repo); !strings.Contains(out2, `"decision":"block"`) {
		t.Fatalf("expected Stop #2 block, got %q", out2)
	}
	if out3, _, _ := st.gr.ExecuteHook(ctx, "claude-stop", stopCont, repo); out3 != "" {
		t.Fatalf("expected Stop #3 at retry cap to yield cleanly, got %q", out3)
	}

	page, err := st.gr.QueryGuardrailLogsPage(ctx, domain.GuardrailLogQuery{Scope: scope, Source: "stop", Page: 1, PageSize: 10})
	if err != nil || page.TotalCount != 3 || page.Records[0].Blocked || !strings.Contains(page.Records[0].Details, "retry cap reached") {
		t.Fatalf("expected 3 stop logs with final cap-yield record Blocked=false, got err=%v page=%+v", err, page)
	}

	nextTurn, _ := json.Marshal(map[string]any{"session_id": "sess-cap", "cwd": repo, "prompt": "next task"})
	if turnOut, _, _ := st.gr.ExecuteHook(ctx, "claude-turn", nextTurn, repo); !strings.Contains(turnOut, "[PRAXIS GUARDRAIL NOTICE]") || !strings.Contains(turnOut, "PERSISTENT_VIOLATION") {
		t.Fatalf("expected next turn to receive unresolved Stop retry cap warning, got %q", turnOut)
	}
}

func TestStopMultiRepoCleanupScopeGroupingDedupAndFilePinpoint(t *testing.T) {
	ctx := context.Background()

	t.Run("non_git_sibling_subpaths_group_by_root_and_skip_decommissioned_dir", func(t *testing.T) {
		eval := &testkit.StubEval{ViolateSubstr: "Removed:"}
		st := newTestStack(t, ":memory:", eval)
		eval.SetDecision(testkit.InsertDecision("testing", "rule"))
		if _, err := st.mem.CommitMemory(ctx, "Never delete tests to bypass verification", "testing", "global"); err != nil {
			t.Fatal(err)
		}
		eval.SetDecision(domain.MutationDecision{Action: "IGNORE"})

		parent := t.TempDir()
		wsSkill := filepath.Join(parent, "ignite-skill")
		protoSrv := filepath.Join(parent, "outgame-server")
		if err := os.MkdirAll(wsSkill, 0o755); err != nil {
			t.Fatal(err)
		}
		specFile := filepath.Join(protoSrv, "test", "contract", "proto.spec.ts")
		rpcFile := filepath.Join(protoSrv, "src", "shared", "rpc", "sync.ts")
		_ = os.MkdirAll(filepath.Dir(specFile), 0o755)
		_ = os.MkdirAll(filepath.Dir(rpcFile), 0o755)
		_ = os.WriteFile(specFile, []byte("describe('proto', () => {})\n"), 0o600)
		_ = os.WriteFile(rpcFile, []byte("export const sync = 1;\n"), 0o600)

		for _, f := range []string{specFile, rpcFile} {
			pre, _ := json.Marshal(map[string]any{
				"conversationId": "sess-decomm",
				"workspacePaths": []string{wsSkill},
				"toolCall":       map[string]any{"name": "edit_file", "args": map[string]any{"Path": f}},
			})
			_, _, _ = st.gr.ExecuteHook(ctx, "antigravity-pretool", pre, wsSkill)
		}

		edits, err := st.gr.loadPendingTurnEdits(ctx, "sess-decomm")
		if err != nil || len(edits) != 2 {
			t.Fatalf("expected 2 pending edits, got len=%d err=%v", len(edits), err)
		}
		for _, e := range edits {
			if e.Scope != "project:outgame-server" {
				t.Fatalf("expected non-git sibling subpaths grouped under project:outgame-server, got %q for %s", e.Scope, e.FilePath)
			}
		}

		if err := os.RemoveAll(protoSrv); err != nil {
			t.Fatal(err)
		}
		stopPayload, _ := json.Marshal(map[string]any{"conversationId": "sess-decomm", "workspacePaths": []string{wsSkill}, "terminationReason": "NO_TOOL_CALL"})
		if out, code, err := st.gr.ExecuteHook(ctx, "antigravity-stop", stopPayload, wsSkill); err != nil || code != 0 || out != "{}" {
			t.Fatalf("expected decommissioned root directory to pass without false deletion block, got code=%d out=%s err=%v", code, out, err)
		}

		explicitPre, _ := json.Marshal(map[string]any{
			"session_id": "sess-explicit-scope", "scope": "project:custom-explicit", "cwd": wsSkill,
			"tool_name": "Edit", "tool_input": map[string]any{"file_path": filepath.Join(wsSkill, "sub", "item.ts")},
		})
		_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", explicitPre, wsSkill)
		if expEdits, err := st.gr.loadPendingTurnEdits(ctx, "sess-explicit-scope"); err != nil || len(expEdits) != 1 || expEdits[0].Scope != "project:custom-explicit" {
			t.Fatalf("expected explicit ev.Scope preserved for non-Git file edit, got %+v (err=%v)", expEdits, err)
		}
	})

	t.Run("new_turn_wipes_cross_scope_zombie_edits_and_pinpoints_capped_files", func(t *testing.T) {
		eval := &testkit.StubEval{ViolateSubstr: "FORBIDDEN_GLOBAL_CALL"}
		st := newTestStack(t, ":memory:", eval)
		eval.SetDecision(testkit.InsertDecision("testing", "rule"))
		if _, err := st.mem.CommitMemory(ctx, "Never call FORBIDDEN_GLOBAL_CALL", "testing", "global"); err != nil {
			t.Fatal(err)
		}
		eval.SetDecision(domain.MutationDecision{Action: "IGNORE"})

		parent := t.TempDir()
		repoZombie := filepath.Join(parent, "zombie-repo")
		repoClean := filepath.Join(parent, "clean-srv")
		repoA := filepath.Join(parent, "alpha-srv")
		repoB := filepath.Join(parent, "beta-srv")
		for _, d := range []string{repoZombie, repoClean, repoA, repoB} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		zombieFile := filepath.Join(repoZombie, "stale.go")
		_ = os.WriteFile(zombieFile, []byte("package z\n"), 0o600)
		preZombie, _ := json.Marshal(map[string]any{"session_id": "sess-multi", "cwd": repoA, "tool_name": "Edit", "tool_input": map[string]any{"file_path": zombieFile}})
		_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", preZombie, repoA)
		_ = os.WriteFile(zombieFile, []byte("package z\nfunc z() { FORBIDDEN_GLOBAL_CALL() }\n"), 0o600)

		turn2, _ := json.Marshal(map[string]any{"session_id": "sess-multi", "cwd": repoA, "prompt": "Implement multi-repo feature"})
		_, _, _ = st.gr.ExecuteHook(ctx, "claude-turn", turn2, repoA)

		cleanFile := filepath.Join(repoClean, "clean.go")
		_ = os.WriteFile(cleanFile, []byte("package c\n"), 0o600)
		preClean, _ := json.Marshal(map[string]any{"session_id": "sess-multi", "cwd": repoA, "tool_name": "Edit", "tool_input": map[string]any{"file_path": cleanFile}})
		_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", preClean, repoA)
		_ = os.WriteFile(cleanFile, []byte("package c\nfunc ok() int { return 42 }\n"), 0o600)

		for i := 1; i <= 9; i++ {
			f := filepath.Join(repoA, fmt.Sprintf("bad_%02d.go", i))
			_ = os.WriteFile(f, []byte("package a\n"), 0o600)
			pre, _ := json.Marshal(map[string]any{"session_id": "sess-multi", "cwd": repoA, "tool_name": "Edit", "tool_input": map[string]any{"file_path": f}})
			_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", pre, repoA)
			_ = os.WriteFile(f, []byte("package a\nfunc bad() { FORBIDDEN_GLOBAL_CALL() }\n"), 0o600)
		}

		fB := filepath.Join(repoB, "bad_beta.go")
		_ = os.WriteFile(fB, []byte("package b\n"), 0o600)
		preB, _ := json.Marshal(map[string]any{"session_id": "sess-multi", "cwd": repoA, "tool_name": "Edit", "tool_input": map[string]any{"file_path": fB}})
		_, _, _ = st.gr.ExecuteHook(ctx, "claude-pretool", preB, repoA)
		_ = os.WriteFile(fB, []byte("package b\nfunc badB() { FORBIDDEN_GLOBAL_CALL() }\n"), 0o600)

		stop2, _ := json.Marshal(map[string]any{"session_id": "sess-multi", "cwd": repoA})
		stopOut, stopCode, err := st.gr.ExecuteHook(ctx, "claude-stop", stop2, repoA)
		if err != nil || stopCode != 0 {
			t.Fatalf("unexpected stop error: code=%d err=%v", stopCode, err)
		}
		if strings.Contains(stopOut, "zombie-repo") || strings.Contains(stopOut, "stale.go") || strings.Contains(stopOut, "clean-srv") || strings.Contains(stopOut, "clean.go") {
			t.Fatalf("expected zombie-repo and clean-srv excluded from Touched files, got:\n%s", stopOut)
		}
		if cnt := strings.Count(stopOut, "Never call FORBIDDEN_GLOBAL_CALL"); cnt != 1 {
			t.Fatalf("expected global rule violation deduplicated to 1 line across scopes, got %d in:\n%s", cnt, stopOut)
		}
		if !strings.Contains(stopOut, "alpha-srv/bad_01.go") || !strings.Contains(stopOut, "(+2 more)") {
			t.Fatalf("expected repo-prefixed violating files capped at 8 with (+2 more), got:\n%s", stopOut)
		}
	})

	t.Run("external_mcp_edit_and_midturn_fastpath_coexist_without_contention", func(t *testing.T) {
		eval := &testkit.StubEval{ViolateSubstr: "FORBIDDEN_MCP_CALL"}
		st := newTestStack(t, ":memory:", eval)
		eval.SetDecision(testkit.InsertDecision("architecture", "rule"))
		if _, err := st.mem.CommitMemory(ctx, "Never call FORBIDDEN_MCP_CALL", "architecture", "global"); err != nil {
			t.Fatal(err)
		}
		activeRules, err := st.mem.LoadActiveFacts(ctx, "global", "global", "")
		if err != nil || len(activeRules) == 0 {
			t.Fatalf("expected committed global rule, got len=%d err=%v", len(activeRules), err)
		}
		ruleID := activeRules[0].ID
		eval.SetDecision(domain.MutationDecision{Action: "IGNORE"})

		repo := testkit.InitGitRepo(t)
		preDirty := filepath.Join(repo, "pre_dirty.go")
		callerFile := filepath.Join(repo, "caller.go")
		_ = os.WriteFile(preDirty, []byte("package m\n"), 0o600)
		_ = testkit.WriteAndCommit(t, repo, "caller.go", "package m\nfunc run() {}\n", "seed")

		_ = os.WriteFile(preDirty, []byte("package m\nfunc old() { FORBIDDEN_MCP_CALL() }\n"), 0o600)

		startReq, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}})
		_, _, _ = st.gr.ExecuteHook(ctx, "antigravity-start", startReq, repo)

		turn0, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}, "lastUserInput": "Refactor symbol safely", "invocationNum": 0})
		_, _, _ = st.gr.ExecuteHook(ctx, "antigravity-turn", turn0, repo)

		turn1, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}, "lastUserInput": "Refactor symbol safely", "invocationNum": 1})
		if out1, _, err := st.gr.ExecuteHook(ctx, "antigravity-turn", turn1, repo); err != nil || out1 != "{}" {
			t.Fatalf("expected mid-turn invocationNum=1 fast-path '{}', got %q err=%v", out1, err)
		}
		pinned := true
		if err := st.mem.UpdateMemoryFull(ctx, ruleID, "", "", nil, "Never call FORBIDDEN_MCP_CALL anywhere", &pinned); err != nil {
			t.Fatal(err)
		}
		turn2, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}, "lastUserInput": "Refactor symbol safely", "invocationNum": 2})
		if out2, _, err := st.gr.ExecuteHook(ctx, "antigravity-turn", turn2, repo); err != nil || !strings.Contains(out2, "Updated #") {
			t.Fatalf("expected mid-turn rule update to invalidate fast-path and deliver delta, got %q err=%v", out2, err)
		}

		repoScope := "project:" + strings.ToLower(filepath.Base(repo))
		if _, err := st.mem.CommitMemoryFull(ctx, "Sync i18n keys in both locales", "convention", "ui", "", repoScope, memory.CommitOptions{
			Paths:        []string{"internal/ui/**"},
			UserApproved: true,
		}); err != nil {
			t.Fatal(err)
		}
		turnNoPath, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}, "lastUserInput": "Refactor symbol safely", "invocationNum": 3})
		if outNP, _, err := st.gr.ExecuteHook(ctx, "antigravity-turn", turnNoPath, repo); err != nil || strings.Contains(outNP, "Sync i18n keys") {
			t.Fatalf("expected path-scoped rule to stay unloaded before touching internal/ui/**, got %q err=%v", outNP, err)
		}
		uiFile := filepath.Join(repo, "internal", "ui", "i18n.go")
		readUI, _ := json.Marshal(map[string]any{
			"conversationId": "conv-mcp", "workspacePaths": []string{repo},
			"toolCall": map[string]any{"name": "read_file", "args": map[string]any{"Path": uiFile}},
		})
		if out, _, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", readUI, repo); err != nil || out != `{"decision":"allow"}` {
			t.Fatalf("expected read_file pretool allow, got %q err=%v", out, err)
		}
		turnWithPath, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}, "lastUserInput": "Refactor symbol safely", "invocationNum": 4})
		if outWP, _, err := st.gr.ExecuteHook(ctx, "antigravity-turn", turnWithPath, repo); err != nil || !strings.Contains(outWP, "Sync i18n keys") || strings.Contains(outWP, "(paths:") {
			t.Fatalf("expected Antigravity next PreInvocation turn to JIT-inject compact path-scoped rule, got %q err=%v", outWP, err)
		}
		turnAfterPath, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}, "lastUserInput": "Refactor symbol safely", "invocationNum": 5})
		if outAP, _, err := st.gr.ExecuteHook(ctx, "antigravity-turn", turnAfterPath, repo); err != nil || outAP != "{}" {
			t.Fatalf("expected subsequent step after JIT path injection to fast-path '{}', got %q err=%v", outAP, err)
		}
		claudeReadUI, _ := json.Marshal(map[string]any{
			"session_id": "claude-jit-path", "cwd": repo, "tool_name": "Read",
			"tool_input": map[string]any{"file_path": uiFile},
		})
		if outClaude, _, err := st.gr.ExecuteHook(ctx, "claude-pretool", claudeReadUI, repo); err != nil || !strings.Contains(outClaude, "Sync i18n keys") {
			t.Fatalf("expected Claude PreToolUse to JIT-inject path-scoped rule on first read, got %q err=%v", outClaude, err)
		}

		readMCP, _ := json.Marshal(map[string]any{
			"conversationId": "conv-mcp", "workspacePaths": []string{repo},
			"toolCall": map[string]any{"name": "call_mcp_tool", "args": map[string]any{"ServerName": "gortex", "ToolName": "search", "Arguments": map[string]any{"query": "FORBIDDEN_MCP_CALL"}}},
		})
		if out, code, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", readMCP, repo); err != nil || code != 0 || out != `{"decision":"allow"}` || eval.PlanCount() != 0 {
			t.Fatalf("expected read-only MCP tool to pass with 0 VerifyPlan calls, got code=%d out=%q plans=%d err=%v", code, out, eval.PlanCount(), err)
		}

		memDenyMCP, _ := json.Marshal(map[string]any{
			"conversationId": "conv-mcp", "workspacePaths": []string{repo},
			"toolCall": map[string]any{"name": "call_mcp_tool", "args": map[string]any{"ServerName": "gortex", "ToolName": "remember", "Arguments": map[string]any{"operation": "memory", "arguments": map[string]any{"body": "rule"}}}},
		})
		if out, _, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", memDenyMCP, repo); err != nil || !strings.Contains(out, `"decision":"deny"`) || !strings.Contains(out, "[PRAXIS SSOT]") {
			t.Fatalf("expected external durable remember to deny with SSOT redirect, got out=%q err=%v", out, err)
		}
		noteAllowMCP, _ := json.Marshal(map[string]any{
			"conversationId": "conv-mcp", "workspacePaths": []string{repo},
			"toolCall": map[string]any{"name": "call_mcp_tool", "args": map[string]any{"ServerName": "gortex", "ToolName": "remember", "Arguments": map[string]any{"operation": "note", "arguments": map[string]any{"body": "scratch"}}}},
		})
		if out, _, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", noteAllowMCP, repo); err != nil || out != `{"decision":"allow"}` {
			t.Fatalf("expected session scratchpad remember(note) to pass, got out=%q err=%v", out, err)
		}
		cliRead, _ := json.Marshal(map[string]any{
			"conversationId": "conv-mcp", "workspacePaths": []string{repo},
			"toolCall": map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "gortex call search --arg operation=symbols --arg query=run"}},
		})
		if out, _, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", cliRead, repo); err != nil || out != `{"decision":"allow"}` || eval.PlanCount() != 0 {
			t.Fatalf("expected read-only gortex CLI call to pass with 0 VerifyPlan calls, got out=%q plans=%d err=%v", out, eval.PlanCount(), err)
		}

		refMCP, _ := json.Marshal(map[string]any{
			"conversationId": "conv-mcp", "workspacePaths": []string{repo},
			"toolCall": map[string]any{"name": "call_mcp_tool", "args": map[string]any{"ServerName": "gortex", "ToolName": "refactor", "Arguments": map[string]any{"operation": "rename", "symbol": "run", "new_name": "FORBIDDEN_MCP_CALL"}}},
		})
		if out, code, err := st.gr.ExecuteHook(ctx, "antigravity-pretool", refMCP, repo); err != nil || code != 0 || out != `{"decision":"allow"}` {
			t.Fatalf("expected MCP refactor pretool allow, got code=%d out=%q err=%v", code, out, err)
		}
		_ = os.WriteFile(callerFile, []byte("package m\nfunc FORBIDDEN_MCP_CALL() {}\n"), 0o600)

		stopReq, _ := json.Marshal(map[string]any{"conversationId": "conv-mcp", "workspacePaths": []string{repo}})
		stopOut, stopCode, err := st.gr.ExecuteHook(ctx, "antigravity-stop", stopReq, repo)
		if err != nil || stopCode != 0 || !strings.Contains(stopOut, `"decision":"continue"`) || !strings.Contains(stopOut, "caller.go") || strings.Contains(stopOut, "pre_dirty.go") {
			t.Fatalf("expected Stop hook to catch MCP refactor violation in caller.go while ignoring pre_dirty.go, got code=%d out=%q err=%v", stopCode, stopOut, err)
		}
	})
}
