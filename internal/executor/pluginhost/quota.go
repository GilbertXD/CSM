package pluginhost

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
)

func quotaFailure() *executor.ExecutionError {
	return &executor.ExecutionError{
		Outcome: executor.OutcomeFailed,
		Kind:    executor.FailureQuotaExhausted,
		Message: "Provider quota exhausted. Automatic retries stopped.",
	}
}

// A status such as 429, an exhausted local budget, and temporary request
// throttling are insufficient evidence. Match only explicit provider errors.
// Anchor text at the start so a quoted example elsewhere cannot trigger a stop.
var (
	providerPrefix = regexp.MustCompile(`(?i)^(?:(?:(?:api |provider )?error|http|400|402|403|429|too many requests)[:\s-]+)+`)
	quotaCode      = regexp.MustCompile(`(?i)^(?:insufficient_quota|quota_exhausted|quota_exceeded|usage_limit_reached|` +
		`billing_hard_limit_reached|insufficient_credits|insufficient_balance|credit_balance_too_low)$`)
	throttled = regexp.MustCompile(`(?i)\b(?:[rt]pm|(?:per[- ]|/)(?:minute|second)|(?:requests|tokens)/min)\b`)
	quotaText = regexp.MustCompile(`(?i)^(?:(?:` +
		`you(?:'ve| have)? (?:hit|reached|exceeded) (?:your |the )?(?:current quota|usage limit|plan usage limit)|` +
		`(?:your )?(?:account |monthly |daily )?quota (?:is |has been )?(?:exhausted|exceeded)|` +
		`usage limit (?:reached|exceeded)|(?:your )?credit balance is too low|` +
		`insufficient (?:credits|quota|account balance)|(?:your )?billing hard limit (?:has been )?reached` +
		`)\b|(?:账户|账号|可用)?(?:余额不足|额度已耗尽|额度已用完|配额已耗尽|配额已用完))`)
)

type providerError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type providerEnvelope struct {
	providerError
	Error *providerError `json:"error"`
}

func (e providerEnvelope) detail() providerError {
	if e.Error != nil {
		return *e.Error
	}
	return e.providerError
}

func (e providerError) exhausted() bool {
	for _, code := range []string{e.Code, e.Type} {
		switch strings.ToLower(code) {
		case "invalid_api_key", "authentication_error", "rate_limit_exceeded", "rate_limit_error":
			return false
		}
	}
	if throttled.MatchString(e.Message) {
		return false
	}
	s := strings.TrimSpace(e.Message)
	first, _, _ := strings.Cut(s, ":")
	return quotaCode.MatchString(e.Code) || quotaCode.MatchString(e.Type) || quotaCode.MatchString(first) || quotaText.MatchString(s)
}

// Some CLIs prefix a JSON error body with the HTTP status. Only inspect
// recognized error fields, never search the body for arbitrary substrings.
func providerQuotaExhausted(message string) bool {
	s := strings.TrimSpace(message)
	s = s[len(providerPrefix.FindString(s)):]
	if strings.HasPrefix(s, "{") {
		var body providerEnvelope
		return json.Unmarshal([]byte(s), &body) == nil && body.detail().exhausted()
	}
	return providerError{Message: s}.exhausted()
}

// These are the native error envelopes of the existing adapters. Do not
// inspect arbitrary stderr, assistant content, tool responses or prompts.
func nativeQuotaExhausted(name string, line []byte) bool {
	if !bytes.Contains(line, []byte(`"error`)) && !bytes.Contains(line, []byte(`"turn.failed"`)) &&
		!bytes.Contains(line, []byte(`"is_error"`)) {
		return false
	}
	switch name {
	case "pi":
		var event struct {
			Type    string
			Message struct{ Role, StopReason, ErrorMessage string }
		}
		return json.Unmarshal(line, &event) == nil &&
			event.Type == "message_end" && event.Message.Role == "assistant" && event.Message.StopReason == "error" &&
			providerQuotaExhausted(event.Message.ErrorMessage)
	case "codex":
		var event providerEnvelope
		if json.Unmarshal(line, &event) != nil || (event.Type != "turn.failed" && event.Type != "error") {
			return false
		}
		detail := event.detail()
		if detail.Code == "" && (detail.Type == "" || detail.Type == "turn.failed" || detail.Type == "error") {
			return providerQuotaExhausted(detail.Message)
		}
		return detail.exhausted()
	case "claude":
		var event struct {
			Type, Subtype, Result string
			IsError               bool `json:"is_error"`
			Errors                []string
		}
		if json.Unmarshal(line, &event) != nil || event.Type != "result" || (!event.IsError && !strings.HasPrefix(event.Subtype, "error")) {
			return false
		}
		for _, s := range event.Errors {
			if providerQuotaExhausted(s) {
				return true
			}
		}
		return providerQuotaExhausted(event.Result)
	}
	return false
}
