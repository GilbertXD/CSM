package storage

// The old call scripts are decoded for schema 12 and 13 only.
// LegacyCursors records the number of calls consumed by each mock role.
type LegacyCursors struct {
	Planner  uint64 `json:"planner"`
	Builder  uint64 `json:"builder"`
	Verifier uint64 `json:"verifier"`
	Reviewer uint64 `json:"reviewer"`
}

type LegacyConfig struct {
	Planner  LegacyAgentConfig `json:"planner"`
	Builder  LegacyAgentConfig `json:"builder"`
	Verifier LegacyAgentConfig `json:"verifier"`
	Reviewer LegacyAgentConfig `json:"reviewer"`
}

// LegacyAgentConfig applies the default delay to each call and the default outcome
// to calls without an outcome override, including calls after the script ends.
type LegacyAgentConfig struct {
	DelayMS        int64              `json:"delay_ms"`
	DefaultOutcome string             `json:"default_outcome"`
	Calls          []LegacyCallConfig `json:"calls"`
}

// LegacyCallConfig overrides one call. A nil DelayMS uses the agent's default delay.
type LegacyCallConfig struct {
	DelayMS *int64 `json:"delay_ms"`
	Outcome string `json:"outcome"`
	Error   string `json:"error"`
}
