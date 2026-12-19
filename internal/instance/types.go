// Package instance manages persistent executor definitions and the resources
// pinned to a run.
package instance

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/permission"
)

const SchemaVersion = 3

var errSchemaVersion = errors.New("unsupported instance schema version")

var ErrInstanceExists = errors.New("instance already exists")

type ErrInstanceInUse struct {
	Name  string
	RunID string
}

func (err *ErrInstanceInUse) Error() string {
	return fmt.Sprintf("instance %q is in use by locked run %q", err.Name, err.RunID)
}

func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".csm", "instances"), nil
}

type Definition struct {
	SchemaVersion  int                   `json:"schema_version"`
	Name           string                `json:"name"`
	Executor       string                `json:"executor"`
	Description    string                `json:"description,omitempty"`
	Policy         Policy                `json:"policy"`
	Auth           registry.AuthSelector `json:"auth"`
	ExecutorConfig json.RawMessage       `json:"executor_config"`
	Resources      Resources             `json:"resources"`
}

type Policy struct {
	Permissions             *permission.Profile    `json:"permissions,omitempty"`
	Model                   string                 `json:"model,omitempty"`
	Effort                  string                 `json:"effort,omitempty"`
	SandboxMode             string                 `json:"sandbox_mode,omitempty"`
	RequireNativeSandbox    bool                   `json:"require_native_sandbox"`
	RequireNetworkIsolation bool                   `json:"require_network_isolation"`
	NetworkExplicit         bool                   `json:"network_explicit,omitempty"`
	NetworkAccess           bool                   `json:"network_access"`
	ApprovalMode            string                 `json:"approval_mode,omitempty"`
	IdleTimeoutMs           int64                  `json:"idle_timeout_ms,omitempty"`
	SessionAction           executor.SessionAction `json:"session_action,omitempty"`
}

func (p Policy) ExecutionPolicy() executor.Policy {
	return executor.Policy{
		Model: p.Model, Effort: p.Effort, SandboxMode: p.SandboxMode, RequireNativeSandbox: p.RequireNativeSandbox,
		RequireNetworkIsolation: p.RequireNetworkIsolation, NetworkAccess: p.NetworkAccess,
		ApprovalMode: p.ApprovalMode, IdleTimeout: time.Duration(p.IdleTimeoutMs) * time.Millisecond,
	}
}

type Resources struct {
	PromptEnabled bool `json:"prompt_enabled"`
	SkillsEnabled bool `json:"skills_enabled"`
	MCPEnabled    bool `json:"mcp_enabled"`
}

type Skill struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Files       []string `json:"files"`
}

type MCPInfo struct {
	Declared    bool     `json:"declared"`
	ServerNames []string `json:"server_names"`
}

type Inspection struct {
	Definition
	Binary              registry.BinaryInfo        `json:"binary"`
	AuthPrerequisites   registry.AuthPrerequisites `json:"auth_prerequisites"`
	EffectiveConfig     json.RawMessage            `json:"effective_config"`
	LiveAuthVerified    bool                       `json:"live_auth_verified"`
	Skills              []Skill                    `json:"skills"`
	MCP                 MCPInfo                    `json:"mcp"`
	MCPRuntimeSupported bool                       `json:"mcp_runtime_supported"`
	PolicyError         string                     `json:"policy_error,omitempty"`
}

type ListItem struct {
	Name        string `json:"name"`
	Executor    string `json:"executor,omitempty"`
	Description string `json:"description,omitempty"`
	Valid       bool   `json:"valid"`
	Error       string `json:"error,omitempty"`
}

type CreateOptions struct {
	SystemInstruction     string
	SystemInstructionFile string
	SkillsDir             string
	MCPFile               string
}

type ActiveRunLookup func(instanceName string) (runID string, active bool)

// ResourceSnapshot binds the merged instance and task resources to a run.
type ResourceSnapshot struct {
	AssemblyDigest     string            `json:"assembly_digest,omitempty"`
	InstructionsFile   string            `json:"instructions_file,omitempty"`
	InstructionsDigest string            `json:"instructions_digest,omitempty"`
	RulesDir           string            `json:"rules_dir,omitempty"`
	RuleDigests        map[string]string `json:"rule_digests,omitempty"`
	MCPFile            string            `json:"mcp_file,omitempty"`
	SkillsDir          string            `json:"skills_dir,omitempty"`
	SkillDigests       map[string]string `json:"skill_digests,omitempty"`
	MCPEnabled         bool              `json:"mcp_enabled"`
	MCPServerNames     []string          `json:"mcp_server_names,omitempty"`
	MCPDigest          string            `json:"mcp_digest,omitempty"`

	// Admission uses the merged transports at preview time. The MCP digest
	// pins their declaration without adding a field to persisted run data.
	MCPTransports []string `json:"-"`
}

func (r ResourceSnapshot) Clone() ResourceSnapshot {
	r.SkillDigests = maps.Clone(r.SkillDigests)
	r.RuleDigests = maps.Clone(r.RuleDigests)
	r.MCPServerNames = slices.Clone(r.MCPServerNames)
	r.MCPTransports = slices.Clone(r.MCPTransports)
	return r
}

func (r ResourceSnapshot) IsZero() bool {
	return r.AssemblyDigest == "" && r.InstructionsFile == "" && r.InstructionsDigest == "" &&
		r.RulesDir == "" && len(r.RuleDigests) == 0 && r.SkillsDir == "" && len(r.SkillDigests) == 0 &&
		!r.MCPEnabled && len(r.MCPServerNames) == 0 && len(r.MCPTransports) == 0 && r.MCPFile == "" && r.MCPDigest == ""
}

// Managed returns the executor-facing subset of a validated snapshot.
func (snapshot ResourceSnapshot) Managed() executor.ManagedResources {
	return executor.ManagedResources{
		InstructionsFile: snapshot.InstructionsFile, InstructionsDigest: snapshot.InstructionsDigest,
		RulesDir: snapshot.RulesDir, RuleDigests: snapshot.RuleDigests,
		MCPFile: snapshot.MCPFile, MCPDigest: snapshot.MCPDigest,
		SkillsDir: snapshot.SkillsDir, SkillDigests: snapshot.SkillDigests, MCPEnabled: snapshot.MCPEnabled, MCPServerNames: snapshot.MCPServerNames,
	}
}

func (def Definition) validatePolicy(reg registry.Registration) error {
	policy := def.Policy
	if policy.Permissions != nil {
		if err := policy.Permissions.Validate(); err != nil {
			return err
		}
	}
	if policy.IdleTimeoutMs < 0 || policy.IdleTimeoutMs > math.MaxInt64/int64(time.Millisecond) {
		return errors.New("instance idle timeout is out of range")
	}
	resources := executor.ManagedResources{MCPEnabled: def.Resources.MCPEnabled}
	if def.Resources.PromptEnabled {
		resources.InstructionsFile = promptFileName
	}
	if def.Resources.SkillsEnabled {
		resources.SkillsDir = skillsDirectory
	}
	if err := reg.ValidatePolicy(policy.ExecutionPolicy(), resources); err != nil {
		return err
	}
	switch policy.SessionAction {
	case "", executor.SessionActionNew:
	case executor.SessionActionContinue:
		if !reg.Capabilities.SessionResume {
			return errors.New("executor does not support session continuation")
		}
	case executor.SessionActionRecoverTurn:
		if !reg.Capabilities.InterruptedTurnRecovery {
			return errors.New("executor does not support interrupted-turn recovery")
		}
	default:
		return errors.New("unsupported instance session action")
	}
	return nil
}

func (s *Store) validateDefinition(def *Definition, expectedName string, live, creating bool) (registry.Registration, error) {
	if def.SchemaVersion != SchemaVersion {
		return registry.Registration{}, errSchemaVersion
	}
	if !registry.ValidName(def.Name) || def.Name != expectedName {
		return registry.Registration{}, errors.New("instance name must match its directory")
	}
	reg, ok := s.registry.Lookup(def.Executor)
	if !ok {
		return registry.Registration{}, errors.New("unknown instance executor")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return registry.Registration{}, err
	}
	if creating {
		def.Auth, err = reg.ResolveAuth(def.Auth, home, filepath.Join(s.dir, def.Name))
	} else {
		err = def.Auth.ValidateAgainst(reg.AuthContract, home, reg.EnvironmentContract, filepath.Join(s.dir, def.Name))
		if err == nil && def.Auth.AuthSource != "" && !filepath.IsAbs(def.Auth.AuthSource) {
			err = errors.New("stored authentication source must be an absolute local file path")
		}
	}
	if err != nil {
		return registry.Registration{}, err
	}
	if reg.Plugin != nil && !live {
		if err := reg.ValidateStaticConfig(def.ExecutorConfig); err != nil {
			return registry.Registration{}, fmt.Errorf("invalid %s executor configuration: %w", reg.Name, err)
		}
		return reg, nil
	}
	raw, err := reg.ValidateConfig(def.ExecutorConfig)
	if err != nil {
		return registry.Registration{}, fmt.Errorf("invalid %s executor configuration: %w", reg.Name, err)
	}
	var object map[string]json.RawMessage
	if err := registry.DecodeConfig(raw, &object); err != nil {
		return registry.Registration{}, errors.New("validated executor configuration must be an object")
	}
	def.ExecutorConfig = raw
	return reg, nil
}
