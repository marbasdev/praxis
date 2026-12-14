package guardrail

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"praxis/internal/domain"
)

type hookToolCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type hookPayload struct {
	SessionID      string         `json:"session_id"`
	Session        string         `json:"session"`
	ConversationID string         `json:"conversation_id"`
	AgentID        string         `json:"agent_id"`
	AgentIDCamel   string         `json:"agentId"`
	SubagentType   string         `json:"subagent_type"`
	AgentType      string         `json:"agent_type"`
	Account        string         `json:"account"`
	Cwd            string         `json:"cwd"`
	Workspace      string         `json:"workspace"`
	Scope          string         `json:"scope"`
	HookEventName  string         `json:"hook_event_name"`
	Source         string         `json:"source"`
	CompactSummary string         `json:"compact_summary"`
	TranscriptPath string         `json:"transcript_path"`
	Prompt         string         `json:"prompt"`
	UserPrompt     string         `json:"user_prompt"`
	Message        string         `json:"message"`
	ToolName       string         `json:"tool_name"`
	Tool           string         `json:"tool"`
	Command        string         `json:"command"`
	ProposedPlan   string         `json:"proposed_plan"`
	ToolInput      map[string]any `json:"tool_input"`
	Input          map[string]any `json:"input"`

	ConversationIDCamel string        `json:"conversationId"`
	TranscriptPathCamel string        `json:"transcriptPath"`
	WorkspacePaths      []string      `json:"workspacePaths"`
	LastUserInput       string        `json:"lastUserInput"`
	InvocationNum       int           `json:"invocationNum"`
	ToolCall            *hookToolCall `json:"toolCall"`
	FullyIdle           *bool         `json:"fullyIdle"`
	TerminationReason   string        `json:"terminationReason"`
	ContinuationActive  bool          `json:"continuationActive"`

	StopHookActive bool `json:"stop_hook_active"`

	ClientCtx *domain.ClientHookContext `json:"client_ctx,omitempty"`
}

type NormalizedHookEvent struct {
	Mode            string
	Agent           string
	Phase           domain.HookPhase
	Valid           bool
	Raw             hookPayload
	SessionID       string
	ParentSessionID string
	SubagentID      string
	Account         string
	Cwd             string
	Scope           string
	Source          string
	Transcript      string
	Prompt          string
	TurnPrompt      string
	ToolName        string
	ToolInput       map[string]any
	TargetPath      string
	TargetPaths     []string
	IsMCP           bool
	ClientCtx       *domain.ClientHookContext
}

func decodeHookEvent(mode string, rawStdin []byte) NormalizedHookEvent {
	m := strings.ToLower(strings.TrimSpace(mode))
	agentID, phase, ok := domain.ParseHookMode(m)

	var p hookPayload
	trimmed := strings.TrimSpace(string(rawStdin))
	if strings.HasPrefix(trimmed, "{") {
		_ = json.Unmarshal([]byte(trimmed), &p)
	} else if trimmed != "" {
		p.Prompt = trimmed
	}

	toolIn := p.ToolInput
	if len(toolIn) == 0 {
		toolIn = p.Input
	}
	if len(toolIn) == 0 && p.ToolCall != nil {
		toolIn = p.ToolCall.Args
	}
	if len(toolIn) == 0 && strings.TrimSpace(p.Command) != "" {
		toolIn = map[string]any{"command": p.Command}
	}

	toolName := domain.FirstNonEmpty(p.ToolName, p.Tool)
	if toolName == "" && p.ToolCall != nil {
		toolName = strings.TrimSpace(p.ToolCall.Name)
	}
	if toolName == "" && strings.TrimSpace(p.Command) != "" {
		toolName = "bash"
	}
	if toolName == "" && phase == domain.HookPhasePreCommit {
		toolName = "git-commit"
	}

	toolName, toolIn, isMCP := domain.UnwrapToolCall(toolName, toolIn)
	targetPaths := domain.ExtractTargetFilePaths(toolIn)
	targetPath := ""
	if len(targetPaths) > 0 {
		targetPath = targetPaths[0]
	}

	rawSID := domain.FirstNonEmpty(p.SessionID, p.Session, p.ConversationID, p.ConversationIDCamel)
	subagentID := domain.FirstNonEmpty(p.AgentID, p.AgentIDCamel)
	transcript := domain.FirstNonEmpty(p.TranscriptPath, p.TranscriptPathCamel)
	effSID := domain.EffectiveHookSessionKey(rawSID, subagentID, transcript)

	return NormalizedHookEvent{
		Mode:            m,
		Agent:           agentID,
		Phase:           phase,
		Valid:           ok,
		Raw:             p,
		SessionID:       effSID,
		ParentSessionID: rawSID,
		SubagentID:      subagentID,
		Account:         strings.TrimSpace(p.Account),
		Cwd:             domain.FirstNonEmpty(p.Cwd, p.Workspace),
		Scope:           strings.TrimSpace(p.Scope),
		Source:          strings.TrimSpace(p.Source),
		Transcript:      transcript,
		Prompt:          domain.FirstNonEmpty(p.Prompt, p.UserPrompt, p.LastUserInput, p.Message),
		TurnPrompt:      domain.FirstNonEmpty(p.Prompt, p.UserPrompt, p.LastUserInput),
		ToolName:        toolName,
		ToolInput:       toolIn,
		TargetPath:      targetPath,
		TargetPaths:     targetPaths,
		IsMCP:           isMCP,
		ClientCtx:       p.ClientCtx,
	}
}

type AgentCodec interface {
	FormatEmpty() (string, int, error)
	FormatContext(body string) (string, int, error)
	FormatAllowPreTool() (string, int, error)
	FormatAllowPreToolWithContext(contextBody string) (string, int, error)
	FormatAskPreTool(reason string) (string, int, error)
	FormatDenyPreTool(reason string) (string, int, error)
	FormatStopContinue(reason string) (string, int, error)
}

var (
	agentCodecsMu sync.RWMutex
	agentCodecs   = map[string]AgentCodec{}
)

func RegisterAgentCodec(agentID string, codec AgentCodec) {
	id := strings.ToLower(strings.TrimSpace(agentID))
	if id == "" || codec == nil {
		return
	}
	agentCodecsMu.Lock()
	agentCodecs[id] = codec
	agentCodecsMu.Unlock()
}

func codecForAgent(agentID string) AgentCodec {
	id := strings.ToLower(strings.TrimSpace(agentID))
	agentCodecsMu.RLock()
	codec, ok := agentCodecs[id]
	agentCodecsMu.RUnlock()
	if ok {
		return codec
	}
	return claudeAgentCodec{}
}

func init() {
	RegisterAgentCodec("claude", claudeAgentCodec{})
	RegisterAgentCodec("antigravity", antigravityAgentCodec{})
	RegisterAgentCodec("freehand", freehandAgentCodec{})
	RegisterAgentCodec("git", gitAgentCodec{})
}

type claudeAgentCodec struct{}

func (claudeAgentCodec) FormatEmpty() (string, int, error) { return "", 0, nil }
func (claudeAgentCodec) FormatContext(body string) (string, int, error) {
	return body, 0, nil
}
func (claudeAgentCodec) FormatAllowPreTool() (string, int, error) { return "{}", 0, nil }
func (c claudeAgentCodec) FormatAllowPreToolWithContext(contextBody string) (string, int, error) {
	if strings.TrimSpace(contextBody) == "" {
		return c.FormatAllowPreTool()
	}
	b, _ := json.Marshal(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":      "PreToolUse",
			"permissionDecision": "allow",
			"additionalContext":  strings.TrimSpace(contextBody),
		},
	})
	return string(b), 0, nil
}
func (claudeAgentCodec) FormatAskPreTool(reason string) (string, int, error) {
	b, _ := json.Marshal(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "ask",
			"permissionDecisionReason": reason,
		},
	})
	return string(b), 0, nil
}
func (claudeAgentCodec) FormatDenyPreTool(reason string) (string, int, error) {
	b, _ := json.Marshal(map[string]any{"decision": "block", "reason": reason})
	return string(b), 2, nil
}
func (claudeAgentCodec) FormatStopContinue(reason string) (string, int, error) {
	b, _ := json.Marshal(map[string]any{"decision": "block", "reason": reason})
	return string(b), 0, nil
}

type antigravityAgentCodec struct{}

func (antigravityAgentCodec) FormatEmpty() (string, int, error) { return "{}", 0, nil }
func (antigravityAgentCodec) FormatContext(body string) (string, int, error) {
	b, _ := json.Marshal(map[string]any{
		"injectSteps": []map[string]any{
			{"systemMessage": map[string]string{"systemMessage": body}},
		},
	})
	return string(b), 0, nil
}
func (antigravityAgentCodec) FormatAllowPreTool() (string, int, error) {
	return `{"decision":"allow"}`, 0, nil
}
func (a antigravityAgentCodec) FormatAllowPreToolWithContext(_ string) (string, int, error) {
	return a.FormatAllowPreTool()
}
func (antigravityAgentCodec) FormatAskPreTool(reason string) (string, int, error) {
	b, _ := json.Marshal(map[string]any{"decision": "force_ask", "reason": reason})
	return string(b), 0, nil
}
func (antigravityAgentCodec) FormatDenyPreTool(reason string) (string, int, error) {
	b, _ := json.Marshal(map[string]any{"decision": "deny", "reason": reason})
	return string(b), 0, nil
}
func (antigravityAgentCodec) FormatStopContinue(reason string) (string, int, error) {
	b, _ := json.Marshal(map[string]any{"decision": "continue", "reason": reason})
	return string(b), 0, nil
}

type gitAgentCodec struct{}

func (gitAgentCodec) FormatEmpty() (string, int, error)              { return "", 0, nil }
func (gitAgentCodec) FormatContext(body string) (string, int, error) { return body, 0, nil }
func (gitAgentCodec) FormatAllowPreTool() (string, int, error)       { return "PASS", 0, nil }
func (g gitAgentCodec) FormatAllowPreToolWithContext(_ string) (string, int, error) {
	return g.FormatAllowPreTool()
}
func (gitAgentCodec) FormatAskPreTool(reason string) (string, int, error)   { return reason, 1, nil }
func (gitAgentCodec) FormatDenyPreTool(reason string) (string, int, error)  { return reason, 1, nil }
func (gitAgentCodec) FormatStopContinue(reason string) (string, int, error) { return reason, 1, nil }

type freehandAgentCodec struct{}

func (freehandAgentCodec) FormatEmpty() (string, int, error)              { return "", 0, nil }
func (freehandAgentCodec) FormatContext(body string) (string, int, error) { return body, 0, nil }
func (freehandAgentCodec) FormatAllowPreTool() (string, int, error)       { return "", 0, nil }
func (f freehandAgentCodec) FormatAllowPreToolWithContext(_ string) (string, int, error) {
	return f.FormatAllowPreTool()
}
func (freehandAgentCodec) FormatAskPreTool(reason string) (string, int, error) {
	return "[CONFIRMATION REQUIRED] " + reason + "\nAsk the user for explicit approval in chat before running this command.", 1, nil
}
func (freehandAgentCodec) FormatDenyPreTool(reason string) (string, int, error) {
	return reason, 1, nil
}
func (freehandAgentCodec) FormatStopContinue(reason string) (string, int, error) {
	return reason, 1, nil
}

func formatScopeChainDisplay(targets []hookWorkspaceTarget) (display string, leafScopes []string, hasHierarchy bool) {
	if len(targets) == 0 {
		return "", nil, false
	}
	var chainParts []string
	for _, t := range targets {
		if t.Scope != "" {
			leafScopes = append(leafScopes, t.Scope)
		}
		if len(t.Layers) == 0 {
			chainParts = append(chainParts, t.Scope)
			continue
		}
		var layerLabels []string
		projCount := 0
		hasProject := false
		for _, l := range t.Layers {
			sc := domain.NormalizeScope(l.Scope)
			if strings.HasPrefix(sc, "project:") {
				hasProject = true
				projCount++
			}
		}
		if projCount > 1 {
			hasHierarchy = true
		}
		if hasProject {
			layerLabels = append(layerLabels, "global")
		}
		for _, l := range t.Layers {
			sc := domain.NormalizeScope(l.Scope)
			if sc == "global" && hasProject {
				continue
			}
			rl := strings.TrimSpace(l.Role)
			if rl != "" && strings.HasPrefix(sc, "project:") {
				layerLabels = append(layerLabels, fmt.Sprintf("%s(%s)", sc, rl))
			} else {
				layerLabels = append(layerLabels, sc)
			}
		}
		chainParts = append(chainParts, strings.Join(layerLabels, " + "))
	}
	return strings.Join(chainParts, ", "), leafScopes, hasHierarchy
}

func formatContextBody(isStart, compacted bool, targets []hookWorkspaceTarget, bodyParts []string) string {
	chainDisplay, scopeNames, hasHierarchy := formatScopeChainDisplay(targets)
	multiHint := ""
	if len(scopeNames) > 1 {
		scopeList := strings.Join(scopeNames, ", ")
		multiHint = fmt.Sprintf(" Multiple workspaces are active (%s): pass matching scope (e.g. %q).", scopeList, scopeNames[0])
	}
	headerTag := ""
	if hasHierarchy {
		headerTag += " · inner scope overrides outer"
	}
	if compacted {
		headerTag += " · Post-Compact Restored"
	}

	sections := []string{fmt.Sprintf("[PRAXIS SSOT (%s)%s%s]", chainDisplay, headerTag, multiHint)}
	if len(bodyParts) > 0 {
		sections = append(sections, strings.Join(bodyParts, "\n"))
	} else if isStart {
		sections = append(sections, "No active memories found for "+chainDisplay+".")
	}
	return strings.Join(sections, "\n")
}
