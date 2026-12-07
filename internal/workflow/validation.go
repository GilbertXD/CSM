package workflow

import (
	"errors"
	"strings"
)

// Validate checks a run request. An empty task ID allows the caller to use a
// generated ID. Rework and replan limits of zero are explicit limits.
func (req RunRequest) Validate() error {
	if strings.TrimSpace(req.Requirement) == "" {
		return errors.New("requirement must contain non-whitespace text")
	}
	if req.TaskID != "" && strings.TrimSpace(req.TaskID) == "" {
		return errors.New("task ID must contain non-whitespace text when supplied")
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
