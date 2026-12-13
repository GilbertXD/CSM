package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

type preferenceWarning struct {
	Field     string `json:"field"`
	Source    string `json:"source"`
	Requested string `json:"requested"`
	Reason    string `json:"reason"`
}

// A binding covers the prepared configuration and credential selector, never
// the override being evaluated. Only explicit inspection can refresh it.
func (r *resolution) match(ctx context.Context, reg registry.Registration, pinned registry.RunConfig) error {
	r.PolicyStatus = "unknown"
	if reg.PolicyDescription == nil {
		return nil
	}
	version, err := probeBuilderVersion(ctx, reg, pinned.Config)
	if err != nil {
		return err
	}
	status, err := reg.PolicyDescription(ctx, pinned.Config, pinned.Auth, version, false)
	r.PolicyStatus = status.Status
	if err != nil || status.Status != "unknown" && (status.Status != "valid" || status.Description == nil || status.Description.Validate() != nil) {
		r.Blocker = &problem{Field: "policy_description", Reason: "refresh_required", Hint: "Refresh the matching selection with executors inspect --refresh-policy."}
		return executorVersionError{"policy_unavailable", r.Blocker.Hint}
	}
	if status.Status == "unknown" {
		return nil
	}
	r.identity = &version
	d := status.Description
	r.PolicyDigest = status.SHA256
	if err := r.field("model", d.Model); err != nil {
		return err
	}
	return r.field("effort", d.EffortFor(r.Policy.Model))
}

func (r *resolution) field(name string, rule cepp.PolicyRule) error {
	f := r.Effective[name]
	if f.Value == "" {
		// Native defaults are evidence about execution, not launch overrides.
		if f.Source == "native_default" {
			if rule.Mode == "fixed" {
				r.Effective[name] = policyField{rule.Values[0], "adapter_fixed"}
			} else if rule.Default != "" {
				r.Effective[name] = policyField{rule.Default, "adapter_default"}
			}
		}
		return nil
	}
	if rule.Accepts(f.Value) {
		return nil
	}
	reason := "outside_declared_values"
	if rule.Mode == "unsupported" {
		reason = "unsupported"
	}
	if name == "effort" && f.Source == "global.default_effort" {
		r.Warnings = append(r.Warnings, preferenceWarning{name, f.Source, f.Value, reason})
		r.Effective[name] = policyField{"", "omitted"}
		r.Policy.Effort = ""
		return nil
	}
	hint := "Remove the override or choose an executor supporting this value."
	if name == "model" {
		hint = "Select a declared model or explicitly clear the model override."
	}
	r.Blocker = &problem{Field: name, Source: f.Source, Reason: reason, Hint: hint}
	return executorVersionError{"policy_unsupported", fmt.Sprintf("%s from %s: %s. %s", name, f.Source, reason, hint)}
}

func (r *resolution) verifyIdentity(v *registry.CLIVersionReport) error {
	if before := r.identity; before != nil && (v == nil || !v.ProbeOK || before.BinaryPath != v.BinaryPath || before.BinarySHA256 != v.BinarySHA256 || before.Raw != v.Raw || before.Normalized != v.Normalized) {
		return executorVersionError{"executor_version_changed", "Target CLI identity changed between policy resolution and readiness."}
	}
	return nil
}

func (app application) inspectBinding(ctx context.Context, reg registry.Registration, raw json.RawMessage, auth registry.AuthSelector, name, workspace string, refresh bool) (registry.VerificationStatus, registry.PolicyStatus, error) {
	policy := registry.PolicyStatus{Status: "unknown"}
	status := registry.VerificationStatus{Status: "missing"}
	if reg.Plugin == nil && reg.PolicyDescription == nil {
		return status, policy, nil
	}
	pinned, err := prepareExecutorRun(ctx, reg, raw, auth, name, workspace)
	if err != nil {
		return registry.VerificationStatus{Status: "stale", Reason: "Could not resolve configuration and authentication."}, policy, err
	}
	cli := reg.ProbeVersion(ctx, pinned.Config)
	if !cli.ProbeOK {
		return registry.VerificationStatus{Status: "stale", Reason: "CLI identity unavailable."}, policy, executorVersionError{"executor_version_probe_failed", "Cannot establish target CLI identity."}
	}
	if reg.Plugin != nil {
		binding, err := pluginhost.NewVerificationBinding(*reg.Plugin, cli, pinned.Config, pinned.Auth)
		if err != nil {
			return registry.VerificationStatus{Status: "stale"}, policy, err
		}
		status = app.boundStatus(ctx, reg, binding)
	}
	if reg.PolicyDescription != nil {
		policy, err = reg.PolicyDescription(ctx, pinned.Config, pinned.Auth, cli, refresh)
	}
	return status, policy, err
}
