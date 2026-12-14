// Package permission resolves Builder authorizations independently of adapter
// feature declarations. Only host-controlled launch rules count as Enforced.
package permission

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

var names = []string{
	"workspace_read", "workspace_write", "outside_read", "outside_write",
	"shell", "background_process", "system_install",
	"internet", "local_service", "local_listen", "lan",
	"browser", "desktop", "managed_mcp", "personal_config", "extra_credentials",
}

const (
	Enforced      = "Enforced"
	Configuration = "Configuration"
	Unsupported   = "Unsupported"
)

type Rule struct {
	Allow           *bool    `json:"allow"`
	Scope           []string `json:"scope,omitempty"`
	RequireEnforced bool     `json:"require_enforced,omitempty"`
}
type Profile map[string]Rule
type Decision struct {
	Rule
	Source      string `json:"source"`
	Capability  string `json:"capability"`
	Enforcement string `json:"enforcement"`
	Basis       string `json:"basis"`
}
type Snapshot map[string]Decision

var domain = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validScope(key, value string) bool {
	if value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	switch key {
	case "outside_read", "outside_write", "workspace_read", "workspace_write":
		outside := strings.HasPrefix(key, "outside_")
		return filepath.IsAbs(value) == outside && filepath.Clean(value) == value && value != ".." && !strings.HasPrefix(value, "../")
	case "managed_mcp":
		return registry.ValidName(value)
	case "local_service", "local_listen":
		n, err := strconv.ParseUint(value, 10, 16)
		return err == nil && n > 0 && strconv.FormatUint(n, 10) == value
	case "internet", "lan":
		if len(value) > 253 {
			return false
		}
		for part := range strings.SplitSeq(value, ".") {
			if !domain.MatchString(part) {
				return false
			}
		}
		return true
	}
	return false
}

func (p Profile) Validate() error {
	for name, r := range p {
		if !slices.Contains(names, name) || r.Allow == nil {
			return fmt.Errorf("unknown permission or missing allow: %q", name)
		}
		if r.Scope != nil && (len(r.Scope) == 0 || !*r.Allow) {
			return fmt.Errorf("permission %s needs a nonempty allow scope", name)
		}
		for i, v := range r.Scope {
			if !validScope(name, v) || slices.Contains(r.Scope[:i], v) {
				return fmt.Errorf("invalid or duplicate %s scope", name)
			}
		}
	}
	return nil
}

// Missing keys inherit. A lower layer may narrow a scope but cannot restore
// a denied permission, remove a required guarantee or extend an allowlist.
func merge(global, preset, task Profile) (Snapshot, error) {
	out := Snapshot{}
	for _, k := range names {
		out[k] = Decision{Source: "default", Capability: "unknown", Enforcement: Unsupported, Basis: "no_trusted_control"}
	}
	for i, p := range []Profile{global, preset, task} {
		if err := p.Validate(); err != nil {
			return nil, err
		}
		for k, v := range p {
			d := out[k]
			if *v.Allow && d.Allow != nil {
				if !*d.Allow {
					return nil, fmt.Errorf("%s denied by %s", k, d.Source)
				}
				if len(d.Scope) > 0 {
					if v.Scope == nil {
						v.Scope = d.Scope
					}
					for _, value := range v.Scope {
						if !slices.Contains(d.Scope, value) {
							return nil, fmt.Errorf("%s exceeds %s scope", k, d.Source)
						}
					}
				}
			}
			v.RequireEnforced = v.RequireEnforced || d.RequireEnforced
			d.Rule = v
			d.Source = []string{"global", "instance", "task"}[i]
			out[k] = d
		}
	}
	return out, nil
}

func (s Snapshot) Denied(name string) bool { return s[name].Allow != nil && !*s[name].Allow }

// Resolve never grants broad network access to implement a narrower request.
// The CEPP model transport may share a loopback proxy with tools.
func Resolve(reg registry.Registration, policy executor.Policy, proxy *executor.ProxyConfig, res executor.ManagedResources, global, preset, task Profile) (Snapshot, error) {
	out, err := merge(global, preset, task)
	if err != nil {
		return nil, err
	}
	host := runtime.GOOS == "darwin" && reg.Plugin != nil && reg.EnvironmentContract.SandboxOwner == cepp.SandboxHost
	set := func(k, level, basis, capability string) {
		d := out[k]
		d.Enforcement, d.Basis, d.Capability = level, basis, capability
		out[k] = d
	}
	restrict := func(k, basis string) {
		d := out[k]
		// Upper-layer allows are ceilings. A concrete task request for
		// access that the host forbids must be rejected before launch.
		if d.Allow == nil || !*d.Allow || d.Source != "task" && !d.RequireEnforced {
			d.Allow = new(false)
			d.Scope = nil
			if d.Source == "default" || d.Source != "task" && !out.Denied(k) {
				d.Source = "runtime"
			}
			out[k] = d
		}
		set(k, Enforced, basis, "host_sandbox")
	}
	if host {
		restrict("outside_write", "host_deny_except_session_step_devnull")
		if reg.SecurityDefaults.SandboxMode == "read-only" || out.Denied("workspace_write") {
			restrict("workspace_write", "host_read_only")
		} else {
			d := out["workspace_write"]
			if d.Allow == nil {
				d.Allow = new(true)
				d.Source = "runtime"
				out["workspace_write"] = d
			}
			set("workspace_write", Enforced, "host_workspace_except_metadata", "host_sandbox")
		}
		if !policy.NetworkAccess {
			restrict("local_listen", "host_network_deny")
			var ports []string
			if proxy != nil {
				for _, raw := range []string{proxy.HTTPProxy, proxy.HTTPSProxy, proxy.ALLProxy} {
					if raw == "" {
						continue
					}
					u, err := url.Parse(raw)
					if err != nil || !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname()) || !validScope("local_service", u.Port()) {
						return nil, fmt.Errorf("host sandbox requires a loopback proxy with an explicit port")
					}
					if !slices.Contains(ports, u.Port()) {
						ports = append(ports, u.Port())
					}
				}
			}
			if len(ports) == 0 {
				for _, k := range []string{"internet", "local_service", "lan"} {
					restrict(k, "host_network_deny")
				}
			} else {
				for _, k := range []string{"internet", "lan"} {
					set(k, Unsupported, "direct_denied_proxy_shared", "host_sandbox")
				}
				d := out["local_service"]
				for _, port := range ports {
					if out.Denied("local_service") || len(d.Scope) > 0 && !slices.Contains(d.Scope, port) {
						return nil, fmt.Errorf("local_service conflicts with shared proxy port")
					}
				}
				if d.Allow == nil {
					d.Allow = new(true)
					d.Source = "runtime"
				}
				d.Scope = ports
				out["local_service"] = d
				set("local_service", Enforced, "host_proxy_ports_only", "host_sandbox")
			}
		}
	} else {
		if policy.SandboxMode == "read-only" || policy.SandboxMode == "workspace-write" {
			for _, k := range []string{"outside_write", "workspace_write"} {
				set(k, Configuration, "adapter_sandbox_mode", "adapter_config")
			}
		}
		if reg.Capabilities.NetworkIsolation && policy.RequireNetworkIsolation {
			for _, k := range []string{"internet", "lan", "local_service", "local_listen"} {
				set(k, Configuration, "adapter_network_isolation", "adapter_declared")
			}
		}
	}
	// This permission covers only grants through CSM's managed MCP channel.
	// It says nothing about programs the agent can launch via shell.
	m := out["managed_mcp"]
	if m.RequireEnforced && m.Allow != nil && *m.Allow && !res.MCPEnabled {
		return nil, fmt.Errorf("managed_mcp requires an enabled server binding")
	}
	cap := "unavailable"
	if reg.Capabilities.ManagedMCP {
		cap = "adapter_declared"
	}
	if res.MCPEnabled {
		if !reg.Capabilities.ManagedMCP || out.Denied("managed_mcp") || len(res.MCPServerNames) == 0 {
			return nil, fmt.Errorf("managed_mcp unavailable or denied")
		}
		for _, server := range res.MCPServerNames {
			if len(m.Scope) > 0 && !slices.Contains(m.Scope, server) {
				return nil, fmt.Errorf("managed_mcp server outside permission scope")
			}
		}
		m.Scope = slices.Clone(res.MCPServerNames)
	} else {
		m.Scope = nil
	}
	m.Allow = new(res.MCPEnabled)
	if m.Source == "default" {
		m.Source = "runtime"
	}
	out["managed_mcp"] = m
	set("managed_mcp", Enforced, "host_managed_grants_only", cap)
	for _, k := range names {
		d := out[k]
		if d.Allow == nil {
			continue
		}
		if *d.Allow && (d.Basis == "host_read_only" || d.Basis == "host_network_deny" || d.Basis == "host_deny_except_session_step_devnull") {
			return nil, fmt.Errorf("%s conflicts with enforced runtime restrictions", k)
		}
		if len(d.Scope) > 0 && k != "managed_mcp" && k != "local_service" {
			return nil, fmt.Errorf("%s scoped enforcement unsupported", k)
		}
		if (!*d.Allow || len(d.Scope) > 0 || d.RequireEnforced) && d.Enforcement != Enforced {
			return nil, fmt.Errorf("%s requires Enforced, got %s (%s)", k, d.Enforcement, d.Basis)
		}
	}
	return out, nil
}
