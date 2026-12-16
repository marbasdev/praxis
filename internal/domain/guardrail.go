package domain

const (
	GuardrailVerdictPass          = "pass"
	GuardrailVerdictAskConfirm    = "ask_confirm"
	GuardrailVerdictRuleViolation = "rule_violation"
	GuardrailVerdictPreMutateGate = "pre_mutate_gate"
	GuardrailVerdictPlanViolation = "plan_violation"
	GuardrailVerdictPartial       = "partial"
	GuardrailVerdictError         = "error"
)

type GuardrailLogInput struct {
	Scope       string
	Account     string
	IsPrivate   bool
	Source      string
	ToolName    string
	Verdict     string
	Blocked     bool
	RuleCount   int
	ViolatedIDs []int64
	PlanSnippet string
	Details     string
	ElapsedMs   float64
}

type GuardrailLogRecord struct {
	ID          int64   `json:"id"`
	Scope       string  `json:"scope"`
	Account     string  `json:"account,omitempty"`
	IsPrivate   bool    `json:"is_private,omitempty"`
	Source      string  `json:"source"`
	ToolName    string  `json:"tool_name"`
	Verdict     string  `json:"verdict"`
	Blocked     bool    `json:"blocked"`
	RuleCount   int     `json:"rule_count"`
	ViolatedIDs []int64 `json:"violated_ids,omitempty"`
	PlanSnippet string  `json:"plan_snippet"`
	Details     string  `json:"details,omitempty"`
	ElapsedMs   float64 `json:"elapsed_ms,omitempty"`
	CreatedAt   string  `json:"created_at"`
}

type GuardrailLogQuery struct {
	Scope          string
	Account        string
	IncludePrivate bool
	State          string // "all", "blocked", "pass"
	Source         string // "", "pretool", "git-precommit", "verify"
	Page           int
	PageSize       int
}

type GuardrailLogPage struct {
	Records       []GuardrailLogRecord `json:"records"`
	TotalCount    int                  `json:"total_count"`
	BlockedCount  int                  `json:"blocked_count"`
	PassCount     int                  `json:"pass_count"`
	FilteredCount int                  `json:"filtered_count"`
	Page          int                  `json:"page"`
	PageSize      int                  `json:"page_size"`
	TotalPages    int                  `json:"total_pages"`
}

type GuardrailRuleFriction struct {
	Rule        Fact     `json:"rule"`
	HitCount    int      `json:"hit_count"`
	Snippets    []string `json:"snippets"`
	LastBlocked string   `json:"last_blocked,omitempty"`
}

type GuardrailRuleRefinement struct {
	ID              int64    `json:"id"`
	Scope           string   `json:"scope"`
	Category        string   `json:"category"`
	SubCategory     string   `json:"sub_category,omitempty"`
	Pinned          bool     `json:"pinned"`
	HitCount        int      `json:"hit_count"`
	MaxLogID        int64    `json:"max_log_id,omitempty"`
	OriginalContent string   `json:"original_content"`
	RefinedContent  string   `json:"refined_content"`
	SuggestedPaths  []string `json:"suggested_paths,omitempty"`
	Reason          string   `json:"reason"`
	SampleSnippets  []string `json:"sample_snippets,omitempty"`
}
