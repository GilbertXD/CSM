package roleadapter

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
)

// PlanChallenge fits the existing Builder error_detail field. Only the task
// graph opts into this protocol. A claim is never an authorization to replan.
type PlanChallenge struct {
	Task     string   `json:"task_id"`
	Revision int      `json:"plan_revision"`
	Claim    string   `json:"claim"`
	Evidence []string `json:"evidence"`
	Proposal string   `json:"proposal"`
	Impact   []string `json:"impact"`
}

func ParseChallenge(raw []byte, task string, revision int) (PlanChallenge, error) {
	var c PlanChallenge
	if len(raw) > 16384 || jsonv2.Unmarshal(raw, &c, jsonv2.RejectUnknownMembers(true)) != nil || c.Task != task || c.Revision != revision || strings.TrimSpace(c.Claim) == "" || strings.TrimSpace(c.Proposal) == "" || len(c.Evidence) == 0 || len(c.Impact) == 0 {
		return c, errors.New("plan_challenge requires matching task and revision, claim, evidence, proposal and impact")
	}
	for _, v := range append(c.Evidence, c.Impact...) {
		if strings.TrimSpace(v) == "" {
			return c, errors.New("plan_challenge needs nonblank evidence and impact")
		}
	}
	return c, nil
}
