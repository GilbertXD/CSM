package workflow

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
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
		name          string
		mode          RoleMode
		allowExternal bool
	}{
		{"planner", modes.Planner, true},
		{"builder", modes.Builder, false},
		{"verifier", modes.Verifier, false},
		{"reviewer", modes.Reviewer, true},
	} {
		if role.mode != RoleModeMock && !(role.allowExternal && role.mode == RoleModeExternal) {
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
	return req.Limits.Validate()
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
