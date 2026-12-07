package guardrail

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"praxis/internal/domain"
	"praxis/internal/infra/git"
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
		return
	}
	if s.mem != nil {
		s.mem.RememberRepoPath(ctx, scope, repoDir)
	}
}

func (s *Service) runGuardrailHook(ctx context.Context, ev NormalizedHookEvent, codec AgentCodec, scope, repoDir, rootDir, sid string) (string, int, error) {
	s.rememberRepo(ctx, scope, repoDir)
	_ = s.EnsureRepoPreCommitHook(ctx, sid, scope, repoDir, false)
	if s.rp != nil && strings.HasPrefix(scope, "project:") {
		_, _ = s.rp.SyncTurnNotice(ctx, scope, repoDir)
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
			}
		} else if repoDir != "" {
			if stagedFiles, err := git.StagedDiffFiles(ctx, repoDir); err == nil && len(stagedFiles) > 0 {
				stagedSections = make([]fileDiffSection, 0, len(stagedFiles))
				for _, sf := range stagedFiles {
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
		return codec.FormatAllowPreTool()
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
		return codec.FormatAllowPreTool()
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
		return codec.FormatAllowPreTool()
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
