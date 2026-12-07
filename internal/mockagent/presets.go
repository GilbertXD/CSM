package mockagent

import "fmt"

// Preset provides an independent config for a named scenario.
func Preset(name string) (Config, error) {
	switch name {
	case "happy_path":
		return Config{}, nil
	case "verify_rework":
		return Config{Verifier: AgentConfig{Calls: []CallConfig{{Outcome: "fail"}}}}, nil
	case "review_revise":
		return Config{Reviewer: AgentConfig{Calls: []CallConfig{{Outcome: "revise"}}}}, nil
	case "replan":
		return Config{Reviewer: AgentConfig{Calls: []CallConfig{{Outcome: "replan"}}}}, nil
	case "verify_budget_exhausted":
		return Config{Verifier: AgentConfig{DefaultOutcome: "fail"}}, nil
	case "review_budget_exhausted":
		return Config{Reviewer: AgentConfig{DefaultOutcome: "revise"}}, nil
	case "replan_budget_exhausted":
		return Config{Reviewer: AgentConfig{DefaultOutcome: "replan"}}, nil
	case "builder_error":
		return Config{Builder: AgentConfig{Calls: []CallConfig{{Error: "scripted builder failure"}}}}, nil
	case "slow":
		return Config{Builder: AgentConfig{DelayMS: 5000}}, nil
	default:
		return Config{}, fmt.Errorf("unknown mock scenario %q", name)
	}
}
