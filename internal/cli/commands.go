package cli

import (
	"flag"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

// CommandSpec defines the public command tree, including the flags each command parses.
type CommandSpec struct {
	Name        string         `json:"name"`
	Summary     string         `json:"summary"`
	Usage       string         `json:"usage"`
	Aliases     []string       `json:"aliases,omitempty"`
	AliasFor    string         `json:"alias_for,omitempty"`
	Flags       []FlagSpec     `json:"flags"`
	ExitCodes   []ExitCodeSpec `json:"exit_codes"`
	Examples    []string       `json:"examples"`
	Subcommands []CommandSpec  `json:"subcommands,omitempty"`
}

type FlagSpec struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Default     any    `json:"default"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
}

type ExitCodeSpec struct {
	Code        int    `json:"code"`
	Description string `json:"description"`
}

func flagSpec(name string, value any, required bool, description string) FlagSpec {
	var kind string
	switch value.(type) {
	case string:
		kind = "string"
	case []string:
		kind = "slice"
	case bool:
		kind = "bool"
	case int:
		kind = "int"
	case time.Duration:
		kind = "duration"
	default:
		panic("unsupported flag type: " + name)
	}
	return FlagSpec{Name: name, Type: kind, Default: value, Required: required, Description: description}
}

var (
	helpFlags = []FlagSpec{
		flagSpec("help", false, false, "show help for this command"),
		flagSpec("h", false, false, "short form of --help"),
	}
	configFlag               = flagSpec("config", "", false, "configuration file (overrides CSM_CONFIG and ~/.csm/config.json)")
	pluginsDirFlag           = flagSpec("plugins-dir", "", false, "plugin directory (overrides CSM_PLUGINS_DIR and ~/.csm/plugins)")
	executorConfigFlag       = flagSpec("executor-config", "", false, "executor configuration override as a JSON object or file")
	stateDirFlag             = flagSpec("state-dir", "", false, "run state directory (overrides CSM_STATE_DIR and ~/.csm/runs)")
	workspaceFlag            = flagSpec("workspace", "", false, "existing repository for Git tasks or explicit direct directory")
	timeoutFlag              = flagSpec("timeout", time.Duration(0), false, "command timeout (zero disables the overall deadline)")
	runIDFlag                = flagSpec("run-id", "", true, "existing run identifier")
	builderSessionActionFlag = flagSpec("builder-session-action", "", false, "removed on resume, select a compatible session in a graph import")
	instancesDirFlag         = flagSpec("instances-dir", "", false, "instance directory (defaults to ~/.csm/instances)")
	resourcesDirFlag         = flagSpec("resources-dir", "", false, "resource store directory (overrides CSM_RESOURCES_DIR and ~/.csm/resources)")
	preflightFlag            = flagSpec("preflight", false, false, "enable adapter-local fixture preflight when supported")
	liveAuthFlag             = flagSpec("live-auth", false, false, "send at most one isolated authentication challenge without granting environment approval")
	maxLiveTurnsFlag         = flagSpec("max-live-turns", 0, false, "cap dispatches including retries and rework (run also counts fake). Zero leaves existing ledger caps in force")
	executorMaxTurnsFlag     = flagSpec("executor-max-turns", "", false, "per-executor dispatch caps as comma-separated name=N pairs (e.g. alpha=2,beta=3)")
	budgetLedgerFlag         = flagSpec("budget-ledger", "", false, "share cumulative caps across runs and executors via this locked JSON file. A blocked run exits 2")
	dispatchBudgetFlags      = []FlagSpec{maxLiveTurnsFlag, executorMaxTurnsFlag, budgetLedgerFlag}
	readinessFlags           = []FlagSpec{configFlag, workspaceFlag, timeoutFlag, preflightFlag, executorConfigFlag, pluginsDirFlag, liveAuthFlag}
	executorCheckFlags       = slices.Concat(readinessFlags, authFlags(), dispatchBudgetFlags)
	executorVerifyFlags      = slices.Concat([]FlagSpec{configFlag, workspaceFlag, timeoutFlag, executorConfigFlag, pluginsDirFlag,
		flagSpec("mode", "offline", false, "offline checks can leave gates unverified without a controlled fixture. Live mode can call a provider"),
		flagSpec("step-timeout", time.Duration(0), false, "per-turn timeout (zero uses 90s live or 15s offline)"),
		flagSpec("audit-evidence", "", false, "JSON file of capability audit evidence to bind and persist alongside verification"),
		flagSpec("bind-existing-verification", false, false, "bind --audit-evidence to an existing valid live verification without re-running turns")}, authFlags(), dispatchBudgetFlags)
	executorAuditFlags = slices.Concat([]FlagSpec{configFlag, executorConfigFlag, pluginsDirFlag,
		flagSpec("evidence", "", false, "optional read-only candidate capability evidence JSON to evaluate without writing")}, authFlags())
	permissionsFlag = flagSpec("permissions", "", false, "permission profile JSON object or file")
	builderFlags    = slices.Concat([]FlagSpec{
		flagSpec("builder-permissions", "", false, "Builder task permissions JSON object or file"),
		flagSpec("builder-mode", "executor", false, "compatibility flag, only executor is supported"),
		flagSpec("builder-executor", "", false, "registered Builder executor type"),
		flagSpec("builder-instance", "", false, "configured Builder instance name (implies executor mode)"),
		workspaceFlag, instancesDirFlag, configFlag, executorConfigFlag, pluginsDirFlag,
	}, executorPolicyFlags("builder-"))
	evidenceFlags = []FlagSpec{stateDirFlag, runIDFlag, flagSpec("graph", 0, false, "graph number (default active)")}
	briefRunFlag  = flagSpec("brief", false, false, "summarize run progress, pauses and outcomes (omit for --dry-run, --result and --rates)")
	statusFlags   = []FlagSpec{briefRunFlag, flagSpec("result", "", false, "read the given node output"), flagSpec("result-version", 0, false, "published version (default current)"), flagSpec("graph", 0, false, "graph number (default active)"), stateDirFlag, runIDFlag,
		flagSpec("rates", "", false, "optional rate card JSON file for exact decimal cost estimation")}

	basicExitCodes    = []ExitCodeSpec{{0, "Success"}, {1, "Invalid arguments or command failed"}}
	workflowExitCodes = []ExitCodeSpec{
		{0, "Workflow completed"},
		{1, "Invalid arguments or workflow failed"},
		{2, "Workflow aborted or reached an execution limit"},
		{10, "Workflow paused for an external response or Builder usage limit"},
		{124, "Workflow timed out"},
		{130, "Workflow canceled"},
	}
)

func authFlags() []FlagSpec {
	return []FlagSpec{
		flagSpec("auth-mode", "", false, "authentication mode (none, native_ambient, auth_file, env_var, or isolated_login)"),
		flagSpec("auth-env-var", "", false, "environment variable name for env_var authentication"),
		flagSpec("auth-source", "", false, "local file for auth_file authentication"),
		flagSpec("auth-home", "", false, "private home for isolated_login authentication"),
		flagSpec("allow-auth-refresh", false, false, "authorize native credential refresh for this selection"),
	}
}

func executorPolicyFlags(prefix string) []FlagSpec {
	idle := time.Duration(0)
	if prefix == "builder-" {
		idle = 5 * time.Minute
	}
	return []FlagSpec{
		flagSpec(prefix+"model", "", false, "executor model override"),
		flagSpec(prefix+"effort", "", false, "executor reasoning effort override"),
		flagSpec(prefix+"idle-timeout", idle, false, "executor timeout without effective progress"),
		flagSpec("require-native-sandbox", false, false, "require the executor to enforce a native sandbox"),
		flagSpec("require-network-isolation", false, false, "require the executor to isolate the network"),
		flagSpec(prefix+"sandbox-mode", "", false, "requested executor sandbox mode"),
		flagSpec(prefix+"approval-mode", "", false, "requested executor approval mode"),
		flagSpec(prefix+"network-access", false, false, "request network access for executor tools"),
		sessionActionFlag(prefix),
	}
}

func sessionActionFlag(prefix string) FlagSpec {
	return flagSpec(prefix+"session-action", string(workflow.SessionActionNew), false, "executor session action (new or continue)")
}

func runFlags() []FlagSpec {
	limits := workflow.DefaultRunLimits()
	return slices.Concat([]FlagSpec{
		briefRunFlag,
		flagSpec("allow-weak-isolation", "", false, "explicitly accept unconfined writes for one named executor in this run only"),
		flagSpec("dry-run", false, false, "validate the effective policy, resources and planned workspace without creating a run or executing the task"),
		flagSpec("start-paused", false, false, "pin a single task and wait for --resume-build"), flagSpec("hold", false, false, "pause between graphs for next or finish"), flagSpec("delivery", "", false, "fixed run delivery requirement: ordinary or engineering"), flagSpec("executor", "", false, "run one ordinary task with this Executor"),
		flagSpec("plan", "", false, "Plan 1/2/3 JSON file or external with --task for a host plan"),
		flagSpec("task", "", false, "task requirement when --plan is absent"),
		flagSpec("task-id", "", false, "node identifier (default task)"),
		flagSpec("run-id", "", false, "new run identifier (generated if omitted)"),
		stateDirFlag,
		flagSpec("verifier-mode", "command", false, "command verification requires trusted checks"),
		flagSpec("verify-spec", "", false, "command JSON object, array, or file. Each command requires id, kind (test, lint, build, custom) and argv (string array)"),
		flagSpec("verify-cmd", []string{}, false, "one complete trusted command string per flag, e.g. 'go test ./...'. Use --verify-spec for complex arguments"),
		flagSpec("verify-timeout", 2*time.Minute, false, "default timeout per verification command"),
		flagSpec("verify-repair-session-action", "new", false, "start fresh for verification repairs (default), or require continuation for up to two repairs"),
		flagSpec("planner-mode", "", false, "removed, use --plan external or --start-paused"),
		flagSpec("reviewer-mode", "external", false, "engineering delivery uses external review"),
	}, builderFlags, authFlags(), []FlagSpec{
		flagSpec("workspace-mode", "", false, "direct for one explicit directory, worktree for Git writes, ordinary tasks default to isolated scratch"),
		flagSpec("allow-unverified-cli", false, false, "authorize the resolved unknown Builder CLI version for this run"),
		flagSpec("allow-unverified-env", false, false, "authorize this run without passing bound executor environment verification"),
		flagSpec("require-live-verified", false, false, "require a passing bound live authentication verification"),
		flagSpec("run-instructions", "", false, "temporary system instructions for this run"),
		flagSpec("run-instructions-file", "", false, "file of temporary system instructions for this run"),
		flagSpec("run-rules-dir", "", false, "directory of temporary managed rules"),
		flagSpec("run-skills-dir", "", false, "directory of temporary managed skills"),
		flagSpec("run-mcp-file", "", false, "file of temporary MCP declarations"),
		resourcesDirFlag,
		flagSpec("resource-ref", []string{}, false, "resource reference from the user resource store (<type>/<name>[@<version>]), repeatable"),
		flagSpec("max-rework", 0, false, "set both rework limits unless individually overridden"),
		flagSpec("max-verify-reworks", limits.MaxVerifyReworks, false, "verification rework limit"),
		flagSpec("max-review-reworks", limits.MaxReviewReworks, false, "review rework limit"),
		flagSpec("max-replans", workflow.DefaultTaskPlan().Budgets.Run.MaxReplans, false, "replan limit"),
		flagSpec("max-steps", workflow.DefaultTaskPlan().Budgets.Run.MaxAttempts, false, "total dispatch limit for shorthand"),
		flagSpec("max-env-retries", 0, false, "safe transient Builder retries (at most 1, default 0 in direct mode)"),
		flagSpec("max-protocol-retries", 0, false, "safe Builder protocol retries (at most 1, default 0 in direct mode)"),
		flagSpec("retry-backoff", time.Second, false, "delay before retrying a transient Builder fault"),
		maxLiveTurnsFlag,
		executorMaxTurnsFlag,
		budgetLedgerFlag,
		flagSpec("timeout", time.Hour, false, "total Run timeout (default 1h excluding pauses, explicit value includes pauses, 0 disables)"),
		flagSpec("builder-timeout", 20*time.Minute, false, "timeout for each Builder dispatch including retries (0 disables)"),
		flagSpec("mock-scenario", "happy_path", false, "removed, use --executor fake --executor-config"),
		flagSpec("mock-config", "", false, "removed, use --executor fake --executor-config"),
	})
}

func commandTree() CommandSpec {
	return CommandSpec{
		Name: "csm", Summary: "Run one executor or a static task graph with optional engineering delivery.",
		Usage: "csm [command] [options]", ExitCodes: basicExitCodes,
		Examples: []string{"csm help --json", "csm version", "csm runs list"},
		Subcommands: []CommandSpec{
			{
				Name: "ping", Summary: "Return a JSON connectivity response. This is the default when no command is given.",
				Usage: "csm ping", ExitCodes: basicExitCodes, Examples: []string{"csm ping"},
			},
			{
				Name: "version", Summary: "Report build information, protocol versions, default paths, and registered executors.",
				Usage: "csm version [options]", Flags: []FlagSpec{pluginsDirFlag}, ExitCodes: basicExitCodes, Examples: []string{"csm version"},
			},
			{
				Name: "help", Summary: "Describe the CLI or a specific command.",
				Usage: "csm help [--json] [command [subcommand]]", ExitCodes: basicExitCodes,
				Flags:    []FlagSpec{flagSpec("json", false, false, "emit deterministic JSON instead of text"), pluginsDirFlag},
				Examples: []string{"csm help", "csm help --json", "csm help --json executors inspect"},
			},
			{
				Name: "run", Summary: "Start a static graph or a single Executor task.",
				Usage: "csm run (--task <requirement> [--plan external] | --plan <file>) [options]", Flags: runFlags(), ExitCodes: workflowExitCodes,
				Examples: []string{`csm run --task "Add a health check"`, `csm run --plan external --task "Review release readiness" --brief`, `csm run --task "Add a health check" --builder-instance dev --workspace "$PWD"`},
			},
			{
				Name: "cancel", Summary: "Request cancellation of one running attempt.", Usage: "csm cancel --run-id ID --graph N --target NODE --attempt N", Flags: []FlagSpec{stateDirFlag, runIDFlag, flagSpec("graph", 0, true, "active graph number"), flagSpec("target", "", true, "node ID"), flagSpec("attempt", 0, true, "in-flight attempt ID")}, ExitCodes: basicExitCodes,
			},
			{
				Name: "resume", Summary: "Respond to an interrupt or select the next static graph.",
				Usage: "csm resume --run-id <id> --interrupt-id <id> [options]", ExitCodes: workflowExitCodes,
				Flags: []FlagSpec{
					runIDFlag, briefRunFlag,
					flagSpec("interrupt-id", "", true, "pending interrupt identifier"),
					flagSpec("graph", 0, false, "expected active graph number (required with next, stop, finish)"), flagSpec("target", "", false, "node ID for targeted revision or challenge"),
					flagSpec("challenge-file", "", false, "host-submitted task plan challenge with evidence"),
					flagSpec("verify-spec", "", false, "trusted replacement checks with a revised task plan"),
					instancesDirFlag, resourcesDirFlag, configFlag,
					stateDirFlag,
					pluginsDirFlag,
					timeoutFlag,
					builderSessionActionFlag,
					flagSpec("plan-json", "", false, "removed, use --plan external and --plan-file"),
					flagSpec("plan-file", "", false, "full static graph JSON file"),
					flagSpec("review-json", "", false, "removed, use --decision and --summary"),
					flagSpec("review-file", "", false, "removed, use --decision and --summary"),
					flagSpec("decision", "", false, "approve, revise, reverify, reject, replan, stop, next, finish"),
					flagSpec("summary", "", false, "review summary (with --decision)"),
					flagSpec("feedback", "", false, "revision feedback"),
					flagSpec("rollback-to", "", false, "reset the target to base or a checkpoint with revise"),
					flagSpec("confirm-transport-from", "", false, "removed, use matching legacy CLI"),
					flagSpec("resume-build", false, false, "continue a pinned task, recovered graph or usage-limit pause"),
					flagSpec("abort", false, false, "abort the run"),
					flagSpec("reason", "", false, "abort reason (with --abort)"),
					maxLiveTurnsFlag,
					executorMaxTurnsFlag,
					budgetLedgerFlag,
				},
				Examples: []string{"csm resume --run-id example --interrupt-id <id> --plan-file plan.json", `csm resume --run-id example --interrupt-id <id> --decision approve --summary "Plan satisfied"`},
			},
			{
				Name: "status", Summary: "Read a run's state, trace, interrupt, token usage, and code delivery.",
				Usage: "csm status --run-id <id> [--brief] [--state-dir <directory>]", Flags: statusFlags, ExitCodes: basicExitCodes,
				Aliases: []string{"runs inspect"}, Examples: []string{"csm status --run-id example --brief", "csm status --run-id example --result task"},
			},
			{
				Name: "executors", Summary: "Discover registered executors and check readiness.",
				Usage: "csm executors <list|inspect|audit|check|verify> [options]", ExitCodes: basicExitCodes,
				Examples: []string{"csm executors list", "csm executors audit <name>"},
				Subcommands: []CommandSpec{
					{
						Name: "list", Summary: "List registered executors and local binary availability.",
						Usage: "csm executors list [options]", Flags: []FlagSpec{configFlag, pluginsDirFlag, flagSpec("brief", false, false, "show static summaries, main limits and historical verification only")}, ExitCodes: basicExitCodes,
						Examples: []string{"csm executors list"},
					},
					{
						Name: "inspect", Summary: "Report an executor's capabilities, configuration, and local prerequisites.",
						Usage: "csm executors inspect <name> [options]", Flags: slices.Concat([]FlagSpec{configFlag, executorConfigFlag, pluginsDirFlag, flagSpec("refresh-policy", false, false, "refresh local model and effort declarations for this binding without a model call")}, authFlags()), ExitCodes: basicExitCodes,
						Examples: []string{"csm executors inspect <name>"},
					},
					{
						Name: "audit", Summary: "Evaluate three-layer contract, capability, and completeness audit results read-only without launching plugins.",
						Usage: "csm executors audit <name> [options]", Flags: executorAuditFlags, ExitCodes: basicExitCodes,
						Examples: []string{"csm executors audit <name>"},
					},
					{
						Name: "check", Summary: "Check local executor readiness or explicitly request live authentication verification.",
						Usage: "csm executors check <name> [options]", Flags: slices.Concat(executorCheckFlags, executorPolicyFlags("")),
						ExitCodes: []ExitCodeSpec{{0, "All active readiness checks passed"}, {1, "A readiness check failed or arguments were invalid"}},
						Examples:  []string{"csm executors check <name>", "csm executors check <name> --live-auth"},
					},
					{
						Name: "verify", Summary: "Verify the executor environment and authentication contract.",
						Usage: "csm executors verify <name> [options]", Flags: executorVerifyFlags,
						ExitCodes: []ExitCodeSpec{{0, "Required verification gates passed"}, {1, "Check summary.failed_gates and summary.unverified_gates, or the argument error"}},
						Examples:  []string{"csm executors verify <name> --mode offline", "csm executors verify <name> --mode live"},
					},
				},
			},
			{
				Name: "instances", Summary: "Manage named executor instances.",
				Usage: "csm instances <list|create|update|inspect|check|remove> [options]", ExitCodes: basicExitCodes,
				Examples: []string{"csm instances list"},
				Subcommands: []CommandSpec{
					{
						Name: "list", Summary: "List instance definitions and per-entry validation errors.",
						Usage: "csm instances list [options]", Flags: []FlagSpec{instancesDirFlag, pluginsDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm instances list"},
					},
					{
						Name: "create", Summary: "Create a private instance definition.",
						Usage: "csm instances create --name <name> --executor <type> [options]", ExitCodes: basicExitCodes,
						Flags: slices.Concat([]FlagSpec{
							instancesDirFlag,
							pluginsDirFlag,
							flagSpec("name", "", true, "new instance name"),
							flagSpec("executor", "", true, "registered executor type"),
							flagSpec("description", "", false, "instance description"),
							executorConfigFlag,
							flagSpec("system-instruction", "", false, "persistent Instance system instruction text"),
							flagSpec("system-instruction-file", "", false, "file containing the persistent Instance system instruction"),
							flagSpec("skills-enabled", false, false, "enable instance-managed skills"),
							flagSpec("skills-dir", "", false, "directory of skills to copy into the instance"),
							flagSpec("mcp-enabled", false, false, "request managed MCP execution if supported"),
							flagSpec("mcp-file", "", false, "MCP declaration file to copy into the instance"),
							permissionsFlag,
						}, executorPolicyFlags(""), authFlags()),
						Examples: []string{"csm instances create --name dev --executor <type>"},
					},
					{
						Name: "update", Summary: "Atomically update instance preferences and description.",
						Usage: "csm instances update <name> [options]", ExitCodes: basicExitCodes,
						Flags:    slices.Concat([]FlagSpec{instancesDirFlag, pluginsDirFlag, permissionsFlag, flagSpec("description", "", false, "new description")}, executorPolicyFlags("")),
						Examples: []string{"csm instances update dev --description 'Go development'"},
					},
					{
						Name: "inspect", Summary: "Read an instance's configuration, resources, and local prerequisites.",
						Usage: "csm instances inspect <name> [options]", Flags: []FlagSpec{instancesDirFlag, configFlag, pluginsDirFlag, flagSpec("refresh-policy", false, false, "refresh policy evidence for this instance selection")}, ExitCodes: basicExitCodes,
						Examples: []string{"csm instances inspect dev"},
					},
					{
						Name: "check", Summary: "Check an instance's executor, resource policy, and readiness.",
						Usage: "csm instances check <name> [options]", ExitCodes: basicExitCodes,
						Flags:    slices.Concat([]FlagSpec{instancesDirFlag}, readinessFlags, executorPolicyFlags("")),
						Examples: []string{"csm instances check dev --preflight=false"},
					},
					{
						Name: "remove", Summary: "Remove an instance after checking for active runs.",
						Usage: "csm instances remove <name> [options]", Flags: []FlagSpec{instancesDirFlag, stateDirFlag, pluginsDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm instances remove dev"},
					},
				},
			},
			{
				Name: "config", Summary: "Initialize, read, or validate CSM configuration.",
				Usage: "csm config <init|show|validate> [options]", ExitCodes: basicExitCodes, Examples: []string{"csm config show"},
				Subcommands: []CommandSpec{
					{
						Name: "init", Summary: "Create a private configuration template.",
						Usage: "csm config init [options]", Flags: []FlagSpec{configFlag, pluginsDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm config init"},
					},
					{
						Name: "show", Summary: "Show effective non-sensitive configuration and its sources.",
						Usage: "csm config show [options]", Flags: []FlagSpec{configFlag, stateDirFlag, pluginsDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm config show --config config.json"},
					},
					{
						Name: "validate", Summary: "Validate the configuration file and report errors.",
						Usage: "csm config validate [options]", Flags: []FlagSpec{configFlag, pluginsDirFlag},
						ExitCodes: []ExitCodeSpec{{0, "Configuration is valid"}, {1, "Configuration or arguments were invalid"}},
						Examples:  []string{"csm config validate --config config.json"},
					},
				},
			},
			{
				Name: "resources", Summary: "Manage user-level reusable skills, MCP declarations, rules, and instructions.",
				Usage: "csm resources <list|inspect|add|update|remove|prune> [options]", ExitCodes: basicExitCodes,
				Examples: []string{"csm resources list", "csm resources add --type skill --name api-review --from ./api-review"},
				Subcommands: []CommandSpec{
					{
						Name: "list", Summary: "List active resources by type and query without creating an empty store.",
						Usage: "csm resources list [options]",
						Flags: []FlagSpec{
							resourcesDirFlag,
							flagSpec("type", "", false, "filter by resource type (skill, mcp, rules, instructions)"),
							flagSpec("query", "", false, "substring filter over resource ID, name, and purpose"),
						},
						ExitCodes: basicExitCodes, Examples: []string{"csm resources list --type skill"},
					},
					{
						Name: "inspect", Summary: "Inspect a resource manifest, redacted content, provenance, versions, and visible references.",
						Usage: "csm resources inspect <id> [options]",
						Flags: []FlagSpec{
							resourcesDirFlag, instancesDirFlag, stateDirFlag,
							flagSpec("version", 0, false, "specific version number (zero selects current version)"),
							flagSpec("brief", false, false, "show version, digest, integrity and reference count without content or provenance"),
						},
						ExitCodes: basicExitCodes, Examples: []string{"csm resources inspect skill/api-review --brief", "csm resources inspect skill/api-review --version 1"},
					},
					{
						Name: "add", Summary: "Import or register a local resource into the content-addressed store.",
						Usage: "csm resources add --type <type> --name <name> --from <path> [options]",
						Flags: []FlagSpec{
							resourcesDirFlag,
							flagSpec("type", "", true, "resource type (skill, mcp, rules, instructions)"),
							flagSpec("name", "", true, "logical resource name"),
							flagSpec("from", "", true, "local file or directory path to import"),
							flagSpec("purpose", "", false, "short description of the resource's purpose"),
							flagSpec("source", "", false, "provenance origin label"),
							flagSpec("license", "", false, "license identifier or note"),
							flagSpec("upstream-version", "", false, "upstream version label if imported"),
						},
						ExitCodes: basicExitCodes, Examples: []string{"csm resources add --type skill --name api-review --from ./api-review"},
					},
					{
						Name: "update", Summary: "Publish a new version of an existing resource with optimistic version checking.",
						Usage: "csm resources update <id> --from <path> --if-version <n> [options]",
						Flags: []FlagSpec{
							resourcesDirFlag,
							flagSpec("from", "", true, "local file or directory path for the new version"),
							flagSpec("if-version", 0, true, "expected current version number"),
							flagSpec("purpose", "", false, "updated resource purpose"),
							flagSpec("source", "", false, "provenance origin label"),
							flagSpec("license", "", false, "license identifier or note"),
							flagSpec("upstream-version", "", false, "upstream version label if imported"),
						},
						ExitCodes: basicExitCodes, Examples: []string{"csm resources update skill/api-review --from ./api-review-v2 --if-version 1"},
					},
					{
						Name: "remove", Summary: "Preview or remove global visibility of a resource without affecting pinned runs.",
						Usage: "csm resources remove <id> [--apply] [options]",
						Flags: []FlagSpec{
							resourcesDirFlag, instancesDirFlag, stateDirFlag,
							flagSpec("apply", false, false, "execute removal (omit for dry-run preview)"),
							flagSpec("if-version", 0, false, "optional expected current version number"),
						},
						ExitCodes: basicExitCodes, Examples: []string{"csm resources remove skill/api-review", "csm resources remove skill/api-review --apply"},
					},
					{
						Name: "prune", Summary: "Preview or reclaim unreferenced content objects from removed resources.",
						Usage: "csm resources prune [--apply] [options]",
						Flags: []FlagSpec{
							resourcesDirFlag, instancesDirFlag, stateDirFlag,
							flagSpec("apply", false, false, "reclaim unreferenced objects (omit for dry-run preview)"),
							flagSpec("preview-digest", "", false, "expected preview digest to prevent stale pruning"),
						},
						ExitCodes: basicExitCodes, Examples: []string{"csm resources prune", "csm resources prune --apply --preview-digest <sha256>"},
					},
				},
			},
			{
				Name: "plugins", Summary: "Discover, verify, and manage installed CEPP executors.",
				Usage: "csm plugins <list|inspect|verify|install|remove> [options]", ExitCodes: basicExitCodes,
				Examples: []string{"csm plugins list"},
				Subcommands: []CommandSpec{
					{
						Name: "list", Summary: "List plugin entries and integrity diagnostics without launching plugins.",
						Usage: "csm plugins list [options]", Flags: []FlagSpec{pluginsDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm plugins list"},
					},
					{
						Name: "inspect", Summary: "Read a plugin manifest and verify its installed entry statically.",
						Usage: "csm plugins inspect <name> [options]", Flags: []FlagSpec{pluginsDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm plugins inspect example"},
					},
					{
						Name: "verify", Summary: "Verify installed files and live handshake agreement.",
						Usage: "csm plugins verify <name> [options]", Flags: []FlagSpec{pluginsDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm plugins verify example"},
					},
					{
						Name: "install", Summary: "Validate and atomically install or upgrade a plugin from a local directory.",
						Usage: "csm plugins install --from <dir> [--upgrade] [options]", ExitCodes: basicExitCodes,
						Flags: []FlagSpec{pluginsDirFlag, stateDirFlag, flagSpec("from", "", true, "plugin source directory"), flagSpec("verified", false, false, "publish the accepted plugin from a private scratch store with its live verification"),
							flagSpec("upgrade", false, false, "allow replacing an installed plugin when no run holds an active lock for it")},
						Examples: []string{"csm plugins install --from ./example"},
					},
					{
						Name: "remove", Summary: "Remove an installed plugin after checking active run locks.",
						Usage: "csm plugins remove <name> [options]", Flags: []FlagSpec{pluginsDirFlag, stateDirFlag}, ExitCodes: basicExitCodes,
						Examples: []string{"csm plugins remove example"},
					},
				},
			},
			{
				Name: "storage", Summary: "Inspect local Run storage and preview selective cleanup.",
				Usage: "csm storage <usage|gc> [options]", ExitCodes: basicExitCodes, Examples: []string{"csm storage usage"},
				Subcommands: []CommandSpec{
					{
						Name: "usage", Summary: "Report logical file bytes by Run without following symlinks.",
						Usage: "csm storage usage [--run-id ID] [--state-dir DIR]", ExitCodes: basicExitCodes,
						Flags:    []FlagSpec{stateDirFlag, flagSpec("run-id", "", false, "restrict the report to one Run")},
						Examples: []string{"csm storage usage"},
					},
					{
						Name: "gc", Summary: "Preview old Run logs and native sessions eligible for removal. Retain results, scratch files and audit records.",
						Usage: "csm storage gc [--run-id ID] [--older-than DURATION] [--merged-into BRANCH] [--apply --preview-digest SHA] [--state-dir DIR]", ExitCodes: basicExitCodes,
						Flags: []FlagSpec{stateDirFlag, flagSpec("run-id", "", false, "restrict cleanup to one Run"),
							flagSpec("older-than", time.Duration(0), false, "minimum time since finish (default 72h for success, 336h for other terminal states, explicit 0s for immediate cleanup)"),
							flagSpec("merged-into", "", false, "also retire merged, unused CSM refs for the specified Run in this local branch"),
							flagSpec("apply", false, false, "remove only the exact previewed items"),
							flagSpec("preview-digest", "", false, "digest returned by the cleanup preview")},
						Examples: []string{"csm storage gc", "csm storage gc --run-id example --older-than 0s --merged-into main"},
					},
				},
			},
			{
				Name: "runs", Summary: "Discover saved runs and review or clean up code delivery.",
				Usage: "csm runs <list|inspect|verification|checkpoints|diff|land|export|cleanup|recover> [options]", ExitCodes: basicExitCodes, Examples: []string{"csm runs list"},
				Subcommands: []CommandSpec{
					{
						Name: "list", Summary: "List saved runs, including entries with incompatible or unreadable state.",
						Usage: "csm runs list [options]", ExitCodes: basicExitCodes,
						Flags: []FlagSpec{
							stateDirFlag,
							flagSpec("status", "", false, "filter by workflow status"),
							flagSpec("limit", 0, false, "maximum results (zero means unlimited)"),
						},
						Examples: []string{"csm runs list --status interrupted --limit 10"},
					},
					{
						Name: "inspect", Summary: "Read a run's state, trace, interrupt, token usage, and code delivery.",
						Usage: "csm runs inspect --run-id <id> [--state-dir <directory>]", Flags: statusFlags, ExitCodes: basicExitCodes,
						AliasFor: "status", Examples: []string{"csm runs inspect --run-id example"},
					},
					{
						Name: "verification", Summary: "Read integrity-checked command verification reports.",
						Usage: "csm runs verification --run-id <id> [--state-dir <directory>]", Flags: evidenceFlags, ExitCodes: basicExitCodes,
						Examples: []string{"csm runs verification --run-id example"},
					},
					{
						Name: "checkpoints", Summary: "Read the code checkpoint and rollback history of a managed worktree.",
						Usage: "csm runs checkpoints --run-id <id> [--state-dir <directory>]", Flags: evidenceFlags, ExitCodes: basicExitCodes,
						Examples: []string{"csm runs checkpoints --run-id example"},
					},
					{
						Name: "diff", Summary: "Read the Git patch and diff statistics for code checkpoint commits.",
						Usage: "csm runs diff --run-id <id> [--state-dir <directory>] [--from <base|cp-XXX>] [--to <head|cp-XXX>]",
						Flags: slices.Concat(evidenceFlags, []FlagSpec{
							flagSpec("from", "base", false, "base commit (cp-XXX for legacy runs only)"),
							flagSpec("to", "head", false, "final head (cp-XXX for legacy runs only)"),
						}),
						ExitCodes: basicExitCodes, Examples: []string{"csm runs diff --run-id example --from base --to head"},
					},
					{
						Name: "recover", Summary: "Inspect an abandoned run. With --to-pause, verify publications and restore eligible managed worktrees without dispatch. Detached processes that close inherited locks may go undetected.",
						Usage: "csm runs recover --run-id <id> [--state-dir <directory>] [--to-pause | --abort] [--reason <text>]",
						Flags: slices.Concat([]FlagSpec{stateDirFlag, runIDFlag}, []FlagSpec{pluginsDirFlag,
							flagSpec("to-pause", false, false, "recover abandoned work under lock, returning a pause or a nonzero failure without dispatch"),
							flagSpec("abort", false, false, "abort an abandoned run and preserve worktree evidence"),
							flagSpec("reason", "", false, "explanation for a recovery action"),
						}),
						ExitCodes: basicExitCodes,
						Examples:  []string{"csm runs recover --run-id example"},
					},
					{
						Name: "land", Summary: "Preview a verified fast-forward into an explicitly named local branch. Never push.",
						Usage: "csm runs land --run-id ID --branch NAME [--apply --expected-head SHA --commit SHA [--cleanup]] [--state-dir DIR]",
						Flags: []FlagSpec{stateDirFlag, runIDFlag, flagSpec("branch", "", true, "current local target branch"),
							flagSpec("apply", false, false, "land the exact previewed commit"),
							flagSpec("expected-head", "", false, "target HEAD from preview"),
							flagSpec("commit", "", false, "verified delivery commit from preview"),
							flagSpec("cleanup", false, false, "remove clean managed worktrees and sessions after landing")},
						ExitCodes: basicExitCodes, Examples: []string{"csm runs land --run-id example --branch main"},
					},
					{
						Name: "export", Summary: "Preview selected files from a completed private task, then publish to a new directory.",
						Usage: "csm runs export --run-id ID --task-id NODE [--graph N] --file PATH [--file PATH ...] --to NEW_DIR [--apply --preview-digest SHA] [--state-dir DIR]",
						Flags: slices.Concat(evidenceFlags, []FlagSpec{
							flagSpec("task-id", "", true, "ordinary task owning the private workspace"),
							flagSpec("file", []string{}, true, "relative path to one regular file (repeatable)"),
							flagSpec("to", "", true, "new directory under an existing parent, outside the state root"),
							flagSpec("apply", false, false, "publish the previewed files without replacing any destination"),
							flagSpec("preview-digest", "", false, "digest from the previous export preview")}),
						ExitCodes: basicExitCodes, Examples: []string{"csm runs export --run-id example --task-id task --file report.pdf --to ./report"},
					},
					{
						Name: "cleanup", Summary: "Remove the managed worktree of a terminal run and preserve its delivery branch.",
						Usage: "csm runs cleanup --run-id <id> [--state-dir <directory>] [--discard-dirty]",
						Flags: slices.Concat([]FlagSpec{stateDirFlag, runIDFlag}, []FlagSpec{flagSpec("discard-dirty", false, false, "allow removal of dirty worktree files after a terminal failure or abort")}), ExitCodes: basicExitCodes,
						Examples: []string{"csm runs cleanup --run-id example"},
					},
				},
			},
		},
	}
}

func (cmd *CommandSpec) child(name string) *CommandSpec {
	for i := range cmd.Subcommands {
		if cmd.Subcommands[i].Name == name {
			return &cmd.Subcommands[i]
		}
	}
	return nil
}

func (cmd *CommandSpec) newFlagSet() *flag.FlagSet {
	flags := flag.NewFlagSet(cmd.Name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	for _, specs := range [][]FlagSpec{helpFlags, cmd.Flags} {
		for _, spec := range specs {
			switch value := spec.Default.(type) {
			case []string:
				flags.Var(new(repeatableStrings), spec.Name, spec.Description)
			case string:
				flags.String(spec.Name, value, spec.Description)
			case bool:
				flags.Bool(spec.Name, value, spec.Description)
			case int:
				flags.Int(spec.Name, value, spec.Description)
			case time.Duration:
				flags.Duration(spec.Name, value, spec.Description)
			}
		}
	}
	return flags
}

func flagValue[T any](flags *flag.FlagSet, name string) T {
	var zero T
	if flags == nil {
		return zero
	}
	option := flags.Lookup(name)
	if option == nil {
		return zero
	}
	return option.Value.(flag.Getter).Get().(T)
}

type repeatableStrings []string

func (s *repeatableStrings) String() string {
	if s == nil {
		return "[]"
	}
	return "[" + strings.Join(*s, ", ") + "]"
}

func (s *repeatableStrings) Get() any { return append([]string{}, (*s)...) }
func (s *repeatableStrings) Set(value string) error {
	*s = append(*s, value)
	return nil
}
