package pluginhost

import (
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func TestNativeQuotaExhausted(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		quota      bool
	}{
		{"pi", `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"API Error: 429 {\"error\":{\"code\":\"insufficient_quota\"}}"}}`, true},
		{"pi", `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"402 账户余额不足，请充值"}}`, true},
		{"pi", `{"type":"message_end","message":{"role":"toolResult","stopReason":"error","errorMessage":"quota_exhausted"}}`, false},
		{"pi", `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","errorMessage":"insufficient_quota","content":[{"text":"quota exceeded"}]}}`, false},
		{"pi", `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"HTTP 429 Too Many Requests"}}`, false},
		{"pi", `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"insufficient_quota"}}`, false},
		{"codex", `{"type":"turn.failed","error":{"message":"You've hit your usage limit. Try again later."}}`, true},
		{"codex", `{"type":"error","code":"usage_limit_reached"}`, true},
		{"codex", `{"type":"error","message":"You exceeded your current quota, please check your plan and billing details."}`, true},
		{"codex", `{"type":"turn.failed","error":{"code":"rate_limit_exceeded","message":"Rate limit reached for model X on requests per minute."}}`, false},
		{"codex", `{"type":"error","code":"rate_limit_exceeded","message":"Quota exceeded"}`, false},
		{"codex", `{"type":"turn.failed","error":{"type":"authentication_error","message":"insufficient_quota"}}`, false},
		{"codex", `{"type":"error","message":"Quota exceeded for requests per minute"}`, false},
		{"codex", `{"type":"turn.failed","error":{"message":"429 {\"error\":{\"code\":\"insufficient_quota\"}}"}}`, true},
		{"codex", `{"type":"item.completed","item":{"type":"agent_message","text":"quota_exhausted"},"error":{"code":"quota_exceeded"}}`, false},
		{"codex", `{"type":"error","message":"tool failed: insufficient_quota"}`, false},
		{"codex", `{"type":"error","message":"401 Unauthorized"}`, false},
		{"codex", `{"type":"turn.failed","error":{"message":"Disk quota exceeded."}}`, false},
		{"codex", `{"type":"turn.failed","error":{"code":"quota_exceeded"}`, false},
		{"claude", `{"type":"result","is_error":true,"result":"Your credit balance is too low to access the API."}`, true},
		{"claude", `{"type":"result","subtype":"error_during_execution","errors":["billing_hard_limit_reached"]}`, true},
		{"claude", `{"type":"result","subtype":"success","is_error":false,"result":"quota_exhausted"}`, false},
		{"claude", `{"type":"user","is_error":true,"result":"quota_exhausted"}`, false},
		{"custom", `{"type":"error","code":"quota_exhausted"}`, false},
	} {
		if got := nativeQuotaExhausted(tc.name, []byte(tc.line)); got != tc.quota {
			t.Errorf("%s event %s quota=%t, want %t", tc.name, tc.line, got, tc.quota)
		}
	}
}

// Exercise the actual CEPP path with a local shell fixture, including a plugin
// that sets retryable on a permanent quota wall and legacy generic failures.
func TestQuotaReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    cepp.FailureKind
		message string
		want    executor.FailureKind
	}{
		{"explicit", cepp.FailureQuotaExhausted, "provider details", executor.FailureQuotaExhausted},
		{"legacy-json", cepp.FailureExecutionError, `API Error: 400 {"error":{"type":"invalid_request_error","message":"Your credit balance is too low. provider details"}}`, executor.FailureQuotaExhausted},
		{"legacy", cepp.FailureExecutionError, "insufficient_quota: provider details", executor.FailureQuotaExhausted},
		{"explicit-paused", cepp.FailurePausedLimit, "usage limit reached, provider details", executor.FailureQuotaExhausted},
		{"temporary-pause", cepp.FailurePausedLimit, "rate limit exceeded", executor.FailurePausedLimit},
		{"rate-limit", cepp.FailureExecutionError, "429 Too Many Requests", executor.FailureExecutionError},
		{"auth", cepp.FailureAuthRejected, "quota_exhausted", executor.FailureAuthRejected},
		{"no-error", cepp.FailureNone, "quota_exhausted", executor.FailureNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := hostFixtureMetadata()
			meta.Capabilities.PausedLimit = true
			ready := cepp.InspectLocalResult{AuthPrerequisites: hostFixturePrerequisites(cepp.AuthNone, true), EffectiveConfig: meta.DefaultConfig}
			reply := cepp.ExecuteRunResult{OK: new(false), ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeFailed, FailureKind: tc.kind, Message: tc.message, Retryable: true}, Reported: &cepp.ExecutionReport{}}
			if tc.kind == cepp.FailurePausedLimit {
				reply.Outcome = cepp.OutcomePausedLimit
			}
			if tc.kind == cepp.FailureNone {
				reply.OK = new(true)
				reply.ErrorDetail = cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone}
				reply.Output = &cepp.AgentOutput{Text: tc.message}
				reply.Reported.StderrTail = "insufficient_quota"
			}
			reg, _ := installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodInspectLocal, ready, "")+hostFixtureReply(t, cepp.MethodExecuteRun, reply, ""))
			result, err := buildExecutor(t, reg, meta.DefaultConfig).Execute(t.Context(), fixtureRequest(t))
			if result.FailureKind != tc.want || (err == nil) != (tc.want == executor.FailureNone) {
				t.Fatalf("kind %s want %s, err %v", result.FailureKind, tc.want, err)
			}
			if tc.want == executor.FailureQuotaExhausted && (result.Outcome != executor.OutcomeFailed || result.Retryable || strings.Contains(err.Error(), "provider details")) {
				t.Fatalf("quota error must be terminal and sanitized, got %s, %t, %v", result.Outcome, result.Retryable, err)
			}
		})
	}
}

// Exercise cancellation before a provider returns its CEPP receipt, plus
// final log drain when a legacy plugin exits before the first polling tick.
func TestNativeQuotaStop(t *testing.T) {
	const event = `{"type":"turn.failed","error":{"code":"insufficient_quota"}}`
	for _, tc := range []struct{ name, command string }{{"active", "sleep 15\n"}, {"fast", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			req := fixtureRequest(t)
			meta := hostFixtureMetadata()
			meta.Name = "codex"
			ready := cepp.InspectLocalResult{AuthPrerequisites: hostFixturePrerequisites(cepp.AuthNone, true), EffectiveConfig: meta.DefaultConfig}
			before := "printf '%s\\n' " + shellQuote(event) + " > " + shellQuote(req.Dirs.StepArtifactDir+"/stdout.log") + "\n" + tc.command
			reply := cepp.ExecuteRunResult{OK: new(false), ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeFailed, FailureKind: cepp.FailureExecutionError, Message: "generic CLI failure"}, Reported: &cepp.ExecutionReport{}}
			reg, _ := installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodInspectLocal, ready, "")+hostFixtureReply(t, cepp.MethodExecuteRun, reply, before))
			result, err := buildExecutor(t, reg, meta.DefaultConfig).Execute(t.Context(), req)
			if err == nil || result.FailureKind != executor.FailureQuotaExhausted || result.Retryable || result.Observed.Canceled || result.Observed.TimedOut {
				t.Fatalf("provider quota failure misclassified, got %+v err %v", result, err)
			}
		})
	}
}
