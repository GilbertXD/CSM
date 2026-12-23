package cepp

// UsageProgressType is an optional CEPP v2 diagnostic. Older hosts can ignore
// the diagnostic and receive the ordinary final report without a wire change.
const UsageProgressType = "csm.usage.v1"

// UsageProgress contains cumulative counters for this execute/run only.
// Input includes cache reads and writes. Output includes reasoning. No payload,
// model text, credentials, rate estimates, or session identifiers are accepted.
type UsageProgress struct {
	Sequence   int64  `json:"sequence"`
	ModelTurns int64  `json:"model_turns"`
	Input      int64  `json:"input_tokens"`
	Cached     int64  `json:"cached_input_tokens"`
	Output     int64  `json:"output_tokens"`
	Write      *int64 `json:"cache_write_tokens,omitempty"`
	Reasoning  *int64 `json:"reasoning_tokens,omitempty"`
}

func (p UsageProgress) Valid() bool {
	return p.Sequence > 0 && p.ModelTurns > 0 && p.ModelTurns <= 1000000 &&
		p.Input >= 0 && p.Input <= 1<<45 && p.Output >= 0 && p.Output <= 1<<45 &&
		p.Cached >= 0 && p.Cached <= p.Input &&
		(p.Write == nil || *p.Write >= 0 && *p.Write <= p.Input-p.Cached) &&
		(p.Reasoning == nil || *p.Reasoning >= 0 && *p.Reasoning <= p.Output)
}
