package guardrail

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"praxis/internal/domain"
	"praxis/internal/inference/router"
	"praxis/internal/infra/eventbus"
	"praxis/internal/modules/memory"
	"praxis/internal/modules/progress"
)

type RulePack interface {
	LoadExtraFacts(ctx context.Context, scopeA, scopeB, category string) ([]domain.Fact, error)
	SyncTurnNotice(ctx context.Context, rawScope, repoDir string) (string, error)
}

type Service struct {
	mem                *memory.Service
	prog               *progress.Service
	rp                 RulePack
	db                 *sql.DB
	dbPath             string
	router             *router.Router
	bus                *eventbus.Bus
	lastRetentionSweep atomic.Int64
	preCommitChecked   sync.Map
}

func New(mem *memory.Service, prog *progress.Service) *Service {
	var (
		db     *sql.DB
		dbPath string
		rtr    *router.Router
		bus    *eventbus.Bus
	)
	if mem != nil {
		db = mem.DB()
		dbPath = mem.DBPath()
		rtr = mem.Router()
		bus = mem.Bus()
	}
	if bus == nil {
		bus = eventbus.New()
	}
	return &Service{
		mem:    mem,
		prog:   prog,
		db:     db,
		dbPath: dbPath,
		router: rtr,
		bus:    bus,
	}
}

func (s *Service) AttachRulePack(rp RulePack) {
	if s != nil {
		s.rp = rp
	}
}

func (s *Service) CheckEngineReadiness(ctx context.Context) (bool, string) {
	if s == nil || s.router == nil {
		return false, "no inference engine configured"
	}
	return s.router.CheckReadiness(ctx)
}

func (s *Service) notifyGuardrailsChange() {
	if s != nil && s.bus != nil {
		s.bus.Publish("guardrails")
	}
}

func filterEnforceableRules(loaded []domain.Fact) []domain.Fact {
	var rules []domain.Fact
	for _, r := range loaded {
		if r.Category == "preference" && !r.Pinned {
			continue
		}
		rules = append(rules, r)
	}
	return rules
}

func filterAndSortViolations(violations []domain.PlanViolation, minProb float64) []domain.PlanViolation {
	var filtered []domain.PlanViolation
	for _, v := range violations {
		if minProb <= 0 || v.Probability >= minProb {
			filtered = append(filtered, v)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Fact.IsTeam() != filtered[j].Fact.IsTeam() {
			return filtered[i].Fact.IsTeam()
		}
		if filtered[i].Probability != filtered[j].Probability {
			return filtered[i].Probability > filtered[j].Probability
		}
		return filtered[i].ID < filtered[j].ID
	})
	return filtered
}

func (s *Service) loadEnforceableFactsForEvent(ctx context.Context, ev NormalizedHookEvent, rawScope string) ([]domain.Fact, error) {
	scA := domain.NormalizeScope(rawScope)
	var layers []domain.ScopeLayer
	var activeRelPaths map[string][]string
	filterPaths := false

	if ev.ClientCtx != nil && len(ev.ClientCtx.TargetScopeLayers) > 0 {
		layers = ev.ClientCtx.TargetScopeLayers
		activeRelPaths = ev.ClientCtx.ActiveRelPaths
		filterPaths = len(activeRelPaths) > 0
	} else {
		layers = s.mem.ExpandProjectScopeChain(ctx, scA, "")
		if len(ev.TargetPaths) > 0 || strings.TrimSpace(ev.Cwd) != "" {
			activeRelPaths = computeActiveRelPaths(layers, ev.Cwd, ev.TargetPaths, "")
			filterPaths = true
		}
	}

	hasProject := strings.HasPrefix(scA, "project:")
	for _, l := range layers {
		if strings.HasPrefix(domain.NormalizeScope(l.Scope), "project:") {
			hasProject = true
			break
		}
	}
	loaded, orderedScopes, err := s.mem.LoadActiveFactsForChain(ctx, memory.ChainLoadOptions{
		Layers:          layers,
		IncludeGlobal:   hasProject,
		IncludePersonal: hasProject && s.mem.IncludePersonalInProject(ctx),
		FilterPaths:     filterPaths,
		ActiveRelPaths:  activeRelPaths,
	})
	if err != nil {
		return nil, err
	}
	if s.rp != nil {
		seenTeam := make(map[string]bool)
		for _, f := range loaded {
			if f.IsTeam() {
				seenTeam[f.Scope+"|"+f.RuleKey] = true
			}
		}
		expandedScopes, aliasToBase := s.mem.ExpandScopesWithAliases(ctx, orderedScopes)
		var extra []domain.Fact
		var rerr error
		if mp, ok := s.rp.(interface {
			LoadExtraFactsForScopes(context.Context, []string, string) ([]domain.Fact, error)
		}); ok {
			extra, rerr = mp.LoadExtraFactsForScopes(ctx, expandedScopes, "")
		} else if len(expandedScopes) > 0 {
			sc2 := expandedScopes[0]
			if len(expandedScopes) > 1 {
				sc2 = expandedScopes[len(expandedScopes)-1]
			}
			extra, rerr = s.rp.LoadExtraFacts(ctx, expandedScopes[0], sc2, "")
		}
		if rerr != nil {
			return nil, rerr
		}
		var missingTeam []domain.Fact
		for _, f := range extra {
			key := f.Scope + "|" + f.RuleKey
			if seenTeam[key] {
				continue
			}
			if filterPaths && len(f.Paths) > 0 {
				fsc := domain.NormalizeScope(f.Scope)
				base := aliasToBase[fsc]
				var rels []string
				if base != "" {
					rels = append(rels, activeRelPaths[base]...)
				}
				if base != fsc {
					rels = append(rels, activeRelPaths[fsc]...)
				}
				if !domain.MatchPathGlobs(f.Paths, rels) {
					continue
				}
			}
			seenTeam[key] = true
			missingTeam = append(missingTeam, f)
		}
		if len(missingTeam) > 0 {
			loaded = append(missingTeam, loaded...)
			domain.SortFactsByScopeChain(loaded, expandedScopes)
		}
	}
	return filterEnforceableRules(loaded), nil
}

func hasPrivateViolation(ctx context.Context, violations []domain.PlanViolation) bool {
	for _, v := range violations {
		if domain.IsUserPrivateScope(ctx, v.Scope) {
			return true
		}
	}
	return false
}

func formatViolationRef(f domain.Fact) string {
	if f.IsTeam() {
		return "TEAM"
	}
	return fmt.Sprintf("#%d", f.ID)
}

func (s *Service) EvaluatePlanViolations(ctx context.Context, proposedPlan, rawScope string, minProb float64) (string, int, []domain.PlanViolation, error) {
	scA := domain.NormalizeScope(rawScope)
	res := s.evaluateGuardrailPlanChunks(ctx, func(budget int) []diffPlanChunk {
		return packPlainTextChunks(proposedPlan, budget)
	}, NormalizedHookEvent{}, rawScope, minProb, false)
	if res.VerifyErr != nil {
		return scA, res.RuleCount, nil, res.VerifyErr
	}
	return scA, res.RuleCount, res.Blocking, nil
}

func (s *Service) VerifyPlan(ctx context.Context, proposedPlan string, scope ...string) (string, error) {
	rawScope := ""
	if len(scope) > 0 {
		rawScope = scope[0]
	}
	t0 := time.Now()
	scA, ruleCount, violations, err := s.EvaluatePlanViolations(ctx, proposedPlan, rawScope, 0)
	if err != nil {
		return "", err
	}
	if ruleCount == 0 {
		return fmt.Sprintf("PASS: No active rules in scope [%s] to verify against.", scA), nil
	}
	elapsedMs := domain.ElapsedMsSince(t0)
	src := domain.VerifySourceFromContext(ctx)
	if len(violations) == 0 {
		_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
			Scope:       scA,
			Source:      src,
			ToolName:    "verify_plan",
			Verdict:     domain.GuardrailVerdictPass,
			Blocked:     false,
			RuleCount:   ruleCount,
			PlanSnippet: proposedPlan,
			ElapsedMs:   elapsedMs,
		})
		return "PASS: Proposed plan complies with all active memories.", nil
	}
	vIDs, vDetails := formatViolationDetails(violations)
	_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
		Scope:       scA,
		IsPrivate:   hasPrivateViolation(ctx, violations),
		Source:      src,
		ToolName:    "verify_plan",
		Verdict:     domain.GuardrailVerdictPlanViolation,
		Blocked:     true,
		RuleCount:   ruleCount,
		ViolatedIDs: vIDs,
		PlanSnippet: proposedPlan,
		Details:     vDetails,
		ElapsedMs:   elapsedMs,
	})
	var sb strings.Builder
	sb.WriteString("**Plan Memory Violations Detected:**\n")
	for _, v := range violations {
		fmt.Fprintf(&sb, "- **[%s / %s %s]** %s *(violation prob: %.0f%%, conf: %.2f)*\n",
			v.Scope, v.Category, formatViolationRef(v.Fact), v.Content, v.Probability*100, v.Confidence)
	}
	return sb.String(), nil
}
