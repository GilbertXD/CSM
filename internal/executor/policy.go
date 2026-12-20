package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

type Policy struct {
	HostReadOnly            bool // Core-only narrowing of a host-owned workspace sandbox.
	MaxProviderRequests     int
	RequireNativeSandbox    bool
	RequireNetworkIsolation bool
	NetworkAccess           bool
	SandboxMode             string
	ApprovalMode            string
	// Model and Effort are optional settings interpreted by the executor.
	Model              string
	Effort             string
	Timeout            time.Duration
	IdleTimeout        time.Duration
	MaxStderrBytes     int
	MaxStdoutLineBytes int
	Env                map[string]string `json:"-"`
}

func ValidatePolicy(caps Capabilities, policy Policy, resources ...ManagedResources) error {
	switch {
	case policy.MaxProviderRequests < 0 || (policy.MaxProviderRequests > 0 && !caps.ProviderRequestLimit):
		return unsupportedPolicy("executor cannot enforce the provider request limit")
	case policy.RequireNativeSandbox && !caps.NativeSandbox:
		return unsupportedPolicy("executor does not support a native sandbox")
	case policy.RequireNetworkIsolation && !caps.NetworkIsolation:
		return unsupportedPolicy("executor does not support network isolation")
	}
	for _, resource := range resources {
		switch {
		case (resource.InstructionsFile != "" || resource.InstructionsDigest != "") && !caps.SystemInstruction:
			return unsupportedPolicy("executor does not support system instructions")
		case (resource.RulesDir != "" || len(resource.RuleDigests) != 0) && !caps.ManagedRules:
			return unsupportedPolicy("executor does not support managed rules")
		case (resource.MCPEnabled || len(resource.MCPServerNames) != 0 || resource.MCPFile != "" || resource.MCPDigest != "") && !caps.ManagedMCP:
			return unsupportedPolicy("executor does not support managed MCP runtime execution")
		case (resource.SkillsDir != "" || len(resource.SkillDigests) != 0) && !caps.ManagedSkills:
			return unsupportedPolicy("executor does not support managed skills")
		}
	}
	return validateRuntimeLimits(policy)
}

// ValidateExecutionPolicy checks the runtime request, including instructions
// supplied directly instead of through an assembly file.
func ValidateExecutionPolicy(caps Capabilities, req ExecuteRequest) error {
	if req.SystemInstruction != "" && !caps.SystemInstruction {
		return unsupportedPolicy("executor does not support system instructions")
	}
	return ValidatePolicy(caps, req.Policy, req.Resources)
}

// ValidateOutputRequest checks the requested output format before execution.
func ValidateOutputRequest(caps Capabilities, schema json.RawMessage, required bool) error {
	if required && !caps.OutputSchema {
		return unsupportedPolicy("executor does not support structured output schemas")
	}
	if len(bytes.TrimSpace(schema)) == 0 {
		if required {
			return environmentError("a structured output schema is required")
		}
		return nil
	}
	if err := ValidateOutputSchema(schema); err != nil {
		failure := environmentError(fmt.Sprintf("invalid output schema: %v", err))
		failure.Cause = err
		return failure
	}
	return nil
}

// ValidateSecurityDefaults applies the adapter's fixed sandbox boundaries.
func ValidateSecurityDefaults(defaults SecurityBoundary, policy Policy) error {
	switch {
	case defaults.SandboxMode != "" && policy.SandboxMode != "" && policy.SandboxMode != defaults.SandboxMode:
		return unsupportedPolicy(fmt.Sprintf("executor requires sandbox mode %s", defaults.SandboxMode))
	case defaults.NetworkIsolated && policy.NetworkAccess:
		return unsupportedPolicy("executor requires tool network isolation")
	case defaults.ApprovalMode != "" && policy.ApprovalMode != "" && policy.ApprovalMode != defaults.ApprovalMode:
		return unsupportedPolicy(fmt.Sprintf("executor requires approval mode %s", defaults.ApprovalMode))
	}
	return nil
}

func validateRuntimeLimits(policy Policy) error {
	if policy.Timeout < 0 || policy.IdleTimeout < 0 {
		return environmentError("execution timeouts must be non-negative")
	}
	if policy.MaxStderrBytes < 0 || policy.MaxStdoutLineBytes < 0 || policy.MaxStdoutLineBytes > math.MaxInt-2 {
		return environmentError("invalid subprocess output limits")
	}
	return nil
}

func ValidateSessionRequest(caps Capabilities, session SessionRef) error {
	switch session.Action {
	case "", SessionActionNew:
		return nil
	case SessionActionContinue:
		if !caps.SessionResume {
			return unsupportedPolicy("executor does not support session continuation")
		}
		if strings.TrimSpace(session.SessionID) == "" {
			return unsupportedPolicy("session continuation requires a session ID")
		}
	case SessionActionRecoverTurn:
		if !caps.InterruptedTurnRecovery {
			return unsupportedPolicy("executor does not support interrupted-turn recovery")
		}
		if strings.TrimSpace(session.SessionID) == "" || strings.TrimSpace(session.RecoveryKey) == "" {
			return unsupportedPolicy("interrupted-turn recovery requires a session ID and recovery key")
		}
	default:
		return unsupportedPolicy("unsupported session action")
	}
	return nil
}

func unsupportedPolicy(message string) *ExecutionError {
	return &ExecutionError{Outcome: OutcomePolicyUnsupported, Kind: FailurePolicyUnsupported, Message: message}
}

func environmentError(message string) *ExecutionError {
	return &ExecutionError{Outcome: OutcomeFailed, Kind: FailureEnvError, Message: message}
}

func ValidateWorkspace(workspace string) error {
	if strings.TrimSpace(workspace) == "" {
		return environmentError("workspace directory is required")
	}
	info, err := os.Stat(workspace)
	if err != nil {
		return environmentError(fmt.Sprintf("inspect workspace: %v", err))
	}
	if !info.IsDir() {
		return environmentError("workspace must be a directory")
	}
	return nil
}

// ValidateExecutionDirs checks the workspace and directory layout without
// creating anything. The runtime can create a missing final artifact directory.
func ValidateExecutionDirs(workspace string, dirs ExecutionDirs) error {
	if err := ValidateWorkspace(workspace); err != nil {
		return err
	}
	if strings.TrimSpace(dirs.StepArtifactDir) == "" {
		return environmentError("step artifact directory is required")
	}
	info, err := os.Lstat(dirs.StepArtifactDir)
	switch {
	case err == nil && !hostfs.PrivateDir(dirs.StepArtifactDir, info):
		return environmentError("step artifact directory must be a private 0700 directory")
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return environmentError(fmt.Sprintf("inspect step artifact directory: %v", err))
	}
	workspacePath, err := resolveDirectory(workspace)
	if err != nil {
		return environmentError(fmt.Sprintf("resolve workspace: %v", err))
	}
	artifactPath, err := resolveDirectory(dirs.StepArtifactDir)
	if err != nil {
		return environmentError(fmt.Sprintf("resolve step artifact directory: %v", err))
	}
	if containsPath(artifactPath, workspacePath) {
		return environmentError("step artifact directory must not contain the workspace")
	}

	paths := []string{artifactPath}
	for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir} {
		if dir == "" {
			continue
		}
		resolved, err := resolveDirectory(dir)
		if err != nil {
			return environmentError(fmt.Sprintf("resolve executor directory: %v", err))
		}
		for _, path := range paths {
			if containsPath(path, resolved) || containsPath(resolved, path) {
				return environmentError("executor configuration, session and artifact directories must be separate")
			}
		}
		paths = append(paths, resolved)
	}
	return nil
}

// ValidateExecutionDirsWithProtectedPaths checks the isolated directory
// contract in addition to the generic subprocess directory layout.
func ValidateExecutionDirsWithProtectedPaths(workspace string, dirs ExecutionDirs, homeDir string, protectedHostPaths []string) error {
	if err := ValidateExecutionDirs(workspace, dirs); err != nil {
		return err
	}
	if dirs.SessionDataDir != "" {
		info, err := os.Lstat(filepath.Clean(dirs.SessionDataDir))
		switch {
		case err == nil && !hostfs.PrivateDir(dirs.SessionDataDir, info):
			return environmentError("session data directory must be a private 0700 directory")
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return environmentError(fmt.Sprintf("inspect session data directory: %v", err))
		}
	}
	for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir} {
		if dir == "" {
			continue
		}
		if err := isolation.ValidateIsolatedPath(dir, homeDir, protectedHostPaths, workspace); err != nil {
			return environmentError(fmt.Sprintf("invalid isolated execution directory: %v", err))
		}
	}
	return nil
}

func resolveDirectory(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := resolveExistingDirectory(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	// A dangling symlink is distinct from a missing directory.
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	// Only the final path component may be missing.
	parent, err := resolveExistingDirectory(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func resolveExistingDirectory(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q must be a directory", path)
	}
	return resolved, nil
}

func containsPath(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	// SameFile also recognizes aliases on case-insensitive filesystems.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(dirInfo, info) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

type ProxyConfig struct {
	HTTPProxy  string `json:"http_proxy,omitempty"`
	HTTPSProxy string `json:"https_proxy,omitempty"`
	ALLProxy   string `json:"all_proxy,omitempty"`
	NOProxy    string `json:"no_proxy,omitempty"`
}

func (p ProxyConfig) Validate() error {
	for _, setting := range []struct{ name, value string }{
		{"HTTP_PROXY", p.HTTPProxy}, {"HTTPS_PROXY", p.HTTPSProxy}, {"ALL_PROXY", p.ALLProxy},
	} {
		name, value := setting.name, setting.value
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.User != nil {
			return fmt.Errorf("%s must be a valid proxy URL without embedded credentials", name)
		}
		switch u.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return fmt.Errorf("%s uses an unsupported proxy scheme", name)
		}
		if u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return fmt.Errorf("%s must contain only a proxy scheme, host, and optional port", name)
		}
	}
	if strings.ContainsAny(p.NOProxy, "@/?#") {
		// CIDR entries use a slash. Reject URL syntax while accepting CIDRs.
		for entry := range strings.SplitSeq(p.NOProxy, ",") {
			entry = strings.TrimSpace(entry)
			if strings.Contains(entry, "/") {
				if _, _, err := net.ParseCIDR(entry); err != nil {
					return errors.New("NO_PROXY contains an invalid CIDR or URL")
				}
			} else if strings.ContainsAny(entry, "@?#") {
				return errors.New("NO_PROXY contains URL or credential syntax")
			}
		}
	}
	if strings.ContainsAny(p.NOProxy, "\x00\r\n") {
		return errors.New("NO_PROXY must be a comma-separated list")
	}
	return nil
}
