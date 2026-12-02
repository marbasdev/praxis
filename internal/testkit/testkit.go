package testkit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"praxis/internal/domain"
	"praxis/internal/infra/git"
)

func InsertDecision(category, tier string) domain.MutationDecision {
	if category == "" {
		category = "architecture"
	}
	if tier == "" {
		tier = "rule"
	}
	glob := 0.30
	if tier == "invariant" {
		glob = 0.92
	}
	return domain.MutationDecision{
		Category:          category,
		Tier:              tier,
		IsPermanent:       0.92,
		IsGlobalInvariant: glob,
		Action:            "INSERT",
		Confidence:        0.95,
	}
}

type StubEval struct {
	EvalName      string
	DefaultScore  float64
	CtxLimit      int
	BatchSize     int
	Decision      domain.MutationDecision
	Scored        []domain.ScoredFact
	Violations    []domain.PlanViolation
	Violate       bool
	ViolateSubstr string

	ScoreFn  func(ctx context.Context, currentTask string, facts []domain.Fact) ([]domain.ScoredFact, error)
	MutateFn func(ctx context.Context, scope, candidate string, existing []domain.Fact) (domain.MutationDecision, error)
	VerifyFn func(ctx context.Context, proposedPlan string, rules []domain.Fact) ([]domain.PlanViolation, error)

	mu                sync.Mutex
	scoreCalls        int
	capturedPlans     []string
	lastFacts         []domain.Fact
	lastVerifiedRules []domain.Fact
}

func (s *StubEval) Name() string {
	if s != nil && s.EvalName != "" {
		return s.EvalName
	}
	return "stub"
}

func (s *StubEval) InputTokenLimit(_ context.Context) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.CtxLimit
}

func (s *StubEval) RuleBatchSize() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.BatchSize
}

func (s *StubEval) Configure(fn func(*StubEval)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *StubEval) SetDecision(dec domain.MutationDecision) {
	s.mu.Lock()
	s.Decision = dec
	s.mu.Unlock()
}

func (s *StubEval) ScoreCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scoreCalls
}

func (s *StubEval) ResetScoreCalls() {
	s.mu.Lock()
	s.scoreCalls = 0
	s.mu.Unlock()
}

func (s *StubEval) Plans() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.capturedPlans...)
}

func (s *StubEval) PlanCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.capturedPlans)
}

func (s *StubEval) ResetPlans() {
	s.mu.Lock()
	s.capturedPlans = nil
	s.mu.Unlock()
}

func (s *StubEval) LastMutationFacts() []domain.Fact {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Fact(nil), s.lastFacts...)
}

func (s *StubEval) LastVerifiedRules() []domain.Fact {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Fact(nil), s.lastVerifiedRules...)
}

func (s *StubEval) ScoreRelevance(ctx context.Context, currentTask string, facts []domain.Fact) ([]domain.ScoredFact, error) {
	s.mu.Lock()
	s.scoreCalls++
	fn := s.ScoreFn
	preset := append([]domain.ScoredFact(nil), s.Scored...)
	defScore := s.DefaultScore
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, currentTask, facts)
	}
	if preset != nil {
		return preset, nil
	}
	if defScore == 0 {
		defScore = 4.5
	}
	out := make([]domain.ScoredFact, len(facts))
	for i, f := range facts {
		out[i] = domain.ScoredFact{Fact: f, Score: defScore, Confidence: 0.95}
	}
	return out, nil
}

func (s *StubEval) EvaluateMutation(ctx context.Context, scope, candidate string, existing []domain.Fact) (domain.MutationDecision, error) {
	s.mu.Lock()
	s.lastFacts = append([]domain.Fact(nil), existing...)
	fn := s.MutateFn
	dec := s.Decision
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, scope, candidate, existing)
	}
	if dec.Action == "" {
		return InsertDecision("architecture", "invariant"), nil
	}
	return dec, nil
}

func (s *StubEval) VerifyPlan(ctx context.Context, proposedPlan string, rules []domain.Fact) ([]domain.PlanViolation, error) {
	s.mu.Lock()
	s.capturedPlans = append(s.capturedPlans, proposedPlan)
	s.lastVerifiedRules = append([]domain.Fact(nil), rules...)
	fn := s.VerifyFn
	viols := append([]domain.PlanViolation(nil), s.Violations...)
	violate := s.Violate
	substr := s.ViolateSubstr
	s.mu.Unlock()

	if fn != nil {
		return fn(ctx, proposedPlan, rules)
	}
	if len(viols) > 0 {
		return viols, nil
	}
	if substr != "" && strings.Contains(proposedPlan, substr) && len(rules) > 0 {
		return []domain.PlanViolation{{Fact: rules[0], Probability: 0.95, Confidence: 0.93}}, nil
	}
	if violate && len(rules) > 0 {
		return []domain.PlanViolation{{Fact: rules[0], Probability: 0.94, Confidence: 0.92}}, nil
	}
	return nil, nil
}

type FullStubEval struct {
	StubEval
	CommitsFn    func(ctx context.Context, scope, lang string, commits []domain.GitCommitBrief) ([]domain.CommitProgressItem, error)
	MilestonesFn func(ctx context.Context, scope, lang string, commits []domain.GitCommitBrief) ([]domain.GitMilestoneSummary, error)
	DraftFn      func(ctx context.Context, scope, rawRuleText, sourceCat, sourceSub string, outline []domain.RuleOutlineEntry) (domain.RulePlacementProposal, error)
	RedundancyFn func(ctx context.Context, scope string, teamRules []domain.TeamRule, localFacts []domain.Fact) ([]domain.RuleDuplicateSuggestion, error)
	RefineFn     func(ctx context.Context, scope string, items []domain.GuardrailRuleFriction) ([]domain.GuardrailRuleRefinement, error)
}

func (f *FullStubEval) ConfigureFull(fn func(*FullStubEval)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *FullStubEval) ConsolidateFacts(_ context.Context, _, _ string, facts []domain.Fact) (string, error) {
	if len(facts) > 0 {
		return facts[0].Content, nil
	}
	return "", nil
}

func (f *FullStubEval) SuggestConsolidations(_ context.Context, _ string, facts []domain.Fact) ([]domain.ConsolidationProposal, error) {
	if len(facts) < 2 {
		return nil, nil
	}
	return []domain.ConsolidationProposal{{
		SourceIDs:     []int64{facts[0].ID, facts[1].ID},
		Category:      facts[0].Category,
		MergedContent: "통합된 카테고리 규칙 요약",
		Reason:        "동일 카테고리 중복 통합",
	}}, nil
}

func (f *FullStubEval) CalibrateConfidence(_ context.Context, _ string, facts []domain.Fact) (map[int64]float64, error) {
	out := make(map[int64]float64, len(facts))
	for _, item := range facts {
		out[item.ID] = 0.90
	}
	return out, nil
}

func (f *FullStubEval) SummarizeCommitProgress(ctx context.Context, scope, lang string, commits []domain.GitCommitBrief) ([]domain.CommitProgressItem, error) {
	f.mu.Lock()
	fn := f.CommitsFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, scope, lang, commits)
	}
	out := make([]domain.CommitProgressItem, 0, len(commits))
	for _, c := range commits {
		out = append(out, domain.CommitProgressItem{
			SHA:         c.SHA,
			Category:    "architecture",
			SubCategory: "dashboard",
			Summary:     "대시보드 진행상황 동기화 구현: " + c.Subject,
		})
	}
	return out, nil
}

func (f *FullStubEval) SummarizeCommitMilestones(ctx context.Context, scope, lang string, commits []domain.GitCommitBrief) ([]domain.GitMilestoneSummary, error) {
	f.mu.Lock()
	fn := f.MilestonesFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, scope, lang, commits)
	}
	if len(commits) == 0 {
		return nil, nil
	}
	shas := make([]string, len(commits))
	for i, c := range commits {
		shas[i] = c.SHA
	}
	return []domain.GitMilestoneSummary{{
		Track:      "Architecture",
		Category:   "architecture",
		Date:       commits[len(commits)-1].Date,
		Summary:    commits[0].Subject,
		CommitSHAs: shas,
	}}, nil
}

func (f *FullStubEval) SuggestTaxonomyRebalance(_ context.Context, _ string, facts []domain.Fact) ([]domain.TaxonomyRebalanceItem, error) {
	var out []domain.TaxonomyRebalanceItem
	for _, item := range facts {
		if item.SubCategory == "" {
			out = append(out, domain.TaxonomyRebalanceItem{
				ID:             item.ID,
				NewCategory:    item.Category,
				NewSubCategory: "observability",
				Reason:         "미분류 항목 의미 기반 세부 분류 배정",
			})
		}
	}
	return out, nil
}

func (f *FullStubEval) DraftRulePackProposal(ctx context.Context, scope, rawRuleText, sourceCat, sourceSub string, outline []domain.RuleOutlineEntry) (domain.RulePlacementProposal, error) {
	f.mu.Lock()
	fn := f.DraftFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, scope, rawRuleText, sourceCat, sourceSub, outline)
	}
	cat := domain.FirstNonEmpty(sourceCat, "convention")
	title := strings.TrimSpace(rawRuleText)
	return domain.RulePlacementProposal{
		RuleKey:     domain.ComputeRuleKey(cat, title),
		Category:    cat,
		SubCategory: sourceSub,
		Pinned:      true,
		Title:       title,
	}, nil
}

func (f *FullStubEval) FindRedundantLocalMemories(ctx context.Context, scope string, teamRules []domain.TeamRule, localFacts []domain.Fact) ([]domain.RuleDuplicateSuggestion, error) {
	f.mu.Lock()
	fn := f.RedundancyFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, scope, teamRules, localFacts)
	}
	return nil, nil
}

func (f *FullStubEval) SuggestGuardrailRefinements(ctx context.Context, scope string, items []domain.GuardrailRuleFriction) ([]domain.GuardrailRuleRefinement, error) {
	f.mu.Lock()
	fn := f.RefineFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, scope, items)
	}
	out := make([]domain.GuardrailRuleRefinement, 0, len(items))
	for _, it := range items {
		out = append(out, domain.GuardrailRuleRefinement{
			ID:              it.Rule.ID,
			Scope:           it.Rule.Scope,
			Category:        it.Rule.Category,
			SubCategory:     it.Rule.SubCategory,
			Pinned:          it.Rule.Pinned,
			HitCount:        it.HitCount,
			OriginalContent: it.Rule.Content,
			RefinedContent:  it.Rule.Content + " — refined via dashboard",
			Reason:          "clarify alternative",
			SampleSnippets:  it.Snippets,
		})
	}
	return out, nil
}

func RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git.Run(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(out)
}

func WriteAndCommit(t *testing.T, dir, rel, body, msg string) string {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	RunGit(t, dir, "add", ".")
	RunGit(t, dir, "commit", "-m", msg)
	return RunGit(t, dir, "rev-parse", "--short=12", "HEAD")
}

func InitGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	RunGit(t, dir, "init")
	RunGit(t, dir, "config", "user.name", "Test User")
	RunGit(t, dir, "config", "user.email", "test@example.com")
	WriteAndCommit(t, dir, "README.md", "# Test\n", "init")
	return dir
}

func InitOriginAndTwoClones(t *testing.T) (originDir, devADir, devBDir string) {
	t.Helper()
	tmp := t.TempDir()
	originDir = filepath.Join(tmp, "origin.git")
	devADir = filepath.Join(tmp, "repo-a")
	devBDir = filepath.Join(tmp, "repo-b")

	RunGit(t, tmp, "init", "--bare", "--initial-branch=main", originDir)
	RunGit(t, tmp, "clone", originDir, devADir)
	RunGit(t, devADir, "config", "user.name", "Alice Dev")
	RunGit(t, devADir, "config", "user.email", "alice@example.com")
	WriteAndCommit(t, devADir, "README.md", "# Demo\n", "initial")
	RunGit(t, devADir, "branch", "-M", "main")
	RunGit(t, devADir, "push", "-u", "origin", "main")

	RunGit(t, tmp, "clone", originDir, devBDir)
	RunGit(t, devBDir, "config", "user.name", "Bob Dev")
	RunGit(t, devBDir, "config", "user.email", "bob@example.com")
	return originDir, devADir, devBDir
}

func BuildBinary(t *testing.T, repoRoot, version string) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "praxis")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	args := []string{"build", "-o", binPath, "./cmd/praxis"}
	if version != "" {
		args = []string{"build", "-ldflags=-X main.version=" + version, "-o", binPath, "./cmd/praxis"}
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build praxis (%s) failed: %v\n%s", version, err, string(out))
	}
	return binPath
}
