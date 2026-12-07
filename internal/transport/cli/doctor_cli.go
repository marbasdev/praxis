package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"praxis/internal/domain"
	"praxis/internal/inference/localmodel"
	"praxis/internal/infra/config"
	"praxis/internal/infra/git"
	"praxis/internal/infra/sqlite"
	"praxis/internal/modules/memory"
	thttp "praxis/internal/transport/http"
	tmcp "praxis/internal/transport/mcp"
)

type DoctorCheck struct {
	Category string `json:"category"`
	Status   string `json:"status"` // "ok", "warn", "fail", "info"
	Title    string `json:"title"`
	Detail   string `json:"detail"`
}

type DoctorReport struct {
	OK      bool          `json:"ok"`
	Version string        `json:"version"`
	Checks  []DoctorCheck `json:"checks"`
}

func runDoctorCLI(args []string, dbPath, modelsDir, version string, hooks RuntimeHooks) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	jsonFlag := fs.Bool("json", false, "output JSON format")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	effVer := strings.TrimSpace(version)
	if effVer == "" {
		effVer = "dev"
	}

	checks := []DoctorCheck{
		checkDoctorBinary(effVer),
		checkDoctorDaemon(dbPath, effVer),
		checkDoctorStorage(ctx, dbPath),
		checkDoctorGitScope(ctx),
		checkDoctorInference(ctx, dbPath, modelsDir),
		checkDoctorRemotes(dbPath),
	}

	allOK := true
	for _, c := range checks {
		if c.Status == "fail" {
			allOK = false
			break
		}
	}

	report := DoctorReport{
		OK:      allOK,
		Version: effVer,
		Checks:  checks,
	}

	if *jsonFlag {
		_ = json.NewEncoder(os.Stdout).Encode(report)
		if allOK {
			return 0
		}
		return 1
	}

	fmt.Println("[praxis doctor]")
	for _, c := range checks {
		tag := "[OK]  "
		switch c.Status {
		case "warn":
			tag = "[WARN]"
		case "fail":
			tag = "[FAIL]"
		case "info":
			tag = "[INFO]"
		}
		fmt.Printf("%s %-18s %s\n", tag, c.Title, c.Detail)
	}
	fmt.Println()
	if allOK {
		fmt.Println("All critical checks passed. System is healthy.")
		return 0
	}
	fmt.Println("One or more checks failed. Review the report above.")
	return 1
}

func checkDoctorBinary(version string) DoctorCheck {
	title := "Binary & Plugin"
	exe, _ := os.Executable()
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}

	homeDir, _ := os.UserHomeDir()
	cleanBinVer := strings.TrimPrefix(version, "v")
	if homeDir != "" {
		var warnings []string
		var syncedHosts []string
		pluginDir := filepath.Join(homeDir, ".gemini", "config", "plugins", "praxis")
		pluginPath := filepath.Join(pluginDir, "plugin.json")
		if data, err := os.ReadFile(pluginPath); err == nil {
			syncedHosts = append(syncedHosts, "Antigravity plugin & MCP")
			var p struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(data, &p) == nil && p.Version != "" {
				cleanManifestVer := strings.TrimPrefix(p.Version, "v")
				if cleanBinVer != "dev" && cleanManifestVer != cleanBinVer {
					warnings = append(warnings, fmt.Sprintf("plugin manifest v%s (run 'agy plugin install ./plugins/praxis')", cleanManifestVer))
				}
			}
			skillPath := filepath.Join(pluginDir, "skills", "memory-curator", "SKILL.md")
			if skillData, serr := os.ReadFile(skillPath); serr != nil || strings.TrimSpace(string(skillData)) != strings.TrimSpace(memory.PlaybookSkillMD) {
				warnings = append(warnings, "installed SKILL.md out of date (run 'agy plugin install ./plugins/praxis')")
			}
			mcpInstPath := filepath.Join(homeDir, ".gemini", "antigravity", "mcp", "praxis_mcp", "instructions.md")
			if instData, ierr := os.ReadFile(mcpInstPath); ierr == nil && strings.TrimSpace(string(instData)) != strings.TrimSpace(tmcp.ServerInstructions) {
				warnings = append(warnings, "host MCP cache out of date (reload IDE / MCP session)")
			}
		}
		if claudeSynced, claudeWarns := checkClaudePluginWarnings(homeDir, cleanBinVer); claudeSynced {
			syncedHosts = append(syncedHosts, "Claude Code")
			warnings = append(warnings, claudeWarns...)
		}
		warnings = append(warnings, checkExternalGraphHookWarnings(homeDir)...)
		if len(warnings) > 0 {
			return DoctorCheck{
				Category: "binary",
				Status:   "warn",
				Title:    title,
				Detail:   fmt.Sprintf("v%s (%s) — %s", cleanBinVer, exe, strings.Join(warnings, "; ")),
			}
		}
		if len(syncedHosts) > 0 {
			return DoctorCheck{
				Category: "binary",
				Status:   "ok",
				Title:    title,
				Detail:   fmt.Sprintf("v%s (%s, in-sync with %s)", cleanBinVer, exe, strings.Join(syncedHosts, " & ")),
			}
		}
	}
	return DoctorCheck{
		Category: "binary",
		Status:   "ok",
		Title:    title,
		Detail:   fmt.Sprintf("v%s (%s)", cleanBinVer, exe),
	}
}

func checkClaudePluginWarnings(homeDir, cleanBinVer string) (bool, []string) {
	if homeDir == "" {
		return false, nil
	}
	regPath := filepath.Join(homeDir, ".claude", "plugins", "installed_plugins.json")
	raw, err := os.ReadFile(regPath)
	if err != nil {
		return false, nil
	}
	var reg struct {
		Plugins map[string][]struct {
			InstallPath string `json:"installPath"`
			Version     string `json:"version"`
		} `json:"plugins"`
	}
	if json.Unmarshal(raw, &reg) != nil || len(reg.Plugins) == 0 {
		return false, nil
	}

	disabled := make(map[string]bool)
	if sRaw, serr := os.ReadFile(filepath.Join(homeDir, ".claude", "settings.json")); serr == nil {
		var settings struct {
			EnabledPlugins map[string]bool `json:"enabledPlugins"`
		}
		if json.Unmarshal(sRaw, &settings) == nil {
			for k, enabled := range settings.EnabledPlugins {
				if !enabled {
					disabled[k] = true
				}
			}
		}
	}

	keys := make([]string, 0, len(reg.Plugins))
	for k := range reg.Plugins {
		if k == "praxis" || strings.HasPrefix(k, "praxis@") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	var found bool
	var warnings []string
	for _, key := range keys {
		if disabled[key] {
			continue
		}
		for _, ent := range reg.Plugins[key] {
			if strings.TrimSpace(ent.InstallPath) == "" {
				continue
			}
			if info, serr := os.Stat(ent.InstallPath); serr != nil || !info.IsDir() {
				continue
			}
			found = true
			refreshCmd := fmt.Sprintf("claude plugin uninstall %s && claude plugin install %s", key, key)
			if cleanVer := strings.TrimPrefix(strings.TrimSpace(ent.Version), "v"); cleanBinVer != "dev" && cleanVer != "" && cleanVer != cleanBinVer {
				warnings = append(warnings, fmt.Sprintf("Claude plugin cache v%s (run '%s')", cleanVer, refreshCmd))
			}
			skillPath := filepath.Join(ent.InstallPath, "skills", "memory-curator", "SKILL.md")
			if skillData, serr := os.ReadFile(skillPath); serr != nil || strings.TrimSpace(string(skillData)) != strings.TrimSpace(memory.PlaybookSkillMD) {
				warnings = append(warnings, fmt.Sprintf("Claude cached SKILL.md out of date (run '%s')", refreshCmd))
			}
			manifestPath := filepath.Join(ent.InstallPath, ".claude-plugin", "plugin.json")
			manifestData, merr := os.ReadFile(manifestPath)
			_, hasPre := findHookTimeoutInJSON(manifestData, "claude-pretool")
			_, hasStop := findHookTimeoutInJSON(manifestData, "claude-stop")
			if merr != nil || !hasPre || !hasStop {
				warnings = append(warnings, fmt.Sprintf("Claude cached plugin.json out of date (run '%s')", refreshCmd))
			}
		}
	}
	return found, warnings
}

func hasSoftGortexHookMode(s string) bool {
	for _, m := range []string{"nudge", "consult-unlock", "enrich"} {
		if strings.Contains(s, "--mode="+m) || strings.Contains(s, "--mode "+m) {
			return true
		}
	}
	return false
}

func checkExternalGraphHookWarnings(homeDir string) []string {
	if homeDir == "" {
		return nil
	}
	var out []string
	gortexRules := filepath.Join(homeDir, ".gemini", "config", "plugins", "gortex", "rules", "AGENTS.md")
	if info, err := os.Stat(gortexRules); err == nil && !info.IsDir() {
		out = append(out, "gortex global rules file detected (run 'gortex install --yes --hooks --hook-mode=nudge --no-claude-md' to avoid Dual-SSOT prompt conflict)")
	}
	claudeMD := filepath.Join(homeDir, ".claude", "CLAUDE.md")
	if rawMD, err := os.ReadFile(claudeMD); err == nil && strings.Contains(strings.ToLower(string(rawMD)), "store_memory") && strings.Contains(strings.ToLower(string(rawMD)), "gortex") {
		out = append(out, "gortex rule block in ~/.claude/CLAUDE.md detected (recommended: 'gortex install --yes --hooks --hook-mode=nudge --no-claude-md')")
	}
	hooksPath := filepath.Join(homeDir, ".gemini", "config", "hooks.json")
	if raw, err := os.ReadFile(hooksPath); err == nil {
		var root map[string]any
		if json.Unmarshal(raw, &root) == nil {
			if gSpec, ok := root["gortex"].(map[string]any); ok {
				if enabled, hasEnabled := gSpec["enabled"].(bool); !hasEnabled || enabled {
					if preRaw, err := json.Marshal(gSpec["PreToolUse"]); err == nil {
						s := strings.ToLower(string(preRaw))
						if strings.Contains(s, "gortex") && strings.Contains(s, "hook") && !hasSoftGortexHookMode(s) {
							out = append(out, "gortex Antigravity PreToolUse hook is in hard 'deny' mode (recommended: 'gortex install --yes --hooks --hook-mode=nudge --no-claude-md')")
						}
					}
				}
			}
		}
	}
	claudeSettings := filepath.Join(homeDir, ".claude", "settings.json")
	if raw, err := os.ReadFile(claudeSettings); err == nil {
		var root map[string]any
		if json.Unmarshal(raw, &root) == nil {
			if hooksMap, ok := root["hooks"].(map[string]any); ok {
				if preRaw, err := json.Marshal(hooksMap["PreToolUse"]); err == nil {
					s := strings.ToLower(string(preRaw))
					if strings.Contains(s, "gortex") && strings.Contains(s, "hook") && !hasSoftGortexHookMode(s) {
						out = append(out, "gortex Claude PreToolUse hook is in hard 'deny' mode (recommended: 'gortex install --yes --hooks --hook-mode=nudge --no-claude-md')")
					}
				}
			}
		}
	}
	return out
}

func checkDoctorDaemon(dbPath, version string) DoctorCheck {
	title := "Daemon Process"
	st, targetAddr, ok, authReq := thttp.ProbeLiveDaemonState("", dbPath)
	if targetAddr == "" {
		targetAddr, _ = thttp.ResolveDaemonTargetAddr("", dbPath)
	}
	healthz := thttp.ProbeDaemonHealthz(targetAddr)
	healthzStr := "unreachable"
	if healthz {
		healthzStr = "ok"
	}

	if authReq {
		return DoctorCheck{
			Category: "daemon",
			Status:   "ok",
			Title:    title,
			Detail:   fmt.Sprintf("team server running on http://%s (authenticated, healthz=%s)", targetAddr, healthzStr),
		}
	}
	if ok && st != nil && st.Running {
		fallback := ""
		if st.DaemonFallback {
			fallback = fmt.Sprintf(" [fallback from :%d]", st.ConfiguredDaemonPort)
		}
		dVer := strings.TrimPrefix(strings.TrimSpace(st.Version), "v")
		binVer := strings.TrimPrefix(strings.TrimSpace(version), "v")
		if dVer != "" && binVer != "" && binVer != "dev" && dVer != binVer {
			return DoctorCheck{
				Category: "daemon",
				Status:   "warn",
				Title:    title,
				Detail:   fmt.Sprintf("running v%s on http://%s%s vs CLI v%s (pid=%d, run 'praxis daemon restart')", dVer, targetAddr, fallback, binVer, st.PID),
			}
		}
		verTag := ""
		if dVer != "" {
			verTag = "v" + dVer + ", "
		}
		return DoctorCheck{
			Category: "daemon",
			Status:   "ok",
			Title:    title,
			Detail:   fmt.Sprintf("running on http://%s%s (%spid=%d, uptime=%ds, healthz=%s)", targetAddr, fallback, verTag, st.PID, st.UptimeSec, healthzStr),
		}
	}
	return DoctorCheck{
		Category: "daemon",
		Status:   "warn",
		Title:    title,
		Detail:   fmt.Sprintf("stopped on http://%s (auto-spawns on first MCP or hook call)", targetAddr),
	}
}

func checkDoctorStorage(ctx context.Context, dbPath string) DoctorCheck {
	title := "Storage"
	if !config.IsPersistentDBPath(dbPath) {
		return DoctorCheck{
			Category: "storage",
			Status:   "ok",
			Title:    title,
			Detail:   fmt.Sprintf("%s (in-memory mode)", dbPath),
		}
	}

	dbFile, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return DoctorCheck{
				Category: "storage",
				Status:   "ok",
				Title:    title,
				Detail:   fmt.Sprintf("%s (ready to initialize)", dbPath),
			}
		}
		return DoctorCheck{
			Category: "storage",
			Status:   "fail",
			Title:    title,
			Detail:   fmt.Sprintf("%s (stat error: %v)", dbPath, err),
		}
	}

	db, oerr := sqlite.Open(dbPath)
	if oerr != nil {
		return DoctorCheck{
			Category: "storage",
			Status:   "fail",
			Title:    title,
			Detail:   fmt.Sprintf("%s (open error: %v)", dbPath, oerr),
		}
	}
	defer db.Close()

	ins, _ := sqlite.InspectStorage(ctx, db)
	memCount := 0
	if mem, merr := memory.Open(dbPath, nil); merr == nil {
		if p, qerr := mem.QueryRecordsPage(ctx, domain.RecordQuery{State: "active"}); qerr == nil {
			memCount = p.FilteredActiveCount
			if memCount == 0 {
				memCount = p.TotalRecords
			}
		}
		_ = mem.Close()
	}

	modeStr := ins.JournalMode
	if modeStr == "" {
		modeStr = "WAL"
	}
	bto := ins.BusyTimeout
	if bto == 0 {
		bto = 10000
	}

	permWarn := ""
	if dbFile.Mode().Perm()&0o077 != 0 {
		permWarn = fmt.Sprintf(" [permissions %04o, recommended 0600]", dbFile.Mode().Perm())
	}

	return DoctorCheck{
		Category: "storage",
		Status:   "ok",
		Title:    title,
		Detail:   fmt.Sprintf("%s (mode=%s, busy_timeout=%dms, active_memories=%d%s)", dbPath, strings.ToUpper(modeStr), bto, memCount, permWarn),
	}
}

func checkDoctorGitScope(ctx context.Context) DoctorCheck {
	title := "Git & Scope"
	cwd, _ := os.Getwd()
	scope, root := git.CanonicalScope(ctx, cwd)
	if root == "" {
		return DoctorCheck{
			Category: "git_scope",
			Status:   "warn",
			Title:    title,
			Detail:   fmt.Sprintf("not in a Git repository (falling back to folder scope: %s)", scope),
		}
	}

	hookStatus := git.InspectPreCommitHook(ctx, root)

	teamRulesNote := ""
	teamRulesPath := filepath.Join(root, ".praxis", "TEAM_RULES.md")
	if b, err := os.ReadFile(teamRulesPath); err == nil {
		ruleCount := 0
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "- ") {
				ruleCount++
			}
		}
		teamRulesNote = fmt.Sprintf(", team_rules=%d", ruleCount)
	}

	return DoctorCheck{
		Category: "git_scope",
		Status:   "ok",
		Title:    title,
		Detail:   fmt.Sprintf("%s (scope=%s, pre-commit=%s%s)", root, scope, hookStatus, teamRulesNote),
	}
}

func checkDoctorInference(ctx context.Context, dbPath, modelsDir string) DoctorCheck {
	title := "Inference Engine"
	var cfg map[string]string
	if db, err := sqlite.Open(dbPath); err == nil {
		cfg = config.GetConfigMap(ctx, db)
		_ = db.Close()
	}
	if cfg == nil {
		cfg = make(map[string]string)
	}

	eff := domain.NormalizeProviderID(cfg[config.CfgActiveProvider])
	if eff == "" {
		eff = domain.ResolveExplicitEnvProvider()
	}
	if eff == "" {
		eff = domain.DefaultProvider()
	}

	mgr := localmodel.NewManager(modelsDir)
	switch eff {
	case "gguf":
		st := mgr.Status(0)
		modName := cfg[config.CfgGGUFModel]
		if modName == "" && len(st.Installed) > 0 {
			modName = st.Installed[0].FileName
		}
		if modName == "" {
			modName = "none installed"
		}
		if st.ServerRunning {
			return DoctorCheck{
				Category: "inference",
				Status:   "ok",
				Title:    title,
				Detail:   fmt.Sprintf("gguf:%s (running on %s)", modName, st.Endpoint),
			}
		}
		if len(st.Installed) > 0 {
			return DoctorCheck{
				Category: "inference",
				Status:   "ok",
				Title:    title,
				Detail:   fmt.Sprintf("gguf:%s (installed, ready to start)", modName),
			}
		}
		return DoctorCheck{
			Category: "inference",
			Status:   "warn",
			Title:    title,
			Detail:   "gguf (no model downloaded; 1-click install in Web Console -> Engines)",
		}

	case "gemini":
		apiKey := domain.FirstNonEmpty(cfg["gemini_api_key"], os.Getenv("GEMINI_API_KEY"))
		mod := domain.FirstNonEmpty(cfg["gemini_model"], os.Getenv("GEMINI_MODEL"), "gemini-3.5-flash-lite")
		if apiKey != "" {
			return DoctorCheck{
				Category: "inference",
				Status:   "ok",
				Title:    title,
				Detail:   fmt.Sprintf("gemini:%s (API key configured)", mod),
			}
		}
		return DoctorCheck{
			Category: "inference",
			Status:   "warn",
			Title:    title,
			Detail:   fmt.Sprintf("gemini:%s (API key missing; set GEMINI_API_KEY or configure in Web Console)", mod),
		}

	case "local":
		u := domain.FirstNonEmpty(cfg["local_model_url"], os.Getenv("LOCAL_MODEL_URL"), "http://127.0.0.1:11434/v1")
		m := domain.FirstNonEmpty(cfg["local_model_name"], os.Getenv("LOCAL_MODEL_NAME"), "qwen3:4b")
		return DoctorCheck{
			Category: "inference",
			Status:   "ok",
			Title:    title,
			Detail:   fmt.Sprintf("local:%s (%s)", m, u),
		}

	case "jev":
		u := domain.FirstNonEmpty(cfg["jev_api_url"], os.Getenv("JEV_API_URL"), "http://127.0.0.1:8000")
		m := domain.FirstNonEmpty(cfg["jev_model"], os.Getenv("JEV_MODEL"), "jev-latest")
		return DoctorCheck{
			Category: "inference",
			Status:   "ok",
			Title:    title,
			Detail:   fmt.Sprintf("jev:%s (%s)", m, u),
		}

	default:
		return DoctorCheck{
			Category: "inference",
			Status:   "warn",
			Title:    title,
			Detail:   fmt.Sprintf("%s (configure in Web Console -> Engines)", eff),
		}
	}
}

func checkDoctorRemotes(dbPath string) DoctorCheck {
	title := "Team Remote"
	dataDir := resolveClientDataDir(dbPath)
	bindings := config.LoadRemoteBindings(dataDir)

	cwd, _ := os.Getwd()
	if target, ok := config.ResolveRemoteTarget(dataDir, cwd); ok {
		st, err := thttp.QueryDaemonStatusWithAuth(target.URL, target.Token)
		if err == nil && st != nil {
			acc := target.Account
			if acc == "" {
				acc = st.Account
			}
			role := target.Role
			if role == "" {
				role = st.Role
			}
			return DoctorCheck{
				Category: "remotes",
				Status:   "ok",
				Title:    title,
				Detail:   fmt.Sprintf("connected to %s (account: @%s, role: %s)", target.URL, acc, role),
			}
		}
		return DoctorCheck{
			Category: "remotes",
			Status:   "warn",
			Title:    title,
			Detail:   fmt.Sprintf("bound to %s (server unreachable: %v)", target.URL, err),
		}
	}

	if len(bindings.Profiles) > 0 {
		return DoctorCheck{
			Category: "remotes",
			Status:   "ok",
			Title:    title,
			Detail:   fmt.Sprintf("local solo mode (%d saved remote profiles; use 'praxis switch' to connect)", len(bindings.Profiles)),
		}
	}

	return DoctorCheck{
		Category: "remotes",
		Status:   "info",
		Title:    title,
		Detail:   "local solo mode (no remote team server bound)",
	}
}
