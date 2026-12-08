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
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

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
		{"verifier", modes.Verifier, ""},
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
	if err := req.ExecutorSelection.Validate(); err != nil {
		return err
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
	if err := req.BuilderAuth.Validate(); err != nil {
		return err
	}
	if err := req.BuilderResources.Validate(); err != nil {
		return err
	}
	if req.ExecutorSelection.BuilderInstance == "" && !req.BuilderResources.IsZero() {
		return errors.New("builder resources require an instance selection")
	}
	return req.Limits.Validate()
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

// ValidateBuilderConfig checks the storage envelope. The registered adapter
// validates the meaning and sensitivity of its fields before use.
func ValidateBuilderConfig(raw json.RawMessage) error {
	var config map[string]json.RawMessage
	if err := registry.DecodeConfig(raw, &config); err != nil {
		return errors.New("builder configuration must be a valid JSON object")
	}
	return nil
}

func (r ResourceSnapshot) Validate() error {
	if r.SkillsDir == "" {
		if len(r.SkillDigests) != 0 {
			return errors.New("skill digests require a run-local skills directory")
		}
	} else if !filepath.IsAbs(r.SkillsDir) || filepath.Clean(r.SkillsDir) != r.SkillsDir || strings.ContainsRune(r.SkillsDir, 0) {
		return errors.New("skill snapshot directory must be an absolute, clean path")
	}
	for name, digest := range r.SkillDigests {
		if !fs.ValidPath(name) || !strings.Contains(name, "/") || strings.ContainsAny(name, "\\\x00\r\n") || !validSHA256(digest) {
			return errors.New("invalid skill snapshot path or SHA-256 digest")
		}
		for part := range strings.SplitSeq(name, "/") {
			if strings.HasPrefix(part, ".") {
				return errors.New("skill snapshot paths cannot contain hidden names")
			}
		}
	}
	if r.MCPDigest == "" {
		if r.MCPEnabled || len(r.MCPServerNames) != 0 {
			return errors.New("managed MCP snapshot requires a declaration digest")
		}
	} else if !validSHA256(r.MCPDigest) {
		return errors.New("invalid MCP snapshot SHA-256 digest")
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
	if payload.Abort {
		if payload.PlanOutput != nil || payload.ReviewOutput != nil {
			return errors.New("abort cannot be combined with a plan or review output")
		}
		return nil
	}

	switch pending.Kind {
	case InterruptPlanRequired:
		if payload.PlanOutput == nil || payload.ReviewOutput != nil {
			return errors.New("pending planner interrupt requires only a plan output")
		}
		plan := payload.PlanOutput.Plan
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
