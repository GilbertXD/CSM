package cepp

import "errors"

var (
	ErrFrameTooLarge       = errors.New("CEPP frame exceeds its size limit")
	ErrTruncatedFrame      = errors.New("CEPP frame is missing its terminating LF")
	ErrInvalidFrame        = errors.New("invalid CEPP JSON-RPC frame")
	ErrInvalidBody         = errors.New("invalid CEPP message body")
	ErrUnsupportedProtocol = errors.New("unsupported CEPP protocol version")
)

type RPCErrorCode int64

const (
	RPCParseError     RPCErrorCode = -32700
	RPCInvalidRequest RPCErrorCode = -32600
	RPCMethodNotFound RPCErrorCode = -32601
	RPCInvalidParams  RPCErrorCode = -32602
	RPCInternalError  RPCErrorCode = -32603
)

type RPCError struct {
	Code    RPCErrorCode `json:"code"`
	Message string       `json:"message"`
}

func (e RPCError) valid(id int64) bool {
	if e.Message == "" || id < 0 {
		return false
	}
	switch e.Code {
	case RPCParseError, RPCInvalidRequest:
		return true
	case RPCMethodNotFound, RPCInvalidParams, RPCInternalError:
		return id > 0
	}
	return false
}

type Outcome string

const (
	OutcomeCompleted         Outcome = "completed"
	OutcomeBlocked           Outcome = "blocked"
	OutcomeFailed            Outcome = "failed"
	OutcomeTimedOut          Outcome = "timed_out"
	OutcomeIdleTimedOut      Outcome = "idle_timed_out"
	OutcomeCanceled          Outcome = "canceled"
	OutcomePausedLimit       Outcome = "paused_limit"
	OutcomeInvalidResult     Outcome = "invalid_result"
	OutcomePolicyUnsupported Outcome = "policy_unsupported"
)

type FailureKind string

const (
	FailureModelUnavailable FailureKind = "model_unavailable"
	FailureAuthRejected     FailureKind = "auth_rejected"
	FailureRequestBudget    FailureKind = "request_budget_exhausted"
	// The provider explicitly rejected an execution due to depleted quota.
	// A generic rate limit or a local dispatch cap does not imply this failure.
	FailureQuotaExhausted    FailureKind = "quota_exhausted"
	FailureNone              FailureKind = "none"
	FailurePolicyUnsupported FailureKind = "policy_unsupported"
	FailureBinaryNotFound    FailureKind = "binary_not_found"
	FailureEnvError          FailureKind = "env_error"
	FailureProtocolError     FailureKind = "protocol_error"
	FailureLockConflict      FailureKind = "lock_conflict"
	FailurePausedLimit       FailureKind = "paused_limit"
	FailureTimeout           FailureKind = "timed_out"
	FailureIdleTimeout       FailureKind = "idle_timeout"
	FailureCanceled          FailureKind = "canceled"
	FailureExecutionError    FailureKind = "execution_error"
)

type ErrorDetail struct {
	Outcome     Outcome     `json:"outcome"`
	FailureKind FailureKind `json:"failure_kind"`
	Message     string      `json:"message"`
	Retryable   bool        `json:"retryable"`
}

func (e ErrorDetail) validFailure() bool {
	switch e.Outcome {
	case OutcomeTimedOut:
		return e.FailureKind == FailureTimeout
	case OutcomeIdleTimedOut:
		return e.FailureKind == FailureIdleTimeout
	case OutcomeCanceled:
		return e.FailureKind == FailureCanceled
	case OutcomePausedLimit:
		return e.FailureKind == FailurePausedLimit
	case OutcomeInvalidResult:
		return e.FailureKind == FailureProtocolError
	case OutcomePolicyUnsupported:
		return e.FailureKind == FailurePolicyUnsupported
	case OutcomeBlocked, OutcomeFailed:
		switch e.FailureKind {
		case FailureModelUnavailable, FailureAuthRejected, FailureRequestBudget, FailureQuotaExhausted, FailureBinaryNotFound, FailureEnvError, FailureProtocolError, FailureLockConflict, FailureExecutionError:
			return true
		}
	}
	return false
}

// ValidateFailure checks a domain failure carried in a control result.
func (e ErrorDetail) ValidateFailure() error {
	if e.Message == "" || !e.validFailure() {
		return errors.New("invalid CEPP domain failure")
	}
	return nil
}

// ValidateOutcome checks the result shape common to every execution outcome.
// The Host separately validates the report, artifacts, policy and agent output.
func (r ExecuteRunResult) ValidateOutcome() error {
	if r.OK == nil || r.Reported == nil {
		return errors.New("CEPP run result requires ok and reported fields")
	}
	if !*r.OK {
		return r.ErrorDetail.ValidateFailure()
	}
	if r.Outcome != OutcomeCompleted || r.FailureKind != FailureNone || r.Retryable || r.Message != "" {
		return errors.New("inconsistent CEPP run success")
	}
	return nil
}
