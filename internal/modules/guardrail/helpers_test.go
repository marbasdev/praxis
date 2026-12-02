package guardrail

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"praxis/internal/domain"
	"praxis/internal/modules/memory"
	"praxis/internal/modules/progress"
	"praxis/internal/testkit"
)

type testStack struct {
	mem  *memory.Service
	prog *progress.Service
	gr   *Service
}

func newTestStack(t *testing.T, dbPath string, eval domain.Evaluator) *testStack {
	t.Helper()
	if dbPath == "" {
		dbPath = ":memory:"
	}
	mem, err := memory.Open(dbPath, eval)
	if err != nil {
		t.Fatalf("memory.Open(%q): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	prog := progress.New(mem)
	gr := New(mem, prog)
	return &testStack{mem: mem, prog: prog, gr: gr}
}

func (s *testStack) seedRepoRule(t *testing.T, eval *testkit.StubEval, rule, cat string) (string, string) {
	t.Helper()
	repo := t.TempDir()
	scope := "project:" + strings.ToLower(filepath.Base(repo))
	eval.SetDecision(testkit.InsertDecision(cat, "rule"))
	if _, err := s.mem.CommitMemory(context.Background(), rule, cat, scope); err != nil {
		t.Fatalf("seedRepoRule: %v", err)
	}
	eval.SetDecision(domain.MutationDecision{Action: "IGNORE"})
	return repo, scope
}
