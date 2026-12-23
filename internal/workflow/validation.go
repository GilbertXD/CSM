package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

var (
	runIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	commitSHAPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

func ValidateRunID(runID string) error {
	if !runIDPattern.MatchString(runID) {
		return errors.New("run ID must be 1–64 ASCII letters, digits, underscores, or hyphens and start with a letter or digit")
	}
	return nil
}

func (modes RoleModes) Validate() error {
	modes = modes.WithDefaults()
	for _, role := range []struct {
		name      string
		mode      RoleMode
		alternate RoleMode
	}{
		{"planner", modes.Planner, RoleModeExternal},
		{"builder", modes.Builder, RoleModeExecutor},
		{"verifier", modes.Verifier, RoleModeCommand},
		{"reviewer", modes.Reviewer, RoleModeExternal},
	} {
		if role.mode != RoleModeMock && role.mode != role.alternate {
			return fmt.Errorf("unsupported %s mode %q", role.name, role.mode)
		}
	}
	return nil
}

// Validate checks a run request. Empty run and task IDs allow callers to
// generate IDs. Rework and replan limits of zero are explicit limits.
func (req RunRequest) Validate() error {
	if strings.TrimSpace(req.Requirement) == "" {
		return errors.New("requirement must contain non-whitespace text")
	}
	if req.TaskID != "" && strings.TrimSpace(req.TaskID) == "" {
		return errors.New("task ID must contain non-whitespace text when supplied")
	}
	if req.RunID != "" {
		if err := ValidateRunID(req.RunID); err != nil {
			return err
		}
	}
	if err := req.RoleModes.Validate(); err != nil {
		return err
	}
	if err := req.VerifierConfig.Validate(req.RoleModes.WithDefaults().Verifier); err != nil {
		return err
	}
	if req.VerifierConfig.VerifyRepairSessionAction == SessionActionContinue && req.RoleModes.Builder != RoleModeExecutor {
		return errors.New("verification repair session continuation requires an executor Builder")
	}
	if err := req.ExecutorSelection.Validate(); err != nil {
		return err
	}
	switch req.WorkspaceMode {
	case "", WorkspaceModeDirect, WorkspaceModeWorktree:
	default:
		return fmt.Errorf("unsupported workspace mode %q", req.WorkspaceMode)
	}
	if err := req.WorkspaceSpec.Validate(req.RunID); err != nil {
		return err
	}
	if req.WorkspaceMode != "" && req.WorkspaceSpec.Mode != "" && req.WorkspaceMode != req.WorkspaceSpec.Mode {
		return errors.New("workspace mode does not match the workspace snapshot")
	}
	if req.WorkspaceMode == WorkspaceModeWorktree || req.WorkspaceSpec.Mode == WorkspaceModeWorktree {
		if req.RoleModes.Builder != RoleModeExecutor {
			return errors.New("worktree mode requires an executor Builder")
		}
		if req.WorkspaceSpec.Mode == WorkspaceModeWorktree && req.WorkspaceSpec.WorktreePath != req.Workspace {
			return errors.New("builder workspace does not match the managed worktree path")
		}
	}
	if req.RoleModes.Builder == RoleModeExecutor {
		if strings.TrimSpace(req.ExecutorSelection.Builder) == "" {
			return errors.New("builder executor selection is required in executor mode")
		}
		if strings.TrimSpace(req.Workspace) == "" {
			return errors.New("workspace is required in executor mode")
		}
		info, err := os.Stat(req.Workspace)
		if err != nil {
			return fmt.Errorf("inspect workspace: %w", err)
		}
		if !info.IsDir() {
			return errors.New("workspace must be a directory")
		}
		if err := req.BuilderPolicy.Validate(); err != nil {
			return err
		}
	}
	if len(req.BuilderConfig) != 0 {
		if err := ValidateBuilderConfig(req.BuilderConfig); err != nil {
			return err
		}
	}
	if !req.BuilderCLIVersion.IsZero() {
		if req.RoleModes.Builder != RoleModeExecutor {
			return errors.New("builder CLI version requires executor mode")
		}
		if err := req.BuilderCLIVersion.Validate(); err != nil {
			return err
		}
	}
	if !req.BuilderPlugin.IsZero() {
		if req.RoleModes.Builder != RoleModeExecutor || req.BuilderPlugin.Name != req.ExecutorSelection.Builder {
			return errors.New("builder plugin requires a matching executor selection")
		}
		if err := req.BuilderPlugin.Validate(); err != nil {
			return err
		}
		if req.BuilderCLIVersion.BinarySHA256 == "" {
			return errors.New("builder plugin requires a pinned target CLI SHA-256")
		}
	}
	if err := req.BuilderEnvironment.Validate(req.RoleModes.Builder); err != nil {
		return err
	}
	if err := req.BuilderAuth.Validate(); err != nil {
		return err
	}
	if err := ValidateResourceSnapshot(req.BuilderResources); err != nil {
		return err
	}
	if req.WorkspaceMode == WorkspaceModeDirect || req.WorkspaceSpec.Mode == WorkspaceModeDirect {
		if req.Limits.MaxEnvRetries > 0 || req.Limits.MaxProtocolRetries > 0 {
			return errors.New("automatic Builder retries require worktree mode")
		}
	}
	return req.Limits.Validate()
}

func (v EnvironmentVerification) Validate(mode RoleMode) error {
	if v.AllowUnverified && v.RequireLiveVerified {
		return errors.New("the environment verification override conflicts with requiring live verification")
	}
	if v != (EnvironmentVerification{}) && mode != RoleModeExecutor {
		return errors.New("environment verification options require an executor Builder")
	}
	return nil
}

func (s WorkspaceSnapshot) Validate(runID string) error {
	switch s.Mode {
	case "", WorkspaceModeDirect:
		if s != (WorkspaceSnapshot{Mode: s.Mode}) {
			return errors.New("select worktree mode to supply a Git worktree identity")
		}
	case WorkspaceModeWorktree:
		if err := ValidateRunID(runID); err != nil {
			return err
		}
		if s.Branch != "csm/"+runID || !commitSHAPattern.MatchString(s.BaseCommit) ||
			!filepath.IsAbs(s.RepoRoot) || !filepath.IsAbs(s.WorktreeGitDir) || !filepath.IsAbs(s.WorktreePath) ||
			filepath.Base(s.WorktreePath) != "worktree" || s.WorktreePath == s.RepoRoot {
			return errors.New("invalid managed worktree identity")
		}
		if s.MainRepoDirtyCount < 0 || s.MainRepoDirtyAtStart != (s.MainRepoDirtyCount > 0) {
			return errors.New("invalid main repository dirty count")
		}
	default:
		return fmt.Errorf("unsupported workspace snapshot mode %q", s.Mode)
	}
	return nil
}

// Validate checks the manifest's run identity and active commit chain.
func (m CodeCheckpointManifest) Validate(runID string) error {
	if m.RunID != runID || !commitSHAPattern.MatchString(m.BaseCommit) {
		return errors.New("invalid code checkpoint manifest run ID or base commit")
	}
	activeHead := m.BaseCommit
	knownCommits := map[string]struct{}{m.BaseCommit: {}}
	for i, cp := range m.Checkpoints {
		if cp.ID != fmt.Sprintf("cp-%03d", i+1) || !commitSHAPattern.MatchString(cp.CommitSHA) ||
			len(cp.CommitSHA) != len(m.BaseCommit) || cp.EmptyDiff != (cp.CommitSHA == cp.ParentSHA) {
			return fmt.Errorf("invalid code checkpoint at position %d", i+1)
		}
		if cp.GitRef != CodeCheckpointRef(runID, cp.ID) {
			return fmt.Errorf("code checkpoint %s has invalid git ref %q", cp.ID, cp.GitRef)
		}
		if _, ok := knownCommits[cp.ParentSHA]; !ok {
			return fmt.Errorf("code checkpoint %s has an unknown parent commit", cp.ID)
		}
		knownCommits[cp.CommitSHA] = struct{}{}
		switch cp.Status {
		case CodeCheckpointActive:
			if cp.ParentSHA != activeHead {
				return fmt.Errorf("code checkpoint %s breaks the active commit chain", cp.ID)
			}
			activeHead = cp.CommitSHA
		case CodeCheckpointRolledBack:
		default:
			return fmt.Errorf("code checkpoint %s has invalid status %q", cp.ID, cp.Status)
		}
	}
	if m.ActiveHead != activeHead {
		return errors.New("code checkpoint manifest active head disagrees with the active chain")
	}
	return nil
}

func (s ExecutorSelection) Validate() error {
	if s.Builder != "" && !registry.ValidName(s.Builder) {
		return errors.New("invalid builder executor name")
	}
	if s.BuilderInstance != "" && (s.Builder == "" || !registry.ValidName(s.BuilderInstance)) {
		return errors.New("invalid builder instance selection")
	}
	return nil
}

func (p BuilderPolicy) Validate() error {
	if p.RoleVersion != 0 && RoleContracts(p.RoleVersion) == nil {
		return errors.New("unsupported role contract version")
	}
	if p.TimeoutMs < 0 || p.TimeoutMs > math.MaxInt64/int64(time.Millisecond) {
		return errors.New("builder timeout is out of range")
	}
	if p.IdleTimeoutMs < 0 || p.IdleTimeoutMs > math.MaxInt64/int64(time.Millisecond) {
		return errors.New("builder idle timeout is out of range")
	}
	switch p.SessionAction {
	case "", SessionActionNew, SessionActionContinue, SessionActionRecoverTurn:
		return nil
	default:
		return errors.New("unsupported builder session action")
	}
}

func (v CLIVersionSnapshot) Validate() error {
	switch v.Status {
	case registry.CompatibilityVerified:
		if v.UnverifiedAllowed {
			return errors.New("unverified CLI authorization requires an unknown version")
		}
	case registry.CompatibilityUnknown:
		if !v.UnverifiedAllowed {
			return errors.New("unknown CLI version requires per-run authorization")
		}
	default:
		return errors.New("invalid builder CLI version status")
	}
	if !filepath.IsAbs(v.BinaryPath) || filepath.Clean(v.BinaryPath) != v.BinaryPath || strings.ContainsAny(v.BinaryPath, "\x00\r\n") {
		return errors.New("builder CLI binary path must be absolute and clean")
	}
	if v.BinarySHA256 != "" && !validSHA256(v.BinarySHA256) {
		return errors.New("invalid builder CLI binary SHA-256")
	}
	if _, err := registry.ParseSemVer(v.Normalized); err != nil {
		return errors.New("builder CLI version must be a valid semantic version")
	}
	if strings.TrimSpace(v.Raw) == "" || len(v.Raw) > 256 || !utf8.ValidString(v.Raw) || strings.ContainsFunc(v.Raw, unicode.IsControl) {
		return errors.New("invalid raw builder CLI version")
	}
	return (registry.VersionSupport{VerifiedVersions: v.VerifiedVersions}).Validate()
}

func (p PluginSnapshot) Validate() error {
	if !registry.ValidName(p.Name) || p.ProtocolVersion != cepp.ProtocolVersion {
		return errors.New("invalid builder plugin name or protocol version")
	}
	if _, err := registry.ParseSemVer(p.PluginVersion); err != nil {
		return errors.New("builder plugin version must be a valid semantic version")
	}
	if !filepath.IsAbs(p.BinaryPath) || filepath.Clean(p.BinaryPath) != p.BinaryPath || strings.ContainsAny(p.BinaryPath, "\x00\r\n") {
		return errors.New("builder plugin binary path must be absolute and clean")
	}
	if !validSHA256(p.ManifestSHA256) || !validSHA256(p.BinarySHA256) {
		return errors.New("invalid builder plugin manifest or binary SHA-256")
	}
	return nil
}

// ValidateBuilderConfig checks the storage envelope. The registered adapter
// validates the meaning and sensitivity of its fields before use.
func ValidateBuilderConfig(raw json.RawMessage) error {
	var config map[string]json.RawMessage
	if err := registry.DecodeConfig(raw, &config); err != nil {
		return errors.New("builder configuration must be a valid JSON object")
	}
	return nil
}

func ParseSessionEnvID(id string) (int, bool) {
	digits, ok := strings.CutPrefix(id, "env-")
	seq, err := strconv.Atoi(digits)
	return seq, ok && err == nil && seq > 0 && fmt.Sprintf("%03d", seq) == digits
}

// Validate checks the Host session binding stored in a run or checkpoint.
func (ref SessionRef) Validate() error {
	if _, ok := ParseSessionEnvID(ref.EnvID); !ok || !registry.ValidName(ref.Executor) || strings.TrimSpace(ref.SessionID) == "" {
		return errors.New("session requires an executor, native session ID, and valid environment ID")
	}
	switch ref.Action {
	case SessionActionNew, SessionActionContinue, SessionActionRecoverTurn:
		return nil
	default:
		return errors.New("invalid persisted session action")
	}
}

// ValidateResourceSnapshot checks the shape of a persisted run binding.
func ValidateResourceSnapshot(r ResourceSnapshot) error {
	if r.IsZero() {
		return nil
	}
	if !validSHA256(r.AssemblyDigest) {
		return errors.New("resource snapshot requires a valid assembly SHA-256 digest")
	}
	var configDir string
	for _, entry := range []struct{ path, name string }{
		{r.InstructionsFile, "instructions.md"}, {r.RulesDir, "rules"},
		{r.SkillsDir, "skills"}, {r.MCPFile, "mcp.json"},
	} {
		if entry.path == "" {
			continue
		}
		parent := filepath.Dir(entry.path)
		if !filepath.IsAbs(entry.path) || filepath.Clean(entry.path) != entry.path ||
			strings.ContainsAny(entry.path, "\x00\r\n") || filepath.Base(entry.path) != entry.name ||
			filepath.Base(parent) != "config" || configDir != "" && configDir != parent {
			return errors.New("snapshot resources must share the run-local config directory")
		}
		configDir = parent
	}
	if (r.InstructionsFile != "") != (r.InstructionsDigest != "") ||
		r.InstructionsDigest != "" && !validSHA256(r.InstructionsDigest) {
		return errors.New("invalid instruction snapshot path or SHA-256 digest")
	}
	for _, tree := range []struct {
		dir     string
		digests map[string]string
		skills  bool
	}{{r.RulesDir, r.RuleDigests, false}, {r.SkillsDir, r.SkillDigests, true}} {
		if tree.dir == "" && len(tree.digests) != 0 {
			return errors.New("resource digests require a run-local snapshot directory")
		}
		for name, digest := range tree.digests {
			if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\\x00\r\n") || !validSHA256(digest) {
				return errors.New("invalid resource snapshot path or SHA-256 digest")
			}
			if tree.skills {
				if !strings.Contains(name, "/") {
					return errors.New("skill snapshot files require a skill directory")
				}
			} else if ext := strings.ToLower(filepath.Ext(name)); ext != ".md" && ext != ".txt" {
				return errors.New("rule snapshot files must use .md or .txt")
			}
			for part := range strings.SplitSeq(name, "/") {
				if strings.HasPrefix(part, ".") {
					return errors.New("resource snapshot paths cannot contain hidden names")
				}
			}
		}
	}
	if (r.MCPFile != "") != (r.MCPDigest != "") ||
		r.MCPDigest == "" && (r.MCPEnabled || len(r.MCPServerNames) != 0) ||
		r.MCPDigest != "" && !validSHA256(r.MCPDigest) {
		return errors.New("invalid MCP snapshot path or SHA-256 digest")
	}
	if !slices.IsSorted(r.MCPServerNames) {
		return errors.New("MCP snapshot server names must be sorted")
	}
	for index, name := range r.MCPServerNames {
		if !registry.ValidName(name) || (index > 0 && r.MCPServerNames[index-1] == name) {
			return errors.New("invalid or duplicate MCP snapshot server name")
		}
	}
	return nil
}

func validSHA256(digest string) bool {
	if len(digest) != 2*sha256.Size || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (limits RunLimits) Validate() error {
	switch {
	case limits.MaxEnvRetries < 0 || limits.MaxProtocolRetries < 0:
		return errors.New("Builder retry limits must be non-negative")
	case limits.RetryBackoffMs < 0 || limits.RetryBackoffMs > math.MaxInt64/int64(time.Millisecond):
		return errors.New("invalid retry backoff")
	case limits.MaxVerifyReworks < 0:
		return errors.New("max verify reworks must be non-negative")
	case limits.MaxReviewReworks < 0:
		return errors.New("max review reworks must be non-negative")
	case limits.MaxReplans < 0:
		return errors.New("max replans must be non-negative")
	case limits.MaxSteps <= 0:
		return errors.New("max steps must be positive")
	default:
		return nil
	}
}

func ValidateResumePayload(pending PendingInterrupt, payload ResumePayload) error {
	if payload.InterruptID == "" || payload.InterruptID != pending.InterruptID {
		return errors.New("interrupt ID must match the pending interrupt")
	}
	if payload.RollbackTo != "" {
		if payload.Abort || pending.Kind != InterruptReviewRequired ||
			payload.ReviewOutput == nil || payload.ReviewOutput.Decision != ReviewDecisionReplan {
			return errors.New("rollback_to requires a pending review and a replan decision")
		}
		if payload.RollbackTo != "base" && !validCodeCheckpointID(payload.RollbackTo) {
			return errors.New("rollback_to must be base or a code checkpoint ID such as cp-001")
		}
	}
	if payload.ResumeBuild && (pending.Kind != InterruptBuilderPausedLimit || payload.Abort) {
		return errors.New("resume_build requires a Builder usage-limit pause and cannot be combined with abort")
	}
	if payload.Abort {
		if payload.PlanOutput != nil || payload.ReviewOutput != nil {
			return errors.New("abort cannot be combined with a plan or review output")
		}
		return nil
	}

	switch pending.Kind {
	case InterruptBuilderPausedLimit:
		if !payload.ResumeBuild || payload.PlanOutput != nil || payload.ReviewOutput != nil {
			return errors.New("Builder usage-limit pause requires resume_build or abort")
		}
		return nil
	case InterruptPlanRequired:
		if payload.PlanOutput == nil || payload.ReviewOutput != nil {
			return errors.New("pending planner interrupt requires only a plan output")
		}
		plan := payload.PlanOutput.Plan
		if err := plan.ValidateVerificationCommands(); err != nil {
			return err
		}
		if strings.TrimSpace(plan.Summary) == "" {
			return errors.New("plan summary must contain non-whitespace text")
		}
		for _, step := range plan.Steps {
			if strings.TrimSpace(step) != "" {
				return nil
			}
		}
		return errors.New("plan must contain at least one non-blank step")
	case InterruptReviewRequired:
		if payload.ReviewOutput == nil || payload.PlanOutput != nil {
			return errors.New("pending reviewer interrupt requires only a review output")
		}
		review := payload.ReviewOutput
		switch review.Decision {
		case ReviewDecisionApprove, ReviewDecisionRevise, ReviewDecisionReplan:
		default:
			return fmt.Errorf("unsupported review decision %q", review.Decision)
		}
		if strings.TrimSpace(review.Summary) == "" {
			return errors.New("review summary must contain non-whitespace text")
		}
		return nil
	default:
		return fmt.Errorf("unsupported interrupt kind %q", pending.Kind)
	}
}

func validCodeCheckpointID(id string) bool {
	digits, ok := strings.CutPrefix(id, "cp-")
	seq, err := strconv.ParseUint(digits, 10, 64)
	return ok && err == nil && seq > 0 && fmt.Sprintf("cp-%03d", seq) == id
}

func (c VerifierConfig) Validate(mode RoleMode) error {
	if mode != RoleModeCommand && !c.IsZero() {
		return errors.New("verification command settings require command mode")
	}
	switch c.VerifyRepairSessionAction {
	case "", SessionActionNew, SessionActionContinue:
	default:
		return errors.New("verification repair session action must be new or continue")
	}
	if err := verifier.ValidateTimeoutMs(c.DefaultTimeoutMs); err != nil {
		return err
	}
	if len(c.Commands) != 0 {
		_, _, err := verifier.MergeCommands(c.Commands, nil)
		return err
	}
	return nil
}

func (p Plan) ValidateVerificationCommands() error {
	if len(p.VerificationCommands) == 0 {
		return nil
	}
	_, _, err := verifier.MergeCommands(nil, p.VerificationCommands)
	return err
}
