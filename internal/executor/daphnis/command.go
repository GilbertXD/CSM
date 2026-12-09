package daphnis

import (
	"regexp"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
)

const (
	sandboxMode  = "none"
	approvalMode = "full"
)

var sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

func securityDefaults() executor.SecurityBoundary {
	return executor.SecurityBoundary{
		NativeSandboxEnforced: false,
		SandboxMode:           sandboxMode,
		NetworkIsolated:       false,
		ApprovalMode:          approvalMode,
		Notes: []string{
			"Daphnis does not provide an OS-level filesystem sandbox or tool network isolation.",
			"Non-interactive execution runs with --approval-mode full, --no-web, and --no-mcp by default.",
			"Managed MCP is disabled by default (allow_managed_mcp=false). When explicitly enabled, MCP servers run under host user privileges without OS sandbox or network isolation.",
		},
	}
}

func validatePolicy(policy executor.Policy, caps executor.Capabilities, resources ...executor.ManagedResources) error {
	if err := executor.ValidatePolicy(caps, policy, resources...); err != nil {
		return err
	}
	return executor.ValidateSecurityDefaults(securityDefaults(), policy)
}

func (cfg Config) validatePolicy(policy executor.Policy, caps executor.Capabilities, resources ...executor.ManagedResources) error {
	if err := validatePolicy(policy, caps, resources...); err != nil {
		return err
	}
	for _, resource := range resources {
		if resource.MCPEnabled && !enabledDefaultFalse(cfg.AllowManagedMCP) {
			return &executor.ExecutionError{
				Outcome: executor.OutcomePolicyUnsupported,
				Kind:    executor.FailurePolicyUnsupported,
				Message: "Daphnis managed MCP is disabled by default because MCP servers run without OS sandbox or network isolation; set allow_managed_mcp=true (--daphnis-allow-managed-mcp) to opt in explicitly",
			}
		}
	}
	return nil
}

func resolveProviderAndModel(cfg Config, env runtimeEnv, policy executor.Policy) (provider, model string) {
	provider = cfg.Provider
	model = cfg.Model
	if policy.Model != "" {
		raw := strings.TrimSpace(policy.Model)
		if p, m, ok := strings.Cut(raw, "/"); ok && validProvider(p) && p != "" && m != "" {
			provider, model = p, m
		} else if p, m, ok := strings.Cut(raw, ":"); ok && validProvider(p) && p != "" && m != "" {
			provider, model = p, m
		} else {
			model = raw
			switch {
			case strings.HasPrefix(raw, "deepseek-"):
				provider = "deepseek"
			case strings.HasPrefix(raw, "mimo-"):
				provider = "mimo"
			}
		}
	}
	if provider == "" {
		provider = env.lookup("LLM_PROVIDER")
	}
	if model == "" {
		model = env.lookup("LLM_MODEL")
	}
	return provider, model
}

func (cfg Config) args(req executor.ExecuteRequest, files runFiles, provider, model string) []string {
	args := []string{"run"}
	switch req.Session.Action {
	case executor.SessionActionContinue:
		args = append(args, "--session", req.Session.SessionID)
	case executor.SessionActionRecoverTurn:
		args = append(args, "--session", req.Session.SessionID)
		if req.Session.RecoveryKind == "FAILED_USER" {
			args = append(args, "--retry")
		} else {
			args = append(args, "--continue")
		}
		args = append(args, "--recovery-key", req.Session.RecoveryKey)
	default:
		args = append(args, "--workspace", req.Workspace)
	}
	args = append(args, "--approval-mode", approvalMode)
	if provider != "" {
		args = append(args, "--provider", provider)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	thinking := cfg.Thinking
	if req.Policy.Effort != "" {
		thinking = req.Policy.Effort
	}
	if thinking != "" {
		args = append(args, "--thinking", thinking)
	}
	if req.Policy.NetworkAccess {
		args = append(args, "--web")
	} else {
		args = append(args, "--no-web")
	}
	if req.Resources.MCPEnabled && enabledDefaultFalse(cfg.AllowManagedMCP) {
		args = append(args, "--mcp")
	} else {
		args = append(args, "--no-mcp")
	}
	args = append(args, "-o", files.output, "--output", "jsonl")
	if req.Session.Action != executor.SessionActionRecoverTurn {
		args = append(args, "-")
	}
	return args
}

func (cfg Config) boundary(req executor.ExecuteRequest) executor.SecurityBoundary {
	webNote := "Built-in web search/fetch tools are disabled via --no-web."
	if req.Policy.NetworkAccess {
		webNote = "Built-in web search/fetch tools are enabled via --web."
	}
	mcpNote := "Managed MCP is disabled via --no-mcp."
	if req.Resources.MCPEnabled && enabledDefaultFalse(cfg.AllowManagedMCP) {
		mcpNote = "Managed MCP is explicitly enabled via --mcp; MCP servers run with host user privileges without OS sandbox or network isolation and may perform local execution or network access."
	}
	boundary := securityDefaults()
	boundary.WorkspacePath = req.Workspace
	boundary.Notes = append(boundary.Notes,
		webNote,
		mcpNote,
		"Tool subprocesses and MCP servers are not network-isolated or OS-sandboxed by Daphnis.",
	)
	return boundary
}
