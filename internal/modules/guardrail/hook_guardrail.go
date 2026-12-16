package guardrail

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"praxis/internal/domain"
	"praxis/internal/infra/git"
	"praxis/internal/modules/memory"
)

func (s *Service) evaluateGuardrailViolations(ctx context.Context, plan string, ev NormalizedHookEvent, scope string, minProb float64) (int, []domain.PlanViolation, error) {
	res := s.evaluateGuardrailPlanChunks(ctx, func(budget int) []diffPlanChunk {
		return packPlainTextChunks(plan, budget)
	}, ev, scope, minProb, false)
	return res.RuleCount, res.Blocking, res.VerifyErr
}

func (s *Service) rememberRepo(ctx context.Context, scope, repoDir string) {
	if repoDir == "" {
		return
	}
	if s.prog != nil {
		s.prog.RememberRepoPath(ctx, scope, repoDir)
	}
	if s.mem != nil {
		s.mem.RememberRepoPath(ctx, scope, repoDir)
	}
}

func (s *Service) collectJITSubScopeContext(ctx context.Context, ev NormalizedHookEvent, target hookWorkspaceTarget, sid string, newlyAdded []string, hasNewPaths bool) string {
	if ev.Phase != domain.HookPhasePreTool || ev.Agent != "claude" || (len(newlyAdded) == 0 && !hasNewPaths) || s.mem == nil {
		return ""
	}
	layers := target.Layers
	if len(layers) == 0 {
		layers = []domain.ScopeLayer{{Scope: target.Scope, RepoDir: target.RepoDir}}
	}
	loadOpts := memory.ChainLoadOptions{
		Layers:         layers,
		IncludeGlobal:  true,
		FilterPaths:    true,
		ActiveRelPaths: target.ActiveRelPaths,
	}
	hasUnsentPaths := s.mem.HasUnsentPathScopedFacts(ctx, sid, loadOpts)
	if len(newlyAdded) == 0 && !hasUnsentPaths {
		return ""
	}
	engineReady, _ := s.CheckEngineReadiness(ctx)
	task := ""
	if engineReady {
		task = domain.FirstNonEmpty(ev.Prompt, s.mem.ActiveTurnInput(ctx, ev.SessionID, target.Scope))
		if task == "" && hasUnsentPaths {
			task = ev.TargetPath
		}
	}
	qOut, err := s.mem.QuerySessionMemoryChain(ctx, sid, task, "", loadOpts, false)
	if err != nil {
		return ""
	}
	qOut = strings.TrimSpace(qOut)
	if qOut == "" ||
		strings.HasPrefix(qOut, "No new memories") ||
		strings.HasPrefix(qOut, "No active") ||
		strings.HasPrefix(qOut, "No relevant memories") {
		return ""
	}
	return formatContextBody(false, false, []hookWorkspaceTarget{target}, []string{qOut})
}

func (s *Service) runGuardrailHook(ctx context.Context, ev NormalizedHookEvent, codec AgentCodec, target hookWorkspaceTarget, sid string) (string, int, error) {
	scope := target.Scope
	repoDir := target.RepoDir
	rootDir := target.RootDir
	layers := target.Layers
	if len(layers) == 0 {
		layers = []domain.ScopeLayer{{Scope: scope, Role: "target", RepoDir: repoDir}}
	}

	var newlyAddedScopes []string
	hasNewPaths := false
	for _, l := range layers {
		s.rememberRepo(ctx, l.Scope, l.RepoDir)
		_ = s.EnsureRepoPreCommitHook(ctx, sid, l.Scope, l.RepoDir, false)
		if s.rp != nil && strings.HasPrefix(l.Scope, "project:") {
			_, _ = s.rp.SyncTurnNotice(ctx, l.Scope, l.RepoDir)
		}
	}
	if ev.Phase == domain.HookPhasePreTool && ev.SessionID != "" && s.mem != nil && !domain.IsServerMode(ctx) {
		touchedLayers := make([]domain.ScopeLayer, len(layers))
		for i, l := range layers {
			rl := l.Role
			if rl == "" || rl == "target" {
				rl = "touched"
			}
			touchedLayers[i] = domain.ScopeLayer{Scope: l.Scope, Role: rl, RepoDir: l.RepoDir}
		}
		newlyAddedScopes = s.mem.RecordSessionWorkspaceLayers(ctx, ev.SessionID, touchedLayers, false)
		hasNewPaths = s.mem.RecordSessionActivePaths(ctx, ev.SessionID, target.ActiveRelPaths)
		target.ActiveRelPaths = mergeActiveRelPaths(target.ActiveRelPaths, s.mem.LoadSessionActivePaths(ctx, ev.SessionID))
	}

	plan := extractPlanFromEvent(ev)
	if ev.Phase == domain.HookPhasePreTool && ev.SessionID != "" {
		s.mem.TouchTurnSession(ctx, ev.SessionID, scope)
	}
	var stagedSections []fileDiffSection
	if plan == "" && ev.Phase == domain.HookPhasePreCommit {
		if ev.ClientCtx != nil && len(ev.ClientCtx.StagedDiffs) > 0 {
			stagedSections = make([]fileDiffSection, 0, len(ev.ClientCtx.StagedDiffs))
			for _, sf := range ev.ClientCtx.StagedDiffs {
				stagedSections = append(stagedSections, fileDiffSection{Label: sf.Label, Body: sf.Body})
				if sf.Label != "" {
					ev.TargetPaths = append(ev.TargetPaths, sf.Label)
				}
			}
		} else if repoDir != "" {
			if stagedFiles, err := git.StagedDiffFiles(ctx, repoDir); err == nil && len(stagedFiles) > 0 {
				stagedSections = make([]fileDiffSection, 0, len(stagedFiles))
				for _, sf := range stagedFiles {
					ev.TargetPaths = append(ev.TargetPaths, filepath.Join(repoDir, filepath.FromSlash(sf.Path)))
					if sf.Binary || sf.Body == "(whitespace/formatting only)" {
						stagedSections = append(stagedSections, fileDiffSection{
							Label: sf.Path,
							Body:  fmt.Sprintf("File: %s %s", sf.Path, sf.Body),
						})
						continue
					}
					stagedSections = append(stagedSections, fileDiffSection{
						Label: sf.Path,
						Body:  fmt.Sprintf("File: %s\n%s", sf.Path, sf.Body),
					})
				}
			}
		}
	}
	if plan == "" && len(stagedSections) == 0 {
		return codec.FormatAllowPreToolWithContext(s.collectJITSubScopeContext(ctx, ev, target, sid, newlyAddedScopes, hasNewPaths))
	}
	hookStart := time.Now()
	toolName := ev.ToolName

	if ev.Phase == domain.HookPhasePreTool && (domain.IsExternalDurableMemoryWrite(toolName, ev.ToolInput) || domain.HasShellDurableMemoryWrite(ev.ToolInput)) {
		msg := "[PRAXIS SSOT] Store durable rules, invariants, and decisions in Praxis via commit_memory, manage_memory, or team_rules so guardrails enforce them across agents. (Session scratchpad 'note', 'risk_ack', and 'suppress_finding' remain allowed.)"
		_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
			Scope:       scope,
			Source:      ev.Mode,
			ToolName:    toolName,
			Verdict:     domain.GuardrailVerdictRuleViolation,
			Blocked:     true,
			PlanSnippet: plan,
			Details:     msg,
			ElapsedMs:   domain.ElapsedMsSince(hookStart),
		})
		return codec.FormatDenyPreTool(msg)
	}

	if gateReason, gateIDs := s.checkTurnPreMutateGate(ctx, ev, scope); gateReason != "" {
		gateSnippet := plan
		if gateSnippet == "" && len(stagedSections) > 0 {
			gateSnippet = stagedSections[0].Body
		}
		_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
			Scope:       scope,
			Source:      ev.Mode,
			ToolName:    toolName,
			Verdict:     domain.GuardrailVerdictPreMutateGate,
			Blocked:     true,
			ViolatedIDs: gateIDs,
			PlanSnippet: gateSnippet,
			Details:     gateReason,
			ElapsedMs:   domain.ElapsedMsSince(hookStart),
		})
		return codec.FormatDenyPreTool(gateReason)
	}

	if ev.Phase == domain.HookPhasePreTool && strings.TrimSpace(ev.Raw.ProposedPlan) == "" && domain.IsFileEditTool(toolName) {
		if ev.ClientCtx == nil || !ev.ClientCtx.RemoteManagedEdit {
			s.recordPendingTurnEdits(ctx, sid, scope, repoDir, domain.FirstNonEmpty(rootDir, repoDir), toolName, ev, plan)
		}
		return codec.FormatAllowPreToolWithContext(s.collectJITSubScopeContext(ctx, ev, target, sid, newlyAddedScopes, hasNewPaths))
	}

	var (
		candidateCount int
		blocking       []domain.PlanViolation
		verifyErr      error
		logSnippet     = plan
	)
	if len(stagedSections) > 0 {
		res := s.evaluateGuardrailPlanChunks(ctx, func(budget int) []diffPlanChunk {
			return packDiffChunks(func(idx, total int, labels []string) string {
				if total <= 1 {
					return "Git staged commit diff:\n"
				}
				return fmt.Sprintf("Git staged commit diff (part %d/%d — %s):\n", idx+1, total, strings.Join(labels, ", "))
			}, stagedSections, budget)
		}, ev, scope, 0.80, false)
		candidateCount, blocking, verifyErr = res.RuleCount, res.Blocking, res.VerifyErr
		logSnippet = res.CombinedSnippet
	} else {
		candidateCount, blocking, verifyErr = s.evaluateGuardrailViolations(ctx, plan, ev, scope, 0.80)
	}
	if verifyErr == nil && ev.Phase == domain.HookPhasePreTool && allViolationsRequireConfirmOnly(blocking) {
		vIDs, vDetails := formatViolationDetails(blocking)
		_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
			Scope:       scope,
			IsPrivate:   hasPrivateViolation(ctx, blocking),
			Source:      ev.Mode,
			ToolName:    toolName,
			Verdict:     domain.GuardrailVerdictAskConfirm,
			Blocked:     false,
			RuleCount:   candidateCount,
			ViolatedIDs: vIDs,
			PlanSnippet: logSnippet,
			Details:     vDetails,
			ElapsedMs:   domain.ElapsedMsSince(hookStart),
		})
		var sb strings.Builder
		sb.WriteString("[PRAXIS CONFIRMATION REQUIRED] Action requires user confirmation under active rules:\n")
		for _, v := range blocking {
			fmt.Fprintf(&sb, "- [%s / %s %s] %s\n", v.Scope, v.Category, formatViolationRef(v.Fact), v.Content)
		}
		return codec.FormatAskPreTool(strings.TrimSpace(sb.String()))
	}
	if blocked := s.recordVerifyOutcomeLog(ctx, scope, ev.Mode, toolName, candidateCount, logSnippet, blocking, verifyErr, domain.ElapsedMsSince(hookStart)); !blocked {
		if ev.Phase == domain.HookPhasePreTool && repoDir != "" && domain.HasShellRepoMutation(ev.ToolInput) {
			if ev.ClientCtx == nil || !ev.ClientCtx.RemoteManagedEdit {
				s.recordPendingTurnEdits(ctx, sid, scope, repoDir, domain.FirstNonEmpty(rootDir, repoDir), toolName, ev, plan)
			}
		}
		return codec.FormatAllowPreToolWithContext(s.collectJITSubScopeContext(ctx, ev, target, sid, newlyAddedScopes, hasNewPaths))
	}
	if verifyErr != nil {
		return codec.FormatDenyPreTool("guardrail verification failed under fail-closed policy")
	}

	var sb strings.Builder
	sb.WriteString("[PRAXIS GUARDRAIL BLOCKED] Proposed action violates active project rules:\n")
	for _, v := range blocking {
		fmt.Fprintf(&sb, "- [%s / %s %s] %s (violation prob: %.0f%%)\n",
			v.Scope, v.Category, formatViolationRef(v.Fact), v.Content, v.Probability*100)
	}
	sb.WriteString("Adjust the action to comply, or—if superseding this rule is genuinely better—ask the user for explicit approval before updating/forgetting the rule (never self-revoke without consent).")
	return codec.FormatDenyPreTool(strings.TrimSpace(sb.String()))
}

func allViolationsRequireConfirmOnly(violations []domain.PlanViolation) bool {
	if len(violations) == 0 {
		return false
	}
	for _, v := range violations {
		if !v.RequiresConfirm {
			return false
		}
	}
	return true
}

func (s *Service) recordVerifyOutcomeLog(ctx context.Context, scope, source, toolName string, ruleCount int, planSnippet string, blocking []domain.PlanViolation, verifyErr error, elapsedMs float64) bool {
	if verifyErr != nil {
		failClosed := os.Getenv("PRAXIS_GUARDRAIL_FAIL_CLOSED") == "1"
		_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
			Scope:       scope,
			Source:      source,
			ToolName:    toolName,
			Verdict:     domain.GuardrailVerdictError,
			Blocked:     failClosed,
			RuleCount:   ruleCount,
			PlanSnippet: planSnippet,
			Details:     verifyErr.Error(),
			ElapsedMs:   elapsedMs,
		})
		return failClosed
	}
	if len(blocking) == 0 {
		if ruleCount > 0 {
			_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
				Scope:       scope,
				Source:      source,
				ToolName:    toolName,
				Verdict:     domain.GuardrailVerdictPass,
				Blocked:     false,
				RuleCount:   ruleCount,
				PlanSnippet: planSnippet,
				ElapsedMs:   elapsedMs,
			})
		}
		return false
	}
	vIDs, vDetails := formatViolationDetails(blocking)
	_, _ = s.RecordGuardrailLog(ctx, domain.GuardrailLogInput{
		Scope:       scope,
		IsPrivate:   hasPrivateViolation(ctx, blocking),
		Source:      source,
		ToolName:    toolName,
		Verdict:     domain.GuardrailVerdictRuleViolation,
		Blocked:     true,
		RuleCount:   ruleCount,
		ViolatedIDs: vIDs,
		PlanSnippet: planSnippet,
		Details:     vDetails,
		ElapsedMs:   elapsedMs,
	})
	return true
}
